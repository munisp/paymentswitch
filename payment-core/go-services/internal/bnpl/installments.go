// Package bnpl implements rail-level BNPL / Pay-Small-Small: installment
// splitting as a switch primitive any merchant or PSP inherits. The credit
// decision comes from the platform's PD (probability-of-default) model via the
// CreditScorer interface; the installment schedule is posted as TigerBeetle
// linked transfers with an escrow hold on the merchant settlement until the
// buyer's first installment clears.
package bnpl

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

var (
	ErrNotEligible   = errors.New("bnpl: not credit-eligible at this PD")
	ErrBadTermCount  = errors.New("bnpl: terms must be 2–12 installments")
	ErrAmountTooLow  = errors.New("bnpl: amount below minimum (₦5,000)")
	ErrAmountTooHigh = errors.New("bnpl: amount above BNPL cap (₦2,000,000)")
)

const (
	MinAmountKobo = 500_000     // ₦5,000
	MaxAmountKobo = 200_000_000 // ₦2,000,000
	MaxTerms      = 12
	// PDCeiling: max probability-of-default we'll extend credit to.
	PDCeiling = 0.35
)

// CreditScorer scores a buyer (wired to the trained PD model).
type CreditScorer interface {
	ScorePD(ctx context.Context, buyerID string, amountKobo int64) (float64, error)
}

// Escrow holds merchant settlement until first installment clears.
type Escrow interface {
	Hold(ctx context.Context, merchantID string, amountKobo int64, ref string) (string, error)
	Release(ctx context.Context, holdID string) error
}

// Schedule posts the installment ledger entries (TigerBeetle linked chain).
type Schedule interface {
	PostInstallments(ctx context.Context, buyer, merchant string,
		installments []Installment, ref string) (string, error)
}

// Installment is one scheduled repayment.
type Installment struct {
	Seq       int
	DueDate   time.Time
	Principal int64
	Interest  int64
	Total     int64
}

// Plan is a full BNPL installment plan.
type Plan struct {
	ID           string
	BuyerID      string
	MerchantID   string
	Principal    int64
	TotalRepay   int64
	Terms        int
	Installments []Installment
	PD           float64
	AprBps       int
	CreatedAt    time.Time
	// HoldID is the escrow hold on the merchant settlement, set by Commit and
	// released when the first installment clears (webhook-driven).
	HoldID string
}

// Service creates and manages BNPL plans.
type Service struct {
	scorer   CreditScorer
	escrow   Escrow
	schedule Schedule
}

func NewService(sc CreditScorer, es Escrow, sch Schedule) *Service {
	return &Service{scorer: sc, escrow: es, schedule: sch}
}

// aprForPD prices risk: 0% baseline at PD≈0 up to 24% APR at the ceiling.
// Integer bps, no float rate drift in the money path.
func aprForPD(pd float64) int {
	// linear: 0 → 0 bps, 0.35 → 2400 bps (24%)
	return int(math.Round(pd / PDCeiling * 2400))
}

// Quote computes an installment plan without committing.
func (s *Service) Quote(ctx context.Context, buyerID, merchantID string,
	amountKobo int64, terms int) (*Plan, error) {
	if amountKobo < MinAmountKobo {
		return nil, ErrAmountTooLow
	}
	if amountKobo > MaxAmountKobo {
		return nil, ErrAmountTooHigh
	}
	if terms < 2 || terms > MaxTerms {
		return nil, ErrBadTermCount
	}

	pd, err := s.scorer.ScorePD(ctx, buyerID, amountKobo)
	if err != nil {
		return nil, fmt.Errorf("credit score: %w", err)
	}
	if pd > PDCeiling {
		return nil, fmt.Errorf("%w: pd %.3f > %.2f", ErrNotEligible, pd, PDCeiling)
	}

	aprBps := aprForPD(pd)
	// equal-principal amortization; interest on declining balance
	principalPer := amountKobo / int64(terms)
	var installments []Installment
	var totalRepay int64
	balance := amountKobo
	now := time.Now().UTC()
	for i := 0; i < terms; i++ {
		interest := balance * int64(aprBps) / 10000 / 12
		inst := Installment{
			Seq:       i + 1,
			DueDate:   now.AddDate(0, i+1, 0),
			Principal: principalPer,
			Interest:  interest,
			Total:     principalPer + interest,
		}
		// last installment absorbs rounding remainder
		if i == terms-1 {
			inst.Principal = balance
			inst.Total = inst.Principal + interest
		}
		balance -= inst.Principal
		totalRepay += inst.Total
		installments = append(installments, inst)
	}

	return &Plan{
		BuyerID: buyerID, MerchantID: merchantID, Principal: amountKobo,
		TotalRepay: totalRepay, Terms: terms, Installments: installments,
		PD: pd, AprBps: aprBps, CreatedAt: now,
	}, nil
}

// Commit locks the plan: escrow the merchant settlement, post the schedule.
func (s *Service) Commit(ctx context.Context, plan *Plan) (string, error) {
	if s.escrow == nil || s.schedule == nil {
		return "", errors.New("bnpl: escrow/schedule not wired")
	}
	ref := fmt.Sprintf("bnpl-%s-%d", plan.BuyerID, plan.CreatedAt.Unix())
	holdID, err := s.escrow.Hold(ctx, plan.MerchantID, plan.Principal, ref)
	if err != nil {
		return "", fmt.Errorf("escrow hold: %w", err)
	}
	txID, err := s.schedule.PostInstallments(ctx, plan.BuyerID, plan.MerchantID,
		plan.Installments, ref)
	if err != nil {
		// escrow leak guard: the schedule never posted, so release the hold
		if relErr := s.escrow.Release(ctx, holdID); relErr != nil {
			return "", fmt.Errorf("post installments: %w (also failed to release escrow hold %s: %v)",
				err, holdID, relErr)
		}
		return "", fmt.Errorf("post installments: %w", err)
	}
	plan.HoldID = holdID
	return txID, nil
}
