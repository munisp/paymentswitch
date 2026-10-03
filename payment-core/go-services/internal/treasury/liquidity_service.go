// Package treasury implements Programmable Treasury & Liquidity-as-a-Service.
//
// Member institutions (banks/DFIs) pledge liquidity into shared pools. The
// switch tracks each participant's net debit position against its cap in real
// time (TigerBeetle is the source of truth), forecasts positions across the
// settlement window with an ML model, and auto-rebalances by initiating
// liquidity transfers before a breach — not after.
//
// Design:
//   - LiquidityPool: a shared pool participants pledge into
//   - Position: live net-debit-cap headroom per participant
//   - Forecaster: calls the Python ML forecast service (settlement_forecaster.py)
//   - Rebalancer: triggers a liquidity movement when forecast breach risk
//     exceeds a threshold — proactive, not reactive
package treasury

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrInsufficientLiquidity = errors.New("treasury: insufficient pooled liquidity")
	ErrBreachImminent        = errors.New("treasury: net debit cap breach forecast")
	ErrParticipantNotFound   = errors.New("treasury: participant not in pool")
	ErrInvalidPledge         = errors.New("treasury: pledge/cap amounts must not be negative")
)

// Participant is a member institution in a liquidity pool.
type Participant struct {
	ID            string
	InstitutionID string
	PledgedKobo   int64 // liquidity pledged into the pool
	NetDebitCap   int64 // max net debit position (kobo)
	CurrentNet    int64 // live net position (from TigerBeetle)
}

// Headroom is remaining capacity before the net debit cap.
func (p *Participant) Headroom() int64 { return p.NetDebitCap - p.CurrentNet }

// Utilization is net position as a fraction of the cap (0..1+).
func (p *Participant) Utilization() float64 {
	if p.NetDebitCap == 0 {
		return 1.0
	}
	return float64(p.CurrentNet) / float64(p.NetDebitCap)
}

// LiquidityPool is a shared pool for a settlement window.
type LiquidityPool struct {
	ID           string
	Currency     string
	WindowID     string
	Participants map[string]*Participant
	mu           sync.RWMutex
}

// TotalPledged is the pool's aggregate liquidity.
func (pool *LiquidityPool) TotalPledged() int64 {
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.totalPledgedLocked()
}

// totalPledgedLocked aggregates pledged liquidity; caller must hold pool.mu.
func (pool *LiquidityPool) totalPledgedLocked() int64 {
	var total int64
	for _, p := range pool.Participants {
		total += p.PledgedKobo
	}
	return total
}

// SettlementForecast is the ML-predicted end-of-window net position.
type SettlementForecast struct {
	ParticipantID  string    `json:"participant_id"`
	PredictedNet   int64     `json:"predicted_net_kobo"`
	Confidence     float64   `json:"confidence"`
	BreachRisk     float64   `json:"breach_risk"` // 0..1 P(cap breach)
	HorizonMinutes int       `json:"horizon_minutes"`
	GeneratedAt    time.Time `json:"generated_at"`
}

// Forecaster calls the ML forecast service.
type Forecaster interface {
	Forecast(ctx context.Context, participantID string, horizonMin int) (*SettlementForecast, error)
}

// Service orchestrates pools, forecasting, and rebalancing.
type Service struct {
	pools      map[string]*LiquidityPool
	forecaster Forecaster
	mu         sync.RWMutex
	// BreachThreshold is the forecast breach-risk that triggers a rebalance.
	BreachThreshold float64
	// RebalanceCallback moves liquidity (wired to TigerBeetle linked transfer).
	RebalanceCallback func(ctx context.Context, poolID, participantID string, amountKobo int64) error
}

func NewService(f Forecaster) *Service {
	return &Service{
		pools:           make(map[string]*LiquidityPool),
		forecaster:      f,
		BreachThreshold: 0.7,
	}
}

// CreatePool registers a new liquidity pool.
func (s *Service) CreatePool(id, currency, windowID string) *LiquidityPool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := &LiquidityPool{
		ID: id, Currency: currency, WindowID: windowID,
		Participants: make(map[string]*Participant),
	}
	s.pools[id] = pool
	return pool
}

// Pledge adds a participant's liquidity to a pool.
func (s *Service) Pledge(poolID string, p Participant) error {
	s.mu.RLock()
	pool, ok := s.pools[poolID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("pool %s not found", poolID)
	}
	if p.PledgedKobo < 0 || p.NetDebitCap < 0 {
		return fmt.Errorf("%w: pledged %d, cap %d", ErrInvalidPledge, p.PledgedKobo, p.NetDebitCap)
	}
	pool.mu.Lock()
	pool.Participants[p.ID] = &p
	pool.mu.Unlock()
	return nil
}

