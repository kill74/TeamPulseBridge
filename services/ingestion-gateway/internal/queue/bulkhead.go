package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type SourcePublisher struct {
	queue  *AsyncPublisher
	source string
}

type BulkheadPublisher struct {
	mu              sync.RWMutex
	sources         map[string]*SourcePublisher
	logger          *slog.Logger
	bufferPerSource int
	maxSources      int
	inner           Publisher
	options         AsyncPublisherOptions
	softLimit       int
	hardLimit       int
	// cachedAgg avoids O(N) Snapshot work on every metrics scrape. A single
	// atomic.Value holds both the snapshot and its timestamp so readers
	// never observe a mismatched pair.
	cachedAgg  atomic.Value // bulkheadSnapshotCache
	allowedSet map[string]struct{}
	closed     atomic.Bool
	closeOnce  sync.Once
	closeErr   error
}

type bulkheadSnapshotCache struct {
	snapshot PublisherSnapshot
	at       time.Time
}

// allowedSources is the closed set of webhook sources. Unknown sources are
// routed to a shared "other" queue so attacker-controlled cardinality can't
// leak goroutines/channels.
var allowedSources = map[string]struct{}{
	"slack":  {},
	"github": {},
	"gitlab": {},
	"teams":  {},
}

func NewBulkheadPublisher(inner Publisher, bufferPerSource int, logger *slog.Logger, options AsyncPublisherOptions) *BulkheadPublisher {
	return NewBulkheadPublisherWithMaxSources(inner, bufferPerSource, logger, options, 8)
}

func NewBulkheadPublisherWithMaxSources(inner Publisher, bufferPerSource int, logger *slog.Logger, options AsyncPublisherOptions, maxSources int) *BulkheadPublisher {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if bufferPerSource <= 0 {
		bufferPerSource = 1
	}
	if maxSources <= 0 {
		maxSources = 8
	}
	options = options.withDefaults()

	return &BulkheadPublisher{
		sources:         make(map[string]*SourcePublisher),
		logger:          logger,
		bufferPerSource: bufferPerSource,
		maxSources:      maxSources,
		inner:           inner,
		options:         options,
		softLimit:       limitFromRatio(bufferPerSource, options.Backpressure.SoftLimitRatio),
		hardLimit:       limitFromRatio(bufferPerSource, options.Backpressure.HardLimitRatio),
		allowedSet:      allowedSources,
	}
}

func (b *BulkheadPublisher) normalizeSource(source string) string {
	s := strings.ToLower(strings.TrimSpace(source))
	if _, ok := b.allowedSet[s]; ok {
		return s
	}
	return "other"
}

// GetOrCreateSource returns the per-source queue, creating it on first
// use. It returns nil once the bulkhead is closed.
func (b *BulkheadPublisher) GetOrCreateSource(source string) *SourcePublisher {
	if b.closed.Load() {
		return nil
	}
	source = b.normalizeSource(source)

	b.mu.RLock()
	sp, ok := b.sources[source]
	if !ok && len(b.sources) >= b.maxSources && source != "other" {
		// At capacity: fall back to the shared "other" bucket instead of
		// leaking a queue. If "other" does not exist yet, create this
		// queue as "other" (allowed as the last bucket).
		if other, otherOK := b.sources["other"]; otherOK {
			sp, ok = other, true
		} else {
			source = "other"
		}
	}
	b.mu.RUnlock()
	if ok {
		return sp
	}
	if b.closed.Load() {
		return nil
	}

	queue := NewAsyncPublisherWithOptions(b.inner, b.bufferPerSource, b.logger, b.options)

	b.mu.Lock()
	if b.closed.Load() {
		b.mu.Unlock()
		_ = queue.Close()
		return nil
	}
	if sp, ok = b.sources[source]; ok {
		b.mu.Unlock()
		_ = queue.Close()
		return sp
	}
	if len(b.sources) >= b.maxSources && source != "other" {
		if other, otherOK := b.sources["other"]; otherOK {
			b.mu.Unlock()
			_ = queue.Close()
			return other
		}
		// Still allow creation of "other" as the last bucket; the
		// freshly created queue is inserted below (not closed).
		source = "other"
		if sp, ok = b.sources[source]; ok {
			b.mu.Unlock()
			_ = queue.Close()
			return sp
		}
	}

	sp = &SourcePublisher{
		queue:  queue,
		source: source,
	}
	b.sources[source] = sp
	b.mu.Unlock()

	b.logger.Info("bulkhead source queue created", "source", source, "buffer", b.bufferPerSource)
	return sp
}

