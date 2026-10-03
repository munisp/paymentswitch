package main

import (
	"bytes"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/skip2/go-qrcode"

	"github.com/payment-switch/go-services/internal/qr"
)

// dynamicQRTTL is the validity window for dynamic (single-use) EMVCo QRs.
const dynamicQRTTL = 15 * time.Minute

var (
	errUnknownKeyID = errors.New("unknown key id")
	errBadSignature = errors.New("invalid signature")
	errPayloadStale = errors.New("emvco payload expired")
)

// EMVCoQRService generates and verifies interoperable EMVCo MPM QR codes.
// Replaces the custom HMAC-JSON payload:
//   - any scheme scanner (NIBSS NQR, mVisa, Mastercard QR) can read these
//   - RSA-PSS signatures: verification key is public, merchant-side compromise
//     can no longer forge QRs (HMAC shared-secret weakness eliminated)
//   - integer kobo money, consumer-entered amount supported (tag 54 omitted)
//   - legacy HMAC payloads still decode via VerifyAny (migration window)
type EMVCoQRService struct {
	signKey    *rsa.PrivateKey
	verifyKeys map[string]*rsa.PublicKey // keyID → public key (rotation)
	activeKey  string
	legacy     *QRPaymentService // HMAC fallback during migration
}

func NewEMVCoQRService(signKey *rsa.PrivateKey, activeKeyID string,
	verifyKeys map[string]*rsa.PublicKey, legacy *QRPaymentService) *EMVCoQRService {
	return &EMVCoQRService{signKey: signKey, activeKey: activeKeyID,
		verifyKeys: verifyKeys, legacy: legacy}
}

// EMVCoQRRequest — amount 0 means consumer-entered (open amount).
type EMVCoQRRequest struct {
	MerchantAccount string `json:"merchant_account"` // NUBAN
	InstitutionCode string `json:"institution_code"`
	MerchantName    string `json:"merchant_name"`
	MerchantCity    string `json:"merchant_city"`
	MCC             string `json:"mcc"`
	AmountKobo      int64  `json:"amount_kobo"` // 0 = consumer enters
	Reference       string `json:"reference"`
	Dynamic         bool   `json:"dynamic"` // 12=dynamic single-use, 11=static
}

type EMVCoQRResponse struct {
	QRCodeID    string `json:"qr_code_id"`
	EMVPayload  string `json:"emv_payload"`
	Signature   string `json:"signature"`
	KeyID       string `json:"key_id"`
	QRCodeImage string `json:"qr_code_image"`
	ExpiresAt   string `json:"expires_at,omitempty"`
}

