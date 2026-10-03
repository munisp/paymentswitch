// Admin REST API — closes the audit finding "admin-dashboard calls
// /api/v1/* endpoints that have no handler". Every handler here is
// Postgres-backed against the platform schema (switch_participants,
// settlement_batches, fraud_alerts, webhook_configurations, transactions);
// ops-only resources (journeys, admin notifications, push subscriptions,
// bulk onboarding batches) get their own durable tables created below.
// Nothing is served from process memory.
package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/payment-switch/go-services/internal/operations"
)

// AdminAPI groups the admin-dashboard REST handlers.
type AdminAPI struct {
	db *sql.DB
}

// NewAdminAPI creates the API and ensures its ops tables exist.
func NewAdminAPI(db *sql.DB) (*AdminAPI, error) {
	a := &AdminAPI{db: db}
	if err := a.ensureTables(); err != nil {
		return nil, fmt.Errorf("admin api schema: %w", err)
	}
	return a, nil
}

func (a *AdminAPI) ensureTables() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS customer_journeys (
			id BIGSERIAL PRIMARY KEY,
			journey_id TEXT NOT NULL UNIQUE,
			customer_id TEXT NOT NULL,
			journey_type TEXT NOT NULL,
			current_step TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active',
			steps_json TEXT NOT NULL DEFAULT '[]',
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			completed_at TIMESTAMPTZ,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS admin_notifications (
			id BIGSERIAL PRIMARY KEY,
			notification_id TEXT NOT NULL UNIQUE,
			audience TEXT NOT NULL DEFAULT 'operators',
			title TEXT NOT NULL,
			body TEXT NOT NULL DEFAULT '',
			severity TEXT NOT NULL DEFAULT 'info',
			created_by TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			read_at TIMESTAMPTZ
		)`,
		`CREATE TABLE IF NOT EXISTS push_subscriptions (
			id BIGSERIAL PRIMARY KEY,
			user_id TEXT NOT NULL,
			endpoint TEXT NOT NULL UNIQUE,
			keys_json TEXT NOT NULL DEFAULT '{}',
			user_agent TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS onboarding_bulk_batches (
			id BIGSERIAL PRIMARY KEY,
			batch_id TEXT NOT NULL UNIQUE,
			submitted_by TEXT NOT NULL,
			total INT NOT NULL,
			succeeded INT NOT NULL DEFAULT 0,
			failed INT NOT NULL DEFAULT 0,
			results_json TEXT NOT NULL DEFAULT '[]',
			status TEXT NOT NULL DEFAULT 'completed',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
	}
	for _, s := range stmts {
		if _, err := a.db.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

// RegisterRoutes mounts every admin endpoint the dashboards call.
func (a *AdminAPI) RegisterRoutes(mux *http.ServeMux) {
	// Participants
	mux.HandleFunc("/api/v1/participants", a.participants)
	mux.HandleFunc("/api/v1/participants/metrics", a.participantMetrics)
	mux.HandleFunc("/api/v1/participants/", a.participantByID)
	// Settlements
	mux.HandleFunc("/api/v1/settlements", a.settlements)
	mux.HandleFunc("/api/v1/settlements/windows", a.settlementWindows)
	mux.HandleFunc("/api/v1/settlements/metrics", a.settlementMetrics)
	mux.HandleFunc("/api/v1/settlements/", a.settlementAction)
	// Fraud
	mux.HandleFunc("/api/v1/fraud/alerts", a.fraudAlerts)
	mux.HandleFunc("/api/v1/fraud/alerts/", a.fraudAlertAction)
	mux.HandleFunc("/api/v1/fraud/metrics", a.fraudMetrics)
	// Analytics
	mux.HandleFunc("/api/v1/analytics/transactions", a.analyticsTransactions)
	mux.HandleFunc("/api/v1/analytics/fraud", a.fraudMetrics)
	mux.HandleFunc("/api/v1/analytics/settlements", a.settlementMetrics)
	// Journeys
	mux.HandleFunc("/api/v1/journeys", a.journeys)
	mux.HandleFunc("/api/v1/journeys/analytics", a.journeyAnalytics)
	// Notifications
	mux.HandleFunc("/api/v1/notifications", a.notifications)
	// Webhooks
	mux.HandleFunc("/api/v1/webhooks", a.webhooks)
	// Provisioning
	mux.HandleFunc("/api/v1/provisioning/health", a.provisioningHealth)
	mux.HandleFunc("/api/v1/provisioning/sagas", a.provisioningSagas)
	// 2FA verification (admin login step-up)
	mux.HandleFunc("/api/v1/auth/verify-2fa", a.verify2FA)
	// Web push
	mux.HandleFunc("/api/push/subscribe", a.pushSubscribe)
	mux.HandleFunc("/api/push/unsubscribe", a.pushUnsubscribe)
	// Bulk onboarding
	mux.HandleFunc("/api/v1/onboarding/bulk", a.bulkOnboarding)
	mux.HandleFunc("/api/v1/onboarding/bulk/", a.bulkOnboardingStatus)
}

func adminJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func adminErr(w http.ResponseWriter, status int, msg string) {
	adminJSON(w, status, map[string]string{"error": msg})
}

// ---------- participants ----------

func (a *AdminAPI) participants(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT id, name, short_code, type, COALESCE(cbn_license,''), tier, status,
		       COALESCE(daily_limit::text,''), active_corridors, created_at, updated_at
		FROM switch_participants ORDER BY created_at DESC LIMIT 500`)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var (
			id, activeCorridors                                    int
			name, shortCode, typ, license, tier, status, dailyLimit string
			createdAt, updatedAt                                    time.Time
		)
		if err := rows.Scan(&id, &name, &shortCode, &typ, &license, &tier, &status,
			&dailyLimit, &activeCorridors, &createdAt, &updatedAt); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, map[string]interface{}{
			"id": id, "name": name, "short_code": shortCode, "type": typ,
			"cbn_license": license, "tier": tier, "status": status,
			"daily_limit": dailyLimit, "active_corridors": activeCorridors,
			"created_at": createdAt, "updated_at": updatedAt,
		})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"participants": out, "count": len(out)})
}

func (a *AdminAPI) participantMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	var total, active, pending, suspended int
	if err := a.db.QueryRowContext(r.Context(), `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE status='active'),
		       COUNT(*) FILTER (WHERE status='pending'),
		       COUNT(*) FILTER (WHERE status='suspended')
		FROM switch_participants`).Scan(&total, &active, &pending, &suspended); err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{
		"total": total, "active": active, "pending": pending, "suspended": suspended,
	})
}

// participantByID handles PATCH /api/v1/participants/{id}/status and
// PUT /api/v1/participants/{id}/limits.
func (a *AdminAPI) participantByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/participants/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" {
		adminErr(w, http.StatusBadRequest, "expected /api/v1/participants/{id}/status|limits")
		return
	}
	id, action := parts[0], parts[1]
	switch action {
	case "status":
		if r.Method != http.MethodPatch && r.Method != http.MethodPost {
			adminErr(w, http.StatusMethodNotAllowed, "PATCH required")
			return
		}
		var req struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Status == "" {
			adminErr(w, http.StatusBadRequest, "status is required")
			return
		}
		switch req.Status {
		case "active", "pending", "suspended", "offboarded":
		default:
			adminErr(w, http.StatusBadRequest, "invalid status")
			return
		}
		res, err := a.db.ExecContext(r.Context(),
			`UPDATE switch_participants SET status=$1, updated_at=NOW() WHERE id=$2`, req.Status, id)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			adminErr(w, http.StatusNotFound, "participant not found")
			return
		}
		adminJSON(w, http.StatusOK, map[string]string{"status": req.Status, "id": id})
	case "limits":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			adminErr(w, http.StatusMethodNotAllowed, "PUT required")
			return
		}
		var req struct {
			DailyLimit string `json:"daily_limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.DailyLimit == "" {
			adminErr(w, http.StatusBadRequest, "daily_limit is required")
			return
		}
		res, err := a.db.ExecContext(r.Context(),
			`UPDATE switch_participants SET daily_limit=$1::numeric, updated_at=NOW() WHERE id=$2`, req.DailyLimit, id)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			adminErr(w, http.StatusNotFound, "participant not found")
			return
		}
		adminJSON(w, http.StatusOK, map[string]string{"status": "updated", "id": id})
	default:
		adminErr(w, http.StatusBadRequest, "supported actions: status, limits")
	}
}

