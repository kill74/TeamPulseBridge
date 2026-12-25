package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"teampulsebridge/services/ingestion-gateway/internal/config"
)

// Regression: patterns scan "token" before "secret", but the body here has
// "secret" first. Unsorted application panicked with a slice-bounds error
// on s[prev:r.start]. Both values must be redacted.
func TestRedactSecretsSecretBeforeTokenInBody(t *testing.T) {
	in := `{"secret":"x","token":"y"}`
	got := redactSecrets(in)
	want := `{"secret":[REDACTED],"token":[REDACTED]}`
	if got != want {
		t.Fatalf("redactSecrets(%q) = %q, want %q", in, got, want)
	}
}

func TestRedactSecretsNeverPanics(t *testing.T) {
	inputs := []string{
		"",
		`"token"`,
		`"token":`,
		`{"token":}`,
		`{"token":"unterminated`,
		`{"secret":"x"}`,
		`{"token":"y","secret":"x"}`,
		`{"password":"p","api_key":"k","secret":"s","token":"t"}`,
		`{"SECRET":"X","ToKeN":"Y"}`,
		"no secrets here at all",
		`{"token" "missing-colon","secret":"s"}`,
		`"secret":` + strings.Repeat("a", 4096),
		"unicode ï»¿ {\"token\":\"v\"} éè",
		strings.Repeat(`{"token":"v"},`, 50),
	}
	for _, in := range inputs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("redactSecrets(%q) panicked: %v", in, r)
				}
			}()
			_ = redactSecrets(in)
		}()
	}
}

func signedAdminToken(t *testing.T, secret string, claims jwt.MapClaims) string {
	t.Helper()
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return s
}

func TestReplayActorIgnoresSpoofedHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/admin/events/replay", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	req.Header.Set("X-Operator", "spoofed-admin")
	req.Header.Set("X-User", "spoofed-user")

	if got := replayActorFromRequest(req, "test-secret", "", ""); got != "ip:203.0.113.7" {
		t.Fatalf("expected ip fallback, got %q", got)
	}
}