func (b *BulkheadPublisher) Publish(ctx context.Context, source string, body []byte, headers map[string]string) error {
	if b.closed.Load() {
		return ErrQueueClosed
	}
	sp := b.GetOrCreateSource(source)
	if sp == nil {
		return ErrQueueClosed
	}
	// Single enqueue attempt: AsyncPublisher.Publish already enforces
	// hard/soft backpressure atomically. The old double Snapshot() (here +
	// inside) cost 2-3 mutex takes per webhook.
	err := sp.queue.Publish(ctx, sp.source, body, headers)
	if err != nil {
		if b.options.Hooks.OnPublish != nil {
			// Zero snapshot: hooks must not rely on it (the in-repo
			// consumer ignores it); avoids a statsMu lock on the
			// request goroutine per publish.
			b.options.Hooks.OnPublish(safeContext(ctx), sp.source, "failed", PublisherSnapshot{})
		}
		return err
	}

	if b.options.Hooks.OnPublish != nil {
		b.options.Hooks.OnPublish(safeContext(ctx), sp.source, "queued", PublisherSnapshot{})
	}
	return nil
}

func (b *BulkheadPublisher) Close() error {
	b.closeOnce.Do(func() {
		// Mark closed under the write lock before snapshotting so no new
		// queue can be inserted after the snapshot (it would leak workers).
		b.mu.Lock()
		b.closed.Store(true)
		queues := make([]*SourcePublisher, 0, len(b.sources))
		for _, sp := range b.sources {
			queues = append(queues, sp)
		}
		b.mu.Unlock()

		// Close outside the lock (Publish/GetOrCreateSource aren't blocked
		// for the drain), concurrently: drains are independent and each
		// queue bounds its own wait.
		var wg sync.WaitGroup
		var mu sync.Mutex
		var errs []error
		for _, sp := range queues {
			wg.Add(1)
			go func(sp *SourcePublisher) {
				defer wg.Done()
				if err := sp.queue.Close(); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("source %s: %w", sp.source, err))
					mu.Unlock()
					b.logger.Error("bulkhead source queue close failed", "source", sp.source, "error", err)
				}
			}(sp)
		}
		wg.Wait()
		b.closeErr = errors.Join(errs...)
	})
	return b.closeErr
}

func (b *BulkheadPublisher) Snapshot() PublisherSnapshot {
	// Cache aggregate for 5s so Prometheus scrapes don't pay O(N) each time.
	if v := b.cachedAgg.Load(); v != nil {
		if cached, ok := v.(bulkheadSnapshotCache); ok && time.Since(cached.at) < 5*time.Second {
			return cached.snapshot
		}
	}
	snapshots := b.SourceSnapshots()
	aggregate := PublisherSnapshot{}
	var weightedFailures float64
	for _, snapshot := range snapshots {
		aggregate.Depth += snapshot.Depth
		aggregate.Capacity += snapshot.Capacity
		aggregate.RecentSamples += snapshot.RecentSamples
		weightedFailures += snapshot.FailureRatio * float64(snapshot.RecentSamples)
	}
	if aggregate.Capacity > 0 {
		aggregate.UsageRatio = clampRatio(float64(aggregate.Depth) / float64(aggregate.Capacity))
	}
	if aggregate.RecentSamples > 0 {
		aggregate.FailureRatio = clampRatio(weightedFailures / float64(aggregate.RecentSamples))
	}
	b.cachedAgg.Store(bulkheadSnapshotCache{snapshot: aggregate, at: time.Now()})
	return aggregate
}

func (b *BulkheadPublisher) SourceSnapshots() map[string]PublisherSnapshot {
	b.mu.RLock()
	defer b.mu.RUnlock()

	snapshots := make(map[string]PublisherSnapshot, len(b.sources))
	for source, sp := range b.sources {
		snapshots[source] = sp.queue.Snapshot()
	}
	return snapshots
}

func (b *BulkheadPublisher) HealthCheck(ctx context.Context) error {
	if err := b.inner.HealthCheck(ctx); err != nil {
		return fmt.Errorf("inner publisher health check: %w", err)
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	for source, sp := range b.sources {
		if err := sp.queue.HealthCheck(ctx); err != nil {
			return fmt.Errorf("source queue %s unhealthy: %w", source, err)
		}
	}
	return nil
}

func limitFromRatio(capacity int, ratio float64) int {
	if capacity <= 0 {
		return 1
	}
	if ratio <= 0 {
		return 1
	}
	limit := int(math.Ceil(float64(capacity) * ratio))
	if limit < 1 {
		return 1
	}
	if limit > capacity {
		return capacity
	}
	return limit
}
