package cbdc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"
)

type stubQuoter struct{ rate int64 }

func (q stubQuoter) Quote(ctx context.Context, from, to Instrument) (FxQuote, error) {
	return FxQuote{RateScaled1e9: q.rate, FetchedAt: time.Now(), TTL: time.Minute}, nil
}

type okScreener struct{}

func (okScreener) Screen(ctx context.Context, accountID string) (bool, error) { return true, nil }

type countingLedger struct{ calls atomic.Int32 }

func (l *countingLedger) PostLinkedSwap(ctx context.Context, from, to string,
	fromAmt, toAmt int64, ref string) (string, error) {
	l.calls.Add(1)
	return fmt.Sprintf("tx-%s", ref), nil
}

func swapReq(ref string) SwapRequest {
	return SwapRequest{FromInstrument: InstrumentBankAccount, ToInstrument: InstrumentENairaWallet,
		FromAccount: "a", ToAccount: "b", AmountKobo: 100_000, Reference: ref}
}

func TestSwapIdempotentReplay(t *testing.T) {
	lg := &countingLedger{}
	b := NewBridge(stubQuoter{rate: 1_000_000_000}, okScreener{}, lg)
	ctx := context.Background()
	r1, err := b.Swap(ctx, swapReq("ref-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := b.Swap(ctx, swapReq("ref-1"))
	if err != nil {
		t.Fatal(err)
	}
	if r1 != r2 {
		t.Fatalf("replay should return the original SwapResult pointer")
	}
	if lg.calls.Load() != 1 {
		t.Fatalf("ledger posted %d times, want 1", lg.calls.Load())
	}
	if _, err := b.Swap(ctx, swapReq("ref-2")); err != nil {
		t.Fatal(err)
	}
	if lg.calls.Load() != 2 {
		t.Fatalf("ledger posted %d times, want 2", lg.calls.Load())
	}
}

func TestConvertOverflowGuard(t *testing.T) {
	q := FxQuote{RateScaled1e9: 2_000_000_000, FetchedAt: time.Now(), TTL: time.Minute}
	if _, err := q.Convert(math.MaxInt64); !errors.Is(err, ErrAmountOverflow) {
		t.Fatalf("want ErrAmountOverflow, got %v", err)
	}
	v, err := q.Convert(100_000)
	if err != nil || v != 200_000 {
		t.Fatalf("convert = %d, %v; want 200000, nil", v, err)
	}
	// zero rate never overflows
	z := FxQuote{RateScaled1e9: 0, FetchedAt: time.Now(), TTL: time.Minute}
	if v, err := z.Convert(math.MaxInt64); err != nil || v != 0 {
		t.Fatalf("zero rate: %d, %v", v, err)
	}
}
