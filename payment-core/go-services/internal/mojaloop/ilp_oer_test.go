package mojaloop

import (
	"bytes"
	"testing"
	"time"
)

func TestOERRoundTrip(t *testing.T) {
	orig := &ILPPacket{
		PacketType:         ILPPacketTypePrepare,
		Amount:             123456789,
		Expiry:             time.Date(2026, 9, 25, 12, 34, 56, 789000000, time.UTC),
		ExecutionCondition: bytes.Repeat([]byte{0xAB}, 32),
		Destination:        "g.ng.nibss.044.1234567890",
		Data:               []byte(`{"payer":{"partyIdInfo":{"partyIdentifier":"08012345678"}}}`),
	}
	enc, err := orig.MarshalOER()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// canonical wire invariants
	if enc[0] != 12 {
		t.Fatalf("type byte = %d, want 12", enc[0])
	}
	// timestamp at offset 9, 19 bytes, GeneralizedTime (no '-' or ':')
	ts := string(enc[9:28])
	if ts != "20260925123456.789Z" {
		t.Fatalf("timestamp = %q, want canonical ILP format", ts)
	}
	dec, err := UnmarshalOER(enc)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if dec.Amount != orig.Amount || dec.Destination != orig.Destination ||
		!dec.Expiry.Equal(orig.Expiry) ||
		!bytes.Equal(dec.ExecutionCondition, orig.ExecutionCondition) ||
		!bytes.Equal(dec.Data, orig.Data) {
		t.Fatalf("round-trip mismatch: %+v", dec)
	}
}

func TestOERVarUInt(t *testing.T) {
	for _, n := range []uint64{0, 1, 127, 128, 255, 256, 65535, 65536, 1 << 32, 1 << 40} {
		enc := appendVarUInt(nil, n)
		v, consumed, err := readVarUInt(enc)
		if err != nil || v != n || consumed != len(enc) {
			t.Fatalf("VarUInt(%d) round-trip failed: v=%d consumed=%d err=%v", n, v, consumed, err)
		}
	}
}

func TestDecodePacketAnyMigratesLegacy(t *testing.T) {
	legacy := &ILPPacket{
		PacketType:         ILPPacketTypePrepare,
		Amount:             5000,
		Expiry:             time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		ExecutionCondition: bytes.Repeat([]byte{0x01}, 32),
		Destination:        "g.ng.mfb.011.9876543210",
		Data:               []byte("hello"),
	}
	dec, err := DecodePacketAny(legacy.ToBytes())
	if err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if dec.Amount != 5000 || dec.Destination != legacy.Destination {
		t.Fatalf("legacy round-trip mismatch: %+v", dec)
	}
	// canonical path through the same entry point
	enc, _ := legacy.MarshalOER()
	if IsLegacyEncoding(enc) {
		t.Fatal("canonical OER encoding misdetected as legacy")
	}
	dec2, err := DecodePacketAny(enc)
	if err != nil || dec2.Amount != 5000 {
		t.Fatalf("canonical decode: %v %+v", err, dec2)
	}
}

func TestOERRejectsBadCondition(t *testing.T) {
	p := &ILPPacket{
		PacketType:         ILPPacketTypePrepare,
		Expiry:             time.Now().UTC(),
		ExecutionCondition: []byte{0x01, 0x02}, // not 32 bytes
		Destination:        "g.ng.bank.058.1",
	}
	if _, err := p.MarshalOER(); err == nil {
		t.Fatal("expected error for short execution condition")
	}
}
