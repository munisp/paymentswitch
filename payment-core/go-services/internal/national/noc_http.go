// Package national — HTTP surface for NOC operations (kill switches,
// incidents, system health). Closes the audit finding "kill switch logic
// exists but is unreachable": operators can now actually halt the switch
// via authenticated REST endpoints.
package national

import (
	"encoding/json"
	"net/http"
	"strings"
)

// NOCHandler exposes NOCOperationsCenter over HTTP.
type NOCHandler struct {
	noc *NOCOperationsCenter
}

// NewNOCHandler creates the handler.
func NewNOCHandler(noc *NOCOperationsCenter) *NOCHandler {
	return &NOCHandler{noc: noc}
}

// RegisterRoutes mounts the NOC endpoints on a ServeMux.
// All mutating endpoints expect the caller's RBAC middleware to have
// already restricted access to operator/admin roles.
func (h *NOCHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/noc/kill-switches", h.killSwitches)            // GET list, POST activate
	mux.HandleFunc("/api/v1/noc/kill-switches/", h.killSwitchByKey)        // DELETE deactivate  {type}/{target?}
	mux.HandleFunc("/api/v1/noc/incidents", h.incidents)                   // GET list active, POST create
	mux.HandleFunc("/api/v1/noc/incidents/", h.incidentByID)               // GET one, PATCH update status
	mux.HandleFunc("/api/v1/noc/health", h.systemHealth)                   // GET health checks
	mux.HandleFunc("/api/v1/noc/metrics", h.systemMetrics)                 // GET metrics
}

type activateKillSwitchRequest struct {
	Type     string `json:"type"`
	Target   string `json:"target,omitempty"`
	Reason   string `json:"reason"`
	Operator string `json:"operator"`
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (h *NOCHandler) killSwitches(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"active": h.noc.GetActiveKillSwitches(),
		})
	case http.MethodPost:
		var req activateKillSwitchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if req.Type == "" || req.Reason == "" || req.Operator == "" {
			writeErr(w, http.StatusBadRequest, "type, reason and operator are required — a kill switch activation must always be attributable")
			return
		}
		if !validKillSwitchType(KillSwitchType(req.Type)) {
			writeErr(w, http.StatusBadRequest, "unknown kill switch type")
			return
		}
		if err := h.noc.ActivateKillSwitch(r.Context(), KillSwitchType(req.Type), req.Target, req.Reason, req.Operator); err != nil {
			writeErr(w, http.StatusInternalServerError, "kill switch activation could not be persisted: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "activated", "type": req.Type, "target": req.Target})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func validKillSwitchType(t KillSwitchType) bool {
	switch t {
	case KillSwitchParticipant, KillSwitchCurrency, KillSwitchCorridor,
		KillSwitchTransferType, KillSwitchSettlement, KillSwitchAllTransfers,
		KillSwitchAllSettlements, KillSwitchEmergencyHalt:
		return true
	}
	return false
}

// killSwitchByKey handles DELETE /api/v1/noc/kill-switches/{type}[/{target}]?operator=...
func (h *NOCHandler) killSwitchByKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "DELETE required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/noc/kill-switches/")
	parts := strings.SplitN(rest, "/", 2)
	switchType := KillSwitchType(parts[0])
	target := ""
	if len(parts) == 2 {
		target = parts[1]
	}
	operator := r.URL.Query().Get("operator")
	if operator == "" {
		writeErr(w, http.StatusBadRequest, "operator query parameter is required — deactivation must be attributable")
		return
	}
	if !validKillSwitchType(switchType) {
		writeErr(w, http.StatusBadRequest, "unknown kill switch type")
		return
	}
	if err := h.noc.DeactivateKillSwitch(r.Context(), switchType, target, operator); err != nil {
		writeErr(w, http.StatusInternalServerError, "kill switch deactivation could not be persisted: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deactivated", "type": string(switchType), "target": target})
}

type createIncidentRequest struct {
	Title            string   `json:"title"`
	Description      string   `json:"description"`
	Severity         string   `json:"severity"`
	AffectedServices []string `json:"affected_services"`
	Operator         string   `json:"operator"`
}

func (h *NOCHandler) incidents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"active": h.noc.GetActiveIncidents(),
		})
	case http.MethodPost:
		var req createIncidentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if req.Title == "" || req.Operator == "" {
			writeErr(w, http.StatusBadRequest, "title and operator are required")
			return
		}
		incident, err := h.noc.CreateIncident(r.Context(), req.Title, req.Description,
			IncidentSeverity(req.Severity), req.AffectedServices, req.Operator)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "incident could not be persisted: "+err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, incident)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

type updateIncidentRequest struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Operator string `json:"operator"`
}

// incidentByID handles GET/PATCH /api/v1/noc/incidents/{id}
func (h *NOCHandler) incidentByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/noc/incidents/")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "incident id required")
		return
	}
	switch r.Method {
	case http.MethodGet:
		incident, err := h.noc.GetIncident(id)
		if err != nil {
			writeErr(w, http.StatusNotFound, "incident not found")
			return
		}
		writeJSON(w, http.StatusOK, incident)
	case http.MethodPatch:
		var req updateIncidentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if req.Operator == "" {
			writeErr(w, http.StatusBadRequest, "operator is required")
			return
		}
		if err := h.noc.UpdateIncident(r.Context(), id, IncidentStatus(req.Status), req.Message, req.Operator); err != nil {
			writeErr(w, http.StatusInternalServerError, "incident update could not be persisted: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "updated", "incident_id": id})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET or PATCH required")
	}
}

func (h *NOCHandler) systemHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	checks, err := h.noc.PerformHealthCheck(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"checks": checks})
}

func (h *NOCHandler) systemMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	metrics, err := h.noc.GetSystemMetrics(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, metrics)
}
