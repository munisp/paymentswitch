// Package softpos implements tap-to-phone SoftPOS — turning any Android phone
// into a contactless payment terminal with no dedicated hardware. It reuses
// the ISO 8583 gateway (card-present authorization) and EMVCo QR (software
// fallback), adding the device-attestation and kernel-handoff layer that makes
// a phone a compliant acceptance device.
//
// Security boundary: the EMV kernel and PIN-on-glass handling run in a
// certified HSM/TEE — this package orchestrates attestation, session key
// derivation, and ISO 8583 message construction; it never touches raw PIN.
package softpos

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

var (
	ErrAttestationFailed = errors.New("softpos: device attestation failed")
	ErrDeviceNotEnrolled = errors.New("softpos: device not enrolled")
	ErrSessionExpired    = errors.New("softpos: session key expired")
	ErrAmountOverLimit   = errors.New("softpos: contactless amount over L2 limit")
	ErrCVMProofRequired  = errors.New("softpos: CVM proof required for over-limit amount (PINVerified flag is deprecated and not accepted)")
)

// serverKey is the HMAC key for session-key derivation. Sourced from the
// SOFTPOS_SESSION_KEY env var; if unset, a random key is generated once at
// startup (sessions do not survive restarts in that mode — fine for dev,
// unacceptable for multi-instance prod, hence the warning).
var serverKey = loadServerKey()

func loadServerKey() []byte {
	if k := os.Getenv("SOFTPOS_SESSION_KEY"); k != "" {
		return []byte(k)
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("softpos: cannot generate session server key: " + err.Error())
	}
	log.Println("WARNING: SOFTPOS_SESSION_KEY not set; generated ephemeral in-memory session key — sessions will not survive restart and are not shared across instances")
	return k
}

// Contactless L2 limit (₦50,000 typical tap limit without PIN; configurable)
const DefaultContactlessLimitKobo = 50_000_00

// DeviceAttestation is the result of verifying a phone's integrity
// (Android Play Integrity / SafetyNet verdict, verified server-side).
type DeviceAttestation struct {
	DeviceID     string
	Nonce        string
	VerdictToken string // signed attestation token from Play Integrity
	VerifiedAt   time.Time
	IntegrityOK  bool
}

// AttestationVerifier validates the device attestation token server-side.
type AttestationVerifier interface {
	Verify(ctx context.Context, deviceID, nonce, token string) (bool, error)
}

// SessionKey is a short-lived derived key for one acceptance session.
type SessionKey struct {
	KeyID     string
	Material  []byte // derived, never persisted
	ExpiresAt time.Time
}

// Terminal is an enrolled SoftPOS device.
type Terminal struct {
	DeviceID   string
	MerchantID string
	EnrolledAt time.Time
	Active     bool
}

// Service manages SoftPOS enrollment, attestation, and tap authorization.
type Service struct {
	attester  AttestationVerifier
	mu        sync.RWMutex
	terminals map[string]*Terminal
	// isoAuthorizer builds + sends the ISO 8583 authorization (wired to gateway).
	isoAuthorizer        func(ctx context.Context, tx TapAuthorization) (string, error)
	contactlessLimitKobo int64
}

func NewService(attester AttestationVerifier,
	isoAuthorizer func(ctx context.Context, tx TapAuthorization) (string, error)) *Service {
	return &Service{
		attester: attester, terminals: make(map[string]*Terminal),
		isoAuthorizer: isoAuthorizer, contactlessLimitKobo: DefaultContactlessLimitKobo,
	}
}

// Enroll registers a phone as an acceptance device for a merchant.
func (s *Service) Enroll(deviceID, merchantID string) *Terminal {
	t := &Terminal{DeviceID: deviceID, MerchantID: merchantID,
		EnrolledAt: time.Now().UTC(), Active: true}
	s.mu.Lock()
	s.terminals[deviceID] = t
	s.mu.Unlock()
	return t
}

// Attest verifies device integrity and issues a short-lived session key.
func (s *Service) Attest(ctx context.Context, att DeviceAttestation) (*SessionKey, error) {
	s.mu.RLock()
	t, ok := s.terminals[att.DeviceID]
	s.mu.RUnlock()
	if !ok || !t.Active {
		return nil, ErrDeviceNotEnrolled
	}
	ok, err := s.attester.Verify(ctx, att.DeviceID, att.Nonce, att.VerdictToken)
	if err != nil || !ok || !att.IntegrityOK {
		return nil, ErrAttestationFailed
	}
	// derive a session key: HMAC-SHA256 keyed with the server secret over
	// deviceID|nonce|minute — an attacker who only knows the device ID and
	// nonce can no longer forge session keys.
	mac := hmac.New(sha256.New, serverKey)
	fmt.Fprintf(mac, "%s|%s|%s", att.DeviceID, att.Nonce, time.Now().UTC().Format("200601021504"))
	h := mac.Sum(nil)
	return &SessionKey{
		KeyID:     base64.StdEncoding.EncodeToString(h[:8]),
		Material:  h[:],
		ExpiresAt: time.Now().Add(15 * time.Minute),
	}, nil
}

// TapAuthorization is a card-present tap read from the phone's NFC.
type TapAuthorization struct {
	DeviceID     string
	SessionKeyID string
	AmountKobo   int64
	Currency     string
	EMVTags      string // DE55 ICC data from the tap
	// CVMProof is the cryptographic cardholder-verification proof produced by
	// the certified TEE (EMV CVM result / PIN-on-glass attestation). Required
	// for amounts above the contactless L2 limit.
	// TODO: validate the proof against the TEE attestation chain instead of
	// only checking presence, once the kernel-handoff spec lands.
	CVMProof []byte
	// PINVerified is DEPRECATED: a client-supplied boolean is not proof of
	// cardholder verification. It is retained only as a migration marker and
	// is NOT accepted — over-limit taps without CVMProof are rejected.
	PINVerified bool
}

// AuthorizeTap validates the session and enforces the contactless limit,
// then hands off to the ISO 8583 gateway. Over-limit taps require PIN.
func (s *Service) AuthorizeTap(ctx context.Context, tx TapAuthorization, sess *SessionKey) (string, error) {
	if time.Now().After(sess.ExpiresAt) {
		return "", ErrSessionExpired
	}
	if sess.KeyID != tx.SessionKeyID {
		return "", ErrSessionExpired
	}
	if tx.AmountKobo > s.contactlessLimitKobo && len(tx.CVMProof) == 0 {
		if tx.PINVerified {
			// deprecated fallback: the bare PINVerified flag is not accepted
			return "", fmt.Errorf("%w: %d > %d",
				ErrCVMProofRequired, tx.AmountKobo, s.contactlessLimitKobo)
		}
		return "", fmt.Errorf("%w: %d > %d and no CVM proof",
			ErrAmountOverLimit, tx.AmountKobo, s.contactlessLimitKobo)
	}
	if s.isoAuthorizer == nil {
		return "", errors.New("softpos: ISO 8583 authorizer not wired")
	}
	return s.isoAuthorizer(ctx, tx)
}
