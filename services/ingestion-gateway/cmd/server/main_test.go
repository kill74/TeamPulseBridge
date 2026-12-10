package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewPublicMuxRoutesSmokeEndpointSeparately(t *testing.T) {
	appHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		_, _ = w.Write([]byte(r.URL.Path))
	})
	smokeHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("smoke"))
	})

	mux := newPublicMux(appHandler, smokeHandler)

	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRR := httptest.NewRecorder()
	mux.ServeHTTP(healthRR, healthReq)

	if healthRR.Code != http.StatusNoContent {
		t.Fatalf("expected /healthz to reach app handler, got %d", healthRR.Code)
	}
	if got := strings.TrimSpace(healthRR.Body.String()); got != "/healthz" {
		t.Fatalf("expected app handler body /healthz, got %q", got)
	}

	smokeReq := httptest.NewRequest(http.MethodPost, "/ui/smoke-test", strings.NewReader(`{}`))
	smokeRR := httptest.NewRecorder()
	mux.ServeHTTP(smokeRR, smokeReq)

	if smokeRR.Code != http.StatusAccepted {
		t.Fatalf("expected /ui/smoke-test to reach smoke handler, got %d", smokeRR.Code)
	}
	if got := strings.TrimSpace(smokeRR.Body.String()); got != "smoke" {
		t.Fatalf("expected smoke handler body smoke, got %q", got)
	}
}

func TestNewPublicMuxWithoutSmokeHandlerFallsThroughToApp(t *testing.T) {
	appHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		_, _ = w.Write([]byte(r.URL.Path))
	})
	mux := newPublicMux(appHandler, nil)

	smokeReq := httptest.NewRequest(http.MethodPost, "/ui/smoke-test", strings.NewReader(`{}`))
	smokeRR := httptest.NewRecorder()
	mux.ServeHTTP(smokeRR, smokeReq)

	if smokeRR.Code != http.StatusNoContent {
		t.Fatalf("expected /ui/smoke-test to reach app handler without smoke proxy, got %d", smokeRR.Code)
	}
}

func TestResolveTLSConfigFailClosed(t *testing.T) {
	t.Run("both unset serves plaintext", func(t *testing.T) {
		t.Setenv("TLS_CERT_FILE", "")
		t.Setenv("TLS_KEY_FILE", "")
		_, _, enabled, err := resolveTLSConfig()
		if err != nil || enabled {
			t.Fatalf("expected plaintext (enabled=false, err=nil), got enabled=%v err=%v", enabled, err)
		}
	})

	t.Run("only cert set is an error", func(t *testing.T) {
		t.Setenv("TLS_CERT_FILE", "/tmp/cert.pem")
		t.Setenv("TLS_KEY_FILE", "")
		if _, _, _, err := resolveTLSConfig(); err == nil {
			t.Fatal("expected error when only TLS_CERT_FILE is set")
		}
	})

	t.Run("missing files are an error, not plaintext", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.pem")
		t.Setenv("TLS_CERT_FILE", missing)
		t.Setenv("TLS_KEY_FILE", missing)
		if _, _, _, err := resolveTLSConfig(); err == nil {
			t.Fatal("expected error for missing TLS files")
		}
	})

	t.Run("existing files enable TLS", func(t *testing.T) {
		dir := t.TempDir()
		cert := filepath.Join(dir, "cert.pem")
		key := filepath.Join(dir, "key.pem")
		if err := os.WriteFile(cert, []byte("cert"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TLS_CERT_FILE", cert)
		t.Setenv("TLS_KEY_FILE", key)
		gotCert, gotKey, enabled, err := resolveTLSConfig()
		if err != nil || !enabled || gotCert != cert || gotKey != key {
			t.Fatalf("expected enabled TLS with given files, got cert=%q key=%q enabled=%v err=%v", gotCert, gotKey, enabled, err)
		}
	})
}

func TestServerReadWriteTimeout(t *testing.T) {
	cases := map[int]time.Duration{
		0:  15 * time.Second,
		5:  15 * time.Second,
		10: 15 * time.Second,
		15: 20 * time.Second,
		30: 35 * time.Second,
	}
	for sec, want := range cases {
		if got := serverReadWriteTimeout(sec); got != want {
			t.Fatalf("serverReadWriteTimeout(%d) = %v, want %v", sec, got, want)
		}
	}
}
