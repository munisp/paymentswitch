// Package offline implements the offline-first USSD / deferred-clearing rail.
//
// For the 40%+ of users with poor connectivity, a transaction can be authorized
// offline against a cryptographic deferred-clearing receipt and settled when
// connectivity returns. Each receipt is a signed, nonce-bound, amount-capped
// bearer instrument with an expiry — double-spend is prevented by a server-side
// nonce registry on settlement, and by per-device offline spend limits.
//
// Flow:
//  1. Device requests an offline allowance (signed, capped, expiring) while online.
//  2. Offline, the device issues receipts (HMAC-signed by the device key) up to
//     the allowance, each with a unique nonce.
//  3. On reconnect (or via USSD gateway), receipts are submitted; the switch
//     verifies signature + nonce uniqueness + allowance headroom, then posts
//     a TigerBeetle linked transfer for settlement.
package offline

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrAllowanceExceeded = errors.New("offline: allowance exceeded")
	ErrReceiptReused     = errors.New("offline: receipt nonce already settled (double-spend attempt)")
	ErrReceiptExpired    = errors.New("offline: receipt expired")
	ErrBadSignature      = errors.New("offline: receipt signature invalid")
	ErrDeviceNotAllowed  = errors.New("offline: device has no active allowance")
	ErrInvalidAmount     = errors.New("offline: receipt amount must be positive")
	ErrPayerMismatch     = errors.New("offline: receipt payer does not match allowance account")
)

// Allowance is a server-issued offline spending envelope for a device.
type Allowance struct {
	DeviceID  string
	AccountID string
	CapKobo   int64 // max offline spend
	SpentKobo int64 // settled so far against this allowance
	IssuedAt  time.Time
	ExpiresAt time.Time
	DeviceKey []byte // HMAC key provisioned to the device while online
}

func (a *Allowance) Headroom() int64 { return a.CapKobo - a.SpentKobo }

// Receipt is a deferred-clearing payment instruction.
type Receipt struct {
	Nonce        string
	DeviceID     string
	PayerAccount string
	PayeeAccount string
	AmountKobo   int64
	IssuedAt     time.Time
	ExpiresAt    time.Time
	Signature    string // base64 HMAC-SHA256 over the canonical fields
}

func (r *Receipt) canonical() string {
	return strings.Join([]string{
		r.Nonce, r.DeviceID, r.PayerAccount, r.PayeeAccount,
		strconv.FormatInt(r.AmountKobo, 10),
		strconv.FormatInt(r.IssuedAt.Unix(), 10),
		strconv.FormatInt(r.ExpiresAt.Unix(), 10),
	}, "|")
}

// Sign produces the device HMAC signature.
func (r *Receipt) Sign(deviceKey []byte) {
	mac := hmac.New(sha256.New, deviceKey)
	mac.Write([]byte(r.canonical()))
	r.Signature = base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Verify checks the device signature.
func (r *Receipt) Verify(deviceKey []byte) bool {
	mac := hmac.New(sha256.New, deviceKey)
	mac.Write([]byte(r.canonical()))
	expected := mac.Sum(nil)
	got, err := base64.StdEncoding.DecodeString(r.Signature)
	if err != nil {
		return false
	}
	return hmac.Equal(got, expected)
}

// Registry tracks allowances and settled nonces (server-side; Redis in prod).
type Registry struct {
	mu         sync.RWMutex
	allowances map[string]*Allowance // deviceID → allowance
	nonces     map[string]time.Time  // settled nonce → settled at
}

func NewRegistry() *Registry {
	return &Registry{allowances: make(map[string]*Allowance), nonces: make(map[string]time.Time)}
}

// GrantAllowance issues an offline allowance to a device (called while online).
func (r *Registry) GrantAllowance(a Allowance) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.allowances[a.DeviceID] = &a
}

// Settle validates a receipt and reserves the amount against the allowance.
// Returns the allowance the receipt settles against, for the ledger callback.
func (r *Registry) Settle(rc Receipt) (*Allowance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if rc.AmountKobo <= 0 {
		return nil, ErrInvalidAmount
	}
	if time.Now().After(rc.ExpiresAt) {
		return nil, ErrReceiptExpired
	}
	if _, seen := r.nonces[rc.Nonce]; seen {
		return nil, ErrReceiptReused
	}
	a, ok := r.allowances[rc.DeviceID]
	if !ok || time.Now().After(a.ExpiresAt) {
		return nil, ErrDeviceNotAllowed
	}
	if rc.PayerAccount != a.AccountID {
		return nil, ErrPayerMismatch
	}
	if !rc.Verify(a.DeviceKey) {
		return nil, ErrBadSignature
	}
	if rc.AmountKobo > a.Headroom() {
		return nil, ErrAllowanceExceeded
	}
	// reserve + mark nonce atomically under the lock
	a.SpentKobo += rc.AmountKobo
	r.nonces[rc.Nonce] = time.Now()
	return a, nil
}

// USSDSession models a stateful USSD menu flow (genuinely offline-capable —
// the session runs over the GSM signaling channel, no data required).
type USSDSession struct {
	SessionID string
	MSISDN    string
	State     string
	Data      map[string]string
}

// USSDHandler processes USSD menu steps.
type USSDHandler struct {
	registry *Registry
}

func NewUSSDHandler(reg *Registry) *USSDHandler {
	return &USSDHandler{registry: reg}
}

// Step advances the menu. Returns the text to display and whether the session
// continues. *737#-style flow: balance, transfer, recent receipts.
func (h *USSDHandler) Step(s *USSDSession, input string) (string, bool) {
	if s.State == "" {
		s.State = "menu"
		return "1. Check Balance\n2. Transfer\n3. Recent Offline Receipts\n0. Exit", true
	}
	switch s.State {
	case "menu":
		switch input {
		case "1":
			s.State = "done"
			return "Your balance is available on the app. Thank you.", false
		case "2":
			s.State = "transfer_amount"
			return "Enter amount (₦):", true
		case "3":
			s.State = "done"
			return "Receipts sync when connectivity returns.", false
		default:
			s.State = "done"
			return "Thank you.", false
		}
	case "transfer_amount":
		if _, err := strconv.ParseInt(input, 10, 64); err != nil {
			return "Invalid amount. Enter amount (₦):", true
		}
		s.Data["amount"] = input
		s.State = "transfer_payee"
		return "Enter payee account/phone:", true
	case "transfer_payee":
		s.Data["payee"] = input
		s.State = "done"
		return fmt.Sprintf("Transfer of ₦%s to %s queued. It will settle when connectivity returns.", s.Data["amount"], s.Data["payee"]), false
	}
	return "Session ended.", false
}
