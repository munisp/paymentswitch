// Package copilot implements the agentic AI operations copilot on the LOCAL
// Ollama runtime (Qwen2.5/Llama3.1) — never a cloud LLM, so incident data,
// reconciliation breaks, and regulator queries never leave the platform.
//
// The agent gathers live context from the observability stack (Prometheus
// metrics, OpenSearch logs, TigerBeetle ledger state) and reasons over it to:
//   - diagnose incidents (which component, why, blast radius)
//   - draft reconciliation break explanations with the exact STAN/RRN
//   - answer regulator/compliance queries in natural language
//
// All reasoning is grounded in fetched context — the model never sees raw PII,
// only aggregates, error signatures, and masked identifiers.
package copilot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/payment-switch/go-services/internal/llm"
)

// DataSource fetches operational context for the agent to reason over.
type DataSource interface {
	Name() string
	Fetch(ctx context.Context, query string) (string, error)
}

const opsSystemPrompt = `You are the operations copilot for a national payment switch.
You diagnose incidents, explain reconciliation breaks, and answer regulator
queries. You are given live operational context (metrics, logs, ledger state).
Rules:
- Base every claim ONLY on the provided context; never invent numbers.
- Cite the specific metric/log/STAN/RRN that supports each claim.
- If the context is insufficient, say so and list what to check next.
- Be concise and operational. Output: SUMMARY, ROOT CAUSE, BLAST RADIUS,
  RECOMMENDED ACTIONS (numbered), CONFIDENCE.`

// Agent is the operations copilot.
type Agent struct {
	llm     *llm.Client
	sources []DataSource
}

func NewAgent(client *llm.Client, sources ...DataSource) *Agent {
	return &Agent{llm: client, sources: sources}
}

// gatherContext pulls from every data source, tolerating individual failures.
func (a *Agent) gatherContext(ctx context.Context, query string) string {
	var sb strings.Builder
	for _, src := range a.sources {
		data, err := src.Fetch(ctx, query)
		if err != nil {
			sb.WriteString(fmt.Sprintf("\n[%s] (unavailable: %v)\n", src.Name(), err))
			continue
		}
		// cap each source to keep the prompt within context window
		if len(data) > 4000 {
			data = data[:4000] + "…[truncated]"
		}
		sb.WriteString(fmt.Sprintf("\n[%s]\n%s\n", src.Name(), data))
	}
	return sb.String()
}

// Diagnose runs an incident diagnosis for a natural-language query.
func (a *Agent) Diagnose(ctx context.Context, query string) (string, error) {
	ctxData := a.gatherContext(ctx, query)
	prompt := fmt.Sprintf(`Operational query: %s

Live context (fetched %s):
%s

Diagnose. Follow the output format exactly.`, query, time.Now().UTC().Format(time.RFC3339), ctxData)
	return a.llm.Generate(ctx, opsSystemPrompt, prompt, 0.0)
}

// ExplainBreak explains a reconciliation break given its identifiers.
func (a *Agent) ExplainBreak(ctx context.Context, stan, rrn string, ledgerDelta int64) (string, error) {
	query := fmt.Sprintf("reconciliation break STAN=%s RRN=%s ledger_delta=%d", stan, rrn, ledgerDelta)
	ctxData := a.gatherContext(ctx, query)
	prompt := fmt.Sprintf(`Explain this reconciliation break for a regulator.
STAN: %s
RRN: %s
Ledger delta (kobo): %d

Live context:
%s

State the likely cause, whether it is a timing/settlement-window artefact or a
true break, and the remediation. Cite evidence.`, stan, rrn, ledgerDelta, ctxData)
	return a.llm.Generate(ctx, opsSystemPrompt, prompt, 0.0)
}

// RegulatorQuery answers a compliance/regulator natural-language query.
func (a *Agent) RegulatorQuery(ctx context.Context, question string) (string, error) {
	ctxData := a.gatherContext(ctx, question)
	prompt := fmt.Sprintf(`Regulator query: %s

Live context:
%s

Answer factually, citing the data. If the data does not support a definitive
answer, state what additional report is required.`, question, ctxData)
	return a.llm.Generate(ctx, opsSystemPrompt, prompt, 0.0)
}
