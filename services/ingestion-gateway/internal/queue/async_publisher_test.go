package queue

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type blockingPublisher struct {
	started chan struct{}
	release chan struct{}

	mu      sync.Mutex
	source  string
	body    []byte
	headers map[string]string
}

func (p *blockingPublisher) Publish(_ context.Context, source string, body []byte, headers map[string]string) error {
	close(p.started)
	<-p.release

	p.mu.Lock()
	defer p.mu.Unlock()
	p.source = source
	p.body = append([]byte(nil), body...)
	p.headers = cloneHeaders(headers)
	return nil
}

func (p *blockingPublisher) Close() error {
	return nil
}

func (p *blockingPublisher) HealthCheck(_ context.Context) error {
	return nil
}

type contextCapturePublisher struct {
	started    chan struct{}
	release    chan struct{}
	ctxErr     error
	publishCtx context.Context
}

func (p *contextCapturePublisher) Publish(ctx context.Context, _ string, _ []byte, _ map[string]string) error {
	p.publishCtx = ctx
	close(p.started)
	<-p.release
	p.ctxErr = ctx.Err()
	return nil
}

func (p *contextCapturePublisher) Close() error { return nil }

func (p *contextCapturePublisher) HealthCheck(_ context.Context) error { return nil }

type concurrentTrackingPublisher struct {
	release chan struct{}
	active  atomic.Int64
	maxSeen atomic.Int64
}

func (p *concurrentTrackingPublisher) Publish(_ context.Context, _ string, _ []byte, _ map[string]string) error {
	active := p.active.Add(1)
	for {
		maxSeen := p.maxSeen.Load()
		if active <= maxSeen || p.maxSeen.CompareAndSwap(maxSeen, active) {
			break
		}
	}
	<-p.release
	p.active.Add(-1)
	return nil
}

func (p *concurrentTrackingPublisher) Close() error { return nil }

func (p *concurrentTrackingPublisher) HealthCheck(_ context.Context) error { return nil }

type scriptedPublisher struct {
	started chan struct{}
	release chan struct{}
	err     error

	once  sync.Once
	mu    sync.Mutex
	calls int
}

func (p *scriptedPublisher) Publish(_ context.Context, _ string, _ []byte, _ map[string]string) error {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	if call == 1 {
		return p.err
	}
	p.once.Do(func() {
		close(p.started)
	})
	<-p.release
	return nil
}

func (p *scriptedPublisher) Close() error {
	return nil
}

func (p *scriptedPublisher) HealthCheck(_ context.Context) error {
	return p.err
}

