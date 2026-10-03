package cbdc

import (
	"context"
	"fmt"
	"hash/fnv"

	"github.com/payment-switch/go-services/internal/tigerbeetle"
)

// TBLedger adapts the platform TigerBeetle client to the bridge Ledger
// interface: posts the two swap legs as a LINKED pair (both commit or both
// fail — TigerBeetle linked-transfer semantics give us atomicity).
type TBLedger struct {
	client *tigerbeetle.Client
}

func NewTBLedger(c *tigerbeetle.Client) *TBLedger {
	return &TBLedger{client: c}
}

// swapBaseID derives the deterministic transfer base ID from the swap
// reference alone: a duplicate reference re-derives the same IDs, so
// TigerBeetle rejects it as an idempotent replay instead of double-posting
// the swap.
func swapBaseID(reference string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(reference))
	return h.Sum64() >> 1 // keep top bit clear for leg flag
}

func accountID(s string) uint64 {
	// Deterministic 64-bit account ID from the platform account string
	// (FNV-1a); production should use the account registry's TB IDs.
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

func (l *TBLedger) PostLinkedSwap(ctx context.Context, fromAccount, toAccount string,
	fromAmount, toAmount int64, reference string) (string, error) {
	if fromAmount <= 0 || toAmount <= 0 {
		return "", fmt.Errorf("linked swap amounts must be positive")
	}
	base := swapBaseID(reference)

	debit := tigerbeetle.Transfer{
		ID:              base<<1 | 1,
		DebitAccountID:  accountID(fromAccount),
		CreditAccountID: accountID("cbdc:swap:pool"),
		Amount:          uint64(fromAmount),
		Ledger:          1,
		Code:            701, // eNaira bridge: source leg
		Flags:           tigerbeetle.TransferFlagLinked,
	}
	credit := tigerbeetle.Transfer{
		ID:              base<<1 | 2,
		DebitAccountID:  accountID("cbdc:swap:pool"),
		CreditAccountID: accountID(toAccount),
		Amount:          uint64(toAmount),
		Ledger:          1,
		Code:            702, // eNaira bridge: destination leg
	}
	if err := l.client.CreateTransfers(ctx, []tigerbeetle.Transfer{debit, credit}); err != nil {
		return "", err
	}
	return fmt.Sprintf("tb-%016x", base), nil
}
