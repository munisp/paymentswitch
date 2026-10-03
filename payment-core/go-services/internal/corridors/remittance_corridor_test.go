package corridors

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

type stubFX struct{ rate int64 }

func (f stubFX) Rate(ctx context.Context, from, to string) (int64, bool, error) {
	return f.rate, true, nil
}

type stubScreener struct{}

func (stubScreener) Screen(ctx context.Context, name, country string) (bool, float64, error) {
	return false, 0.1, nil
}

func newTestService() *Service {
	s := NewService(stubFX{rate: 1_500_000_000}, stubScreener{})
	s.OpenCorridor(Corridor{ID: "NGN-GHS", FromCurrency: "NGN", ToCurrency: "GHS",
		Active: true, DailyQuotaKobo: 10_000_000})
	return s
}

func transfer(ref string, amount int64) Transfer {
	return Transfer{CorridorID: "NGN-GHS", SenderName: "A", SenderCountry: "NG",
		ReceiverName: "B", ReceiverCountry: "GH", AmountKobo: amount, Reference: ref}
}

func TestSendDuplicateReferenceRejected(t *testing.T) {
	s := newTestService()
	ctx := context.Background()
	if _, err := s.Send(ctx, transfer("ref-1", 1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, transfer("ref-1", 1000)); !errors.Is(err, ErrDuplicateReference) {
		t.Fatalf("want ErrDuplicateReference, got %v", err)
	}
	// quota only consumed once
	s.mu.RLock()
	got := s.corridors["NGN-GHS"].SettledToday
	s.mu.RUnlock()
	if got != 1000 {
		t.Fatalf("SettledToday = %d, want 1000 (duplicate must not double-count)", got)
	}
}

func TestSendOverflowGuard(t *testing.T) {
	s := newTestService()
	_, err := s.Send(context.Background(), transfer("ref-ovf", math.MaxInt64))
	if !errors.Is(err, ErrAmountOverflow) {
		t.Fatalf("want ErrAmountOverflow, got %v", err)
	}
}

func TestDayRolloverResetsQuota(t *testing.T) {
	s := newTestService()
	ctx := context.Background()
	// nearly exhaust quota
	if _, err := s.Send(ctx, transfer("ref-a", 9_000_000)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, transfer("ref-b", 2_000_000)); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("want ErrQuotaExceeded, got %v", err)
	}
	// simulate UTC midnight boundary crossing
	s.mu.Lock()
	s.lastResetDate = time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02")
	s.mu.Unlock()
	if _, err := s.Send(ctx, transfer("ref-b", 2_000_000)); err != nil {
		t.Fatalf("after rollover quota should reset: %v", err)
	}
	s.mu.RLock()
	got := s.corridors["NGN-GHS"].SettledToday
	s.mu.RUnlock()
	if got != 2_000_000 {
		t.Fatalf("SettledToday after rollover = %d, want 2000000", got)
	}
}