func TestAsyncPublisherPublishAfterCloseReturnsErrQueueClosed(t *testing.T) {
	t.Parallel()

	p := NewAsyncPublisher(&blockingPublisher{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}, 1, nil)

	require.NoError(t, p.Close())

	err := p.Publish(context.Background(), "github", []byte(`{}`), map[string]string{"X-Test": "1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQueueClosed)
}

// Publish takes ownership of the body slice (caller must not reuse it),
// but headers are still cloned defensively.
func TestAsyncPublisherClonesQueuedHeaders(t *testing.T) {
	t.Parallel()

	inner := &blockingPublisher{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	p := NewAsyncPublisher(inner, 1, nil)

	body := []byte(`{"status":"ok"}`)
	headers := map[string]string{"X-Test": "original"}

	require.NoError(t, p.Publish(context.Background(), "github", body, headers))
	<-inner.started

	headers["X-Test"] = "mutated"
	headers["X-New"] = "added"

	close(inner.release)
	require.NoError(t, p.Close())

	inner.mu.Lock()
	defer inner.mu.Unlock()
	assert.Equal(t, "github", inner.source)
	assert.Equal(t, map[string]string{"X-Test": "original"}, inner.headers)
}

func TestAsyncPublisherPropagatesDeadlineFromRequestContext(t *testing.T) {
	inner := &contextCapturePublisher{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	p := NewAsyncPublisherWithOptions(inner, 1, nil, AsyncPublisherOptions{WorkerCount: 1})

	deadline := time.Now().Add(30 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	require.NoError(t, p.Publish(ctx, "github", []byte(`{}`), nil))
	<-inner.started
	close(inner.release)
	require.NoError(t, p.Close())

	// Worker budget is 10s: inner deadline is min(request deadline, 10s budget).
	innerCtxDeadline, ok := inner.publishCtx.Deadline()
	assert.True(t, ok, "inner publisher should have a deadline")
	assert.WithinDuration(t, time.Now().Add(10*time.Second), innerCtxDeadline, 2*time.Second)
}

func TestAsyncPublisherProcessesEventsWithMultipleWorkers(t *testing.T) {
	inner := &concurrentTrackingPublisher{release: make(chan struct{})}
	p := NewAsyncPublisherWithOptions(inner, 3, nil, AsyncPublisherOptions{WorkerCount: 3})

	for i := 0; i < 3; i++ {
		require.NoError(t, p.Publish(context.Background(), "github", []byte(`{}`), nil))
	}

	require.Eventually(t, func() bool {
		return inner.maxSeen.Load() == 3
	}, time.Second, 10*time.Millisecond)

	close(inner.release)
	require.NoError(t, p.Close())
}

func TestAsyncPublisherAdaptiveBackpressureThrottlesUnderFailureBudgetBurn(t *testing.T) {
	t.Parallel()

	inner := &scriptedPublisher{
		started: make(chan struct{}),
		release: make(chan struct{}),
		err:     errors.New("downstream publish failed"),
	}
	p := NewAsyncPublisherWithOptions(inner, 4, nil, AsyncPublisherOptions{
		WorkerCount: 1,
		Backpressure: BackpressureConfig{
			Enabled:               true,
			SoftLimitRatio:        0.50,
			HardLimitRatio:        0.95,
			FailureRatioThreshold: 0.25,
			FailureWindow:         4,
			MinSamples:            1,
		},
	})

	require.NoError(t, p.Publish(context.Background(), "github", []byte(`{"id":1}`), nil))

	require.Eventually(t, func() bool {
		return p.Snapshot().RecentSamples == 1 && p.Snapshot().FailureRatio >= 1
	}, time.Second, 10*time.Millisecond)

	require.NoError(t, p.Publish(context.Background(), "github", []byte(`{"id":2}`), nil))
	<-inner.started

	require.NoError(t, p.Publish(context.Background(), "github", []byte(`{"id":3}`), nil))
	require.NoError(t, p.Publish(context.Background(), "github", []byte(`{"id":4}`), nil))
	require.NoError(t, p.Publish(context.Background(), "github", []byte(`{"id":5}`), nil))

	err := p.Publish(context.Background(), "github", []byte(`{"id":6}`), nil)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrQueueThrottled)

	close(inner.release)
	require.NoError(t, p.Close())
}

type fastCountingPublisher struct {
	calls atomic.Int64
}

func (p *fastCountingPublisher) Publish(_ context.Context, _ string, _ []byte, _ map[string]string) error {
	p.calls.Add(1)
	return nil
}

func (p *fastCountingPublisher) Close() error { return nil }

func (p *fastCountingPublisher) HealthCheck(_ context.Context) error { return nil }

// Regression: Publish must never send on a closed channel when Close races
// publishers (previously a check-then-unlock-then-send TOCTOU in both the
// fast and backpressure paths). Run with -race.
func TestAsyncPublisherConcurrentPublishAndClose(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		backpress bool
	}{
		{name: "backpressure disabled"},
		{name: "backpressure enabled", backpress: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner := &fastCountingPublisher{}
			opts := AsyncPublisherOptions{WorkerCount: 4}
			opts.Backpressure.Enabled = tc.backpress
			p := NewAsyncPublisherWithOptions(inner, 16, nil, opts)

			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < 250; j++ {
						err := p.Publish(context.Background(), "github", []byte(`{}`), nil)
						if err != nil && !errors.Is(err, ErrQueueClosed) && !errors.Is(err, ErrQueueFull) && !errors.Is(err, ErrQueueThrottled) {
							t.Errorf("unexpected publish error: %v", err)
							return
						}
					}
				}()
			}

			closeDone := make(chan error, 1)
			go func() { closeDone <- p.Close() }()

			wg.Wait()
			require.NoError(t, <-closeDone)

			// Second Close must return promptly with the cached result.
			second := make(chan error, 1)
			go func() { second <- p.Close() }()
			select {
			case err := <-second:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("second Close hung")
			}

			require.ErrorIs(t, p.Publish(context.Background(), "github", []byte(`{}`), nil), ErrQueueClosed)
		})
	}
}

type ctxDoneErrorPublisher struct{}

func (p *ctxDoneErrorPublisher) Publish(ctx context.Context, _ string, _ []byte, _ map[string]string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (p *ctxDoneErrorPublisher) Close() error { return nil }

func (p *ctxDoneErrorPublisher) HealthCheck(_ context.Context) error { return nil }

// Regression: OnDLQ must receive a fresh (non-expired) context, not the
// publish context whose deadline the failed publish just consumed.
func TestAsyncPublisherDLQGetsFreshContext(t *testing.T) {
	type captured struct {
		err         error
		hasDeadline bool
	}
	seen := make(chan captured, 1)
	hooks := AsyncPublisherHooks{
		OnDLQ: func(ctx context.Context, _ string, _ []byte, _ map[string]string, _ error) {
			_, hasDeadline := ctx.Deadline()
			seen <- captured{err: ctx.Err(), hasDeadline: hasDeadline}
		},
	}
	p := NewAsyncPublisherWithOptions(&ctxDoneErrorPublisher{}, 1, nil, AsyncPublisherOptions{WorkerCount: 1, Hooks: hooks})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, p.Publish(ctx, "github", []byte(`{}`), nil))

	select {
	case got := <-seen:
		require.NoError(t, got.err, "OnDLQ context must not be expired")
		assert.True(t, got.hasDeadline, "OnDLQ context should carry a fresh deadline")
	case <-time.After(10 * time.Second):
		t.Fatal("OnDLQ was not called")
	}
	require.NoError(t, p.Close())
}
