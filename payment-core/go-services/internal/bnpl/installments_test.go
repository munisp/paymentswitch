package bnpl

import (
	"context"
	"errors"
	"testing"
	"time"
)

type stubScorer struct{}

func (stubScorer) ScorePD(ctx context.Context, buyerID string, amountKobo int64) (float64, error) {
	return 0.10, nil
}

type stubEscrow struct {
	holds    int
	released []string
}

func (e *stubEscrow) Hold(ctx context.Context, merchantID string, amountKobo int64, ref string) (string, error) {
	e.holds++
	return "hold-1", nil
}

func (e *stubEscrow) Release(ctx context.Context, holdID string) error {
	e.released = append(e.released, holdID)
	return nil
}

type stubSchedule struct{ err error }

func (s stubSchedule) PostInstallments(ctx context.Context, buyer, merchant string,
	installments []Installment, ref string) (string, error) {
	if s.err != nil {
		return "", s.err
	}
	return "tx-1", nil
}

func makePlan() *Plan {
	return &Plan{BuyerID: "b1", MerchantID: "m1", Principal: 100_000, Terms: 4,
		Installments: []Installment{{Seq: 1, DueDate: time.Now(), Principal: 25_000, Total: 25_000}},
		CreatedAt:    time.Now().UTC()}
}

func TestCommitReleasesEscrowOnScheduleFailure(t *testing.T) {
	es := &stubEscrow{}
	s := NewService(stubScorer{}, es, stubSchedule{err: errors.New("tb down")})
	plan := makePlan()
	if _, err := s.Commit(context.Background(), plan); err == nil {
		t.Fatal("expected commit failure")
	}
	if len(es.released) != 1 || es.released[0] != "hold-1" {
		t.Fatalf("escrow hold not released on failure: %v", es.released)
	}
	if plan.HoldID != "" {
		t.Fatalf("failed plan must not retain a hold ID, got %q", plan.HoldID)
	}
}

func TestCommitKeepsHoldIDOnSuccess(t *testing.T) {
	es := &stubEscrow{}
	s := NewService(stubScorer{}, es, stubSchedule{})
	plan := makePlan()
	txID, err := s.Commit(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if txID != "tx-1" {
		t.Fatalf("txID %q", txID)
	}
	if plan.HoldID != "hold-1" {
		t.Fatalf("plan.HoldID = %q, want hold-1", plan.HoldID)
	}
	if len(es.released) != 0 {
		t.Fatalf("hold must stay open on success, released %v", es.released)
	}
}
