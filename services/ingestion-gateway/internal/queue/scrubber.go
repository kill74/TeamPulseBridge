package queue

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// StructuralScrubber redacts sensitive fields from a JSON payload without corrupting the structure.
type StructuralScrubber struct {
	SensitiveFields []string
	sensitiveSet    map[string]struct{}
}

func NewStructuralScrubber(fields ...string) *StructuralScrubber {
	if len(fields) == 0 {
		fields = []string{
			"email", "password", "token", "secret", "key", "authorization",
			"api_key", "api-key", "apikey", "access_token", "access-token",
			"client_secret", "client-secret", "auth_token", "auth-token",
			"private_key", "private-key", "bearer", "credential",
		}
	}
	set := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		set[strings.ToLower(f)] = struct{}{}
	}
	return &StructuralScrubber{SensitiveFields: fields, sensitiveSet: set}
}

func (s *StructuralScrubber) Scrub(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	// Fast-path: no sensitive hint substring anywhere in the body =>
	// skip decode/walk/encode and return the payload byte-identical.
	// The scan must cover the whole body: a secret later in a large
	// payload must not slip past a prefix-only check.
	for _, f := range s.SensitiveFields {
		if containsFold(body, f) {
			return s.scrubJSON(body)
		}
	}
	return body
}

func (s *StructuralScrubber) scrubJSON(body []byte) []byte {
	// UseNumber keeps large integers as json.Number instead of mangling
	// them into float64 (1.2345678901234568e+19).
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		// Not valid JSON: passthrough unchanged.
		return body
	}
	// Reject trailing data after the first value (json.Unmarshal parity).
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return body
	}

	s.scrubRecursive(doc)

	scrubbed, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return scrubbed
}

func (s *StructuralScrubber) scrubRecursive(v any) {
	switch val := v.(type) {
	case map[string]any:
		for k, child := range val {
			if s.isSensitive(k) {
				val[k] = "[REDACTED]"
				continue
			}
			s.scrubRecursive(child)
		}
	case []any:
		for _, child := range val {
			s.scrubRecursive(child)
		}
	}
}

func (s *StructuralScrubber) isSensitive(key string) bool {
	if _, ok := s.sensitiveSet[strings.ToLower(key)]; ok {
		return true
	}
	if len(s.sensitiveSet) == 0 {
		// Struct-literal construction without NewStructuralScrubber.
		for _, f := range s.SensitiveFields {
			if strings.EqualFold(f, key) {
				return true
			}
		}
	}
	return false
}

// containsFold reports whether b contains pattern case-insensitively
// without allocating a lowered copy of b.
func containsFold(b []byte, pattern string) bool {
	if pattern == "" || len(b) < len(pattern) {
		return false
	}
	for i := 0; i+len(pattern) <= len(b); i++ {
		match := true
		for j := 0; j < len(pattern); j++ {
			cb := b[i+j]
			cp := pattern[j]
			if 'A' <= cb && cb <= 'Z' {
				cb += 'a' - 'A'
			}
			if 'A' <= cp && cp <= 'Z' {
				cp += 'a' - 'A'
			}
			if cb != cp {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