// ---------- settlements ----------

func (a *AdminAPI) settlements(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT settlement_id, bank_code, bank_name, channel, settlement_window, status,
		       total_transactions, gross_amount::text, fees::text, net_amount::text,
		       settlement_ref, window_opened_at, window_closed_at
		FROM settlement_batches ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var (
			settlementID, bankCode, bankName, channel, window, status, ref string
			totalTx                                                          int
			gross, fees, net                                                 string
			opened                                                           time.Time
			closed                                                           *time.Time
		)
		if err := rows.Scan(&settlementID, &bankCode, &bankName, &channel, &window, &status,
			&totalTx, &gross, &fees, &net, &ref, &opened, &closed); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, map[string]interface{}{
			"settlement_id": settlementID, "bank_code": bankCode, "bank_name": bankName,
			"channel": channel, "window": window, "status": status,
			"total_transactions": totalTx, "gross_amount": gross, "fees": fees,
			"net_amount": net, "settlement_ref": ref,
			"window_opened_at": opened, "window_closed_at": closed,
		})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"settlements": out, "count": len(out)})
}

func (a *AdminAPI) settlementWindows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT settlement_window, COUNT(*),
		       COUNT(*) FILTER (WHERE status='pending') AS pending,
		       COALESCE(SUM(net_amount),0)::text
		FROM settlement_batches GROUP BY settlement_window ORDER BY settlement_window`)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var window string
		var total, pending int
		var net string
		if err := rows.Scan(&window, &total, &pending, &net); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, map[string]interface{}{
			"window": window, "total_batches": total, "pending_batches": pending, "net_amount": net,
		})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"windows": out})
}

func (a *AdminAPI) settlementMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	var total, pending, settled, failed, disputed int
	var netToday string
	err := a.db.QueryRowContext(r.Context(), `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE status='pending'),
		       COUNT(*) FILTER (WHERE status='settled'),
		       COUNT(*) FILTER (WHERE status='failed'),
		       COUNT(*) FILTER (WHERE status='disputed'),
		       COALESCE(SUM(net_amount) FILTER (WHERE window_opened_at::date = CURRENT_DATE),0)::text
		FROM settlement_batches`).Scan(&total, &pending, &settled, &failed, &disputed, &netToday)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{
		"total_batches": total, "pending": pending, "settled": settled,
		"failed": failed, "disputed": disputed, "net_amount_today": netToday,
	})
}

// settlementAction handles POST /api/v1/settlements/{id}/approve|reject.
func (a *AdminAPI) settlementAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/settlements/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		adminErr(w, http.StatusBadRequest, "expected /api/v1/settlements/{id}/approve|reject")
		return
	}
	settlementID, action := parts[0], parts[1]
	var newStatus string
	switch action {
	case "approve":
		newStatus = "settled"
	case "reject":
		newStatus = "disputed"
	default:
		adminErr(w, http.StatusBadRequest, "supported actions: approve, reject")
		return
	}
	// Only pending batches may transition — never rewrite a settled batch.
	res, err := a.db.ExecContext(r.Context(), `
		UPDATE settlement_batches
		SET status=$1, reconciled_at=NOW(), updated_at=NOW()
		WHERE settlement_id=$2 AND status='pending'`, newStatus, settlementID)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		adminErr(w, http.StatusConflict, "settlement not found or not pending")
		return
	}
	adminJSON(w, http.StatusOK, map[string]string{"settlement_id": settlementID, "status": newStatus})
}

// ---------- fraud ----------

func (a *AdminAPI) fraudAlerts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT alert_id, COALESCE(transfer_id,''), COALESCE(participant_id,''), alert_type,
		       risk_score, risk_level, status, created_at, COALESCE(assigned_to,'')
		FROM fraud_alerts ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var (
			alertID, transferID, participantID, alertType, riskLevel, status, assignedTo string
			riskScore                                                                   float64
			createdAt                                                                   time.Time
		)
		if err := rows.Scan(&alertID, &transferID, &participantID, &alertType,
			&riskScore, &riskLevel, &status, &createdAt, &assignedTo); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, map[string]interface{}{
			"alert_id": alertID, "transfer_id": transferID, "participant_id": participantID,
			"alert_type": alertType, "risk_score": riskScore, "risk_level": riskLevel,
			"status": status, "created_at": createdAt, "assigned_to": assignedTo,
		})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"alerts": out, "count": len(out)})
}

// fraudAlertAction handles POST /api/v1/fraud/alerts/{id}/resolve.
func (a *AdminAPI) fraudAlertAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/fraud/alerts/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "resolve" {
		adminErr(w, http.StatusBadRequest, "expected /api/v1/fraud/alerts/{id}/resolve")
		return
	}
	var req struct {
		Resolution string `json:"resolution"`
		ResolvedBy string `json:"resolved_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Resolution == "" {
		adminErr(w, http.StatusBadRequest, "resolution is required")
		return
	}
	res, err := a.db.ExecContext(r.Context(), `
		UPDATE fraud_alerts SET status='RESOLVED', resolution=$1, resolved_at=NOW()
		WHERE alert_id=$2 AND status <> 'RESOLVED'`, req.Resolution, parts[0])
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		adminErr(w, http.StatusConflict, "alert not found or already resolved")
		return
	}
	adminJSON(w, http.StatusOK, map[string]string{"alert_id": parts[0], "status": "RESOLVED"})
}

