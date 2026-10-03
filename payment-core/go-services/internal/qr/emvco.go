// Package qr implements EMVCo Merchant-Presented Mode (MPM) QR generation and
// parsing — the interoperable standard that NIBSS NQR, Visa mVisa, and
// Mastercard QR all build on. Replaces the custom HMAC-JSON payload, which no
// other scheme could scan.
//
// EMVCo MPM is a TLV format: two-digit tag, two-digit length, value. The root
// template holds the merchant account information (tags 26–51), MCC (52),
// currency (53), amount (54, optional for consumer-entered), country (58),
// merchant name (59), and CRC16 (63) — computed over the whole payload
// including the CRC tag header "6304", per the spec.
//
// Interop notes:
//   - Tag 00 must be "02" (EMVCo payload format indicator).
//   - Amount (tag 54) is OMITTED for open/consumer-entered amounts — this
//     closes the amount-swap attack the old hardcoded-float payload had.
//   - Money is integer minor units (kobo), never float.
//   - CRC16-CCITT (0xFFFF, polynomial 0x1021) per EMVCo spec.
package qr

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// EMVCo tag constants
const (
	TagPayloadFormat   = "00"
	TagPointOfInit     = "01" // 11=static, 12=dynamic
	TagMerchantAcctMin = 26   // 26..51 merchant account information templates
	TagMerchantAcctMax = 51
	TagMCC             = "52"
	TagCurrency        = "53"
	TagAmount          = "54"
	TagCountry         = "58"
	TagMerchantName    = "59"
	TagMerchantCity    = "60"
	TagAdditionalData  = "62"
	TagCRC             = "63"

	CurrencyNGN = "566" // ISO-4217 numeric
	CountryNG   = "NG"
)

// NQR (NIBSS QR) scheme-specific sub-tags inside a merchant account template
const (
	NQRSubTagGUID     = "00" // scheme identifier — "NG.NIBSS.NQR"
	NQRSubTagAcctNo   = "01"
	NQRSubTagInstCode = "02"
	NQRGUID           = "NG.NIBSS.NQR"
)

var (
	ErrBadCRC        = errors.New("qr: CRC16 mismatch — payload corrupted or tampered")
	ErrBadFormat     = errors.New("qr: not an EMVCo MPM payload")
	ErrMissingField  = errors.New("qr: mandatory EMVCo field missing")
	ErrAmountPresent = errors.New("qr: amount must be consumer-entered (tag 54 must be absent)")
)

// MerchantAccountInfo is the scheme-specific account template (tags 26–51).
type MerchantAccountInfo struct {
	Tag    int               // 26..51
	GUID   string            // sub-tag 00, e.g. NG.NIBSS.NQR
	Values map[string]string // remaining sub-tags
}

// QRPayload is the decoded EMVCo MPM content.
type QRPayload struct {
	PointOfInitiation string // "11" static / "12" dynamic
	MerchantAccounts  []MerchantAccountInfo
	MCC               string
	Currency          string // ISO-4217 numeric
	AmountKobo        int64  // 0 = consumer-entered
	Country           string
	MerchantName      string
	MerchantCity      string
	ReferenceLabel    string // additional data tag 62 sub-tag 05
	ExpiresAt         string // additional data tag 62 sub-tag 07, RFC3339 (signed expiry metadata)
}

// ── TLV primitives ─────────────────────────────────────────────

func tlv(tag, value string) string {
	return fmt.Sprintf("%s%02d%s", tag, len(value), value)
}

