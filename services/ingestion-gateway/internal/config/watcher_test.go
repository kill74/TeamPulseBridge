package config

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// baseWatcherConfig is a minimal config that passes Validate with
// RequireSecrets=false in a non-prod environment.
func baseWatcherConfig() Config {
	return Config{
		Environment:            "local",
		Port:                   "8080",
		QueueBackend:           "log",
		RequireSecrets:         false,
		SourceRateLimitEnabled: false,
	}
}

// watcherFileConfig is the on-disk config used by watcher tests: it must
// itself pass Validate when loaded from a file (LoadFromMap defaults
// RequireSecrets=true and ADMIN_AUTH_ENABLED=true), so it carries the
// admin auth values a real deployment file would set.
const watcherFileConfig = `ENVIRONMENT=local
PORT=8080
QUEUE_BACKEND=log
REQUIRE_SECRETS=false
SOURCE_RATE_LIMIT_ENABLED=false
ADMIN_AUTH_ENABLED=true
ADMIN_JWT_ISSUER=teampulse
ADMIN_JWT_AUDIENCE=ops
ADMIN_JWT_SECRET=watcher-test-secret-32-chars-long
`

func writeConfigFile(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "config.env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	return path
}

// waitForConfig polls until cond holds or the timeout expires.
func waitForConfig(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for config reload")
}

func newTestWatcher(t *testing.T, cfg Config, onChange func(Config)) *Watcher {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w, err := NewWatcher(cfg, logger, onChange)
	if err != nil {
		t.Fatalf("new watcher: %v", err)
	}
	t.Cleanup(func() { _ = w.Stop() })
	return w
}

func TestWatcherReloadsOnFileChange(t *testing.T) {
	dir := t.TempDir()
	path := writeConfigFile(t, dir, watcherFileConfig)

	var mu sync.Mutex
	var got []Config
	w := newTestWatcher(t, baseWatcherConfig(), func(c Config) {
		mu.Lock()
		got = append(got, c)
		mu.Unlock()
	})

	if err := w.Start(path); err != nil {
		t.Fatalf("start watcher: %v", err)
	}

	// Change a watched value and wait for the reload callback.
	updated := watcherFileConfig + "PORT=9090\n"
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatalf("rewrite config file: %v", err)
	}

	waitForConfig(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) > 0
	})

	mu.Lock()
	last := got[len(got)-1]
	mu.Unlock()
	if last.Port != "9090" {
		t.Fatalf("reloaded config PORT = %q, want 9090", last.Port)
	}
	if w.Get().Port != "9090" {
		t.Fatalf("watcher Get() PORT = %q, want 9090", w.Get().Port)
	}
}

func TestWatcherKeepsCurrentConfigOnInvalidReload(t *testing.T) {
	dir := t.TempDir()
	path := writeConfigFile(t, dir, watcherFileConfig)

	var mu sync.Mutex
	reloadCalled := 0
	w := newTestWatcher(t, baseWatcherConfig(), func(c Config) {
		mu.Lock()
		reloadCalled++
		mu.Unlock()
	})

	if err := w.Start(path); err != nil {
		t.Fatalf("start watcher: %v", err)
	}

	// An invalid config (bad PORT) must be rejected and the old config kept.
	invalid := "PORT=not-a-port\n"
	if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
		t.Fatalf("rewrite config file: %v", err)
	}

	// Give the watcher time to (incorrectly) reload if the guard is broken.
	time.Sleep(300 * time.Millisecond)

	mu.Lock()
	calls := reloadCalled
	mu.Unlock()
	if calls != 0 {
		t.Fatalf("onChange called %d times for invalid config, want 0", calls)
	}
	if w.Get().Port != "8080" {
		t.Fatalf("watcher config changed on invalid reload: PORT = %q, want 8080", w.Get().Port)
	}
}

func TestWatcherIgnoresUnchangedConfig(t *testing.T) {
	dir := t.TempDir()
	path := writeConfigFile(t, dir, watcherFileConfig)

	// Start the watcher with the same config the file parses to, so an
	// identical rewrite is genuinely "unchanged".
	fileCfg, err := LoadFromFile(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	var mu sync.Mutex
	reloadCalled := 0
	w := newTestWatcher(t, fileCfg, func(c Config) {
		mu.Lock()
		reloadCalled++
		mu.Unlock()
	})

	if err := w.Start(path); err != nil {
		t.Fatalf("start watcher: %v", err)
	}

	// Rewrite with identical content: no reload callback should fire.
	if err := os.WriteFile(path, []byte(watcherFileConfig), 0o600); err != nil {
		t.Fatalf("rewrite config file: %v", err)
	}

	time.Sleep(300 * time.Millisecond)

	mu.Lock()
	calls := reloadCalled
	mu.Unlock()
	if calls != 0 {
		t.Fatalf("onChange called %d times for unchanged config, want 0", calls)
	}
}

func TestParseConfigHandlesCommentsAndBlankLines(t *testing.T) {
	cfg, err := ParseConfig([]byte("# comment\n\nPORT=7070\n  QUEUE_BUFFER = 32  \n"))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if cfg.Port != "7070" {
		t.Fatalf("PORT = %q, want 7070", cfg.Port)
	}
	if cfg.QueueBuffer != 32 {
		t.Fatalf("QUEUE_BUFFER = %d, want 32", cfg.QueueBuffer)
	}
}
