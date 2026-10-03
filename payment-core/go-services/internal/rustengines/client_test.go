package rustengines

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fxStub(t *testing.T, handler http.HandlerFunc) *FxClient {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	return NewFxClient(s.URL)
}

func TestFxClientQuote(t *testing.T) {
	now := time.Now().Unix()
	c := fxStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/quote" {
			fmt.Fprintf(w, `{"from":"USD","to":"NGN","rate_scaled":1601600000000,"ttl_secs":30,"fetched_at_unix":%d}`, now)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	q, err := c.Quote(context.Background(), "enaira_wallet", "bank_account")
	if err != nil {
		t.Fatal(err)
	}
	if q.RateScaled1e9 != 1_601_600_000_000 || !q.Fresh() {
		t.Fatalf("bad quote %+v", q)
	}
	// corridors provider view
	rate, fresh, err := c.Rate(context.Background(), "USD", "NGN")
	if err != nil || !fresh || rate != 1_601_600_000_000 {
		t.Fatalf("bad rate %d %v %v", rate, fresh, err)
	}
}

func TestFxClientFailClosed(t *testing.T) {
	// Engine refusing (stale/unknown) must be a hard error.
	c := fxStub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"error":"stale_source"}`)
	})
	if _, err := c.Quote(context.Background(), "USD", "NGN"); err == nil {
		t.Fatal("expected error on refused quote")
	}
	// Unreachable engine must be a hard error.
	dead := NewFxClient("http://127.0.0.1:1")
	if _, err := dead.Quote(context.Background(), "USD", "NGN"); err == nil {
		t.Fatal("expected error on unreachable engine")
	}
	if _, _, err := dead.Rate(context.Background(), "USD", "NGN"); err == nil {
		t.Fatal("expected error on unreachable engine (corridors)")
	}
}

func TestFxClientStaleOnArrival(t *testing.T) {
	c := fxStub(t, func(w http.ResponseWriter, r *http.Request) {
		// Fetched 10 minutes ago with 30s TTL.
		fmt.Fprintf(w, `{"from":"USD","to":"NGN","rate_scaled":1601600000000,"ttl_secs":30,"fetched_at_unix":%d}`,
			time.Now().Add(-10*time.Minute).Unix())
	})
	if _, err := c.Quote(context.Background(), "USD", "NGN"); err == nil {
		t.Fatal("stale quote must be rejected")
	}
}

func sanctionsStub(t *testing.T, score float64) *SanctionsClient {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"score":%f,"match":""}`, score)
	}))
	t.Cleanup(s.Close)
	return NewSanctionsClient(s.URL)
}

func TestSanctionsClient(t *testing.T) {
	hit, score, err := sanctionsStub(t, 0.97).Screen(context.Background(), "Abubaker Shekau", "NG")
	if err != nil || !hit || score < 0.9 {
		t.Fatalf("expected hit, got %v %f %v", hit, score, err)
	}
	hit, _, err = sanctionsStub(t, 0.12).Screen(context.Background(), "Chinwe Okafor", "NG")
	if err != nil || hit {
		t.Fatalf("expected clear, got hit=%v err=%v", hit, err)
	}
}

func TestSanctionsFailClosed(t *testing.T) {
	dead := CBDCScreener{SanctionsClient: NewSanctionsClient("http://127.0.0.1:1")}
	ok, err := dead.Screen(context.Background(), "ANYONE")
	if err == nil || ok {
		t.Fatalf("unreachable screener must fail closed (ok=false, err), got %v %v", ok, err)
	}
}

func TestCBDCScreenerPolarity(t *testing.T) {
	// Clean party → cleared=true; sanctioned party → cleared=false.
	ok, err := CBDCScreener{sanctionsStub(t, 0.10)}.Screen(context.Background(), "CLEAR")
	if err != nil || !ok {
		t.Fatalf("clean party must clear, got %v %v", ok, err)
	}
	ok, err = CBDCScreener{sanctionsStub(t, 0.97)}.Screen(context.Background(), "HIT")
	if err != nil || ok {
		t.Fatalf("sanctioned party must not clear, got %v %v", ok, err)
	}
}

func TestPushRate(t *testing.T) {
	got := ""
	gotKey := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		got = string(b)
		gotKey = r.Header.Get("X-Engine-Key")
	}))
	defer s.Close()
	c := NewFxClientWithKey(s.URL, "test-admin-key")
	if err := c.PushRate(context.Background(), "USD", "NGN", 1_600_000_000_000, 300, 1_735_689_600); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "mid_scaled=1600000000000") {
		t.Fatalf("rate push payload wrong: %q", got)
	}
	if !strings.Contains(got, "published_at_unix=1735689600") {
		t.Fatalf("rate push must carry publication time: %q", got)
	}
	if gotKey != "test-admin-key" {
		t.Fatalf("rate push must authenticate with X-Engine-Key, got %q", gotKey)
	}
}
