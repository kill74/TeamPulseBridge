package replayaudit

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
// is dropped fail-open.
var ErrAsyncDropped = errors.New("async store queue full, record dropped")

// asyncSaveTimeout bounds how long a Save waits for the background writer.
// Keep it consistent across async store wrappers and tolerant of CI load.
const asyncSaveTimeout = 5 * time.Second

// ErrStoreUnavailable is returned when the wrapped store is nil (including a
// typed nil from a failed constructor), so the store is disabled.
var ErrStoreUnavailable = errors.New("store unavailable")

func unavailableError(operation string) error {
	return fmt.Errorf("%s: %w", operation, ErrStoreUnavailable)
}

// AsyncStore makes replay-audit writes non-blocking. Admin replay returns
// immediately; persistence happens on a background goroutine with fail-open
// drop accounting.
type AsyncStore struct {
	inner     Store
	ch        chan asyncReq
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

type asyncReq struct {
	ctx    context.Context
	in     SaveInput
	result chan asyncResult
}

type asyncResult struct {
	record Record
	err    error
}

func NewAsyncStore(inner Store, buffer int) *AsyncStore {
	if buffer <= 0 {
		buffer = 512
	}
	a := &AsyncStore{inner: inner, ch: make(chan asyncReq, buffer), closeCh: make(chan struct{}), done: make(chan struct{})}
	go a.run()
	return a
}

// Close drains buffered records then stops the background writer.
func (a *AsyncStore) Close() {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed.Store(true)
		close(a.closeCh)
		a.mu.Unlock()
		<-a.done
	})
}

func (a *AsyncStore) persist(req asyncReq) {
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
	select {
	case req.result <- asyncResult{record: rec, err: err}:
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

func (a *AsyncStore) Save(ctx context.Context, in SaveInput) (Record, error) {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return Record{}, unavailableError("save replay-audit record")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resCh := make(chan asyncResult, 1)
	// Hold RLock across the closed-check and the non-blocking send so Close
	// (Lock) cannot signal shutdown in between and strand this record in a
	// queue nobody drains. The lock is released before waiting on the
	// result, so Close is never blocked by an in-flight Save's latency.
	a.mu.RLock()
	if a.closed.Load() {
		a.mu.RUnlock()
		rec, err := a.inner.Save(ctx, in)
		if err != nil {
			return rec, fmt.Errorf("sync save replay-audit record: %w", err)
		}
		return rec, nil
	}
	select {
	case a.ch <- asyncReq{ctx: ctx, in: in, result: resCh}:
		a.mu.RUnlock()
		select {
		case res := <-resCh:
			return res.record, res.err
		case <-ctx.Done():
			return Record{}, fmt.Errorf("wait for replay-audit save: %w", ctx.Err())
		case <-time.After(asyncSaveTimeout):
			return Record{}, context.DeadlineExceeded
		}
	default:
		a.dropped.Add(1)
		a.mu.RUnlock()
		return Record{}, fmt.Errorf("%w: replay-audit %s/%s", ErrAsyncDropped, in.Source, in.EventID)
	}
}

func (a *AsyncStore) List(ctx context.Context, q ListQuery) (ListResult, error) {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return ListResult{}, unavailableError("list replay-audit records")
	}
	out, err := a.inner.List(ctx, q)
	if err != nil {
		return out, fmt.Errorf("list replay-audit records: %w", err)
	}
	return out, nil
}

func (a *AsyncStore) ListRecent(ctx context.Context, limit int) ([]Record, error) {
	if storeutil.IsNil(a) || storeutil.IsNil(a.inner) {
		return nil, unavailableError("list recent replay-audit records")
	}
	out, err := a.inner.List(ctx, ListQuery{Limit: limit, Sort: SortDesc})
	if err != nil {
		return nil, fmt.Errorf("list recent replay-audit records: %w", err)
	}
	return out.Records, nil
}

func (a *AsyncStore) Dropped() int64 { return a.dropped.Load() }
