package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKVFlagsSet(t *testing.T) {
	var flags kvFlags
	if err := flags.Set("X-Test=true"); err != nil {
		t.Fatalf("set flag: %v", err)
	}
	if got := flags["X-Test"]; got != "true" {
		t.Fatalf("expected header value true, got %q", got)
	}
}

func TestKVFlagsSetRejectsMissingEquals(t *testing.T) {
	var flags kvFlags
	if err := flags.Set("invalid"); err == nil {
		t.Fatal("expected invalid header format error")
	}
}

// writeCwdFile creates a file under the package working directory (the
// containment root loadEventFromFile enforces) and removes it afterwards.
func writeCwdFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(".", name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write cwd file: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	return path
}

func TestLoadEventFromFileAcceptsFileUnderCwd(t *testing.T) {
	path := writeCwdFile(t, "replay-test-valid.json", `{"action":"opened"}`)
	event, err := loadEventFromFile(path, "github", nil)
	if err != nil {
		t.Fatalf("loadEventFromFile: %v", err)
	}
	if event.Source != "github" || string(event.Body) != `{"action":"opened"}` {
		t.Fatalf("unexpected event: %+v", event)
	}
}

func TestLoadEventFromFileRejectsOutsideCwd(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"action":"opened"}`), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if _, err := loadEventFromFile(outside, "github", nil); err == nil {
		t.Fatal("expected rejection of file outside cwd")
	}
}

func TestLoadEventFromFileRejectsSiblingPrefixDir(t *testing.T) {
	// Regression for the old strings.HasPrefix(path, cwd) check: a sibling
	// directory whose name merely starts with the cwd name (e.g.
	// "<cwd>-evil") passed the prefix test. Rel-based containment must
	// reject it.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	sibling := filepath.Join(filepath.Dir(cwd), filepath.Base(cwd)+"-evil-test")
	if err := os.MkdirAll(sibling, 0o750); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sibling) })
	path := filepath.Join(sibling, "payload.json")
	if err := os.WriteFile(path, []byte(`{"action":"opened"}`), 0o600); err != nil {
		t.Fatalf("write sibling file: %v", err)
	}
	if !strings.HasPrefix(path, cwd) {
		// On platforms where cwd is itself a symlink this precondition
		// may not hold textually; the Rel check must still reject.
		t.Logf("note: sibling path %q lacks textual cwd prefix %q", path, cwd)
	}
	if _, err := loadEventFromFile(path, "github", nil); err == nil {
		t.Fatalf("expected rejection of sibling-prefix dir file %q", path)
	}
}

func TestLoadEventFromFileRejectsOversizedFile(t *testing.T) {
	path := writeCwdFile(t, "replay-test-oversized.json", `{"action":"opened"}`)
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open oversized file: %v", err)
	}
	if err := f.Truncate(maxReplayFileBytes + 1); err != nil {
		_ = f.Close()
		t.Fatalf("truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := loadEventFromFile(path, "github", nil); err == nil {
		t.Fatal("expected rejection of file over 16MiB cap")
	}
}