func (a *AdminAPI) fraudMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	var total, open, resolved, critical int
	err := a.db.QueryRowContext(r.Context(), `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE status='OPEN'),
		       COUNT(*) FILTER (WHERE status='RESOLVED'),
		       COUNT(*) FILTER (WHERE risk_level IN ('HIGH','CRITICAL') AND status='OPEN')
		FROM fraud_alerts`).Scan(&total, &open, &resolved, &critical)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{
		"total_alerts": total, "open": open, "resolved": resolved, "open_high_risk": critical,
	})
}

// ---------- analytics ----------

func (a *AdminAPI) analyticsTransactions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT created_at::date AS day, COUNT(*), COALESCE(SUM(amount),0)::text
		FROM transactions
		WHERE created_at > NOW() - INTERVAL '30 days'
		GROUP BY day ORDER BY day`)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var day time.Time
		var count int
		var volume string
		if err := rows.Scan(&day, &count, &volume); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, map[string]interface{}{"date": day.Format("2006-01-02"), "count": count, "volume": volume})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"series": out})
}

// ---------- journeys ----------

func (a *AdminAPI) journeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := a.db.QueryContext(r.Context(), `
			SELECT journey_id, customer_id, journey_type, current_step, status,
			       steps_json, started_at, completed_at
			FROM customer_journeys ORDER BY updated_at DESC LIMIT 200`)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		out := []map[string]interface{}{}
		for rows.Next() {
			var (
				journeyID, customerID, jType, step, status, steps string
				started                                            time.Time
				completed                                          *time.Time
			)
			if err := rows.Scan(&journeyID, &customerID, &jType, &step, &status, &steps, &started, &completed); err != nil {
				adminErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			out = append(out, map[string]interface{}{
				"journey_id": journeyID, "customer_id": customerID, "journey_type": jType,
				"current_step": step, "status": status, "started_at": started, "completed_at": completed,
			})
		}
		adminJSON(w, http.StatusOK, map[string]interface{}{"journeys": out, "count": len(out)})
	case http.MethodPost:
		var req struct {
			CustomerID  string `json:"customer_id"`
			JourneyType string `json:"journey_type"`
			CurrentStep string `json:"current_step"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CustomerID == "" || req.JourneyType == "" {
			adminErr(w, http.StatusBadRequest, "customer_id and journey_type are required")
			return
		}
		journeyID := fmt.Sprintf("JRN-%d", time.Now().UnixNano())
		_, err := a.db.ExecContext(r.Context(), `
			INSERT INTO customer_journeys (journey_id, customer_id, journey_type, current_step)
			VALUES ($1,$2,$3,$4)`, journeyID, req.CustomerID, req.JourneyType, req.CurrentStep)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		adminJSON(w, http.StatusCreated, map[string]string{"journey_id": journeyID, "status": "active"})
	default:
		adminErr(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func (a *AdminAPI) journeyAnalytics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT journey_type, COUNT(*),
		       COUNT(*) FILTER (WHERE status='completed'),
		       COUNT(*) FILTER (WHERE status='active')
		FROM customer_journeys GROUP BY journey_type ORDER BY journey_type`)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var jType string
		var total, completed, active int
		if err := rows.Scan(&jType, &total, &completed, &active); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		rate := 0.0
		if total > 0 {
			rate = float64(completed) / float64(total)
		}
		out = append(out, map[string]interface{}{
			"journey_type": jType, "total": total, "completed": completed,
			"active": active, "completion_rate": rate,
		})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"analytics": out})
}

// ---------- notifications ----------

func (a *AdminAPI) notifications(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := a.db.QueryContext(r.Context(), `
			SELECT notification_id, audience, title, body, severity, created_by, created_at, read_at
			FROM admin_notifications ORDER BY created_at DESC LIMIT 100`)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		out := []map[string]interface{}{}
		for rows.Next() {
			var (
				id, audience, title, body, severity, createdBy string
				createdAt                                      time.Time
				readAt                                         *time.Time
			)
			if err := rows.Scan(&id, &audience, &title, &body, &severity, &createdBy, &createdAt, &readAt); err != nil {
				adminErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			out = append(out, map[string]interface{}{
				"notification_id": id, "audience": audience, "title": title, "body": body,
				"severity": severity, "created_by": createdBy, "created_at": createdAt, "read_at": readAt,
			})
		}
		adminJSON(w, http.StatusOK, map[string]interface{}{"notifications": out, "count": len(out)})
	case http.MethodPost:
		var req struct {
			Audience  string `json:"audience"`
			Title     string `json:"title"`
			Body      string `json:"body"`
			Severity  string `json:"severity"`
			CreatedBy string `json:"created_by"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Title == "" {
			adminErr(w, http.StatusBadRequest, "title is required")
			return
		}
		if req.Severity == "" {
			req.Severity = "info"
		}
		id := fmt.Sprintf("NTF-%d", time.Now().UnixNano())
		_, err := a.db.ExecContext(r.Context(), `
			INSERT INTO admin_notifications (notification_id, audience, title, body, severity, created_by)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			id, coalesceStr(req.Audience, "operators"), req.Title, req.Body, req.Severity, req.CreatedBy)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		adminJSON(w, http.StatusCreated, map[string]string{"notification_id": id})
	default:
		adminErr(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func coalesceStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ---------- webhooks ----------

func (a *AdminAPI) webhooks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := a.db.QueryContext(r.Context(), `
			SELECT id, url, events, max_retries, retry_interval_seconds, timeout_seconds, is_active
			FROM webhook_configurations ORDER BY id DESC LIMIT 200`)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		out := []map[string]interface{}{}
		for rows.Next() {
			var (
				id, maxRetries, retryInterval, timeout int
				url, events                            string
				isActive                               bool
			)
			if err := rows.Scan(&id, &url, &events, &maxRetries, &retryInterval, &timeout, &isActive); err != nil {
				adminErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			out = append(out, map[string]interface{}{
				"id": id, "url": url, "events": events, "max_retries": maxRetries,
				"retry_interval_seconds": retryInterval, "timeout_seconds": timeout, "is_active": isActive,
			})
		}
		adminJSON(w, http.StatusOK, map[string]interface{}{"webhooks": out, "count": len(out)})
	case http.MethodPost:
		var req struct {
			URL    string `json:"url"`
			Secret string `json:"secret"`
			Events string `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" || req.Secret == "" || req.Events == "" {
			adminErr(w, http.StatusBadRequest, "url, secret and events are required")
			return
		}
		var id int
		err := a.db.QueryRowContext(r.Context(), `
			INSERT INTO webhook_configurations (url, secret, events) VALUES ($1,$2,$3) RETURNING id`,
			req.URL, req.Secret, req.Events).Scan(&id)
		if err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		adminJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "url": req.URL})
	default:
		adminErr(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

// ---------- provisioning ----------

func (a *AdminAPI) provisioningHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	checks := map[string]string{}
	if err := a.db.PingContext(r.Context()); err != nil {
		checks["postgres"] = "down: " + err.Error()
	} else {
		checks["postgres"] = "ok"
	}
	healthy := checks["postgres"] == "ok"
	status := http.StatusOK
	if !healthy {
		status = http.StatusServiceUnavailable
	}
	adminJSON(w, status, map[string]interface{}{"healthy": healthy, "checks": checks})
}

