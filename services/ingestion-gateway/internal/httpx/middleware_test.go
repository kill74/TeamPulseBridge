package httpx

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"teampulsebridge/services/ingestion-gateway/internal/apperr"
)

func TestRateLimitGeneralExceeded(t *testing.T) {
	now := fixedNow(time.Unix(1700000000, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := RateLimit(RateLimitConfig{Enabled: true, General: 2, Admin: 1, Now: now, Window: time.Minute, Limiter: limiter})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, req)
	if rr1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr1.Code)
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req)
	if rr2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr2.Code)
	}

	rr3 := httptest.NewRecorder()
	h.ServeHTTP(rr3, req)
	if rr3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rr3.Code)
	}
	if retryAfter := rr3.Header().Get("Retry-After"); retryAfter != "60" {
		t.Fatalf("expected Retry-After 60, got %q", retryAfter)
	}
	assertErrorCode(t, rr3, apperr.CodeRateLimitExceeded)
}

func TestRateLimitAdminUsesStricterLimit(t *testing.T) {
	now := fixedNow(time.Unix(1700000100, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := RateLimit(RateLimitConfig{Enabled: true, General: 5, Admin: 1, Now: now, Window: time.Minute, Limiter: limiter})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/admin/configz", nil)
	req.RemoteAddr = "10.0.0.2:12345"

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, req)
	if rr1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr1.Code)
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rr2.Code)
	}
	assertErrorCode(t, rr2, apperr.CodeRateLimitExceeded)
}

func TestRateLimitResetsOnNextWindow(t *testing.T) {
	clk := &clock{t: time.Unix(1700000200, 0)}
	limiter := NewIPRateLimiter(clk.Now, time.Minute, 1024)
	defer limiter.Stop()
	h := RateLimit(RateLimitConfig{Enabled: true, General: 1, Admin: 1, Now: clk.Now, Window: time.Minute, Limiter: limiter})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.3:1111"

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, req)
	if rr1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr1.Code)
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rr2.Code)
	}
	assertErrorCode(t, rr2, apperr.CodeRateLimitExceeded)

	clk.Add(61 * time.Second)
	rr3 := httptest.NewRecorder()
	h.ServeHTTP(rr3, req)
	if rr3.Code != http.StatusOK {
		t.Fatalf("expected 200 after window reset, got %d", rr3.Code)
	}
}

