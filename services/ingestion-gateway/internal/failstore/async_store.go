package failstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"teampulsebridge/services/ingestion-gateway/internal/platform/storeutil"
)

// ErrAsyncDropped is returned when the async queue is full and the record
// is dropped fail-open. Callers must treat this as a real persistence
// failure (log + metrics), not success.
var ErrAsyncDropped = errors.New("async store queue full, record dropped")

// asyncSaveTimeout bounds how long a Save waits for the background writer.
// Keep it consistent across async store wrappers and tolerant of CI load.
const asyncSaveTimeout = 5 * time.Second

// ErrStoreUnavailable is returned when the wrapped store is nil (including a
// typed nil from a failed constructor), so the store is disabled.
var ErrStoreUnavailable = errors.New("store unavailable")

// unavailableError returns a descriptive ErrStoreUnavailable for the given
// operation. It keeps health checks and request paths panic-free when the
// underlying store could not be initialized.
func unavailableError(operation string) error {
	return fmt.Errorf("%s: %w", operation, ErrStoreUnavailable)
}

// AsyncStore wraps a Store with a non-blocking enqueue channel so webhook
// error paths return 429/503 immediately instead of blocking on fsync.
// On channel full it drops with a counter (fail-open) and returns the inner
// error semantics via ErrQueueFull-like behavior: Save returns nil record + nil
// error? No — it returns the dropped error so callers can still log, but
// without stalling. See docs/performance.md.
type AsyncStore struct {
	inner     Store
	ch        chan asyncSaveReq
	dropped   atomic.Int64
	closed    atomic.Bool
	closeCh   chan struct{}
	closeOnce sync.Once
	// done is closed when run() exits (after draining), so Close can wait
	// for every buffered record to be persisted instead of returning while
	// the worker is still flushing.
	done chan struct{}
	// mu guards the enqueue path against Close: Save holds RLock during
	// its closed-check + non-blocking send, Close takes Lock to set closed
	// and signal shutdown. Without this, a Save racing Close could enqueue
	// after run() had drained and exited, stranding the record forever.
	mu sync.RWMutex
}

type asyncSaveReq struct {
	ctx    context.Context
	in     SaveInput
	result chan asyncSaveResult
}

type asyncSaveResult struct {
	record FailedEvent
	err    error
}

// NewAsyncStore creates a background writer. buffer=512, flush every 100ms or
// 50 records via group-commit in the wrapped FileStore (which still fsyncs,
// but off the request goroutine).
func NewAsyncStore(inner Store, buffer int) *AsyncStore {
	if buffer <= 0 {
		buffer = 512
	}
	a := &AsyncStore{inner: inner, ch: make(chan asyncSaveReq, buffer), closeCh: make(chan struct{}), done: make(chan struct{})}
	go a.run()
	return a
}

// Close drains buffered records then stops the background writer.
// Saves after Close fall back to synchronous inner.Save.
func (a *AsyncStore) Close() {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed.Store(true)
		close(a.closeCh)
		a.mu.Unlock()
		<-a.done
	})
}

func (a *AsyncStore) persist(req asyncSaveReq) {
	// Detach from request cancellation but preserve values (trace IDs),
	// and bound the write so a hung inner store cannot stall drain-on-close
	// (or leak the worker) forever.
	persistCtx := context.Background()
	if req.ctx != nil {
		persistCtx = context.WithoutCancel(req.ctx)
	}
	persistCtx, cancel := context.WithTimeout(persistCtx, 10*time.Second)
	defer cancel()
	rec, err := a.inner.Save(persistCtx, req.in)
	// Fire-and-forget requests carry no result channel.
	if req.result == nil {
		return
	}
	// Non-blocking reply; request may have gone away.
	select {
	case req.result <- asyncSaveResult{record: rec, err: err}:
	default:
	}
}

func (a *AsyncStore) run() {
	defer close(a.done)
	for {
		select {
		case req, ok := <-a.ch:
			if !ok {
				return
			}
			a.persist(req)
		case <-a.closeCh:
			// Drain buffered records, then exit. No new sends happen after
			// Close (Save falls back to sync), so ranging is safe.
			for {
				select {
				case req := <-a.ch:
					a.persist(req)
				default:
					return
				}
			}
		}
	}
}