func (a *AdminAPI) provisioningSagas(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	// payment_sagas is owned by the Go saga orchestrator; if the table has not
	// been created yet the honest answer is an empty list, not fabricated rows.
	rows, err := a.db.QueryContext(r.Context(), `
		SELECT saga_id, saga_type, status, current_step, created_at, updated_at
		FROM payment_sagas ORDER BY updated_at DESC LIMIT 100`)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			adminJSON(w, http.StatusOK, map[string]interface{}{"sagas": []interface{}{}, "count": 0})
			return
		}
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		var (
			sagaID, sagaType, status, step string
			createdAt, updatedAt           time.Time
		)
		if err := rows.Scan(&sagaID, &sagaType, &status, &step, &createdAt, &updatedAt); err != nil {
			adminErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, map[string]interface{}{
			"saga_id": sagaID, "saga_type": sagaType, "status": status,
			"current_step": step, "created_at": createdAt, "updated_at": updatedAt,
		})
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{"sagas": out, "count": len(out)})
}

// ---------- 2FA ----------

// verify2FA validates a TOTP code against the user's stored secret in
// security_credentials. Fails closed: unknown user, no enrolled secret, or a
// DB error all return 401/503 — never a fabricated pass.
func (a *AdminAPI) verify2FA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		UserID string `json:"user_id"`
		Code   string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID == "" || req.Code == "" {
		adminErr(w, http.StatusBadRequest, "user_id and code are required")
		return
	}
	var secret string
	err := a.db.QueryRowContext(r.Context(), `
		SELECT two_factor_secret FROM users WHERE id=$1 AND two_factor_enabled='true'`,
		req.UserID).Scan(&secret)
	if err == sql.ErrNoRows {
		adminErr(w, http.StatusUnauthorized, "2FA not enrolled for this user")
		return
	}
	if err != nil {
		adminErr(w, http.StatusServiceUnavailable, "credential store unavailable")
		return
	}
	if !verifyTOTP(secret, req.Code, time.Now(), 1) {
		adminErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	adminJSON(w, http.StatusOK, map[string]bool{"verified": true})
}

