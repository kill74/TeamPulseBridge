package queue

import (
	"strings"
	"testing"
)

// Regression: the hint scan previously covered only the first 4096 bytes,
// so a secret later in a large payload passed through unscathed.
func TestStructuralScrubberRedactsSecretAfter4KiB(t *testing.T) {
	s := NewStructuralScrubber()
	padding := strings.Repeat("x", 5000)
	body := []byte(`{"blob":"` + padding + `","secret":"hunter2"}`)

	out := string(s.Scrub(body))
	if strings.Contains(out, "hunter2") {
		t.Fatalf("secret after 4KiB was not redacted: %.80s...%s", out, out[len(out)-40:])
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected redaction marker, got: %.120s", out)
	}
	if !strings.Contains(out, padding) {
		t.Fatal("non-sensitive payload content must be preserved")
	}
}

// Large integers must survive scrubbing byte-exactly (UseNumber), not be
// mangled into float64 scientific notation.
func TestStructuralScrubberPreservesLargeIntegers(t *testing.T) {
	s := NewStructuralScrubber()
	body := []byte(`{"id":12345678901234567890,"secret":"hunter2"}`)

	out := string(s.Scrub(body))
	if !strings.Contains(out, "12345678901234567890") {
		t.Fatalf("large integer mangled: %s", out)
	}
	if strings.Contains(out, "hunter2") {
		t.Fatalf("secret not redacted: %s", out)
	}
}

// Clean payloads (no sensitive hint) pass through byte-identical at any size.
func TestStructuralScrubberCleanPayloadPassthrough(t *testing.T) {
	s := NewStructuralScrubber()
	body := []byte(`{"blob":"` + strings.Repeat("y", 5000) + `","n":42}`)
	if out := s.Scrub(body); string(out) != string(body) {
		t.Fatal("clean payload must pass through unchanged")
	}
}

func TestStructuralScrubberInvalidJSONPassthrough(t *testing.T) {
	s := NewStructuralScrubber()
	body := []byte(`{"secret": hunter2`)
	if out := s.Scrub(body); string(out) != string(body) {
		t.Fatalf("invalid JSON must passthrough, got %s", out)
	}
	// Trailing garbage after a valid value is likewise passthrough.
	body = []byte(`{"secret":"hunter2"} trailing`)
	if out := s.Scrub(body); string(out) != string(body) {
		t.Fatalf("trailing-data payload must passthrough, got %s", out)
	}
}

func TestStructuralScrubberNestedSecret(t *testing.T) {
	s := NewStructuralScrubber()
	body := []byte(`{"outer":[{"api_key":"abc123"}],"ok":true}`)

	out := string(s.Scrub(body))
	if strings.Contains(out, "abc123") || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("nested secret not redacted: %s", out)
	}
}
