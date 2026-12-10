package securityaudit

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAsyncStoreSaveThroughAndCloseFallback(t *testing.T) {
	inner, err := NewFileStore(filepath.Join(t.TempDir(), "security-audit.jsonl"), 30)
	if err != nil {
		t.Fatalf("new file store: %v", err)
	}
	a := NewAsyncStore(inner, 8)
	ctx := context.Background()

	rec, err := a.Save(ctx, SaveInput{
		Category:   "request_rejected",
		Outcome:    "rejected",
		Source:     "github",
		Reason:     "rate_limit_exceeded",
		Path:       "/webhooks/github",
		HTTPStatus: 429,
	})
	if err != nil {
		t.Fatalf("async save: %v", err)
	}
	if rec.Reason != "rate_limit_exceeded" {
		t.Fatalf("unexpected reason %q", rec.Reason)
	}

	a.Close()
	a.Close() // idempotent
	rec2, err := a.Save(ctx, SaveInput{
		Category:   "request_rejected",
		Outcome:    "rejected",
		Source:     "admin",
		Reason:     "auth_failed",
		Path:       "/admin/flags",
		HTTPStatus: 401,
	})
	if err != nil {
		t.Fatalf("post-close save: %v", err)
	}
	if rec2.Reason != "auth_failed" {
		t.Fatalf("unexpected reason %q", rec2.Reason)
	}
	if got := a.Dropped(); got != 0 {
		t.Fatalf("expected 0 dropped records, got %d", got)
	}
}

// blockingStore blocks inside Save until release is closed, so tests can
// deterministically saturate the async queue (busy worker + full buffer).
type blockingStore struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStore) Save(ctx context.Context, in SaveInput) (Record, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return Record{Reason: in.Reason, Source: in.Source}, nil
	case <-ctx.Done():
		return Record{}, ctx.Err()
	}
}

func (s *blockingStore) ListRecent(_ context.Context, _ int) ([]Record, error) {
	return nil, nil
}

// countingStore records every persisted reason (thread-safe).
type countingStore struct {
	mu      sync.Mutex
	reasons []string
}

func (s *countingStore) Save(_ context.Context, in SaveInput) (Record, error) {
	s.mu.Lock()
	s.reasons = append(s.reasons, in.Reason)
	s.mu.Unlock()
	return Record{Reason: in.Reason, Source: in.Source}, nil
}

func (s *countingStore) ListRecent(_ context.Context, _ int) ([]Record, error) {
	return nil, nil
}

func (s *countingStore) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reasons...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAsyncStoreCloseWaitsForBufferedRecords(t *testing.T) {
	inner := &blockingStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	a := NewAsyncStore(inner, 1)
	ctx := context.Background()
	mk := func(reason string) SaveInput {
		return SaveInput{Category: "request_rejected", Outcome: "rejected", Source: "github", Reason: reason, Path: "/webhooks/github", HTTPStatus: 401}
	}

	first := make(chan error, 1)
	go func() {
		_, err := a.Save(ctx, mk("r1"))
		first <- err
	}()
	<-inner.entered // worker blocked inside inner.Save

	second := make(chan error, 1)
	go func() {
		_, err := a.Save(ctx, mk("r2"))
		second <- err
	}()
	waitFor(t, "buffered request", func() bool { return len(a.ch) == 1 })

	closed := make(chan struct{})
	go func() {
		a.Close()
		close(closed)
	}()

	// Close must not return while the worker is still blocked and a record
	// sits buffered: it has to wait for the drain to finish.
	select {
	case <-closed:
		t.Fatal("Close returned before buffered records were drained")
	case <-time.After(100 * time.Millisecond):
	}

	close(inner.release)
	if err := <-first; err != nil {
		t.Fatalf("first save: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("second save: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after drain completed")
	}

	// Saves after Close still persist synchronously.
	if _, err := a.Save(ctx, mk("r3")); err != nil {
		t.Fatalf("post-close save: %v", err)
	}
}

func TestAsyncStoreConcurrentSaveAndCloseDoesNotStrand(t *testing.T) {
	inner := &countingStore{}
	a := NewAsyncStore(inner, 128)
	ctx := context.Background()

	const n = 100
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := a.Save(ctx, SaveInput{
				Category: "request_rejected", Outcome: "rejected", Source: "github",
				Reason: fmt.Sprintf("r-%03d", i), Path: "/webhooks/github", HTTPStatus: 401,
			})
			errs <- err
		}(i)
	}
	go func() {
		<-start
		a.Close()
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent save: %v", err)
		}
	}
	a.Close() // idempotent after concurrent close

	got := inner.snapshot()
	if len(got) != n {
		t.Fatalf("expected %d persisted records (no stranded saves), got %d: %v", n, len(got), got)
	}
	seen := make(map[string]bool, n)
	for _, reason := range got {
		if seen[reason] {
			t.Fatalf("duplicate persisted reason %q", reason)
		}
		seen[reason] = true
	}
}
