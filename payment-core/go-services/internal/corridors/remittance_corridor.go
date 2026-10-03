// Package corridors implements intra-Africa cross-border remittance corridors
// (PAPSS-style): net-settled corridors with on-rail FX and sanctions
// pre-screening. FX comes from the Rust pricing-engine (fixed-point 1e9) with
// the circuit breaker failing over across providers; sanctions from the
// sanctions-engine with normalized fuzzy matching.
package corridors

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

var (
	ErrCorridorClosed     = errors.New("corridors: corridor not active")
	ErrSanctioned         = errors.New("corridors: party on sanctions list")
	ErrQuotaExceeded      = errors.New("corridors: daily corridor quota exceeded")
	ErrRateUnavailable    = errors.New("corridors: no fresh FX rate (all providers down)")
	ErrDuplicateReference = errors.New("corridors: transfer reference already processed")
	ErrAmountOverflow     = errors.New("corridors: amount * rate overflows int64")
)

// Corridor is a bilateral currency pair settlement channel.
type Corridor struct {
	ID             string // e.g. "NGN-GHS", "NGN-KES"
	FromCurrency   string
	ToCurrency     string
	Active         bool
	DailyQuotaKobo int64
	SettledToday   int64
}

// FxRateProvider quotes a corridor rate (Rust pricing-engine + circuit breaker).
type FxRateProvider interface {
	Rate(ctx context.Context, from, to string) (rateScaled1e9 int64, fresh bool, err error)
}

// SanctionsScreener screens a party (Rust sanctions-engine).
type SanctionsScreener interface {
	Screen(ctx context.Context, name, country string) (hit bool, score float64, err error)
}

// NetSettlement batches corridor flows for end-of-day net settlement.
type NetSettlement struct {
	CorridorID string
	NetKobo    int64
	Entries    int
	Cutoff     time.Time
}

// Service manages corridors and netting.
type Service struct {
	mu        sync.RWMutex
	corridors map[string]*Corridor
	fx        FxRateProvider
	sanctions SanctionsScreener
	pending   map[string][]int64  // corridorID → signed net amounts awaiting netting
	seen      map[string]struct{} // transfer reference → processed (idempotency)
	// lastResetDate is the UTC date SettledToday counters were last zeroed.
	lastResetDate string
}

func NewService(fx FxRateProvider, sc SanctionsScreener) *Service {
	return &Service{
		corridors: make(map[string]*Corridor),
		fx:        fx, sanctions: sc,
		pending:       make(map[string][]int64),
		seen:          make(map[string]struct{}),
		lastResetDate: time.Now().UTC().Format("2006-01-02"),
	}
}

// rolloverLocked resets daily quota counters at the UTC midnight boundary.
// Caller must hold s.mu.
func (s *Service) rolloverLocked(now time.Time) {
	today := now.UTC().Format("2006-01-02")
	if today == s.lastResetDate {
		return
	}
	for _, c := range s.corridors {
		c.SettledToday = 0
	}
	s.lastResetDate = today
}

// OpenCorridor registers a corridor.
func (s *Service) OpenCorridor(c Corridor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.corridors[c.ID] = &c
	s.pending[c.ID] = nil
}

// Transfer is one cross-border payment instruction.
type Transfer struct {
	CorridorID      string
	SenderName      string
	SenderCountry   string
	ReceiverName    string
	ReceiverCountry string
	AmountKobo      int64 // source currency
	Reference       string
}

// TransferResult is a screened, FX-converted, netted transfer.
type TransferResult struct {
	Reference     string
	FromAmount    int64
	ToAmount      int64
	RateScaled1e9 int64
	Netted        bool
}

// Send screens, converts, and queues a transfer into the net settlement batch.
func (s *Service) Send(ctx context.Context, t Transfer) (*TransferResult, error) {
	s.mu.Lock()
	s.rolloverLocked(time.Now())
	if t.Reference != "" {
		if _, dup := s.seen[t.Reference]; dup {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrDuplicateReference, t.Reference)
		}
	}
	c, ok := s.corridors[t.CorridorID]
	s.mu.Unlock()
	if !ok || !c.Active {
		return nil, ErrCorridorClosed
	}

	// sanctions pre-screening both parties (normalized fuzzy match)
	for _, p := range [][2]string{{t.SenderName, t.SenderCountry}, {t.ReceiverName, t.ReceiverCountry}} {
		hit, score, err := s.sanctions.Screen(ctx, p[0], p[1])
		if err != nil {
			return nil, fmt.Errorf("sanctions screen: %w", err)
		}
		if hit || score >= 0.85 {
			return nil, fmt.Errorf("%w: %s (score %.2f)", ErrSanctioned, p[0], score)
		}
	}

	// on-rail FX with circuit-broken provider failover
	rate, fresh, err := s.fx.Rate(ctx, c.FromCurrency, c.ToCurrency)
	if err != nil || !fresh {
		return nil, ErrRateUnavailable
	}
	// overflow guard: amount * rate must fit int64 before the multiply
	if rate != 0 && t.AmountKobo > math.MaxInt64/rate {
		return nil, fmt.Errorf("%w: amount %d rate %d", ErrAmountOverflow, t.AmountKobo, rate)
	}
	toAmount := (t.AmountKobo * rate) / 1_000_000_000

	// quota check + queue into the netting batch
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rolloverLocked(time.Now())
	if c.SettledToday+t.AmountKobo > c.DailyQuotaKobo {
		return nil, ErrQuotaExceeded
	}
	c.SettledToday += t.AmountKobo
	if t.Reference != "" {
		s.seen[t.Reference] = struct{}{}
	}
	// sign by direction: outflow negative (this switch pays out ToCurrency)
	s.pending[c.ID] = append(s.pending[c.ID], -toAmount)

	return &TransferResult{
		Reference: t.Reference, FromAmount: t.AmountKobo, ToAmount: toAmount,
		RateScaled1e9: rate, Netted: true,
	}, nil
}

// NetCutoff settles a corridor: sums the signed amounts into one net figure.
func (s *Service) NetCutoff(corridorID string) (*NetSettlement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, ok := s.pending[corridorID]
	if !ok {
		return nil, ErrCorridorClosed
	}
	var net int64
	for _, a := range entries {
		net += a
	}
	s.pending[corridorID] = nil
	return &NetSettlement{
		CorridorID: corridorID, NetKobo: net, Entries: len(entries),
		Cutoff: time.Now().UTC(),
	}, nil
}