// verifyTOTP checks an RFC 6238 code with the given +/- window (in 30s steps).
func verifyTOTP(base32Secret, code string, at time.Time, window int) bool {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(base32Secret))
	if err != nil {
		return false
	}
	counter := at.Unix() / 30
	for offset := -window; offset <= window; offset++ {
		if computeTOTP(key, counter+int64(offset)) == code {
			return true
		}
	}
	return false
}

func computeTOTP(key []byte, counter int64) string {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, uint64(counter))
	mac := hmac.New(sha1.New, key)
	mac.Write(buf)
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := (int(sum[off])&0x7f)<<24 | int(sum[off+1])<<16 | int(sum[off+2])<<8 | int(sum[off+3])
	return fmt.Sprintf("%06d", bin%1000000)
}

// constantTimeCompare is kept for future secret comparisons.
var _ = subtle.ConstantTimeCompare

// ---------- web push ----------

func (a *AdminAPI) pushSubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		UserID    string          `json:"user_id"`
		Endpoint  string          `json:"endpoint"`
		Keys      json.RawMessage `json:"keys"`
		UserAgent string          `json:"user_agent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Endpoint == "" {
		adminErr(w, http.StatusBadRequest, "endpoint is required")
		return
	}
	keys := string(req.Keys)
	if keys == "" {
		keys = "{}"
	}
	_, err := a.db.ExecContext(r.Context(), `
		INSERT INTO push_subscriptions (user_id, endpoint, keys_json, user_agent)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (endpoint) DO UPDATE SET user_id=$1, keys_json=$3, user_agent=$4`,
		req.UserID, req.Endpoint, keys, req.UserAgent)
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminJSON(w, http.StatusCreated, map[string]string{"status": "subscribed"})
}

func (a *AdminAPI) pushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Endpoint == "" {
		adminErr(w, http.StatusBadRequest, "endpoint is required")
		return
	}
	if _, err := a.db.ExecContext(r.Context(),
		`DELETE FROM push_subscriptions WHERE endpoint=$1`, req.Endpoint); err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminJSON(w, http.StatusOK, map[string]string{"status": "unsubscribed"})
}

// ---------- bulk onboarding ----------

func (a *AdminAPI) bulkOnboarding(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		SubmittedBy string `json:"submitted_by"`
		Cases       []struct {
			CustomerID string `json:"customer_id"`
			CaseType   string `json:"case_type"`
			Subject    string `json:"subject"`
		} `json:"cases"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Cases) == 0 {
		adminErr(w, http.StatusBadRequest, "cases array is required")
		return
	}
	if len(req.Cases) > 500 {
		adminErr(w, http.StatusBadRequest, "batch size limited to 500 cases")
		return
	}

	// Insert every case into the shared cases table in ONE transaction —
	// partial bulk batches are how regulators end up with phantom applicants.
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		adminErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	defer tx.Rollback()

	batchID := fmt.Sprintf("BULK-%d", time.Now().UnixNano())
	results := []map[string]string{}
	for i, c := range req.Cases {
		caseID := fmt.Sprintf("%s-%03d", batchID, i+1)
		caseType := coalesceStr(c.CaseType, "KYC")
		_, err := tx.ExecContext(r.Context(), `
			INSERT INTO cases (case_id, case_type, priority, status, customer_id, subject, risk_score,
			                   assigned_to, queue, tags, sla_deadline, escalation_level, created_at, updated_at,
			                   metadata, audit_trail)
			VALUES ($1,$2,'MEDIUM','PENDING',$3,$4,0,'','kyc','[]',NOW() + INTERVAL '24 hours',0,NOW(),NOW(),$5,'[]')`,
			caseID, caseType, c.CustomerID, coalesceStr(c.Subject, "Bulk onboarding"),
			fmt.Sprintf(`{"bulk_batch":"%s","submitted_by":"%s"}`, batchID, req.SubmittedBy))
		if err != nil {
			results = append(results, map[string]string{"case_id": caseID, "status": "failed", "error": err.Error()})
			adminErr(w, http.StatusInternalServerError,
				fmt.Sprintf("bulk batch aborted at case %d: %v — no cases were created", i+1, err))
			return
		}
		results = append(results, map[string]string{"case_id": caseID, "status": "created"})
	}

	resultsJSON, _ := json.Marshal(results)
	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO onboarding_bulk_batches (batch_id, submitted_by, total, succeeded, failed, results_json)
		VALUES ($1,$2,$3,$4,0,$5)`,
		batchID, req.SubmittedBy, len(req.Cases), len(results), string(resultsJSON)); err != nil {
		adminErr(w, http.StatusInternalServerError, "batch record could not be persisted: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		adminErr(w, http.StatusInternalServerError, "bulk batch commit failed: "+err.Error())
		return
	}
	adminJSON(w, http.StatusCreated, map[string]interface{}{
		"batch_id": batchID, "total": len(req.Cases), "succeeded": len(results),
	})
}

func (a *AdminAPI) bulkOnboardingStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	batchID := strings.TrimPrefix(r.URL.Path, "/api/v1/onboarding/bulk/")
	var (
		submittedBy, resultsJSON, status string
		total, succeeded, failed         int
		createdAt                        time.Time
	)
	err := a.db.QueryRowContext(r.Context(), `
		SELECT submitted_by, total, succeeded, failed, results_json, status, created_at
		FROM onboarding_bulk_batches WHERE batch_id=$1`, batchID).
		Scan(&submittedBy, &total, &succeeded, &failed, &resultsJSON, &status, &createdAt)
	if err == sql.ErrNoRows {
		adminErr(w, http.StatusNotFound, "batch not found")
		return
	}
	if err != nil {
		adminErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminJSON(w, http.StatusOK, map[string]interface{}{
		"batch_id": batchID, "submitted_by": submittedBy, "total": total,
		"succeeded": succeeded, "failed": failed, "status": status,
		"created_at": createdAt, "results": json.RawMessage(resultsJSON),
	})
}

// logAdminMount logs which admin groups were mounted (startup diagnostic).
func logAdminMount() {
	log.Println("[admin-api] mounted: participants, settlements, fraud, analytics, journeys, notifications, webhooks, provisioning, verify-2fa, push, onboarding/bulk")
}

// ---------- component kill switches (fraud model, AML screening, challenger) ----------

// KillSwitchHTTP bridges the admin dashboard's
// /api/v1/killswitch/{id}/activate|deactivate calls to the Postgres-backed
// operations.KillSwitchService.
type KillSwitchHTTP struct {
	service *operations.KillSwitchService
}

// NewKillSwitchHTTP creates the handler.
func NewKillSwitchHTTP(service *operations.KillSwitchService) *KillSwitchHTTP {
	return &KillSwitchHTTP{service: service}
}

// RegisterRoutes mounts /api/v1/killswitch/* endpoints.
func (h *KillSwitchHTTP) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/killswitch/", h.byID)
}

func (h *KillSwitchHTTP) byID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/killswitch/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" {
		adminErr(w, http.StatusBadRequest, "expected /api/v1/killswitch/{id}/activate|deactivate")
		return
	}
	switchID, action := parts[0], parts[1]
	switch action {
	case "activate":
		reason := r.URL.Query().Get("reason")
		if reason == "" {
			adminErr(w, http.StatusBadRequest, "reason query parameter is required — a kill must be justified")
			return
		}
		operator := r.URL.Query().Get("operator")
		if operator == "" {
			operator = "admin-dashboard"
		}
		if err := h.service.ActivateKillSwitch(r.Context(), switchID, operator, reason); err != nil {
			status := http.StatusInternalServerError
			if strings.Contains(err.Error(), "not found") {
				status = http.StatusNotFound
			}
			adminErr(w, status, err.Error())
			return
		}
		adminJSON(w, http.StatusOK, map[string]string{"switch_id": switchID, "status": "activated"})
	case "deactivate":
		operator := r.URL.Query().Get("operator")
		if operator == "" {
			operator = "admin-dashboard"
		}
		if err := h.service.DeactivateKillSwitch(r.Context(), switchID, operator); err != nil {
			status := http.StatusInternalServerError
			if strings.Contains(err.Error(), "not found") {
				status = http.StatusNotFound
			}
			adminErr(w, status, err.Error())
			return
		}
		adminJSON(w, http.StatusOK, map[string]string{"switch_id": switchID, "status": "deactivated"})
	default:
		adminErr(w, http.StatusBadRequest, "supported actions: activate, deactivate")
	}
}

