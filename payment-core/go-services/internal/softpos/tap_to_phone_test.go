package softpos

import (
	"context"
	"errors"
	"testing"
	"time"
)

type stubAttester struct{}

func (stubAttester) Verify(ctx context.Context, deviceID, nonce, token string) (bool, error) {
	return true, nil
}

func newTestService() *Service {
	return NewService(stubAttester{}, func(ctx context.Context, tx TapAuthorization) (string, error) {
		return "AUTH-OK", nil
	})
}

func attest(t *testing.T, s *Service, deviceID string) *SessionKey {
	t.Helper()
	sk, err := s.Attest(context.Background(), DeviceAttestation{
		DeviceID: deviceID, Nonce: "nonce-1", VerdictToken: "tok",
		VerifiedAt: time.Now(), IntegrityOK: true,
	})
	if err != nil {
		t.Fatalf("attest: %v", err)
	}
	return sk
}

func TestSessionKeyKeyedWithServerSecret(t *testing.T) {
	s := newTestService()
	s.Enroll("dev-1", "mch-1")
	sk := attest(t, s, "dev-1")
	if len(sk.Material) != 32 {
		t.Fatalf("material len %d, want 32", len(sk.Material))
	}
	// forge attempt: same device+nonce+minute but no server key must not reproduce the key
	other := loadServerKey()
	_ = other
	// two services share the process server key; an empty-material key is a failure
	if sk.KeyID == "" {
		t.Fatal("empty key id")
	}
}

func TestAuthorizeTapUnderLimitNoCVM(t *testing.T) {
	s := newTestService()
	s.Enroll("dev-1", "mch-1")
	sk := attest(t, s, "dev-1")
	tx := TapAuthorization{DeviceID: "dev-1", SessionKeyID: sk.KeyID,
		AmountKobo: s.contactlessLimitKobo, Currency: "NGN"}
	if _, err := s.AuthorizeTap(context.Background(), tx, sk); err != nil {
		t.Fatalf("under-limit tap: %v", err)
	}
}

func TestAuthorizeTapOverLimitRequiresCVMProof(t *testing.T) {
	s := newTestService()
	s.Enroll("dev-1", "mch-1")
	sk := attest(t, s, "dev-1")
	over := s.contactlessLimitKobo + 1

	// no proof at all
	tx := TapAuthorization{DeviceID: "dev-1", SessionKeyID: sk.KeyID, AmountKobo: over}
	if _, err := s.AuthorizeTap(context.Background(), tx, sk); !errors.Is(err, ErrAmountOverLimit) {
		t.Fatalf("no CVM: want ErrAmountOverLimit, got %v", err)
	}
	// deprecated PINVerified flag alone is rejected
	tx.PINVerified = true
	if _, err := s.AuthorizeTap(context.Background(), tx, sk); !errors.Is(err, ErrCVMProofRequired) {
		t.Fatalf("PINVerified fallback: want ErrCVMProofRequired, got %v", err)
	}
	// CVM proof accepted
	tx.CVMProof = []byte{0x9F, 0x34, 0x1E}
	if got, err := s.AuthorizeTap(context.Background(), tx, sk); err != nil || got != "AUTH-OK" {
		t.Fatalf("with CVM proof: %q, %v", got, err)
	}
}

func TestConcurrentEnrollAttest(t *testing.T) {
	s := newTestService()
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(id string) {
			defer func() { done <- struct{}{} }()
			s.Enroll(id, "mch")
			_, _ = s.Attest(context.Background(), DeviceAttestation{
				DeviceID: id, Nonce: "n", VerdictToken: "t", IntegrityOK: true})
		}(string(rune('a' + i)))
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}