func TestReplayActorUsesVerifiedJWTClaimsOverSpoofedHeaders(t *testing.T) {
	const secret = "test-secret-for-actor-test-32-chars"
	token := signedAdminToken(t, secret, jwt.MapClaims{"sub": "user-1", "email": "dev@example.com"})

	req := httptest.NewRequest(http.MethodPost, "/admin/events/replay", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	req.Header.Set("X-Operator", "spoofed-admin")
	req.Header.Set("Authorization", "Bearer "+token)

	if got := replayActorFromRequest(req, secret, "", ""); got != "dev@example.com" {
		t.Fatalf("expected JWT email claim, got %q", got)
	}
}

func TestReplayActorIgnoresForgedJWTAndSpoofedHeaders(t *testing.T) {
	forged := signedAdminToken(t, "wrong-secret-wrong-secret-wrong!", jwt.MapClaims{"email": "forged@example.com"})

	req := httptest.NewRequest(http.MethodPost, "/admin/events/replay", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	req.Header.Set("X-Operator", "spoofed-admin")
	req.Header.Set("Authorization", "Bearer "+forged)

	if got := replayActorFromRequest(req, "test-secret-for-actor-test-32-chars", "", ""); got != "ip:203.0.113.7" {
		t.Fatalf("expected ip fallback for forged token, got %q", got)
	}
}

func TestReplayActorRejectsTokenWithWrongIssuerOrAudience(t *testing.T) {
	const secret = "test-secret-for-actor-test-32-chars"
	token := signedAdminToken(t, secret, jwt.MapClaims{
		"sub":   "user-1",
		"iss":   "other-issuer",
		"aud":   "other-audience",
		"email": "dev@example.com",
	})

	req := httptest.NewRequest(http.MethodPost, "/admin/events/replay", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	req.Header.Set("Authorization", "Bearer "+token)

	// A token minted for another service (same secret, foreign iss/aud)
	// must not be attributed as a trusted audit actor.
	if got := replayActorFromRequest(req, secret, "teampulse", "ops"); got != "ip:203.0.113.7" {
		t.Fatalf("expected ip fallback for foreign iss/aud token, got %q", got)
	}

	// With matching iss/aud the same token is attributed.
	if got := replayActorFromRequest(req, secret, "other-issuer", "other-audience"); got != "dev@example.com" {
		t.Fatalf("expected JWT email claim for matching iss/aud, got %q", got)
	}
}

func TestSecurityActorIgnoresSpoofedHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", nil)
	req.RemoteAddr = "198.51.100.9:4321"
	req.Header.Set("X-Operator", "spoofed-admin")
	req.Header.Set("X-User", "spoofed-user")

	if got := securityActorFromRequest(req); got != "ip:198.51.100.9" {
		t.Fatalf("expected ip fallback, got %q", got)
	}

	rec := SecurityAuditRecord(req, SecurityEvent{Category: "webhook_request_rejected", Source: "github", Reason: "webhook_auth_failed", Status: http.StatusUnauthorized})
	if rec.Actor != "ip:198.51.100.9" {
		t.Fatalf("expected ip actor in audit record, got %q", rec.Actor)
	}
}

func TestWebhookSecurityEventActorUsesVerifiedJWT(t *testing.T) {
	const secret = "test-secret-for-actor-test-32-chars"
	token := signedAdminToken(t, secret, jwt.MapClaims{"email": "dev@example.com"})

	var captured []SecurityEvent
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewWebhookHandlerWithDependencies(
		config.Config{GitHubWebhookSecret: "gh-secret", AdminJWTSecret: secret},
		&stubPublisher{}, logger, nil, nil, nil,
		func(_ *http.Request, event SecurityEvent) { captured = append(captured, event) },
		nil,
	)

	body := []byte(`{"action":"opened"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256=bad")
	req.Header.Set("X-Operator", "spoofed-admin")
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = "198.51.100.9:4321"
	rr := httptest.NewRecorder()
	h.HandleGitHub(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}
	if len(captured) != 1 {
		t.Fatalf("expected 1 security event, got %d", len(captured))
	}
	if captured[0].Actor != "dev@example.com" {
		t.Fatalf("expected verified JWT actor, got %q", captured[0].Actor)
	}
}

func TestFallbackEventIDHashesFullBody(t *testing.T) {
	body := []byte(`{"v":1}`)
	sum := sha256.Sum256(body)
	want := "slack_" + hex.EncodeToString(sum[:])
	if got := fallbackEventID("slack", body); got != want {
		t.Fatalf("fallbackEventID = %q, want %q", got, want)
	}

	// Bodies sharing the first 8KiB (and equal length) used to collide.
	a := append(bytes.Repeat([]byte("a"), 8192), []byte("tail-a")...)
	b := append(bytes.Repeat([]byte("a"), 8192), []byte("tail-b")...)
	if fallbackEventID("teams", a) == fallbackEventID("teams", b) {
		t.Fatal("bodies differing after 8KiB must not collide")
	}
}

func TestSanitizeUISmokeHeadersStripsSpoofableHeaders(t *testing.T) {
	clean := sanitizeUISmokeHeaders(map[string]string{
		"X-Forwarded-For": "1.2.3.4",
		"x-real-ip":       "1.2.3.4",
		"X-Request-Id":    "forged-id",
		"X-Real-Id":       "forged-id",
		"Authorization":   "Bearer x",
		"Cookie":          "a=b",
		"X-Operator":      "spoof",
		"X-User":          "spoof",
		"X-Custom-Smoke":  "keep",
		"Content-Type":    "application/json",
	})
	for _, k := range []string{"X-Forwarded-For", "x-real-ip", "X-Request-Id", "X-Real-Id", "Authorization", "Cookie", "X-Operator", "X-User"} {
		if _, ok := clean[k]; ok {
			t.Fatalf("header %q must be stripped, got %+v", k, clean)
		}
	}
	// Case-insensitive check over the returned keys.
	for k := range clean {
		switch strings.ToLower(k) {
		case "x-forwarded-for", "x-real-ip", "x-request-id", "x-real-id":
			t.Fatalf("spoofable header %q survived sanitisation", k)
		}
	}
	if clean["X-Custom-Smoke"] != "keep" {
		t.Fatalf("allowlisted header must be kept, got %+v", clean)
	}
}

func TestUISmokeProxyRejectsNonPost(t *testing.T) {
	called := false
	proxy := NewUISmokeTestProxy(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}), nil)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		called = false
		req := httptest.NewRequest(method, "/admin/ui/smoke", strings.NewReader(`{"endpoint":"/webhooks/github","payload":{}}`))
		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: expected 405, got %d body=%q", method, rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Allow"); got != http.MethodPost {
			t.Fatalf("%s: expected Allow: POST, got %q", method, got)
		}
		if called {
			t.Fatalf("%s: wrapped handler must not be called", method)
		}
	}
}

func TestAdminUIScriptUsesDOMConstructionForRecordRows(t *testing.T) {
	h := NewAdminHandler(config.Config{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := httptest.NewRequest(http.MethodGet, "/assets/admin.js", nil)
	rr := httptest.NewRecorder()
	h.AdminUIScript(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	body := rr.Body.String()
	for _, bad := range []string{
		"tbody.innerHTML = security.records.map",
		"tbody.innerHTML = failed.events.map",
		"'<tr><td>' +",
	} {
		if strings.Contains(body, bad) {
			t.Fatalf("admin UI script still builds rows via innerHTML interpolation (%q)", bad)
		}
	}
	for _, want := range []string{
		"document.createElement('tr')",
		"badge.textContent = record.outcome",
		"reasonCell.textContent = record.reason",
		"pathCell.textContent = record.path",
		"ipCell.textContent = record.client_ip",
		"sourceCell.textContent = event.source",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin UI script missing DOM row construction %q", want)
		}
	}
}
