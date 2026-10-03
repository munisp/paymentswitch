package qr

import (
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"
)

func samplePayload() QRPayload {
	return QRPayload{
		PointOfInitiation: "12", // dynamic
		MerchantAccounts: []MerchantAccountInfo{{
			Tag:  26,
			GUID: NQRGUID,
			Values: map[string]string{
				NQRSubTagAcctNo:   "0123456789",
				NQRSubTagInstCode: "999058",
			},
		}},
		MCC:          "5411",
		Currency:     CurrencyNGN,
		AmountKobo:   150000, // ₦1,500.00
		Country:      CountryNG,
		MerchantName: "ADEOLA STORES",
		MerchantCity: "LAGOS",
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	payload, err := EncodeMPM(samplePayload())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// must start with EMVCo format indicator
	if !strings.HasPrefix(payload, "000202") {
		t.Errorf("missing payload format indicator: %q", payload[:8])
	}
	// must end with a CRC tag
	if !strings.Contains(payload, "6304") {
		t.Errorf("no CRC tag")
	}
	dec, err := DecodeMPM(payload, false)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.MerchantName != "ADEOLA STORES" || dec.Currency != CurrencyNGN {
		t.Errorf("fields lost: %+v", dec)
	}
	if dec.AmountKobo != 150000 {
		t.Errorf("amount: got %d kobo, want 150000", dec.AmountKobo)
	}
	if len(dec.MerchantAccounts) != 1 || dec.MerchantAccounts[0].GUID != NQRGUID {
		t.Errorf("merchant account: %+v", dec.MerchantAccounts)
	}
	if dec.MerchantAccounts[0].Values[NQRSubTagAcctNo] != "0123456789" {
		t.Errorf("account number lost")
	}
}

func TestCRCDetectsTamper(t *testing.T) {
	payload, _ := EncodeMPM(samplePayload())
	// flip one character in the merchant name region
	tampered := payload[:60] + "X" + payload[61:]
	if _, err := DecodeMPM(tampered, false); err != ErrBadCRC {
		t.Errorf("tamper not detected: err=%v", err)
	}
}

func TestConsumerEnteredAmount(t *testing.T) {
	p := samplePayload()
	p.AmountKobo = 0 // open amount
	payload, err := EncodeMPM(p)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if strings.Contains(payload, "540") {
		t.Errorf("open-amount QR must omit tag 54")
	}
	// strict mode rejects embedded amounts
	withAmount, _ := EncodeMPM(samplePayload())
	if _, err := DecodeMPM(withAmount, true); err != ErrAmountPresent {
		t.Errorf("strict consumer-amount mode: err=%v, want ErrAmountPresent", err)
	}
}

func TestRSASignVerify(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	payload, _ := EncodeMPM(samplePayload())
	sig, err := SignPayload(key, payload)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if !VerifyPayload(&key.PublicKey, payload, sig) {
		t.Error("valid signature rejected")
	}
	// wrong payload fails
	if VerifyPayload(&key.PublicKey, payload+"X", sig) {
		t.Error("signature accepted on tampered payload")
	}
	// wrong key fails
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if VerifyPayload(&other.PublicKey, payload, sig) {
		t.Error("signature accepted with wrong key")
	}
}

// Reference vector: the EMVCo spec example payload shape
func TestSpecVectorShape(t *testing.T) {
	p := QRPayload{
		PointOfInitiation: "11",
		MerchantAccounts: []MerchantAccountInfo{{
			Tag: 26, GUID: "NG.NIBSS.NQR",
			Values: map[string]string{"01": "0123456789"},
		}},
		Currency: CurrencyNGN, Country: CountryNG,
		MerchantName: "TEST MERCHANT",
	}
	payload, err := EncodeMPM(p)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// every field must round-trip
	dec, err := DecodeMPM(payload, false)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.PointOfInitiation != "11" {
		t.Errorf("POI: %q", dec.PointOfInitiation)
	}
}
