// Package main — settlement_engine_http.go wires the previously library-only
// Go settlement engine and reconciliation engine into the running service.
//
// Before this file existed, internal/settlement and internal/reconciliation
// were instantiated only by tests; the live settlement surface was the
// TypeScript read-model router. Here both engines run in-process, Postgres
// write-through persisted (AttachDB + hydrate-on-boot), with the settlement
// window scheduler started and stopped with the service.
//
// Fail-closed policy: the engines are mounted only when DATABASE_URL is set
// and AttachDB succeeds — no in-memory settlement state for a payment switch.
package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/payment-switch/go-services/internal/reconciliation"
	"github.com/payment-switch/go-services/internal/settlement"
)

// SettlementEngineHost bundles the two engines and their scheduler.
type SettlementEngineHost struct {
	engine    *settlement.SettlementEngine
	scheduler *settlement.SettlementScheduler
	recon     *reconciliation.ReconciliationService
}

// NewSettlementEngineHost creates both engines, attaches Postgres
// (write-through + hydration), and starts the window scheduler. It returns an
// error when persistence cannot be established — callers must not mount the
// routes in that case (fail closed, never run settlement from memory only).
func NewSettlementEngineHost(db *sql.DB) (*SettlementEngineHost, error) {
	engine := settlement.NewSettlementEngine()
	if err := engine.AttachDB(db); err != nil {
		return nil, err
	}
	recon := reconciliation.NewReconciliationService(nil)
	if err := recon.GetExceptionQueue().AttachDB(db); err != nil {
		return nil, err
	}
	scheduler := settlement.NewSettlementScheduler(engine)
	scheduler.Start()
	return &SettlementEngineHost{engine: engine, scheduler: scheduler, recon: recon}, nil
}

// Stop halts the settlement window scheduler (called on graceful shutdown).
func (h *SettlementEngineHost) Stop() { h.scheduler.Stop() }

// RegisterRoutes mounts the engine API. All routes are role-gated by the
// caller via requireLedgerRoles.
func (h *SettlementEngineHost) RegisterRoutes(mux *http.ServeMux, gate func(http.HandlerFunc, ...string) http.HandlerFunc, operators, regulators []string) {
	// --- settlement engine ---
	mux.HandleFunc("/api/v1/settlement-engine/transfers", gate(h.handleSubmitTransfer, operators...))
	mux.HandleFunc("/api/v1/settlement-engine/batches", gate(h.handleListBatches, operators...))
	mux.HandleFunc("/api/v1/settlement-engine/batches/", gate(h.handleBatchAction, regulators...))
	mux.HandleFunc("/api/v1/settlement-engine/windows/", gate(h.handleCloseWindow, regulators...))
	mux.HandleFunc("/api/v1/settlement-engine/pending", gate(h.handlePending, operators...))
	mux.HandleFunc("/api/v1/settlement-engine/rails", gate(h.handleRails, operators...))
	mux.HandleFunc("/api/v1/settlement-engine/stats", gate(h.handleStats, operators...))
	mux.HandleFunc("/api/v1/settlement-engine/schedules", gate(h.handleSchedules, regulators...))

	// --- reconciliation engine ---
	mux.HandleFunc("/api/v1/reconciliation-engine/run", gate(h.handleRunReconciliation, regulators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/balances", gate(h.handleReconcileBalances, regulators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/exceptions", gate(h.handleExceptions, operators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/exceptions/", gate(h.handleExceptionAction, regulators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/exception-stats", gate(h.handleExceptionStats, operators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/history", gate(h.handleReconHistory, operators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/latest", gate(h.handleReconLatest, operators...))
	mux.HandleFunc("/api/v1/reconciliation-engine/audit-report", gate(h.handleAuditReport, regulators...))
}

// --- settlement engine handlers ---

func (h *SettlementEngineHost) handleSubmitTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	var t settlement.Transfer
	if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
		writeError(w, http.StatusBadRequest, "invalid transfer payload", err.Error())
		return
	}
	if t.TransferRef == "" || t.RailID == "" || t.ParticipantID == "" || t.AmountNGN == 0 {
		writeError(w, http.StatusBadRequest, "transferRef, railId, participantId and amountNgn are required", "")
		return
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now()
	}
	batch, err := h.engine.SubmitTransfer(t)
	if err != nil {
		writeError(w, http.StatusBadRequest, "settlement submission rejected", err.Error())
		return
	}
	// DeferredNet rails queue — report queue position rather than fabricating a batch.
	if batch == nil {
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"queued":       true,
			"transferRef":  t.TransferRef,
			"railId":       t.RailID,
			"pendingQueue": h.engine.GetPendingQueueSize()[t.RailID],
		})
		return
	}
	writeJSON(w, http.StatusOK, batch)
}

