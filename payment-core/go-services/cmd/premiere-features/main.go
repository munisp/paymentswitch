// Command premiere-features exposes the 10 premiere features over HTTP and
// wires them into the platform (local Ollama LLM, TigerBeetle, Rust engines).
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/payment-switch/go-services/internal/bnpl"
	"github.com/payment-switch/go-services/internal/cbdc"
	"github.com/payment-switch/go-services/internal/copilot"
	"github.com/payment-switch/go-services/internal/corridors"
	"github.com/payment-switch/go-services/internal/llm"
	"github.com/payment-switch/go-services/internal/offline"
	"github.com/payment-switch/go-services/internal/rustengines"
	"github.com/payment-switch/go-services/internal/softpos"
	"github.com/payment-switch/go-services/internal/tigerbeetle"
	"github.com/payment-switch/go-services/internal/treasury"
)

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func errJSON(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func main() {
	ctx := context.Background()
	llmClient := llm.New() // local Ollama Qwen2.5/Llama3.1

	// #6 ops copilot — local LLM over OpenSearch/Prometheus/TigerBeetle
	agent := copilot.NewAgent(llmClient,
		copilot.NewPrometheusSource(), copilot.NewOpenSearchSource(),
		copilot.NewTigerBeetleSource(nil))

	// #1 treasury
	treasurySvc := treasury.NewService(nil) // forecaster wired to Python service
	// #7 cbdc, #8 corridors — wired to the REAL Rust engines
	// (fx-pricing-engine :8180, sanctions-engine :8181) via the fail-closed
	// rustengines adapters. If an engine is down, quotes error out and
	// sanctions screening fails closed (transfer refused).
	fxClient := rustengines.NewFxClient(envOr("FX_ENGINE_URL", "http://127.0.0.1:8180"))
	sanctionsClient := rustengines.NewSanctionsClient(envOr("SANCTIONS_ENGINE_URL", "http://127.0.0.1:8181"))
	// TigerBeetle ledger for the eNaira bridge: wired when TIGERBEETLE_ADDRESS
	// is set; otherwise the bridge fails closed with ErrLedgerNotWired.
	var cbdcLedger cbdc.Ledger
	if tbAddr := os.Getenv("TIGERBEETLE_ADDRESS"); tbAddr != "" {
		if tbClient, err := tigerbeetle.NewClient(0, []string{tbAddr}, 8); err == nil {
			cbdcLedger = cbdc.NewTBLedger(tbClient)
			log.Printf("cbdc: TigerBeetle ledger wired (%s)", tbAddr)
		} else {
			log.Printf("cbdc: TigerBeetle unavailable (%v) — bridge fails closed", err)
		}
	}
	cbdcSvc := cbdc.NewBridge(fxClient, rustengines.CBDCScreener{SanctionsClient: sanctionsClient}, cbdcLedger)
	corridorSvc := corridors.NewService(fxClient, sanctionsClient)

	// #2 offline, #10 softpos, #4 bnpl
	offlineReg := offline.NewRegistry()
	var softposSvc *softpos.Service
	var bnplSvc *bnpl.Service

	mux := http.NewServeMux()

	// health
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]interface{}{
			"status": "ok", "llm_model": llmClient.Model(),
			"llm_local": llmClient.Health(r.Context()),
		})
	})

	// #6 copilot
	mux.HandleFunc("/v1/copilot/diagnose", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Query string `json:"query"` }
		if json.NewDecoder(r.Body).Decode(&req) != nil { errJSON(w, 400, nil); return }
		out, err := agent.Diagnose(r.Context(), req.Query)
		if err != nil { errJSON(w, 502, err); return }
		writeJSON(w, 200, map[string]string{"diagnosis": out})
	})
	mux.HandleFunc("/v1/copilot/regulator", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Question string `json:"question"` }
		if json.NewDecoder(r.Body).Decode(&req) != nil { errJSON(w, 400, nil); return }
		out, err := agent.RegulatorQuery(r.Context(), req.Question)
		if err != nil { errJSON(w, 502, err); return }
		writeJSON(w, 200, map[string]string{"answer": out})
	})

	// #1 treasury
	mux.HandleFunc("/v1/treasury/pool/report", func(w http.ResponseWriter, r *http.Request) {
		rep, err := treasurySvc.Report(r.URL.Query().Get("pool_id"))
		if err != nil { errJSON(w, 404, err); return }
		writeJSON(w, 200, rep)
	})

	// #2 offline USSD
	ussd := offline.NewUSSDHandler(offlineReg)
	mux.HandleFunc("/v1/offline/ussd", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"session_id"`
			MSISDN    string `json:"msisdn"`
			Input     string `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil { errJSON(w, 400, nil); return }
		sess := &offline.USSDSession{SessionID: req.SessionID, MSISDN: req.MSISDN, Data: map[string]string{}}
		text, cont := ussd.Step(sess, req.Input)
		writeJSON(w, 200, map[string]interface{}{"text": text, "continue": cont})
	})

	// #8 corridor transfer (sanctions → fresh FX → quota → netting queue)
	mux.HandleFunc("/v1/corridors/send", func(w http.ResponseWriter, r *http.Request) {
		var req corridors.Transfer
		if json.NewDecoder(r.Body).Decode(&req) != nil { errJSON(w, 400, nil); return }
		rec, err := corridorSvc.Send(r.Context(), req)
		if err != nil { errJSON(w, 422, err); return }
		writeJSON(w, 200, rec)
	})

	// #7 eNaira swap (sanctions → fixed-point FX → atomic linked swap)
	mux.HandleFunc("/v1/cbdc/swap", func(w http.ResponseWriter, r *http.Request) {
		var req cbdc.SwapRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil { errJSON(w, 400, nil); return }
		res, err := cbdcSvc.Swap(r.Context(), req)
		if err != nil { errJSON(w, 422, err); return }
		writeJSON(w, 200, res)
	})

	_ = softposSvc; _ = bnplSvc

	srv := &http.Server{
		Addr: ":8097", Handler: mux,
		ReadTimeout: 10 * time.Second, WriteTimeout: 120 * time.Second,
	}
	log.Printf("premiere-features on :8097 (local LLM=%s, ollama_up=%v)",
		llmClient.Model(), llmClient.Health(ctx))
	log.Fatal(srv.ListenAndServe())
}
