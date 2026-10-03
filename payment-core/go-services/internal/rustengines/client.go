// Package rustengines wires the Rust fx-pricing-engine and sanctions-engine
// HTTP services into the Go feature interfaces:
//
//	cbdc.FxQuoter               <- FxClient     (GET /quote)
//	corridors.FxRateProvider    <- FxClient
//	cbdc.Screener               <- SanctionsClient (GET /screen)
//	corridors.SanctionsScreener <- SanctionsClient
//
// Fail-closed contract: any transport error, timeout, non-200, malformed
// payload, or stale quote is a hard failure — the caller refuses the
// transfer. Sanctions screening that cannot be performed returns a hit.
package rustengines

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/payment-switch/go-services/internal/cbdc"
)

// rejectThreshold mirrors corridors.remittance_corridor.go's sanctions cut-off.
const rejectThreshold = 0.85

// FxClient implements cbdc.FxQuoter and corridors.FxRateProvider against the
// Rust fx-pricing-engine.
type FxClient struct {
	base string
	// adminKey authenticates POST /rate writes (X-Engine-Key header). The
	// engine fails closed: writes are refused unless it matches FX_ADMIN_KEY.
	adminKey string
	http     *http.Client
}

func NewFxClient(base string) *FxClient {
	return &FxClient{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 2 * time.Second}}
}

// NewFxClientWithKey additionally configures the write key for PushRate.
func NewFxClientWithKey(base, adminKey string) *FxClient {
	c := NewFxClient(base)
	c.adminKey = adminKey
	return c
}

type quoteResponse struct {
	From          string `json:"from"`
	To            string `json:"to"`
	RateScaled    int64  `json:"rate_scaled"`
	TTLSecs       int64  `json:"ttl_secs"`
	FetchedAtUnix int64  `json:"fetched_at_unix"`
	Error         string `json:"error"`
}

func (c *FxClient) fetch(ctx context.Context, from, to string) (quoteResponse, error) {
	u := fmt.Sprintf("%s/quote?from=%s&to=%s", c.base, url.QueryEscape(from), url.QueryEscape(to))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return quoteResponse{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return quoteResponse{}, fmt.Errorf("fx engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return quoteResponse{}, err
	}
	var qr quoteResponse
	if err := json.Unmarshal(body, &qr); err != nil {
		return quoteResponse{}, fmt.Errorf("fx engine malformed response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return quoteResponse{}, fmt.Errorf("fx engine refused quote: %s", qr.Error)
	}
	if qr.RateScaled <= 0 {
		return quoteResponse{}, fmt.Errorf("fx engine returned non-positive rate")
	}
	return qr, nil
}

// instrumentCurrency maps payment instruments to the currency code the FX
// engine quotes in. eNaira is pegged 1:1 to the naira, so enaira_wallet maps
// to NGN (the engine answers parity for identical codes).
var instrumentCurrency = map[cbdc.Instrument]string{
	cbdc.InstrumentENairaWallet: "NGN",
	cbdc.InstrumentBankAccount:  "NGN",
	cbdc.InstrumentPOS:          "NGN",
	cbdc.InstrumentQR:           "NGN",
}

// Quote satisfies cbdc.FxQuoter.
func (c *FxClient) Quote(ctx context.Context, from, to cbdc.Instrument) (cbdc.FxQuote, error) {
	fromCcy, ok := instrumentCurrency[from]
	if !ok {
		return cbdc.FxQuote{}, fmt.Errorf("no currency mapping for instrument %q", from)
	}
	toCcy, ok := instrumentCurrency[to]
	if !ok {
		return cbdc.FxQuote{}, fmt.Errorf("no currency mapping for instrument %q", to)
	}
	qr, err := c.fetch(ctx, fromCcy, toCcy)
	if err != nil {
		return cbdc.FxQuote{}, err
	}
	q := cbdc.FxQuote{
		RateScaled1e9: qr.RateScaled,
		FetchedAt:     time.Unix(qr.FetchedAtUnix, 0),
		TTL:           time.Duration(qr.TTLSecs) * time.Second,
	}
	if !q.Fresh() {
		return cbdc.FxQuote{}, fmt.Errorf("fx engine quote stale on arrival")
	}
	return q, nil
}

// Rate satisfies corridors.FxRateProvider.
func (c *FxClient) Rate(ctx context.Context, from, to string) (int64, bool, error) {
	qr, err := c.fetch(ctx, from, to)
	if err != nil {
		return 0, false, err
	}
	fresh := time.Since(time.Unix(qr.FetchedAtUnix, 0)) <= time.Duration(qr.TTLSecs)*time.Second
	if !fresh {
		return 0, false, fmt.Errorf("fx engine quote stale on arrival")
	}
	return qr.RateScaled, true, nil
}

// PushRate refreshes an upstream mid rate on the FX engine (market-data
// feed). publishedAtUnix is the venue's publication time — the engine
// measures staleness against it, never against ingestion time.
func (c *FxClient) PushRate(ctx context.Context, from, to string, midScaled, maxAgeSecs, publishedAtUnix int64) error {
	form := url.Values{
		"from":              {from},
		"to":                {to},
		"mid_scaled":        {strconv.FormatInt(midScaled, 10)},
		"max_age_secs":      {strconv.FormatInt(maxAgeSecs, 10)},
		"published_at_unix": {strconv.FormatInt(publishedAtUnix, 10)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/rate",
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.adminKey != "" {
		req.Header.Set("X-Engine-Key", c.adminKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fx engine rejected rate push: %s", resp.Status)
	}
	return nil
}

// SanctionsClient implements cbdc.Screener and corridors.SanctionsScreener
// against the Rust sanctions-engine.
type SanctionsClient struct {
	base string
	http *http.Client
}

func NewSanctionsClient(base string) *SanctionsClient {
	return &SanctionsClient{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 2 * time.Second}}
}

type screenResponse struct {
	Score float64 `json:"score"`
	Match string  `json:"match"`
	Error string  `json:"error"`
}

// Screen satisfies corridors.SanctionsScreener. Fail-closed: if the engine
// cannot produce a trustworthy score we return an error (callers refuse the
// transfer) — screening is never silently skipped.
func (c *SanctionsClient) Screen(ctx context.Context, name, _ string) (bool, float64, error) {
	u := fmt.Sprintf("%s/screen?name=%s", c.base, url.QueryEscape(name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, 0, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, 0, fmt.Errorf("sanctions engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return false, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, 0, fmt.Errorf("sanctions engine error: %s", resp.Status)
	}
	var sr screenResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return false, 0, fmt.Errorf("sanctions engine malformed response: %w", err)
	}
	if sr.Score < 0 || sr.Score > 1 {
		return false, 0, fmt.Errorf("sanctions engine score out of range: %f", sr.Score)
	}
	return sr.Score >= rejectThreshold, sr.Score, nil
}

// CBDCScreener adapts SanctionsClient to cbdc.Screener, whose bool means
// "cleared to proceed" (opposite polarity to a hit). Fail-closed: any error
// or a hit returns cleared=false, so the bridge refuses the swap.
type CBDCScreener struct{ *SanctionsClient }

func (s CBDCScreener) Screen(ctx context.Context, accountID string) (bool, error) {
	hit, _, err := s.SanctionsClient.Screen(ctx, accountID, "")
	if err != nil {
		return false, err // fail closed
	}
	return !hit, nil
}