func (h *SettlementEngineHost) handleListBatches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"batches": h.engine.GetActiveBatches()})
}

// handleBatchAction routes /api/v1/settlement-engine/batches/{id}/{action}.
func (h *SettlementEngineHost) handleBatchAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/settlement-engine/batches/")
	parts := strings.SplitN(strings.Trim(rest, "/"), "/", 2)
	batchID := parts[0]
	if batchID == "" {
		writeError(w, http.StatusBadRequest, "batch id required", "")
		return
	}
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	switch {
	case action == "file" && r.Method == http.MethodGet:
		content, mime, err := h.engine.GenerateSettlementFile(batchID)
		if err != nil {
			writeError(w, http.StatusNotFound, "cannot generate settlement file", err.Error())
			return
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Content-Disposition", "attachment; filename=\""+batchID+".txt\"")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)

	case action == "confirm" && r.Method == http.MethodPost:
		if err := h.engine.ConfirmSettlement(batchID); err != nil {
			writeError(w, http.StatusNotFound, "confirm failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"batchId": batchID, "status": "CONFIRMED"})

	case action == "fail" && r.Method == http.MethodPost:
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := h.engine.FailSettlement(batchID, body.Reason); err != nil {
			writeError(w, http.StatusNotFound, "fail-transition failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"batchId": batchID, "status": "FAILED_OR_REQUEUED"})

	case action == "reconcile" && r.Method == http.MethodPost:
		var body struct {
			Confirmations []settlement.ProviderConfirmation `json:"confirmations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Confirmations) == 0 {
			writeError(w, http.StatusBadRequest, "confirmations array required", "")
			return
		}
		result, err := h.engine.Reconcile(batchID, body.Confirmations)
		if err != nil {
			writeError(w, http.StatusNotFound, "reconciliation failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)

	default:
		writeError(w, http.StatusNotFound, "unknown batch action", "expected file|confirm|fail|reconcile")
	}
}

// handleCloseWindow routes /api/v1/settlement-engine/windows/{rail}/close.
func (h *SettlementEngineHost) handleCloseWindow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/settlement-engine/windows/")
	parts := strings.SplitN(strings.Trim(rest, "/"), "/", 2)
	if len(parts) != 2 || parts[1] != "close" || parts[0] == "" {
		writeError(w, http.StatusNotFound, "unknown window action", "expected /windows/{railId}/close")
		return
	}
	batch, err := h.engine.CloseBatchWindow(parts[0])
	if err != nil {
		// 409 — the rail exists but has nothing to settle (or wrong model).
		writeError(w, http.StatusConflict, "window close rejected", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, batch)
}

func (h *SettlementEngineHost) handlePending(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"pending": h.engine.GetPendingQueueSize()})
}

func (h *SettlementEngineHost) handleRails(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"rails": h.engine.GetRailConfigs()})
}

func (h *SettlementEngineHost) handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.engine.GetSettlementStats())
}

func (h *SettlementEngineHost) handleSchedules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]interface{}{"schedules": h.scheduler.GetSchedules()})
	case http.MethodPut:
		var body struct {
			RailID   string `json:"railId"`
			CloseAt  string `json:"closeAt"`
			Timezone string `json:"timezone"`
			Enabled  bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RailID == "" || body.CloseAt == "" {
			writeError(w, http.StatusBadRequest, "railId and closeAt (HH:MM) required", "")
			return
		}
		if body.Timezone == "" {
			body.Timezone = "Africa/Lagos"
		}
		h.scheduler.UpdateSchedule(body.RailID, body.CloseAt, body.Timezone, body.Enabled)
		writeJSON(w, http.StatusOK, map[string]string{"railId": body.RailID, "closeAt": body.CloseAt})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
	}
}

// --- reconciliation engine handlers ---

func (h *SettlementEngineHost) handleRunReconciliation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	var body struct {
		StartDate      time.Time                      `json:"startDate"`
		EndDate        time.Time                      `json:"endDate"`
		DBTransactions []*reconciliation.Transaction  `json:"dbTransactions"`
		LedgerEntries  []*reconciliation.LedgerEntry  `json:"ledgerEntries"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid reconciliation payload", err.Error())
		return
	}
	result, err := h.recon.RunReconciliation(body.StartDate, body.EndDate, body.DBTransactions, body.LedgerEntries)
	if err != nil {
		writeError(w, http.StatusConflict, "reconciliation could not run", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *SettlementEngineHost) handleReconcileBalances(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	var body struct {
		DBBalances     map[string]float64 `json:"dbBalances"`
		LedgerBalances map[string]float64 `json:"ledgerBalances"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.DBBalances == nil {
		writeError(w, http.StatusBadRequest, "dbBalances and ledgerBalances maps required", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"balances": h.recon.ReconcileAccountBalances(body.DBBalances, body.LedgerBalances),
	})
}

func (h *SettlementEngineHost) handleExceptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	q := h.recon.GetExceptionQueue()
	status := r.URL.Query().Get("status")
	severity := r.URL.Query().Get("severity")
	var out []*reconciliation.Discrepancy
	switch {
	case status != "":
		out = q.GetByStatus(reconciliation.DiscrepancyStatus(status))
	case severity != "":
		out = q.GetBySeverity(reconciliation.DiscrepancySeverity(severity))
	default:
		out = q.GetPending()
	}
	if out == nil {
		out = []*reconciliation.Discrepancy{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"exceptions": out})
}

// handleExceptionAction routes /api/v1/reconciliation-engine/exceptions/{id}/{resolve|escalate}.
func (h *SettlementEngineHost) handleExceptionAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/reconciliation-engine/exceptions/")
	parts := strings.SplitN(strings.Trim(rest, "/"), "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "unknown exception action", "expected /exceptions/{id}/resolve|escalate")
		return
	}
	id, action := parts[0], parts[1]
	q := h.recon.GetExceptionQueue()

	switch action {
	case "resolve":
		var body struct {
			Resolution string `json:"resolution"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Resolution == "" {
			writeError(w, http.StatusBadRequest, "resolution text required", "")
			return
		}
		if !q.Resolve(id, body.Resolution) {
			writeError(w, http.StatusNotFound, "exception not found", id)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": id, "status": "resolved"})
	case "escalate":
		var body struct {
			AssignedTo string `json:"assignedTo"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.AssignedTo == "" {
			writeError(w, http.StatusBadRequest, "assignedTo required", "")
			return
		}
		if !q.Escalate(id, body.AssignedTo) {
			writeError(w, http.StatusNotFound, "exception not found", id)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": id, "status": "escalated"})
	default:
		writeError(w, http.StatusNotFound, "unknown exception action", "expected resolve|escalate")
	}
}

func (h *SettlementEngineHost) handleExceptionStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.recon.GetExceptionQueue().GetStats())
}

func (h *SettlementEngineHost) handleReconHistory(w http.ResponseWriter, r *http.Request) {
	history := h.recon.GetHistory()
	if history == nil {
		history = []*reconciliation.ReconciliationResult{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"history": history})
}

func (h *SettlementEngineHost) handleReconLatest(w http.ResponseWriter, r *http.Request) {
	latest := h.recon.GetLatestResult()
	if latest == nil {
		writeError(w, http.StatusNotFound, "no reconciliation has run yet", "")
		return
	}
	writeJSON(w, http.StatusOK, latest)
}

func (h *SettlementEngineHost) handleAuditReport(w http.ResponseWriter, r *http.Request) {
	latest := h.recon.GetLatestResult()
	if latest == nil {
		writeError(w, http.StatusNotFound, "no reconciliation has run yet", "")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(h.recon.GenerateAuditReport(latest)))
}

func logSettlementMount() {
	log.Println("[settlement-engine] 9-rail engine mounted at /api/v1/settlement-engine/* (Postgres write-through, scheduler running)")
	log.Println("[reconciliation-engine] mounted at /api/v1/reconciliation-engine/* (exception queue Postgres-backed)")
}
