package auth

// R9: Postgres write-through persistence for auth security state.
// 2FA attempts, account-recovery requests, and trusted devices are
// security-critical: losing them on restart resets brute-force lockouts,
// strands in-flight recovery codes, and re-trusts revoked devices.

import (
	"database/sql"
	"fmt"
	"time"
)

// EnsureAuthStateTables creates the auth-state tables if they do not exist.
func EnsureAuthStateTables(db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("auth state persistence requires a database")
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS auth_recovery_requests (
			id BIGINT PRIMARY KEY,
			user_id BIGINT NOT NULL,
			recovery_method TEXT NOT NULL,
			recovery_code TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL,
			requested_at TIMESTAMPTZ NOT NULL,
			completed_at TIMESTAMPTZ,
			reviewed_by BIGINT,
			reviewed_at TIMESTAMPTZ,
			review_notes TEXT NOT NULL DEFAULT '',
			ip_address TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_auth_recovery_user ON auth_recovery_requests(user_id, status)`,
		`CREATE TABLE IF NOT EXISTS auth_recovery_audit (
			id BIGSERIAL PRIMARY KEY,
			request_id BIGINT NOT NULL,
			user_id BIGINT NOT NULL,
			action TEXT NOT NULL,
			performed_by BIGINT,
			ip_address TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			details TEXT NOT NULL DEFAULT '',
			performed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS auth_trusted_devices (
			id BIGINT PRIMARY KEY,
			user_id BIGINT NOT NULL,
			device_fingerprint TEXT NOT NULL,
			device_name TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			ip_address TEXT NOT NULL DEFAULT '',
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL,
			last_used_at TIMESTAMPTZ NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_auth_devices_user ON auth_trusted_devices(user_id, is_active)`,
		`CREATE TABLE IF NOT EXISTS auth_2fa_attempts (
			user_id BIGINT PRIMARY KEY,
			attempts INT NOT NULL DEFAULT 0,
			last_attempt TIMESTAMPTZ NOT NULL,
			locked_until TIMESTAMPTZ
		)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("ensure auth state tables: %w", err)
		}
	}
	return nil
}

// ---- recovery requests ----

func persistRecoveryRequest(db *sql.DB, r *AccountRecoveryRequest) error {
	_, err := db.Exec(
		`INSERT INTO auth_recovery_requests
		 (id, user_id, recovery_method, recovery_code, status, expires_at, requested_at,
		  completed_at, reviewed_by, reviewed_at, review_notes, ip_address, user_agent)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		 ON CONFLICT (id) DO UPDATE SET
		 status=EXCLUDED.status, completed_at=EXCLUDED.completed_at,
		 reviewed_by=EXCLUDED.reviewed_by, reviewed_at=EXCLUDED.reviewed_at,
		 review_notes=EXCLUDED.review_notes`,
		r.ID, r.UserID, string(r.RecoveryMethod), r.RecoveryCode, string(r.Status),
		r.ExpiresAt, r.RequestedAt, r.CompletedAt, r.ReviewedBy, r.ReviewedAt,
		r.ReviewNotes, r.IPAddress, r.UserAgent,
	)
	return err
}

func loadRecoveryRequests(db *sql.DB) (map[int64]*AccountRecoveryRequest, error) {
	rows, err := db.Query(
		`SELECT id, user_id, recovery_method, recovery_code, status, expires_at, requested_at,
		        completed_at, reviewed_by, reviewed_at, review_notes, ip_address, user_agent
		 FROM auth_recovery_requests`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]*AccountRecoveryRequest)
	for rows.Next() {
		var r AccountRecoveryRequest
		var method, status string
		if err := rows.Scan(&r.ID, &r.UserID, &method, &r.RecoveryCode, &status,
			&r.ExpiresAt, &r.RequestedAt, &r.CompletedAt, &r.ReviewedBy, &r.ReviewedAt,
			&r.ReviewNotes, &r.IPAddress, &r.UserAgent); err != nil {
			return nil, err
		}
		r.RecoveryMethod = RecoveryMethod(method)
		r.Status = RecoveryStatus(status)
		out[r.ID] = &r
	}
	return out, rows.Err()
}

