// Package llm is the platform's shared client for the LOCAL Ollama runtime
// (Qwen2.5 / Llama3.1) — no cloud LLM, no per-token fees, PII and regulator
// data never leave the platform's infrastructure. All AI features (ops
// copilot, document understanding, merchant narrative) route through this
// one client so resilience is enforced uniformly.
//
// Config: OLLAMA_BASE_URL (default http://ollama:11434),
//         OLLAMA_MODEL (default qwen2.5:14b; llama3.1:8b for lighter nodes).
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	defaultBaseURL = "http://ollama:11434"
	defaultModel   = "qwen2.5:14b"
)

var (
	ErrCircuitOpen = errors.New("llm: circuit open — Ollama unavailable")
	ErrTimeout     = errors.New("llm: request timed out")
)

// Client is a circuit-broken, timeout-bounded Ollama client.
type Client struct {
	baseURL string
	model   string
	http    *http.Client
	cb      *circuitBreaker
}

func New() *Client {
	base := os.Getenv("OLLAMA_BASE_URL")
	if base == "" {
		base = defaultBaseURL
	}
	model := os.Getenv("OLLAMA_MODEL")
	if model == "" {
		model = defaultModel
	}
	return &Client{
		baseURL: base,
		model:   model,
		http:    &http.Client{Timeout: 120 * time.Second},
		cb:      newCircuitBreaker(3, 30*time.Second),
	}
}

// Model returns the active model name.
func (c *Client) Model() string { return c.model }

// ── Circuit breaker (same discipline as FX/identity providers) ──

type circuitBreaker struct {
	mu          sync.Mutex
	failures    int
	threshold   int
	openUntil   time.Time
	openDur     time.Duration
}

func newCircuitBreaker(threshold int, openDur time.Duration) *circuitBreaker {
	return &circuitBreaker{threshold: threshold, openDur: openDur}
}

func (cb *circuitBreaker) allow() error {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures >= cb.threshold && time.Now().Before(cb.openUntil) {
		return ErrCircuitOpen
	}
	return nil
}

func (cb *circuitBreaker) success() {
	cb.mu.Lock()
	cb.failures = 0
	cb.mu.Unlock()
}

func (cb *circuitBreaker) fail() {
	cb.mu.Lock()
	cb.failures++
	if cb.failures >= cb.threshold {
		cb.openUntil = time.Now().Add(cb.openDur)
	}
	cb.mu.Unlock()
}

// ── Generate ───────────────────────────────────────────────────

type generateRequest struct {
	Model   string `json:"model"`
	Prompt  string `json:"prompt"`
	System  string `json:"system,omitempty"`
	Stream  bool   `json:"stream"`
	Options map[string]interface{} `json:"options,omitempty"`
}

type generateResponse struct {
	Response string `json:"response"`
	Done     bool   `json:"done"`
}

// Generate runs a single-turn completion against the local model.
// temperature 0 for deterministic operational output.
func (c *Client) Generate(ctx context.Context, system, prompt string, temperature float64) (string, error) {
	if err := c.cb.allow(); err != nil {
		return "", err
	}
	reqBody, _ := json.Marshal(generateRequest{
		Model:  c.model,
		Prompt: prompt,
		System: system,
		Stream: false,
		Options: map[string]interface{}{
			"temperature": temperature,
			"num_predict": 2048,
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/api/generate", bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		c.cb.fail()
		return "", fmt.Errorf("ollama unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.cb.fail()
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("ollama status %d: %s", resp.StatusCode, string(b))
	}
	var out generateResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.cb.fail()
		return "", err
	}
	c.cb.success()
	return out.Response, nil
}

// Health checks the local Ollama is serving (used by readiness probes).
func (c *Client) Health(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/tags", nil)
	if err != nil {
		return false
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
