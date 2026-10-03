package offline

import (
	"errors"
	"testing"
	"time"
)

func setupRegistry() (*Registry, []byte) {
	key := []byte("device-secret-key-0123456789ab")
	reg := NewRegistry()
	reg.GrantAllowance(Allowance{
		DeviceID: "dev-1", AccountID: "acct-payer",
		CapKobo: 100_000, IssuedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour), DeviceKey: key,
	})
	return reg, key
}

func validReceipt(key []byte) Receipt {
	rc := Receipt{
		Nonce: "n-1", DeviceID: "dev-1",
		PayerAccount: "acct-payer", PayeeAccount: "acct-payee",
		AmountKobo: 5_000, IssuedAt: time.Now(),
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	rc.Sign(key)
	return rc
}

func TestSettleRejectsNonPositiveAmount(t *testing.T) {
	reg, key := setupRegistry()
	for _, amt := range []int64{-1, 0} {
		rc := validReceipt(key)
		rc.AmountKobo = amt
		rc.Sign(key)
		if _, err := reg.Settle(rc); !errors.Is(err, ErrInvalidAmount) {
			t.Fatalf("amount %d: want ErrInvalidAmount, got %v", amt, err)
		}
	}
}

func TestSettleRejectsPayerMismatch(t *testing.T) {
	reg, key := setupRegistry()
	rc := validReceipt(key)
	rc.PayerAccount = "acct-attacker"
	rc.Sign(key)
	if _, err := reg.Settle(rc); !errors.Is(err, ErrPayerMismatch) {
		t.Fatalf("want ErrPayerMismatch, got %v", err)
	}
}

func TestSettleValidReceipt(t *testing.T) {
	reg, key := setupRegistry()
	rc := validReceipt(key)
	a, err := reg.Settle(rc)
	if err != nil {
		t.Fatalf("valid settle: %v", err)
	}
	if a.SpentKobo != 5_000 {
		t.Fatalf("spent = %d, want 5000", a.SpentKobo)
	}
	// replay must be rejected (nonce registry)
	if _, err := reg.Settle(rc); !errors.Is(err, ErrReceiptReused) {
		t.Fatalf("replay: want ErrReceiptReused, got %v", err)
	}
}
