package iso8583

import (
	"strings"
	"testing"
)

func buildRequest(t *testing.T) *Message {
	t.Helper()
	return &Message{
		MTI: MTIFinancialRequest,
		Fields: map[int]string{
			DE2PAN:            "5399410123456789",
			DE3ProcessingCode: "000000",       // purchase
			DE4Amount:         "000000150000", // ₦1,500.00 in kobo
			DE7TransmissionDT: "0925080300",
			DE11STAN:          "123456",
			DE12LocalTime:     "080300",
			DE13LocalDate:     "0925",
			DE22POSEntryMode:  "051", // chip
			DE24NII:           "001",
			DE32AcquirerID:    "999058",
			DE37RRN:           "526812345678",
			DE41TerminalID:    "2NGP0001",
			DE42MerchantID:    "NG0000000001234", // exactly 15 chars (fixed DE42)
			DE49Currency:      "566",
		},
	}
}

func TestPackUnpackRoundTrip(t *testing.T) {
	req := buildRequest(t)
	packed, err := req.Pack()
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	back, err := Unpack(packed)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if back.MTI != MTIFinancialRequest {
		t.Errorf("MTI: %q", back.MTI)
	}
	for _, de := range []int{DE2PAN, DE11STAN, DE37RRN, DE41TerminalID, DE4Amount} {
		if back.Fields[de] != req.Fields[de] {
			t.Errorf("DE%d: got %q want %q", de, back.Fields[de], req.Fields[de])
		}
	}
}

func TestFrameRoundTrip(t *testing.T) {
	req := buildRequest(t)
	packed, _ := req.Pack()
	framed := WriteFrame(packed)
	body, err := ReadFrame(framed)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if len(body) != len(packed) {
		t.Errorf("frame body: %d bytes, want %d", len(body), len(packed))
	}
	// truncated frame must fail
	if _, err := ReadFrame(framed[:len(framed)-5]); err == nil {
		t.Error("truncated frame accepted")
	}
}

func TestToCanonicalMasksPAN(t *testing.T) {
	req := buildRequest(t)
	c, err := req.ToCanonical()
	if err != nil {
		t.Fatalf("canonical: %v", err)
	}
	if strings.Contains(c.PANMasked, "012345") && strings.Contains(c.PANMasked, "123456789") {
		t.Errorf("PAN not masked: %s", c.PANMasked)
	}
	if c.PANMasked != "539941******6789" {
		t.Errorf("mask: %q", c.PANMasked)
	}
	if c.AmountKobo != 150000 {
		t.Errorf("amount: %d", c.AmountKobo)
	}
	if c.RRN != "526812345678" || c.STAN != "123456" {
		t.Errorf("reconciliation keys lost: RRN=%s STAN=%s", c.RRN, c.STAN)
	}
	if c.Currency != "566" || c.POSEntryMode != "051" {
		t.Errorf("currency/entry-mode: %s %s", c.Currency, c.POSEntryMode)
	}
}

func TestBuildResponseEchoesReconKeys(t *testing.T) {
	req := buildRequest(t)
	resp, err := req.BuildResponse(RCApproved, "A1B2C3")
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	if resp.MTI != MTIFinancialResponse {
		t.Errorf("response MTI: %q", resp.MTI)
	}
	for _, de := range []int{DE11STAN, DE37RRN, DE41TerminalID, DE42MerchantID} {
		if resp.Fields[de] != req.Fields[de] {
			t.Errorf("DE%d not echoed", de)
		}
	}
	if resp.Fields[DE39ResponseCode] != RCApproved {
		t.Errorf("response code: %q", resp.Fields[DE39ResponseCode])
	}
	// response must itself round-trip
	packed, _ := resp.Pack()
	if _, err := Unpack(packed); err != nil {
		t.Errorf("response doesn't re-parse: %v", err)
	}
}

func TestReversalDetection(t *testing.T) {
	r := &Message{MTI: MTIReversalRequest, Fields: map[int]string{}}
	if !r.IsReversal() {
		t.Error("0400 not detected as reversal")
	}
	if buildRequest(t).IsReversal() {
		t.Error("0200 wrongly flagged as reversal")
	}
}

func TestUnknownDEFails(t *testing.T) {
	req := buildRequest(t)
	req.Fields[99] = "x" // unknown field
	packed, err := req.Pack()
	if err == nil {
		if _, err := Unpack(packed); err == nil {
			t.Error("unknown DE accepted")
		}
	}
}