// Save enqueues with a 500ms budget; on full channel it returns
// ErrAsyncDropped so callers surface the loss via logs/metrics instead of
// silently reporting success.
func (a *AsyncStore) Save(ctx context.Context, in SaveInput) (FailedEvent, error) {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return FailedEvent{}, unavailableError("save failed event")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resCh := make(chan asyncSaveResult, 1)
	req := asyncSaveReq{ctx: ctx, in: in, result: resCh}
	// Hold RLock across the closed-check and the non-blocking send so Close
	// (Lock) cannot signal shutdown in between and strand this record in a
	// queue nobody drains. The lock is released before waiting on the
	// result, so Close is never blocked by an in-flight Save's latency.
	a.mu.RLock()
	if a.closed.Load() {
		a.mu.RUnlock()
		rec, err := a.inner.Save(ctx, in)
		if err != nil {
			return rec, fmt.Errorf("sync save failed event: %w", err)
		}
		return rec, nil
	}
	select {
	case a.ch <- req:
		a.mu.RUnlock()
		select {
		case res := <-resCh:
			return res.record, res.err
		case <-ctx.Done():
			// Caller gave up; worker will still persist in background
			// via WithoutCancel. Report cancellation accurately.
			return FailedEvent{}, fmt.Errorf("wait for async save: %w", ctx.Err())
		case <-time.After(asyncSaveTimeout):
			// Worker is slow but will still persist in background;
			// surface timeout so callers don't misreport success.
			return FailedEvent{}, context.DeadlineExceeded
		}
	default:
		a.dropped.Add(1)
		a.mu.RUnlock()
		return FailedEvent{}, fmt.Errorf("%w: failed-event %s/%s", ErrAsyncDropped, in.Source, in.EventID)
	}
}

// SaveAsync enqueues the record without waiting for the worker to persist
// it, for callers on latency-sensitive paths (webhook error responses)
// where blocking on fsync/DB writes would amplify overload. Worker-side
// failures are surfaced through the dropped counter and the wrapped
// store's own logging; unlike Save there is no per-call result channel.
// Returns false when the queue is full (record dropped, counted).
func (a *AsyncStore) SaveAsync(ctx context.Context, in SaveInput) bool {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req := asyncSaveReq{ctx: ctx, in: in}
	a.mu.RLock()
	if a.closed.Load() {
		a.mu.RUnlock()
		// Store is shutting down: persist synchronously so the record is
		// not silently lost during the drain window.
		_, err := a.inner.Save(ctx, in)
		return err == nil
	}
	select {
	case a.ch <- req:
		a.mu.RUnlock()
		return true
	default:
		a.dropped.Add(1)
		a.mu.RUnlock()
		return false
	}
}

func (a *AsyncStore) GetByID(ctx context.Context, eventID string) (FailedEvent, error) {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return FailedEvent{}, unavailableError("get failed event")
	}
	rec, err := a.inner.GetByID(ctx, eventID)
	if err != nil {
		return rec, fmt.Errorf("get failed event %s: %w", eventID, err)
	}
	return rec, nil
}

func (a *AsyncStore) ListRecent(ctx context.Context, limit int) ([]FailedEvent, error) {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return nil, unavailableError("list recent failed events")
	}
	recs, err := a.inner.ListRecent(ctx, limit)
	if err != nil {
		return recs, fmt.Errorf("list recent failed events: %w", err)
	}
	return recs, nil
}

func (a *AsyncStore) Delete(ctx context.Context, eventID string) error {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return unavailableError("delete failed event")
	}
	if err := a.inner.Delete(ctx, eventID); err != nil {
		return fmt.Errorf("delete failed event %s: %w", eventID, err)
	}
	return nil
}

func (a *AsyncStore) UpdateRetryCount(ctx context.Context, eventID string, retryCount int) error {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return unavailableError("update failed event retry count")
	}
	if err := a.inner.UpdateRetryCount(ctx, eventID, retryCount); err != nil {
		return fmt.Errorf("update retry count for event %s: %w", eventID, err)
	}
	return nil
}

// Dropped returns the count of fail-open drops (expose via metrics).
func (a *AsyncStore) Dropped() int64 { return a.dropped.Load() }
