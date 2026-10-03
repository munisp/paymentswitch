// Package operations — HTTP surface for case management. Closes the audit
// finding "admin KYC portals call /api/v1/kyc/cases* but the Go
// case_management.go service is never mounted".
package operations

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// CaseHTTPHandler exposes CaseManagementService over REST.
type CaseHTTPHandler struct {
	service *CaseManagementService
	db      *sql.DB
}

// NewCaseHTTPHandler creates the handler.
func NewCaseHTTPHandler(service *CaseManagementService, db *sql.DB) *CaseHTTPHandler {
	return &CaseHTTPHandler{service: service, db: db}
}

// RegisterRoutes mounts case endpoints for KYC/KYB/FRAUD/AML queues.
// Both /api/v1/kyc/cases and /api/v1/cases are registered — the admin
// dashboard calls the former; the latter is the canonical path.
func (h *CaseHTTPHandler) RegisterRoutes(mux *http.ServeMux) {
	for _, base := range []string{"/api/v1/kyc/cases", "/api/v1/cases"} {
		b := base
		mux.HandleFunc(b, h.cases(b))
		mux.HandleFunc(b+"/", h.caseByID(b))
	}
	mux.HandleFunc("/api/v1/cases-metrics", h.metrics)
}

func writeCaseJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeCaseErr(w http.ResponseWriter, status int, msg string) {
	writeCaseJSON(w, status, map[string]string{"error": msg})
}

func (h *CaseHTTPHandler) cases(base string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			h.listCases(w, r)
		case http.MethodPost:
			var c Case
			if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
				writeCaseErr(w, http.StatusBadRequest, "invalid JSON body")
				return
			}
			if c.CaseType == "" {
				// A case created under /api/v1/kyc/cases defaults to a KYC case.
				if strings.Contains(base, "/kyc/") {
					c.CaseType = "KYC"
				} else {
					writeCaseErr(w, http.StatusBadRequest, "case_type is required (KYC, KYB, FRAUD, AML)")
					return
				}
			}
			if c.CustomerID == "" || c.Subject == "" {
				writeCaseErr(w, http.StatusBadRequest, "customer_id and subject are required")
				return
			}
			if c.CaseID == "" {
				c.CaseID = fmt.Sprintf("CASE-%d", time.Now().UnixNano())
			}
			if err := h.service.CreateCase(r.Context(), &c); err != nil {
				writeCaseErr(w, http.StatusInternalServerError, "case could not be persisted: "+err.Error())
				return
			}
			writeCaseJSON(w, http.StatusCreated, &c)
		default:
			writeCaseErr(w, http.StatusMethodNotAllowed, "GET or POST required")
		}
	}
}

func (h *CaseHTTPHandler) listCases(w http.ResponseWriter, r *http.Request) {
	q := `SELECT case_id, case_type, priority, status, customer_id, subject, risk_score,
	             assigned_to, queue, sla_deadline, created_at, updated_at
	      FROM cases`
	where := []string{}
	args := []interface{}{}
	if t := r.URL.Query().Get("type"); t != "" {
		where = append(where, fmt.Sprintf("case_type = $%d", len(args)+1))
		args = append(args, t)
	}
	if s := r.URL.Query().Get("status"); s != "" {
		where = append(where, fmt.Sprintf("status = $%d", len(args)+1))
		args = append(args, s)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at DESC LIMIT 200"

	rows, err := h.db.QueryContext(r.Context(), q, args...)
	if err != nil {
		writeCaseErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	cases := []map[string]interface{}{}
	for rows.Next() {
		var (
			caseID, caseType, priority, status, customerID, subject, assignedTo, queue string
			riskScore                                                                float64
			slaDeadline, createdAt, updatedAt                                        time.Time
		)
		if err := rows.Scan(&caseID, &caseType, &priority, &status, &customerID, &subject,
			&riskScore, &assignedTo, &queue, &slaDeadline, &createdAt, &updatedAt); err != nil {
			writeCaseErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cases = append(cases, map[string]interface{}{
			"case_id": caseID, "case_type": caseType, "priority": priority, "status": status,
			"customer_id": customerID, "subject": subject, "risk_score": riskScore,
			"assigned_to": assignedTo, "queue": queue, "sla_deadline": slaDeadline,
			"created_at": createdAt, "updated_at": updatedAt,
		})
	}
	writeCaseJSON(w, http.StatusOK, map[string]interface{}{"cases": cases, "count": len(cases)})
}

func (h *CaseHTTPHandler) caseByID(base string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, base+"/")
		parts := strings.SplitN(rest, "/", 2)
		caseID := parts[0]
		if caseID == "" {
			writeCaseErr(w, http.StatusBadRequest, "case id required")
			return
		}
		// Sub-actions: /{id}/assign, /{id}/resolve
		if len(parts) == 2 {
			switch parts[1] {
			case "assign":
				h.assignCase(w, r, caseID)
				return
			case "resolve":
				h.resolveCase(w, r, caseID)
				return
			}
		}
		writeCaseErr(w, http.StatusBadRequest, "supported actions: assign, resolve")
	}
}

func (h *CaseHTTPHandler) assignCase(w http.ResponseWriter, r *http.Request, caseID string) {
	if r.Method != http.MethodPost {
		writeCaseErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		ReviewerID string `json:"reviewer_id"`
		AssignedBy string `json:"assigned_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ReviewerID == "" || req.AssignedBy == "" {
		writeCaseErr(w, http.StatusBadRequest, "reviewer_id and assigned_by are required")
		return
	}
	if err := h.service.AssignCase(r.Context(), caseID, req.ReviewerID, req.AssignedBy); err != nil {
		writeCaseErr(w, http.StatusInternalServerError, "assignment could not be persisted: "+err.Error())
		return
	}
	writeCaseJSON(w, http.StatusOK, map[string]string{"status": "assigned", "case_id": caseID})
}

func (h *CaseHTTPHandler) resolveCase(w http.ResponseWriter, r *http.Request, caseID string) {
	if r.Method != http.MethodPost {
		writeCaseErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Resolution  string `json:"resolution"`
		Notes       string `json:"notes"`
		ResolvedBy  string `json:"resolved_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Resolution == "" || req.ResolvedBy == "" {
		writeCaseErr(w, http.StatusBadRequest, "resolution and resolved_by are required")
		return
	}
	if err := h.service.ResolveCase(r.Context(), caseID, req.Resolution, req.Notes, req.ResolvedBy); err != nil {
		writeCaseErr(w, http.StatusInternalServerError, "resolution could not be persisted: "+err.Error())
		return
	}
	writeCaseJSON(w, http.StatusOK, map[string]string{"status": "resolved", "case_id": caseID})
}

func (h *CaseHTTPHandler) metrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeCaseErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	writeCaseJSON(w, http.StatusOK, h.service.GetMetrics())
}

// LogCaseNotifier logs case notifications when no external notifier is wired.
type LogCaseNotifier struct{}

func (LogCaseNotifier) NotifyCaseAssigned(ctx context.Context, c *Case) error {
	log.Printf("[cases] assigned: case=%s to=%s", c.CaseID, c.AssignedTo)
	return nil
}

func (LogCaseNotifier) NotifySLABreaching(ctx context.Context, c *Case) error {
	log.Printf("[cases] SLA breaching: case=%s deadline=%s", c.CaseID, c.SLADeadline)
	return nil
}

func (LogCaseNotifier) NotifyCaseEscalated(ctx context.Context, c *Case) error {
	log.Printf("[cases] escalated: case=%s level=%d", c.CaseID, c.EscalationLevel)
	return nil
}
