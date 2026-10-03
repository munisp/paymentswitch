package featuretest

import (
	"context"
	"testing"
	"time"

	"github.com/payment-switch/go-services/internal/bnpl"
	"github.com/payment-switch/go-services/internal/cbdc"
	"github.com/payment-switch/go-services/internal/corridors"
	"github.com/payment-switch/go-services/internal/offline"
	"github.com/payment-switch/go-services/internal/softpos"
	"github.com/payment-switch/go-services/internal/treasury"
)

type fx struct{}
func (fx) Quote(ctx context.Context, a, b cbdc.Instrument) (cbdc.FxQuote, error) {
	return cbdc.FxQuote{RateScaled1e9: 1_000_000_000, FetchedAt: time.Now(), TTL: time.Minute}, nil
}
type scr struct{}
func (scr) Screen(ctx context.Context, a string) (bool, error) { return true, nil }
type lgr struct{}
func (lgr) PostLinkedSwap(ctx context.Context, f, t string, fa, ta int64, r string) (string, error) { return "tx-1", nil }
type cfx struct{}
func (cfx) Rate(ctx context.Context, f, t string) (int64, bool, error) { return 1_500_000_000, true, nil }
type cscr struct{}
func (cscr) Screen(ctx context.Context, n, c string) (bool, float64, error) { return false, 0.1, nil }
type cscorer struct{}
func (cscorer) ScorePD(ctx context.Context, id string, amt int64) (float64, error) { return 0.12, nil }
type attester struct{}
func (attester) Verify(ctx context.Context, d, n, tk string) (bool, error) { return true, nil }
type mockForecaster struct{}
func (m *mockForecaster) Forecast(ctx context.Context, pid string, h int) (*treasury.SettlementForecast, error) {
	return &treasury.SettlementForecast{ParticipantID: pid, PredictedNet: 500000, BreachRisk: 0.2, Confidence: 0.9, HorizonMinutes: h, GeneratedAt: time.Now()}, nil
}

func TestAllFeatures(t *testing.T) {
	ctx := context.Background()

	ts := treasury.NewService(&mockForecaster{})
	ts.CreatePool("pool1", "NGN", "win1")
	ts.Pledge("pool1", treasury.Participant{ID: "bankA", NetDebitCap: 1000000, CurrentNet: 200000})
	if err := ts.CheckLiquidity("pool1", "bankA", 500000); err != nil { t.Fatal(err) }
	if err := ts.CheckLiquidity("pool1", "bankA", 900000); err == nil { t.Fatal("expected breach") }
	if d, _ := ts.EvaluatePool(ctx, "pool1", 120); len(d) != 1 { t.Fatal("no decision") }

	b := cbdc.NewBridge(fx{}, scr{}, lgr{})
	if _, err := b.Swap(ctx, cbdc.SwapRequest{FromInstrument: cbdc.InstrumentBankAccount, ToInstrument: cbdc.InstrumentENairaWallet, FromAccount: "a", ToAccount: "b", AmountKobo: 100000, Reference: "r1"}); err != nil { t.Fatal(err) }

	cs := corridors.NewService(cfx{}, cscr{})
	cs.OpenCorridor(corridors.Corridor{ID: "NGN-GHS", FromCurrency: "NGN", ToCurrency: "GHS", Active: true, DailyQuotaKobo: 10000000})
	if _, err := cs.Send(ctx, corridors.Transfer{CorridorID: "NGN-GHS", SenderName: "A", SenderCountry: "NG", ReceiverName: "B", ReceiverCountry: "GH", AmountKobo: 100000, Reference: "x"}); err != nil { t.Fatal(err) }
	if ns, _ := cs.NetCutoff("NGN-GHS"); ns.Entries != 1 { t.Fatal("netting failed") }

	reg := offline.NewRegistry()
	reg.GrantAllowance(offline.Allowance{DeviceID: "dev1", AccountID: "p", CapKobo: 100000, DeviceKey: []byte("key"), ExpiresAt: time.Now().Add(time.Hour)})
	rc := offline.Receipt{Nonce: "n1", DeviceID: "dev1", PayerAccount: "p", PayeeAccount: "q", AmountKobo: 5000, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	rc.Sign([]byte("key"))
	if _, err := reg.Settle(rc); err != nil { t.Fatal(err) }
	if _, err := reg.Settle(rc); err != offline.ErrReceiptReused { t.Fatal("double-spend not caught") }

	sp := softpos.NewService(attester{}, func(ctx context.Context, tx softpos.TapAuthorization) (string, error) { return "iso-auth", nil })
	sp.Enroll("phone1", "merch1")
	sk, err := sp.Attest(ctx, softpos.DeviceAttestation{DeviceID: "phone1", Nonce: "n", VerdictToken: "tk", IntegrityOK: true})
	if err != nil { t.Fatal(err) }
	if _, err := sp.AuthorizeTap(ctx, softpos.TapAuthorization{DeviceID: "phone1", SessionKeyID: sk.KeyID, AmountKobo: 3000000, Currency: "566"}, sk); err != nil { t.Fatal(err) }
	if _, err := sp.AuthorizeTap(ctx, softpos.TapAuthorization{DeviceID: "phone1", SessionKeyID: sk.KeyID, AmountKobo: 6000000, Currency: "566"}, sk); err == nil { t.Fatal("over-limit no-PIN allowed") }

	bp := bnpl.NewService(cscorer{}, nil, nil)
	plan, err := bp.Quote(ctx, "buyer1", "merch1", 5000000, 6)
	if err != nil { t.Fatal(err) }
	if len(plan.Installments) != 6 || plan.TotalRepay <= plan.Principal { t.Fatal("bad plan") }
	if _, err := bp.Quote(ctx, "buyer1", "merch1", 10000, 6); err != bnpl.ErrAmountTooLow { t.Fatal("min not enforced") }
}
