package failstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"teampulsebridge/services/ingestion-gateway/internal/platform/resilience"
)

// blockingStore blocks inside Save until release is closed, so tests can
// deterministically saturate the async queue (busy worker + full buffer).
type blockingStore struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStore) Save(ctx context.Context, in SaveInput) (FailedEvent, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return FailedEvent{EventID: in.EventID, Source: in.Source, Reason: in.Reason}, nil
	case <-ctx.Done():
		return FailedEvent{}, ctx.Err()
	}
}

func (s *blockingStore) GetByID(_ context.Context, _ string) (FailedEvent, error) {
	return FailedEvent{}, errors.New("not found")
}

func (s *blockingStore) ListRecent(_ context.Context, _ int) ([]FailedEvent, error) {
	return nil, nil
}

func (s *blockingStore) Delete(_ context.Context, _ string) error { return nil }

func (s *blockingStore) UpdateRetryCount(_ context.Context, _ string, _ int) error { return nil }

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

func TestAsyncStoreDropSurfacesError(t *testing.T) {
	inner := &blockingStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	a := NewAsyncStore(inner, 1)
	ctx := context.Background()

	first := make(chan error, 1)
	go func() {
		_, err := a.Save(ctx, SaveInput{EventID: "e1", Source: "github", Reason: "r1"})
		first <- err
	}()
	<-inner.entered // worker is now blocked inside inner.Save

	second := make(chan error, 1)
	go func() {
		_, err := a.Save(ctx, SaveInput{EventID: "e2", Source: "github", Reason: "r2"})
		second <- err
	}()
	waitFor(t, "buffered request", func() bool { return len(a.ch) == 1 })

	// Worker busy + buffer full: must report the loss, not fake success.
	if _, err := a.Save(ctx, SaveInput{EventID: "e3", Source: "github", Reason: "r3"}); !errors.Is(err, ErrAsyncDropped) {
		t.Fatalf("expected ErrAsyncDropped, got %v", err)
	}
	if got := a.Dropped(); got != 1 {
		t.Fatalf("expected 1 dropped record, got %d", got)
	}

	close(inner.release)
	if err := <-first; err != nil {
		t.Fatalf("first save: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("second save: %v", err)
	}
}

// SaveAsync must not block the caller on a busy worker (fire-and-forget),
// and must count drops when the queue is full.
func TestAsyncStoreSaveAsyncDoesNotBlockAndCountsDrops(t *testing.T) {
	inner := &blockingStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	a := NewAsyncStore(inner, 1)
	ctx := context.Background()

	// Occupy the worker.
	go func() {
		_, _ = a.Save(ctx, SaveInput{EventID: "e1", Source: "github", Reason: "r1"})
	}()
	<-inner.entered

	// Fill the buffer via SaveAsync (must return immediately).
	done := make(chan bool, 1)
	go func() {
		done <- a.SaveAsync(ctx, SaveInput{EventID: "e2", Source: "github", Reason: "r2"})
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("expected SaveAsync to enqueue into free buffer slot")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveAsync blocked on busy worker")
	}

	// Worker busy + buffer full: SaveAsync reports the drop without blocking.
	dropDone := make(chan bool, 1)
	go func() {
		dropDone <- a.SaveAsync(ctx, SaveInput{EventID: "e3", Source: "github", Reason: "r3"})
	}()
	select {
	case ok := <-dropDone:
		if ok {
			t.Fatal("expected SaveAsync to report drop when queue full")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveAsync blocked on full queue")
	}
	if got := a.Dropped(); got != 1 {
		t.Fatalf("expected 1 dropped record, got %d", got)
	}

	close(inner.release)
	a.Close()
}

func TestAsyncStoreSaveThroughAndCloseFallback(t *testing.T) {
	inner, err := NewFileStore(filepath.Join(t.TempDir(), "failed-events.jsonl"))
	if err != nil {
		t.Fatalf("new file store: %v", err)
	}
	a := NewAsyncStore(inner, 8)
	ctx := context.Background()

	rec, err := a.Save(ctx, SaveInput{
		EventID: "evt-async-1",
		Source:  "github",
		Reason:  "ERR_PUBLISH_FAILED",
		Body:    []byte(`{"action":"opened"}`),
	})
	if err != nil {
		t.Fatalf("async save: %v", err)
	}
	if rec.EventID != "evt-async-1" {
		t.Fatalf("unexpected event id %q", rec.EventID)
	}

	// After Close, saves fall back to synchronous persistence.
	a.Close()
	a.Close() // idempotent
	rec2, err := a.Save(ctx, SaveInput{
		EventID: "evt-async-2",
		Source:  "gitlab",
		Reason:  "ERR_PUBLISH_FAILED",
		Body:    []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("post-close save: %v", err)
	}
	if rec2.EventID != "evt-async-2" {
		t.Fatalf("unexpected event id %q", rec2.EventID)
	}
}

// countingStore records every persisted event ID (thread-safe).
type countingStore struct {
	mu  sync.Mutex
	ids []string
}

func (s *countingStore) Save(_ context.Context, in SaveInput) (FailedEvent, error) {
	s.mu.Lock()
	s.ids = append(s.ids, in.EventID)
	s.mu.Unlock()
	return FailedEvent{EventID: in.EventID, Source: in.Source, Reason: in.Reason}, nil
}

func (s *countingStore) GetByID(_ context.Context, _ string) (FailedEvent, error) {
	return FailedEvent{}, errors.New("not found")
}

func (s *countingStore) ListRecent(_ context.Context, _ int) ([]FailedEvent, error) {
	return nil, nil
}

func (s *countingStore) Delete(_ context.Context, _ string) error { return nil }

func (s *countingStore) UpdateRetryCount(_ context.Context, _ string, _ int) error { return nil }

func (s *countingStore) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ids...)
}

// failingStore always fails, so a circuit breaker around it opens.
type failingStore struct{}

func (failingStore) Save(_ context.Context, _ SaveInput) (FailedEvent, error) {
	return FailedEvent{}, errors.New("backend down")
}

func (failingStore) GetByID(_ context.Context, _ string) (FailedEvent, error) {
	return FailedEvent{}, errors.New("backend down")
}

func (failingStore) ListRecent(_ context.Context, _ int) ([]FailedEvent, error) {
	return nil, errors.New("backend down")
}

func (failingStore) Delete(_ context.Context, _ string) error { return errors.New("backend down") }

func (failingStore) UpdateRetryCount(_ context.Context, _ string, _ int) error {
	return errors.New("backend down")
}

// Reads must go through the circuit breaker too: once the backend has
// failed enough times to open the breaker, admin/health reads fast-fail
// instead of hammering the failing store.
func TestCircuitBreakerStoreReadsRespectOpenBreaker(t *testing.T) {
	breaker := resilience.NewCircuitBreaker(2, time.Hour)
	s := NewCircuitBreakerStore(failingStore{}, breaker, nil)
	ctx := context.Background()

	// Trip the breaker with writes.
	for i := 0; i < 2; i++ {
		_, _ = s.Save(ctx, SaveInput{EventID: "e1", Source: "github", Reason: "r1"})
	}
	if breaker.State() != "open" {
		t.Fatalf("expected breaker open, got %q", breaker.State())
	}

	calls := 0
	wrapped := &countingReadStore{inner: failingStore{}, calls: &calls}
	s2 := NewCircuitBreakerStore(wrapped, breaker, nil)

	if _, err := s2.GetByID(ctx, "e1"); !errors.Is(err, resilience.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen from GetByID, got %v", err)
	}
	if _, err := s2.ListRecent(ctx, 10); !errors.Is(err, resilience.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen from ListRecent, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("expected no inner read calls while breaker open, got %d", calls)
	}
}

type countingReadStore struct {
	inner Store
	calls *int
}

func (c *countingReadStore) Save(ctx context.Context, in SaveInput) (FailedEvent, error) {
	return c.inner.Save(ctx, in)
}

func (c *countingReadStore) GetByID(ctx context.Context, id string) (FailedEvent, error) {
	*c.calls++
	return c.inner.GetByID(ctx, id)
}

func (c *countingReadStore) ListRecent(ctx context.Context, limit int) ([]FailedEvent, error) {
	*c.calls++
	return c.inner.ListRecent(ctx, limit)
}

func (c *countingReadStore) Delete(ctx context.Context, id string) error {
	return c.inner.Delete(ctx, id)
}

func (c *countingReadStore) UpdateRetryCount(ctx context.Context, id string, n int) error {
	return c.inner.UpdateRetryCount(ctx, id, n)
}

func TestAsyncStoreCloseWaitsForBufferedRecords(t *testing.T) {
	inner := &blockingStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	a := NewAsyncStore(inner, 1)
	ctx := context.Background()

	first := make(chan error, 1)
	go func() {
		_, err := a.Save(ctx, SaveInput{EventID: "e1", Source: "github", Reason: "r1"})
		first <- err
	}()
	<-inner.entered // worker blocked inside inner.Save

	second := make(chan error, 1)
	go func() {
		_, err := a.Save(ctx, SaveInput{EventID: "e2", Source: "github", Reason: "r2"})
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
	if _, err := a.Save(ctx, SaveInput{EventID: "e3", Source: "github", Reason: "r3"}); err != nil {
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
			_, err := a.Save(ctx, SaveInput{EventID: fmt.Sprintf("evt-%03d", i), Source: "github", Reason: "r"})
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
	for _, id := range got {
		if seen[id] {
			t.Fatalf("duplicate persisted id %q", id)
		}
		seen[id] = true
	}
}
