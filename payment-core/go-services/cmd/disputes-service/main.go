// Package main provides the entry point for the Disputes & Escrow service.
//
// This service wires the previously-orphaned internal/disputes package
// (DisputeService + EscrowLedger with persistence) into a served HTTP path.
// Prior to this binary, the escrow ledger and dispute workflow existed only
// as library code unreachable from any running service.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/payment-switch/go-services/internal/disputes"
)

var (
	disputeSvc *disputes.DisputeService
	escrow     *disputes.EscrowLedger
)

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// ── Disputes ────────────────────────────────────────────────

func handleCreateDispute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type          string  `json:"type"`
		TransactionID string  `json:"transaction_id"`
		MerchantID    string  `json:"merchant_id"`
		CustomerID    string  `json:"customer_id"`
		Amount        float64 `json:"amount"`
		Currency      string  `json:"currency"`
		Reason        string  `json:"reason"`
		Description   string  `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.TransactionID == "" || body.Amount <= 0 {
		writeErr(w, http.StatusBadRequest, "transaction_id and positive amount are required")
		return
	}
	d := disputeSvc.CreateDispute(struct {
		Type          disputes.DisputeType
		TransactionID string
		CustomerID    string
		MerchantID    string
		Amount        float64
		Currency      string
		Reason        disputes.DisputeReason
		Description   string
		Priority      disputes.DisputePriority
		Metadata      map[string]interface{}
	}{
		Type:          disputes.DisputeType(body.Type),
		TransactionID: body.TransactionID,
		CustomerID:    body.CustomerID,
		MerchantID:    body.MerchantID,
		Amount:        body.Amount,
		Currency:      body.Currency,
		Reason:        disputes.DisputeReason(body.Reason),
		Description:   body.Description,
	})
	writeJSON(w, http.StatusCreated, d)
}

func handleGetDispute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d := disputeSvc.GetDispute(id)
	if d == nil {
		writeErr(w, http.StatusNotFound, "dispute not found")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func handleResolveDispute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Type                string  `json:"type"`
		Amount              float64 `json:"amount"`
		Description         string  `json:"description"`
		ResolvedBy          string  `json:"resolved_by"`
		RefundTransactionID string  `json:"refund_transaction_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	d, err := disputeSvc.ResolveDispute(id, struct {
		Type                disputes.ResolutionType
		Amount              float64
		Description         string
		ResolvedBy          string
		RefundTransactionID string
	}{disputes.ResolutionType(body.Type), body.Amount, body.Description, body.ResolvedBy, body.RefundTransactionID})
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// ── Escrow ──────────────────────────────────────────────────

func handleEscrowHold(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisputeID     string `json:"dispute_id"`
		TransactionID string `json:"transaction_id"`
		MerchantID    string `json:"merchant_id"`
		AmountNGN     uint64 `json:"amount_ngn"`
		Reason        string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	entry, err := escrow.HoldFunds(body.DisputeID, body.TransactionID, body.MerchantID, body.AmountNGN, body.Reason)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

func handleEscrowRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisputeID     string `json:"dispute_id"`
		MerchantID    string `json:"merchant_id"`
		SettlementRef string `json:"settlement_ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	entry, err := escrow.ReleaseFunds(body.DisputeID, body.MerchantID, body.SettlementRef)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func handleEscrowRefund(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisputeID  string `json:"dispute_id"`
		MerchantID string `json:"merchant_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	entry, err := escrow.RefundFunds(body.DisputeID, body.MerchantID)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func handleEscrowBalance(w http.ResponseWriter, r *http.Request) {
	merchantID := r.PathValue("merchant_id")
	if merchantID == "" {
		writeErr(w, http.StatusBadRequest, "merchant_id required")
		return
	}
	writeJSON(w, http.StatusOK, escrow.GetBalance(merchantID))
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "disputes-service"})
}

func main() {
	disputeSvc = disputes.NewDisputeService(nil) // nil → default SLA config
	escrow = disputes.NewEscrowLedger()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /ready", handleHealth)
	mux.HandleFunc("POST /v1/disputes", handleCreateDispute)
	mux.HandleFunc("GET /v1/disputes/{id}", handleGetDispute)
	mux.HandleFunc("POST /v1/disputes/{id}/resolve", handleResolveDispute)
	mux.HandleFunc("POST /v1/escrow/hold", handleEscrowHold)
	mux.HandleFunc("POST /v1/escrow/release", handleEscrowRelease)
	mux.HandleFunc("POST /v1/escrow/refund", handleEscrowRefund)
	mux.HandleFunc("GET /v1/escrow/balance/{merchant_id}", handleEscrowBalance)

	addr := ":" + getEnv("PORT", "8091")
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
		ReadHeaderTimeout: 2 * time.Second,
	}
	log.Printf("disputes-service listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !strings.Contains(err.Error(), "Server closed") {
		log.Fatalf("disputes-service: %v", err)
	}
}