func crc16(payload string) string {
	var crc uint16 = 0xFFFF
	for _, b := range []byte(payload) {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return fmt.Sprintf("%04X", crc&0xFFFF)
}

// ── Encode ─────────────────────────────────────────────────────

// EncodeMPM builds a spec-compliant EMVCo MPM QR payload.
// amountKobo == 0 produces an open-amount QR (consumer enters the amount) —
// the recommended mode, closing the amount-swap attack.
func EncodeMPM(p QRPayload) (string, error) {
	if p.MerchantName == "" || p.Currency == "" || p.Country == "" {
		return "", ErrMissingField
	}
	if len(p.MerchantAccounts) == 0 {
		return "", fmt.Errorf("%w: at least one merchant account template", ErrMissingField)
	}

	var b strings.Builder
	b.WriteString(tlv(TagPayloadFormat, "02"))
	poi := p.PointOfInitiation
	if poi == "" {
		poi = "11"
	}
	b.WriteString(tlv(TagPointOfInit, poi))

	for _, acct := range p.MerchantAccounts {
		if acct.Tag < TagMerchantAcctMin || acct.Tag > TagMerchantAcctMax {
			return "", fmt.Errorf("merchant account tag %d out of range 26-51", acct.Tag)
		}
		var sub strings.Builder
		sub.WriteString(tlv(NQRSubTagGUID, acct.GUID))
		// deterministic sub-tag order
		for k := "01"; ; {
			if v, ok := acct.Values[k]; ok {
				sub.WriteString(tlv(k, v))
			}
			if k == "99" {
				break
			}
			n, _ := strconv.Atoi(k)
			k = fmt.Sprintf("%02d", n+1)
		}
		b.WriteString(tlv(fmt.Sprintf("%02d", acct.Tag), sub.String()))
	}

	if p.MCC != "" {
		b.WriteString(tlv(TagMCC, p.MCC))
	}
	b.WriteString(tlv(TagCurrency, p.Currency))
	if p.AmountKobo > 0 {
		// minor units → decimal string with 2 places (NGN exponent 2)
		b.WriteString(tlv(TagAmount, fmt.Sprintf("%d.%02d", p.AmountKobo/100, p.AmountKobo%100)))
	}
	b.WriteString(tlv(TagCountry, p.Country))
	b.WriteString(tlv(TagMerchantName, p.MerchantName))
	if p.MerchantCity != "" {
		b.WriteString(tlv(TagMerchantCity, p.MerchantCity))
	}
	var ad strings.Builder
	if p.ReferenceLabel != "" {
		ad.WriteString(tlv("05", p.ReferenceLabel))
	}
	if p.ExpiresAt != "" {
		ad.WriteString(tlv("07", p.ExpiresAt))
	}
	if ad.Len() > 0 {
		b.WriteString(tlv(TagAdditionalData, ad.String()))
	}

	// CRC over everything including the "6304" tag header
	b.WriteString(TagCRC + "04")
	b.WriteString(crc16(b.String()))
	return b.String(), nil
}

// ── Decode ─────────────────────────────────────────────────────

func parseTLV(s string) (map[string]string, error) {
	out := make(map[string]string)
	i := 0
	for i+4 <= len(s) {
		tag := s[i : i+2]
		n, err := strconv.Atoi(s[i+2 : i+4])
		if err != nil || i+4+n > len(s) {
			return nil, fmt.Errorf("%w: malformed TLV at offset %d", ErrBadFormat, i)
		}
		out[tag] = s[i+4 : i+4+n]
		i += 4 + n
	}
	if i != len(s) {
		return nil, fmt.Errorf("%w: trailing %d bytes", ErrBadFormat, len(s)-i)
	}
	return out, nil
}

// DecodeMPM parses and integrity-checks an EMVCo MPM payload.
// requireConsumerAmount=true rejects any payload with an embedded amount.
func DecodeMPM(payload string, requireConsumerAmount bool) (*QRPayload, error) {
	if len(payload) < 8 {
		return nil, ErrBadFormat
	}
	// CRC check: last 4 chars are the CRC; it covers everything before them
	body, wantCRC := payload[:len(payload)-4], payload[len(payload)-4:]
	if !strings.HasSuffix(body, TagCRC+"04") {
		return nil, fmt.Errorf("%w: no CRC tag", ErrBadFormat)
	}
	if crc16(body) != wantCRC {
		return nil, ErrBadCRC
	}

	fields, err := parseTLV(body[:len(body)-4]) // strip "6304"
	if err != nil {
		return nil, err
	}
	if fields[TagPayloadFormat] != "02" {
		return nil, fmt.Errorf("%w: payload format %q", ErrBadFormat, fields[TagPayloadFormat])
	}

	p := &QRPayload{
		PointOfInitiation: fields[TagPointOfInit],
		MCC:               fields[TagMCC],
		Currency:          fields[TagCurrency],
		Country:           fields[TagCountry],
		MerchantName:      fields[TagMerchantName],
		MerchantCity:      fields[TagMerchantCity],
	}
	if p.MerchantName == "" || p.Currency == "" || p.Country == "" {
		return nil, ErrMissingField
	}

	// amount (tag 54) — minor units, integer math
	if amt, ok := fields[TagAmount]; ok {
		if requireConsumerAmount {
			return nil, ErrAmountPresent
		}
		parts := strings.SplitN(amt, ".", 2)
		whole, _ := strconv.ParseInt(parts[0], 10, 64)
		frac := int64(0)
		if len(parts) == 2 {
			fracStr := (parts[1] + "00")[:2]
			frac, _ = strconv.ParseInt(fracStr, 10, 64)
		}
		p.AmountKobo = whole*100 + frac
	}

	// merchant account templates 26..51
	for tag := TagMerchantAcctMin; tag <= TagMerchantAcctMax; tag++ {
		ts := fmt.Sprintf("%02d", tag)
		raw, ok := fields[ts]
		if !ok {
			continue
		}
		sub, err := parseTLV(raw)
		if err != nil {
			return nil, fmt.Errorf("merchant account %d: %w", tag, err)
		}
		guid := sub[NQRSubTagGUID]
		delete(sub, NQRSubTagGUID)
		p.MerchantAccounts = append(p.MerchantAccounts, MerchantAccountInfo{
			Tag: tag, GUID: guid, Values: sub,
		})
	}
	if len(p.MerchantAccounts) == 0 {
		return nil, fmt.Errorf("%w: no merchant account template", ErrMissingField)
	}

	// reference label + signed expiry metadata
	if ad, ok := fields[TagAdditionalData]; ok {
		if sub, err := parseTLV(ad); err == nil {
			p.ReferenceLabel = sub["05"]
			p.ExpiresAt = sub["07"]
		}
	}
	return p, nil
}

// ── RSA signing (asymmetric — replaces the shared-secret HMAC) ──
// The merchant/platform signs the EMVCo payload; verifiers need only the
// public key, so a merchant-side compromise can no longer forge QRs.

// SignPayload returns base64 RSA-PSS(SHA-256) over the EMVCo payload bytes.
func SignPayload(privateKey *rsa.PrivateKey, emvPayload string) (string, error) {
	h := sha256.Sum256([]byte(emvPayload))
	sig, err := rsa.SignPSS(rand.Reader, privateKey, crypto.SHA256, h[:], nil)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyPayload checks an RSA-PSS signature over the EMVCo payload.
func VerifyPayload(publicKey *rsa.PublicKey, emvPayload, sigB64 string) bool {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	h := sha256.Sum256([]byte(emvPayload))
	return rsa.VerifyPSS(publicKey, crypto.SHA256, h[:], sig, nil) == nil
}