// UpdatePosition refreshes a participant's live net position (from TigerBeetle).
func (s *Service) UpdatePosition(poolID, participantID string, netKobo int64) error {
	s.mu.RLock()
	pool, ok := s.pools[poolID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("pool %s not found", poolID)
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	p, ok := pool.Participants[participantID]
	if !ok {
		return ErrParticipantNotFound
	}
	p.CurrentNet = netKobo
	return nil
}

// RebalanceDecision is the output of a rebalance evaluation.
type RebalanceDecision struct {
	ParticipantID string
	Forecast      *SettlementForecast
	Action        string // "none" | "top_up" | "alert"
	AmountKobo    int64
	Reason        string
}

// EvaluatePool forecasts every participant and rebalances proactively.
func (s *Service) EvaluatePool(ctx context.Context, poolID string, horizonMin int) ([]RebalanceDecision, error) {
	s.mu.RLock()
	pool, ok := s.pools[poolID]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pool %s not found", poolID)
	}

	pool.mu.RLock()
	participants := make([]*Participant, 0, len(pool.Participants))
	for _, p := range pool.Participants {
		participants = append(participants, p)
	}
	pool.mu.RUnlock()

	var decisions []RebalanceDecision
	for _, p := range participants {
		fc, err := s.forecaster.Forecast(ctx, p.ID, horizonMin)
		if err != nil {
			decisions = append(decisions, RebalanceDecision{
				ParticipantID: p.ID, Action: "alert",
				Reason: "forecast unavailable: " + err.Error(),
			})
			continue
		}
		d := RebalanceDecision{ParticipantID: p.ID, Forecast: fc, Action: "none"}
		if fc.BreachRisk >= s.BreachThreshold {
			// top up to bring predicted net to 70% of cap
			target := int64(0.7 * float64(p.NetDebitCap))
			need := fc.PredictedNet - target
			if need > 0 {
				d.Action = "top_up"
				d.AmountKobo = need
				d.Reason = fmt.Sprintf("breach risk %.2f ≥ %.2f; forecast net %d vs cap %d",
					fc.BreachRisk, s.BreachThreshold, fc.PredictedNet, p.NetDebitCap)
				if s.RebalanceCallback != nil {
					if err := s.RebalanceCallback(ctx, poolID, p.ID, need); err != nil {
						d.Action = "alert"
						d.Reason = "rebalance failed: " + err.Error()
					}
				}
			}
		}
		decisions = append(decisions, d)
	}
	return decisions, nil
}

// CheckLiquidity verifies a participant can cover a proposed net debit.
// Mirrors the mojaloop liquidity check but against the *pooled* model.
func (s *Service) CheckLiquidity(poolID, participantID string, netDebitKobo int64) error {
	s.mu.RLock()
	pool, ok := s.pools[poolID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("pool %s not found", poolID)
	}
	// hold the lock through the headroom comparison — CurrentNet can be
	// updated concurrently by UpdatePosition, so re-reading after unlock is a TOCTOU.
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	p, ok := pool.Participants[participantID]
	if !ok {
		return ErrParticipantNotFound
	}
	if p.CurrentNet+netDebitKobo > p.NetDebitCap {
		return fmt.Errorf("%w: net %d + %d > cap %d",
			ErrInsufficientLiquidity, p.CurrentNet, netDebitKobo, p.NetDebitCap)
	}
	return nil
}

// PoolReport is a snapshot for the ops dashboard / regulator.
type PoolReport struct {
	PoolID       string             `json:"pool_id"`
	TotalPledged int64              `json:"total_pledged_kobo"`
	Participants int                `json:"participants"`
	Positions    []PositionSnapshot `json:"positions"`
	GeneratedAt  time.Time          `json:"generated_at"`
}

type PositionSnapshot struct {
	ParticipantID string  `json:"participant_id"`
	PledgedKobo   int64   `json:"pledged_kobo"`
	NetKobo       int64   `json:"net_kobo"`
	Utilization   float64 `json:"utilization"`
	HeadroomKobo  int64   `json:"headroom_kobo"`
}

// Report produces a point-in-time pool snapshot.
func (s *Service) Report(poolID string) (*PoolReport, error) {
	s.mu.RLock()
	pool, ok := s.pools[poolID]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pool %s not found", poolID)
	}
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	rep := &PoolReport{
		// pool.mu already held — use the unlocked helper (TotalPledged would self-deadlock)
		PoolID: poolID, TotalPledged: pool.totalPledgedLocked(),
		Participants: len(pool.Participants), GeneratedAt: time.Now().UTC(),
	}
	for _, p := range pool.Participants {
		rep.Positions = append(rep.Positions, PositionSnapshot{
			ParticipantID: p.ID, PledgedKobo: p.PledgedKobo,
			NetKobo: p.CurrentNet, Utilization: p.Utilization(),
			HeadroomKobo: p.Headroom(),
		})
	}
	return rep, nil
}

// serialize helpers for the ML forecast request
func (p *Participant) toJSON() []byte {
	b, _ := json.Marshal(p)
	return b
}
