package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/payment-switch/go-services/internal/qr"
)

func testService(t *testing.T) (*EMVCoQRService, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewEMVCoQRService(key, "k1",
		map[string]*rsa.PublicKey{"k1": &key.PublicKey},
		NewQRPaymentService("legacy-secret"))
	return svc, key
}

// signedPayload builds a signed EMVCo payload, optionally expired.
func signedPayload(t *testing.T, key *rsa.PrivateKey, expiresAt string) (payload, sig string) {
	t.Helper()
	p := qr.QRPayload{
		PointOfInitiation: "12",
		MerchantAccounts: []qr.MerchantAccountInfo{{
			Tag: 26, GUID: qr.NQRGUID,
			Values: map[string]string{
				qr.NQRSubTagAcctNo:   "0123456789",
				qr.NQRSubTagInstCode: "999058",
			},
		}},
		MCC: "5411", Currency: qr.CurrencyNGN, AmountKobo: 150000,
		Country: qr.CountryNG, MerchantName: "ADEOLA STORES",
		ExpiresAt: expiresAt,
	}
	payload, err := qr.EncodeMPM(p)
	if err != nil {
		t.Fatal(err)
	}
	sig, err = qr.SignPayload(key, payload)
	if err != nil {
		t.Fatal(err)
	}
	return payload, sig
}

func TestVerifyBytesValidAndExpiry(t *testing.T) {
	svc, key := testService(t)

	fresh := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	payload, sig := signedPayload(t, key, fresh)
	if _, err := svc.VerifyBytes(emvcoVerifyRequest{
		EMVPayload: payload, Signature: sig, KeyID: "k1",
	}); err != nil {
		t.Fatalf("fresh payload rejected: %v", err)
	}

	stale := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	payload, sig = signedPayload(t, key, stale)
	if _, err := svc.VerifyBytes(emvcoVerifyRequest{
		EMVPayload: payload, Signature: sig, KeyID: "k1",
	}); err != errPayloadStale {
		t.Fatalf("expired payload: want errPayloadStale, got %v", err)
	}
}

// VerifyAny previously decoded the body and then called Verify, which decoded
// it a second time — always failing. This test exercises the fixed EMVCo path
// through the dual-stack endpoint.
func TestVerifyAnyEMVCoPathSingleRead(t *testing.T) {
	svc, key := testService(t)
	payload, sig := signedPayload(t, key, time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339))

	body, _ := json.Marshal(map[string]any{
		"data": payload, "signature": sig, "key_id": "k1",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/qr/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	svc.VerifyAny(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var decoded qr.QRPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("response not a decoded payload: %v", err)
	}
	if decoded.MerchantName != "ADEOLA STORES" {
		t.Fatalf("wrong payload: %+v", decoded)
	}
}

func TestVerifyAnyLegacyPathUnchanged(t *testing.T) {
	svc, _ := testService(t)
	legacy := QRPaymentData{
		Version: "1.0", QRCodeID: "q1", MerchantID: "m1",
		MerchantName: "M", Amount: 12.5, Currency: "NGN",
		Timestamp: time.Now().UTC().Truncate(time.Second), ExpiresAt: time.Now().Add(time.Hour),
	}
	legacy.Signature = svc.legacy.signQRData(legacy)
	raw, _ := json.Marshal(legacy)
	body, _ := json.Marshal(map[string]string{"data": string(raw)})
	req := httptest.NewRequest(http.MethodPost, "/v1/qr/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	svc.VerifyAny(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy path status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestVerifyAnyExpiredReturns410(t *testing.T) {
	svc, key := testService(t)
	payload, sig := signedPayload(t, key, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339))
	body, _ := json.Marshal(map[string]string{
		"data": payload, "signature": sig, "key_id": "k1",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/qr/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	svc.VerifyAny(rec, req)
	if rec.Code != http.StatusGone {
		t.Fatalf("expired: status %d, want 410", rec.Code)
	}
}
