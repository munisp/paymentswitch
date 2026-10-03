package copilot

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

// PrometheusSource queries the Prometheus HTTP API for relevant metrics.
type PrometheusSource struct{ baseURL string }

func NewPrometheusSource() *PrometheusSource {
	b := os.Getenv("PROMETHEUS_URL")
	if b == "" {
		b = "http://prometheus:9090"
	}
	return &PrometheusSource{baseURL: b}
}

func (p *PrometheusSource) Name() string { return "prometheus" }

func (p *PrometheusSource) Fetch(ctx context.Context, query string) (string, error) {
	// instant queries for the golden signals most relevant to the query
	promQL := []string{
		"up",
		`rate(http_requests_total{status=~"5.."}[5m])`,
		`histogram_quantile(0.99, rate(http_request_duration_seconds_bucket[5m]))`,
		`tigerbeetle_queue_depth`,
		`kafka_consumer_lag`,
	}
	var out string
	for _, q := range promQL {
		url := fmt.Sprintf("%s/api/v1/query?query=%s", p.baseURL, urlQueryEscape(q))
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			out += fmt.Sprintf("%s → error %v\n", q, err)
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1500))
		resp.Body.Close()
		out += fmt.Sprintf("%s → %s\n", q, string(b))
	}
	return out, nil
}

// OpenSearchSource pulls recent error/warning logs matching the query.
type OpenSearchSource struct{ baseURL string }

func NewOpenSearchSource() *OpenSearchSource {
	b := os.Getenv("OPENSEARCH_URL")
	if b == "" {
		b = "http://opensearch:9200"
	}
	return &OpenSearchSource{baseURL: b}
}

func (o *OpenSearchSource) Name() string { return "opensearch" }

func (o *OpenSearchSource) Fetch(ctx context.Context, query string) (string, error) {
	body := fmt.Sprintf(`{"size":20,"query":{"bool":{"must":[{"query_string":{"query":%q}}],
		"filter":[{"terms":{"level":["error","warn","fatal"]}}]}},"sort":[{"@timestamp":"desc"}]}`,
		query)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		o.baseURL+"/logs-*/_search", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 3500))
	return string(b), nil
}

// TigerBeetleSource reports ledger/account state relevant to the query.
type TigerBeetleSource struct {
	lookup func(ctx context.Context) (string, error) // wired to tb client
}

func NewTigerBeetleSource(lookup func(ctx context.Context) (string, error)) *TigerBeetleSource {
	return &TigerBeetleSource{lookup: lookup}
}

func (t *TigerBeetleSource) Name() string { return "tigerbeetle" }

func (t *TigerBeetleSource) Fetch(ctx context.Context, query string) (string, error) {
	if t.lookup == nil {
		return "tigerbeetle lookup not wired", nil
	}
	return t.lookup(ctx)
}
