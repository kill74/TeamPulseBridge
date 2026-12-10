package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCombinedCheckFailOpenOnNilClient(t *testing.T) {
	l := NewRedisRateLimiterWithTimeout(nil, "rate_limit", time.Minute, 50*time.Millisecond)
	res := l.CombinedCheckWithContext(context.Background(), "general|1.2.3.4", "source|github|1.2.3.4", "webhook_dedup:github:abc", 300, 100, 5*time.Minute)
	if !res.GeneralAllowed || !res.SourceAllowed || res.IsDuplicate {
		t.Fatalf("expected fail-open allow, got %+v", res)
	}
}

func TestCombinedGateSkipsDedupWhenNoEventID(t *testing.T) {
	l := NewRedisRateLimiterWithTimeout(nil, "rate_limit", time.Minute, 50*time.Millisecond)
	res := l.CombinedCheckWithContext(context.Background(), "general|1.2.3.4", "source|github|1.2.3.4", "", 300, 100, 5*time.Minute)
	if res.IsDuplicate {
		t.Fatalf("empty dedup key must never report duplicate, got %+v", res)
	}
}

// The combined gate must never short-circuit duplicates: dedup happens
// post-auth in the handler, so identical webhook deliveries both reach it.
func TestCombinedGateDoesNotShortCircuitDuplicates(t *testing.T) {
	limiter := NewRedisRateLimiterWithTimeout(nil, "rate_limit", time.Minute, 50*time.Millisecond)
	gate := NewCombinedGate(limiter, "webhook_dedup", 5*time.Minute)
	hits := 0
	h := RateLimitAndDedupCombined(gate, CombinedGateConfig{
		Enabled:       true,
		General:       300,
		SourceDefault: 100,
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", nil)
		req.RemoteAddr = "198.51.100.20:1234"
		req.Header.Set("X-GitHub-Delivery", "delivery-123")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d: expected handler 200 (no gate dedup short-circuit), got %d", i, rr.Code)
		}
	}
	if hits != 2 {
		t.Fatalf("expected handler reached twice, got %d hits", hits)
	}
}

func TestSourceFromWebhookPath(t *testing.T) {
	cases := map[string]string{
		"/webhooks/github":        "github",
		"/api/v1/webhooks/slack":  "slack",
		"/webhooks/gitlab/extra":  "gitlab",
		"/admin/configz":          "",
		"/healthz":                "",
		"/api/v1/admin/flags":     "",
		"/webhooks/":              "",
		"/api/v1/webhooks/teams/": "teams",
		"/WEBHOOKS/github":        "",
	}
	for path, want := range cases {
		if got := sourceFromWebhookPath(path); got != want {
			t.Fatalf("sourceFromWebhookPath(%q)=%q, want %q", path, got, want)
		}
	}
}
