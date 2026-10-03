package qr

import (
	"testing"
	"time"
)

func TestExpiryMetadataRoundTrip(t *testing.T) {
	p := samplePayload()
	p.ReferenceLabel = "INV-42"
	p.ExpiresAt = time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339)
	payload, err := EncodeMPM(p)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	dec, err := DecodeMPM(payload, false)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.ReferenceLabel != "INV-42" {
		t.Errorf("reference label lost: %q", dec.ReferenceLabel)
	}
	if dec.ExpiresAt != p.ExpiresAt {
		t.Errorf("expiry metadata lost: got %q want %q", dec.ExpiresAt, p.ExpiresAt)
	}
}

func TestReferenceOnlyStillWorks(t *testing.T) {
	p := samplePayload()
	p.ReferenceLabel = "INV-1"
	payload, err := EncodeMPM(p)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	dec, err := DecodeMPM(payload, false)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.ExpiresAt != "" {
		t.Errorf("unexpected expiry %q", dec.ExpiresAt)
	}
}
