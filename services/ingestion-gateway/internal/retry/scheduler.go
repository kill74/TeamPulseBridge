package retry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"teampulsebridge/services/ingestion-gateway/internal/failstore"
	"teampulsebridge/services/ingestion-gateway/internal/queue"
)

type Scheduler struct {
	store      failstore.Store
	publisher  queue.Publisher
	logger     *slog.Logger
	maxRetries int
	interval   time.Duration
	workers    int
	ticker     *time.Ticker
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	mu         sync.Mutex
	running    bool
	stopped    bool
	onRetry    func(ctx context.Context, source string, success bool, attempt int)
	leader     *LeaderElection
}

type SchedulerOptions struct {
	MaxRetries     int
	Interval       time.Duration
	Workers        int
	OnRetry        func(ctx context.Context, source string, success bool, attempt int)
	LeaderElection *LeaderElection
}

func NewScheduler(store failstore.Store, publisher queue.Publisher, logger *slog.Logger, opts SchedulerOptions) *Scheduler {
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.Interval <= 0 {
		opts.Interval = 10 * time.Second
	}
	if opts.Workers <= 0 {
		opts.Workers = 8
	}
	if opts.Workers > 32 {
		opts.Workers = 32
	}

	return &Scheduler{
		store:      store,
		publisher:  publisher,
		logger:     logger,
		maxRetries: opts.MaxRetries,
		interval:   opts.Interval,
		workers:    opts.Workers,
		onRetry:    opts.OnRetry,
		leader:     opts.LeaderElection,
	}
}

func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running || s.stopped {
		return
	}

	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.running = true
	// Jitter the tick (0-20%) so N replicas don't fire together (thundering herd).
	jittered := s.interval + time.Duration(rand.Float64()*0.2*float64(s.interval))
	s.ticker = time.NewTicker(jittered)
	s.wg.Add(1)
	go s.run(runCtx)
}

func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.running || s.stopped {
		s.mu.Unlock()
		s.wg.Wait()
		return
	}
	s.running = false
	s.stopped = true
	if s.ticker != nil {
		s.ticker.Stop()
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()

	s.wg.Wait()
}

func (s *Scheduler) run(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-s.ticker.C:
			if s.leader != nil {
				if s.leader.IsLeader(ctx) {
					if !s.leader.Renew(ctx) {
						s.logger.Warn("failed to renew leader lease")
						continue
					}
				} else if !s.leader.TryClaim(ctx) {
					continue
				}
			}
			s.processRetries(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (s *Scheduler) processRetries(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	events, err := s.store.ListRecent(ctx, 50)
	if err != nil {
		s.logger.Error("failed to list events for retry", "error", err)
		return
	}

	// Bounded worker pool: previously sequential 1+2*N RTTs blocked the next tick.
	sem := make(chan struct{}, s.workers)
	var wg sync.WaitGroup
	for _, event := range events {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		default:
		}

		if event.RetryCount >= s.maxRetries {
			s.logger.Info("max retries exceeded, deleting exhausted event",
				"event_id", event.EventID,
				"retry_count", event.RetryCount,
				"max_retries", s.maxRetries,
			)
			if delErr := s.store.Delete(ctx, event.EventID); delErr != nil {
				s.logger.Error("failed to delete exhausted retry event",
					"event_id", event.EventID,
					"error", delErr,
				)
			}
			continue
		}

		backoff := s.calculateBackoff(event.RetryCount, s.interval)
		if time.Since(event.FailedAt) < backoff {
			continue
		}

		// Ctx-aware semaphore acquire: a bare sem send blocks the loop
		// (and, via wg.Wait at the end, the Stop/tick path) for as long as
		// all workers are busy, even after ctx is cancelled. Bail out and
		// wait for in-flight retries instead of acquiring new ones.
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(ev failstore.FailedEvent) {
			defer wg.Done()
			defer func() { <-sem }()
			// A panicking publisher/store must not crash the scheduler
			// goroutine (and, with it, the whole process tick loop).
			defer func() {
				if r := recover(); r != nil && s.logger != nil {
					s.logger.Error("retry panicked; recovered",
						"event_id", ev.EventID,
						"source", ev.Source,
						"panic", r,
					)
				}
			}()
			s.retryEvent(ctx, ev)
		}(event)
	}
	wg.Wait()
}

func (s *Scheduler) retryEvent(ctx context.Context, event failstore.FailedEvent) {
	nextRetries := event.RetryCount + 1

	if nextRetries > s.maxRetries {
		s.logger.Info("max retries exceeded, deleting event",
			"event_id", event.EventID,
			"max_retries", s.maxRetries,
		)
		if delErr := s.store.Delete(ctx, event.EventID); delErr != nil {
			s.logger.Error("failed to delete exhausted retry event",
				"event_id", event.EventID,
				"error", delErr,
			)
		}
		return
	}

	headers := make(map[string]string, len(event.Headers)+1)
	for k, v := range event.Headers {
		headers[k] = v
	}
	headers["X-Retry-Count"] = fmt.Sprintf("%d", nextRetries)

	err := s.publisher.Publish(ctx, event.Source, event.Body, headers)

	success := err == nil
	if s.onRetry != nil {
		s.onRetry(ctx, event.Source, success, nextRetries)
	}

	switch {
	case success:
		s.logger.Info("event retried successfully, removing from store",
			"event_id", event.EventID,
			"source", event.Source,
			"attempt", nextRetries,
		)
		if delErr := s.store.Delete(ctx, event.EventID); delErr != nil {
			s.logger.Error("failed to delete successfully retried event",
				"event_id", event.EventID,
				"error", delErr,
			)
		}
	case isContextCancellation(err):
		// The tick deadline (or shutdown) cancelled the publish; the event
		// never actually failed. Do not burn retry budget for it, otherwise
		// events get deleted after maxRetries cancellations without ever
		// reaching the publisher.
		s.logger.Warn("event retry cancelled, keeping event for next tick",
			"event_id", event.EventID,
			"source", event.Source,
			"attempt", nextRetries,
			"error", err,
		)
	default:
		s.logger.Warn("event retry failed, updating retry count",
			"event_id", event.EventID,
			"source", event.Source,
			"attempt", nextRetries,
			"error", err,
		)
		if updErr := s.store.UpdateRetryCount(ctx, event.EventID, nextRetries); updErr != nil {
			s.logger.Error("failed to update retry count",
				"event_id", event.EventID,
				"error", updErr,
			)
		}
	}
}

// isContextCancellation reports whether err is a cancellation/deadline
// artifact of the scheduler's own tick context rather than a genuine
// publish failure. Publishers may wrap the context error, so unwrap the
// chain before comparing.
func isContextCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (s *Scheduler) calculateBackoff(retryCount int, baseInterval time.Duration) time.Duration {
	if retryCount < 0 {
		retryCount = 0
	}

	exp := math.Pow(2, float64(retryCount))
	backoff := time.Duration(float64(baseInterval) * exp)

	jitter := time.Duration(rand.Float64() * float64(baseInterval))
	backoff += jitter

	maxBackoff := 5 * time.Minute
	if backoff > maxBackoff {
		backoff = maxBackoff
	}

	return backoff
}