func persistRecoveryAudit(db *sql.DB, l *RecoveryAuditLog) error {
	_, err := db.Exec(
		`INSERT INTO auth_recovery_audit (request_id, user_id, action, performed_by, ip_address, user_agent, details, performed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		l.RequestID, l.UserID, l.Action, l.PerformedBy, l.IPAddress, l.UserAgent, l.Details, l.PerformedAt,
	)
	return err
}

// ---- trusted devices ----

func persistTrustedDevice(db *sql.DB, d *TrustedDevice) error {
	_, err := db.Exec(
		`INSERT INTO auth_trusted_devices
		 (id, user_id, device_fingerprint, device_name, user_agent, ip_address, is_active, created_at, last_used_at, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		 ON CONFLICT (id) DO UPDATE SET
		 device_name=EXCLUDED.device_name, is_active=EXCLUDED.is_active,
		 last_used_at=EXCLUDED.last_used_at, expires_at=EXCLUDED.expires_at`,
		d.ID, d.UserID, d.DeviceFingerprint, d.DeviceName, d.UserAgent, d.IPAddress,
		d.IsActive, d.CreatedAt, d.LastUsedAt, d.ExpiresAt,
	)
	return err
}

func loadTrustedDevices(db *sql.DB) (map[int64][]*TrustedDevice, error) {
	rows, err := db.Query(
		`SELECT id, user_id, device_fingerprint, device_name, user_agent, ip_address, is_active, created_at, last_used_at, expires_at
		 FROM auth_trusted_devices`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]*TrustedDevice)
	for rows.Next() {
		var d TrustedDevice
		if err := rows.Scan(&d.ID, &d.UserID, &d.DeviceFingerprint, &d.DeviceName,
			&d.UserAgent, &d.IPAddress, &d.IsActive, &d.CreatedAt, &d.LastUsedAt, &d.ExpiresAt); err != nil {
			return nil, err
		}
		out[d.UserID] = append(out[d.UserID], &d)
	}
	return out, rows.Err()
}

func deleteTrustedDevice(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM auth_trusted_devices WHERE id=$1`, id)
	return err
}

// ---- 2FA attempts ----

func persistTwoFactorAttempt(db *sql.DB, a *TwoFactorAttempt) error {
	_, err := db.Exec(
		`INSERT INTO auth_2fa_attempts (user_id, attempts, last_attempt, locked_until)
		 VALUES ($1,$2,$3,$4)
		 ON CONFLICT (user_id) DO UPDATE SET
		 attempts=EXCLUDED.attempts, last_attempt=EXCLUDED.last_attempt, locked_until=EXCLUDED.locked_until`,
		a.UserID, a.Attempts, a.LastAttempt, a.LockedUntil,
	)
	return err
}

func deleteTwoFactorAttempt(db *sql.DB, userID int64) error {
	_, err := db.Exec(`DELETE FROM auth_2fa_attempts WHERE user_id=$1`, userID)
	return err
}

func loadTwoFactorAttempts(db *sql.DB) (map[int64]*TwoFactorAttempt, error) {
	rows, err := db.Query(`SELECT user_id, attempts, last_attempt, locked_until FROM auth_2fa_attempts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]*TwoFactorAttempt)
	for rows.Next() {
		var a TwoFactorAttempt
		if err := rows.Scan(&a.UserID, &a.Attempts, &a.LastAttempt, &a.LockedUntil); err != nil {
			return nil, err
		}
		out[a.UserID] = &a
	}
	return out, rows.Err()
}

// maxRecoveryID returns the highest persisted recovery-request ID (for ID counter hydration).
func maxRecoveryID(db *sql.DB) (int64, error) {
	var id sql.NullInt64
	err := db.QueryRow(`SELECT MAX(id) FROM auth_recovery_requests`).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id.Int64, nil
}

// maxDeviceID returns the highest persisted trusted-device ID.
func maxDeviceID(db *sql.DB) (int64, error) {
	var id sql.NullInt64
	err := db.QueryRow(`SELECT MAX(id) FROM auth_trusted_devices`).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id.Int64, nil
}

var _ = time.Now // keep time import if unused after refactors
