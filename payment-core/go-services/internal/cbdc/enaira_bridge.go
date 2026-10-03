// Package cbdc implements the eNaira / CBDC interoperability bridge.
//
// Atomic swaps between eNaira wallets, bank accounts, and POS/QR instruments
// are posted as TigerBeetle LINKED transfers — all legs commit or all fail,
// so there is never a half-settled CBDC conversion. Rates come from the
// Rust pricing-engine (fixed-point 1e9) via the FxQuote interface; sanctions
// screening runs before the swap is staged.
package cbdc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

var (
	ErrSameInstrument = errors.New("cbdc: source and destination instrument identical")
	ErrRateStale      = errors.New("cbdc: FX quote stale")
	ErrScreeningFail  = errors.New("cbdc: sanctions screening failed")
	ErrAmountInvalid  = errors.New("cbdc: amount must be positive")
	ErrLedgerNotWired = errors.New("cbdc: TigerBeetle ledger not wired")
	ErrAmountOverflow = errors.New("cbdc: amount * rate overflows int64")
)

// Instrument is one side of a CBDC swap.
type Instrument string

const (
	InstrumentENairaWallet Instrument = "enaira_wallet"
	InstrumentBankAccount  Instrument = "bank_account"
	InstrumentPOS          Instrument = "pos"
	InstrumentQR           Instrument = "qr"
)

// FxQuote is a fixed-point rate from the pricing engine (rate scaled by 1e9).
type FxQuote struct {
	RateScaled1e9 int64
	FetchedAt     time.Time
	TTL           time.Duration
}

func (q FxQuote) Fresh() bool { return time.Since(q.FetchedAt) <= q.TTL }

// Convert applies the fixed-point rate to an amount in kobo.
// Returns ErrAmountOverflow if amount*rate would overflow int64.
func (q FxQuote) Convert(amountKobo int64) (int64, error) {
	// overflow guard before the multiply
	if q.RateScaled1e9 != 0 && amountKobo > math.MaxInt64/q.RateScaled1e9 {
		return 0, fmt.Errorf("%w: amount %d rate %d", ErrAmountOverflow, amountKobo, q.RateScaled1e9)
	}
	// amount * rate / 1e9, integer math, no float drift
	return (amountKobo * q.RateScaled1e9) / 1_000_000_000, nil
}

// FxQuoter provides quotes (wired to the Rust pricing-engine).
type FxQuoter interface {
	Quote(ctx context.Context, from, to Instrument) (FxQuote, error)
}

// Screener runs sanctions screening before staging (wired to sanctions-engine).
type Screener interface {
	Screen(ctx context.Context, accountID string) (bool, error)
}

// Ledger posts the linked TigerBeetle transfer (wired to the tb client).
type Ledger interface {
	PostLinkedSwap(ctx context.Context, fromAccount, toAccount string,
		fromAmount, toAmount int64, reference string) (string, error)
}

// Bridge orchestrates atomic CBDC swaps.
type Bridge struct {
	fx       FxQuoter
	screener Screener
	ledger   Ledger
	mu       sync.Mutex
	seen     map[string]*SwapResult // reference → committed result (idempotent replay)
}

func NewBridge(fx FxQuoter, sc Screener, lg Ledger) *Bridge {
	return &Bridge{fx: fx, screener: sc, ledger: lg, seen: make(map[string]*SwapResult)}
}

// SwapRequest describes a conversion between instruments.
type SwapRequest struct {
	FromInstrument Instrument
	ToInstrument   Instrument
	FromAccount    string
	ToAccount      string
	AmountKobo     int64 // source-leg amount
	Reference      string
}

// SwapResult is the committed swap.
type SwapResult struct {
	TransferID    string
	FromAmount    int64
	ToAmount      int64
	RateScaled1e9 int64
	SettledAt     time.Time
}

// Swap executes an atomic conversion: screen → quote → linked post.
func (b *Bridge) Swap(ctx context.Context, req SwapRequest) (*SwapResult, error) {
	if req.FromInstrument == req.ToInstrument {
		return nil, ErrSameInstrument
	}
	if req.AmountKobo <= 0 {
		return nil, ErrAmountInvalid
	}

	// idempotency: a previously committed reference replays its original
	// result instead of re-screening / re-posting the swap
	if req.Reference != "" {
		b.mu.Lock()
		prev, dup := b.seen[req.Reference]
		b.mu.Unlock()
		if dup {
			return prev, nil
		}
	}

	// 1. sanctions pre-screening on both legs
	for _, acct := range []string{req.FromAccount, req.ToAccount} {
		ok, err := b.screener.Screen(ctx, acct)
		if err != nil || !ok {
			return nil, fmt.Errorf("%w: %s", ErrScreeningFail, acct)
		}
	}

	// 2. FX quote (fixed-point)
	quote, err := b.fx.Quote(ctx, req.FromInstrument, req.ToInstrument)
	if err != nil {
		return nil, fmt.Errorf("fx quote: %w", err)
	}
	if !quote.Fresh() {
		return nil, ErrRateStale
	}
	toAmount, err := quote.Convert(req.AmountKobo)
	if err != nil {
		return nil, err
	}

	// 3. atomic linked post — both legs or neither
	if b.ledger == nil {
		return nil, ErrLedgerNotWired
	}
	transferID, err := b.ledger.PostLinkedSwap(ctx, req.FromAccount, req.ToAccount,
		req.AmountKobo, toAmount, req.Reference)
	if err != nil {
		return nil, fmt.Errorf("ledger post: %w", err)
	}

	res := &SwapResult{
		TransferID:    transferID,
		FromAmount:    req.AmountKobo,
		ToAmount:      toAmount,
		RateScaled1e9: quote.RateScaled1e9,
		SettledAt:     time.Now().UTC(),
	}
	if req.Reference != "" {
		b.mu.Lock()
		b.seen[req.Reference] = res
		b.mu.Unlock()
	}
	return res, nil
}
