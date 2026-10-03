package treasury

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type stubForecaster struct{}

func (stubForecaster) Forecast(ctx context.Context, participantID string, horizonMin int) (*SettlementForecast, error) {
	return &SettlementForecast{ParticipantID: participantID, GeneratedAt: time.Now().UTC()}, nil
}

func newServiceWithPool(t *testing.T) *Service {
	t.Helper()
	s := NewService(stubForecaster{})
	s.CreatePool("pool-1", "NGN", "win-1")
	return s
}

func TestReportNoDeadlock(t *testing.T) {
	s := newServiceWithPool(t)
	if err := s.Pledge("pool-1", Participant{ID: "p1", PledgedKobo: 1_000, NetDebitCap: 5_000}); err != nil {
		t.Fatal(err)
	}
	done := make(chan *PoolReport, 1)
	go func() {
		rep, err := s.Report("pool-1")
		if err != nil {
			t.Error(err)
		}
		done <- rep
	}()
	select {
	case rep := <-done:
		if rep.TotalPledged != 1_000 {
			t.Fatalf("total pledged = %d, want 1000", rep.TotalPledged)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Report deadlocked")
	}
}

func TestCheckLiquidityConcurrentWithPositionUpdate(t *testing.T) {
	s := newServiceWithPool(t)
	if err := s.Pledge("pool-1", Participant{ID: "p1", PledgedKobo: 0, NetDebitCap: 1_000}); err != nil {
		t.Fatal(err)
	}
	// hammer check + update concurrently; a TOCTOU re-read would race
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(n int64) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = s.CheckLiquidity("pool-1", "p1", 500)
			}
		}(int64(i))
		go func(n int64) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = s.UpdatePosition("pool-1", "p1", n)
			}
		}(int64(i))
	}
	wg.Wait()
	// deterministic over-cap rejection
	if err := s.UpdatePosition("pool-1", "p1", 600); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckLiquidity("pool-1", "p1", 500); !errors.Is(err, ErrInsufficientLiquidity) {
		t.Fatalf("want ErrInsufficientLiquidity, got %v", err)
	}
	if err := s.CheckLiquidity("pool-1", "p1", 400); err != nil {
		t.Fatalf("600+400 = cap should pass, got %v", err)
	}
}

func TestPledgeRejectsNegativeAmounts(t *testing.T) {
	s := newServiceWithPool(t)
	if err := s.Pledge("pool-1", Participant{ID: "p1", PledgedKobo: -1, NetDebitCap: 100}); !errors.Is(err, ErrInvalidPledge) {
		t.Fatalf("negative pledge: want ErrInvalidPledge, got %v", err)
	}
	if err := s.Pledge("pool-1", Participant{ID: "p2", PledgedKobo: 100, NetDebitCap: -1}); !errors.Is(err, ErrInvalidPledge) {
		t.Fatalf("negative cap: want ErrInvalidPledge, got %v", err)
	}
	if err := s.Pledge("pool-1", Participant{ID: "p3", PledgedKobo: 100, NetDebitCap: 100}); err != nil {
		t.Fatalf("valid pledge: %v", err)
	}
}