func (s *EMVCoQRService) Generate(w http.ResponseWriter, r *http.Request) {
	var req EMVCoQRRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if req.MerchantName == "" || req.MerchantAccount == "" {
		http.Error(w, "merchant_name and merchant_account required", http.StatusBadRequest)
		return
	}
	poi := "11"
	if req.Dynamic {
		poi = "12"
	}
	qp := qr.QRPayload{
		PointOfInitiation: poi,
		MerchantAccounts: []qr.MerchantAccountInfo{{
			Tag:  26,
			GUID: qr.NQRGUID,
			Values: map[string]string{
				qr.NQRSubTagAcctNo:   req.MerchantAccount,
				qr.NQRSubTagInstCode: req.InstitutionCode,
			},
		}},
		MCC:           req.MCC,
		Currency:      qr.CurrencyNGN,
		AmountKobo:    req.AmountKobo,
		Country:       qr.CountryNG,
		MerchantName:  req.MerchantName,
		MerchantCity:  req.MerchantCity,
		ReferenceLabel: req.Reference,
	}
	var expiresAt string
	if req.Dynamic {
		// expiry is embedded in the SIGNED payload metadata so it cannot be
		// stripped or extended without invalidating the RSA signature
		expiresAt = time.Now().Add(dynamicQRTTL).UTC().Format(time.RFC3339)
		qp.ExpiresAt = expiresAt
	}
	payload, err := qr.EncodeMPM(qp)
	if err != nil {
		http.Error(w, "encode: "+err.Error(), http.StatusBadRequest)
		return
	}
	sig, err := qr.SignPayload(s.signKey, payload)
	if err != nil {
		http.Error(w, "sign: "+err.Error(), http.StatusInternalServerError)
		return
	}
	png, err := qrcode.Encode(payload, qrcode.Medium, 512)
	if err != nil {
		http.Error(w, "qr image: "+err.Error(), http.StatusInternalServerError)
		return
	}
	resp := EMVCoQRResponse{
		QRCodeID:    uuid.NewString(),
		EMVPayload:  payload,
		Signature:   sig,
		KeyID:       s.activeKey,
		QRCodeImage: base64.StdEncoding.EncodeToString(png),
		ExpiresAt:   expiresAt,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// emvcoVerifyRequest carries an EMVCo payload + its RSA signature for
// verification. Used by both Verify (whole request body) and VerifyAny
// (fields lifted from the dual-stack envelope).
type emvcoVerifyRequest struct {
	EMVPayload string `json:"emv_payload"`
	Signature  string `json:"signature"`
	KeyID      string `json:"key_id"`
	RequireOpenAmount bool `json:"require_open_amount"`
}

// VerifyBytes decodes an EMVCo payload, checks CRC + RSA signature, enforces
// consumer-entered amount when required, and rejects payloads whose signed
// expiry metadata has passed. The error maps to an HTTP status via
// verifyStatus.
func (s *EMVCoQRService) VerifyBytes(req emvcoVerifyRequest) (*qr.QRPayload, error) {
	p, err := qr.DecodeMPM(req.EMVPayload, req.RequireOpenAmount)
	if err != nil {
		return nil, err
	}
	pub, ok := s.verifyKeys[req.KeyID]
	if !ok {
		return nil, errUnknownKeyID
	}
	if !qr.VerifyPayload(pub, req.EMVPayload, req.Signature) {
		return nil, errBadSignature
	}
	// enforce the signed 15-min expiry (dynamic QRs)
	if p.ExpiresAt != "" {
		exp, err := time.Parse(time.RFC3339, p.ExpiresAt)
		if err != nil || time.Now().After(exp) {
			return nil, errPayloadStale
		}
	}
	return p, nil
}

// verifyStatus maps VerifyBytes errors to HTTP status codes.
func verifyStatus(err error) int {
	switch {
	case errors.Is(err, errUnknownKeyID), errors.Is(err, errBadSignature):
		return http.StatusUnauthorized
	case errors.Is(err, errPayloadStale):
		return http.StatusGone
	default:
		return http.StatusBadRequest
	}
}

// Verify is the thin HTTP wrapper around VerifyBytes.
func (s *EMVCoQRService) Verify(w http.ResponseWriter, r *http.Request) {
	var req emvcoVerifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	p, err := s.VerifyBytes(req)
	if err != nil {
		http.Error(w, err.Error(), verifyStatus(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(p)
}

// VerifyAny accepts either the new EMVCo payload or a legacy HMAC-JSON QR
// (migration window). EMVCo payloads start with "000202"; legacy are JSON.
// The body is read exactly once — the EMVCo branch verifies the bytes from
// this envelope (data = EMV payload, signature/key_id alongside), no second
// decode of the (already consumed) request body.
func (s *EMVCoQRService) VerifyAny(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var raw struct {
		Data       string `json:"data"`
		Signature  string `json:"signature"`
		KeyID      string `json:"key_id"`
		RequireOpenAmount bool `json:"require_open_amount"`
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&raw); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if len(raw.Data) >= 6 && raw.Data[:6] == "000202" {
		p, err := s.VerifyBytes(emvcoVerifyRequest{
			EMVPayload: raw.Data, Signature: raw.Signature,
			KeyID: raw.KeyID, RequireOpenAmount: raw.RequireOpenAmount,
		})
		if err != nil {
			http.Error(w, err.Error(), verifyStatus(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(p)
		return
	}
	// legacy HMAC path via the old service's signature check
	var legacy qrDataAlias
	if err := json.Unmarshal([]byte(raw.Data), &legacy); err != nil {
		http.Error(w, "unrecognized QR format", http.StatusBadRequest)
		return
	}
	if s.legacy == nil || !s.legacy.verifyQRSignature(legacy.QRPaymentData) {
		http.Error(w, "invalid legacy signature", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(legacy)
}

type qrDataAlias struct{ QRPaymentData }

// RegisterEMVCoRoutes wires the EMVCo endpoints alongside the legacy ones.
func (s *EMVCoQRService) RegisterEMVCoRoutes(r *mux.Router) {
	r.HandleFunc("/v1/qr/emvco/generate", s.Generate).Methods("POST")
	r.HandleFunc("/v1/qr/emvco/verify", s.Verify).Methods("POST")
	r.HandleFunc("/v1/qr/verify", s.VerifyAny).Methods("POST") // dual-stack
}

// ensure strconv import used (kobo parsing helper for future schemes)
var _ = strconv.Itoa