func TestRateLimitDoesNotTrustXFFWithoutTrustedProxy(t *testing.T) {
	now := fixedNow(time.Unix(1700000300, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := RateLimit(RateLimitConfig{Enabled: true, General: 1, Admin: 1, Now: now, Window: time.Minute, Limiter: limiter})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	reqA := httptest.NewRequest(http.MethodGet, "/", nil)
	reqA.RemoteAddr = "198.51.100.10:1234"
	reqA.Header.Set("X-Forwarded-For", "10.1.1.1")
	rrA := httptest.NewRecorder()
	h.ServeHTTP(rrA, reqA)
	if rrA.Code != http.StatusOK {
		t.Fatalf("expected first request 200, got %d", rrA.Code)
	}

	reqB := httptest.NewRequest(http.MethodGet, "/", nil)
	reqB.RemoteAddr = "198.51.100.10:5678"
	reqB.Header.Set("X-Forwarded-For", "10.1.1.2")
	rrB := httptest.NewRecorder()
	h.ServeHTTP(rrB, reqB)
	if rrB.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 because limiter should key by remote addr, got %d", rrB.Code)
	}
	assertErrorCode(t, rrB, apperr.CodeRateLimitExceeded)
}

func TestSourceRateLimitUsesDefaultWhenSourceMapIsEmpty(t *testing.T) {
	now := fixedNow(time.Unix(1700000450, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := SourceRateLimit(SourceRateLimitConfig{
		Enabled: true,
		Default: 1,
		Limiter: limiter,
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", nil)
	req.RemoteAddr = "10.0.0.4:12345"

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, req)
	if rr1.Code != http.StatusOK {
		t.Fatalf("expected first request 200, got %d", rr1.Code)
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected second request 429, got %d", rr2.Code)
	}
	assertErrorCode(t, rr2, apperr.CodeRateLimitExceeded)
}

func TestSourceRateLimitTrustsConfiguredProxyCIDRs(t *testing.T) {
	now := fixedNow(time.Unix(1700000475, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := SourceRateLimit(SourceRateLimitConfig{
		Enabled:           true,
		Default:           1,
		TrustedProxyCIDRs: []string{"198.51.100.0/24"},
		Limiter:           limiter,
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	reqA := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
	reqA.RemoteAddr = "198.51.100.10:1234"
	reqA.Header.Set("X-Forwarded-For", "10.1.1.1")
	rrA := httptest.NewRecorder()
	h.ServeHTTP(rrA, reqA)
	if rrA.Code != http.StatusOK {
		t.Fatalf("expected first forwarded client request 200, got %d", rrA.Code)
	}

	reqB := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
	reqB.RemoteAddr = "198.51.100.10:5678"
	reqB.Header.Set("X-Forwarded-For", "10.1.1.2")
	rrB := httptest.NewRecorder()
	h.ServeHTTP(rrB, reqB)
	if rrB.Code != http.StatusOK {
		t.Fatalf("expected second forwarded client request 200, got %d", rrB.Code)
	}
}

func TestRateLimitTrustsXFFFromTrustedProxy(t *testing.T) {
	now := fixedNow(time.Unix(1700000400, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := RateLimit(RateLimitConfig{Enabled: true, General: 1, Admin: 1, Now: now, Window: time.Minute, TrustedProxyCIDRs: []string{"198.51.100.0/24"}, Limiter: limiter})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	reqA := httptest.NewRequest(http.MethodGet, "/", nil)
	reqA.RemoteAddr = "198.51.100.10:1234"
	reqA.Header.Set("X-Forwarded-For", "10.1.1.1")
	rrA := httptest.NewRecorder()
	h.ServeHTTP(rrA, reqA)
	if rrA.Code != http.StatusOK {
		t.Fatalf("expected first request 200, got %d", rrA.Code)
	}

	reqB := httptest.NewRequest(http.MethodGet, "/", nil)
	reqB.RemoteAddr = "198.51.100.10:5678"
	reqB.Header.Set("X-Forwarded-For", "10.1.1.2")
	rrB := httptest.NewRecorder()
	h.ServeHTTP(rrB, reqB)
	if rrB.Code != http.StatusOK {
		t.Fatalf("expected 200 because trusted proxy should key by forwarded client ip, got %d", rrB.Code)
	}
}

func fixedNow(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func TestRateLimitBypassesProbes(t *testing.T) {
	now := fixedNow(time.Unix(1700000500, 0))
	limiter := NewIPRateLimiter(now, time.Minute, 1024)
	defer limiter.Stop()
	h := RateLimit(RateLimitConfig{Enabled: true, General: 1, Admin: 1, Now: now, Window: time.Minute, Limiter: limiter})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		for i := 0; i < 3; i++ {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.RemoteAddr = "10.0.0.9:1234"
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("expected probe %s bypass (200), got %d on iter %d", path, rr.Code, i)
			}
		}
	}
}

func TestRecovererReturnsStructuredError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Chain(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("boom")
		}),
		RequestID(),
		Recoverer(logger),
	)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-Id", "req-test-123")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rr.Code)
	}
	assertErrorCode(t, rr, apperr.CodeInternalServerError)

	var payload struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("expected json response: %v", err)
	}
	if payload.RequestID != "req-test-123" {
		t.Fatalf("expected request_id req-test-123, got %q", payload.RequestID)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestClientIPFromRequestXFFWalkSkipsTrustedHops(t *testing.T) {
	trusted := parseCIDRs([]string{"10.0.0.0/8"})
	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		xRealIP    string
		want       string
	}{
		{
			name:       "spoofed first entry ignored",
			remoteAddr: "10.0.0.1:1234",
			xff:        "1.2.3.4, 5.6.7.8",
			want:       "5.6.7.8",
		},
		{
			name:       "trusted hops skipped right to left",
			remoteAddr: "10.0.0.1:1234",
			xff:        "9.9.9.9, 10.0.0.2, 10.0.0.3",
			want:       "9.9.9.9",
		},
		{
			name:       "all trusted returns leftmost",
			remoteAddr: "10.0.0.1:1234",
			xff:        "10.0.0.2, 10.0.0.3",
			want:       "10.0.0.2",
		},
		{
			name:       "xff present ignores x-real-ip",
			remoteAddr: "10.0.0.1:1234",
			xff:        "5.6.7.8",
			xRealIP:    "9.9.9.9",
			want:       "5.6.7.8",
		},
		{
			name:       "x-real-ip fallback when xff absent",
			remoteAddr: "10.0.0.1:1234",
			xRealIP:    "9.9.9.9",
			want:       "9.9.9.9",
		},
		{
			name:       "untrusted remote ignores both headers",
			remoteAddr: "198.51.100.7:1234",
			xff:        "5.6.7.8",
			xRealIP:    "9.9.9.9",
			want:       "198.51.100.7",
		},
		{
			name:       "invalid xff entries skipped",
			remoteAddr: "10.0.0.1:1234",
			xff:        "9.9.9.9, not-an-ip",
			want:       "9.9.9.9",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xRealIP != "" {
				req.Header.Set("X-Real-IP", tc.xRealIP)
			}
			if got := ClientIPFromRequest(req, trusted); got != tc.want {
				t.Fatalf("ClientIPFromRequest() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCleanupStaleNeverEvictsCurrentWindow(t *testing.T) {
	clk := &clock{t: time.Unix(1700001000, 0)}
	// cleanupEveryN=1 forces the opportunistic sweep on every Allow.
	limiter := NewIPRateLimiter(clk.Now, time.Minute, 1)
	defer limiter.Stop()

	for i := 0; i < 5000; i++ {
		key := "key-" + strconv.Itoa(i)
		if i == 0 {
			key = "victim"
			// Exhaust the victim's budget in the current window.
			for j := 0; j < 3; j++ {
				limiter.Allow(key, 3)
			}
			continue
		}
		limiter.Allow(key, 100)
	}

	limiter.CleanupStale()
	maybeVictimBlocked := !limiter.Allow("victim", 3)
	if !maybeVictimBlocked {
		t.Fatal("current-window counter was reset by cleanup; victim should still be blocked")
	}

	clk.Add(2 * time.Minute)
	limiter.CleanupStale()
	total := 0
	for _, sh := range limiter.shards {
		sh.mu.Lock()
		total += len(sh.entries)
		sh.mu.Unlock()
	}
	if total != 0 {
		t.Fatalf("expected all expired entries swept, got %d remaining", total)
	}
}
