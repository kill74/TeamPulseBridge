package queue_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"teampulsebridge/services/ingestion-gateway/internal/platform/resilience"
	"teampulsebridge/services/ingestion-gateway/internal/queue"
)

type mockPublisher struct {
	err error
}

func (m *mockPublisher) Publish(ctx context.Context, source string, body []byte, headers map[string]string) error {
	return m.err
}

func (m *mockPublisher) Close() error {
	return nil
}

func (m *mockPublisher) HealthCheck(ctx context.Context) error {
	return nil
}

func TestCircuitBreaker(t *testing.T) {
	cb := resilience.NewCircuitBreaker(3, 100*time.Millisecond)
	assert.True(t, cb.Allow())
	assert.Equal(t, "closed", cb.State())

	cb.RecordFailure()
	cb.RecordFailure()
	cb.RecordFailure()

	assert.False(t, cb.Allow())
	assert.Equal(t, "open", cb.State())

	time.Sleep(150 * time.Millisecond)

	assert.True(t, cb.Allow())
	assert.Equal(t, "half-open", cb.State())

	cb.RecordSuccess()
	assert.Equal(t, "closed", cb.State())
}

func TestCircuitBreakerPublisher(t *testing.T) {
	logger := slog.Default()
	mp := &mockPublisher{}
	cb := resilience.NewCircuitBreaker(2, 50*time.Millisecond)
	p := queue.NewCircuitBreakerPublisher(mp, cb, logger)

	// Success
	err := p.Publish(context.Background(), "src", []byte("body"), nil)
	require.NoError(t, err)

	// Failures
	mp.err = errors.New("failing")
	err = p.Publish(context.Background(), "src", []byte("body"), nil)
	require.Error(t, err)
	err = p.Publish(context.Background(), "src", []byte("body"), nil)
	require.Error(t, err)

	// Circuit open
	err = p.Publish(context.Background(), "src", []byte("body"), nil)
	require.Equal(t, resilience.ErrCircuitOpen, err)

	// Wait for half-open
	time.Sleep(100 * time.Millisecond)
	mp.err = nil // Recover
	err = p.Publish(context.Background(), "src", []byte("body"), nil)
	require.NoError(t, err)
	assert.Equal(t, "closed", cb.State())
}

// Regression: a half-open probe whose downstream enqueue is rejected with
// ErrQueueFull must still resolve the probe (RecordSuccess). Previously
// the early return left halfOpenInFlight stuck and wedged the breaker.
func TestCircuitBreakerPublisherHalfOpenProbeResolvesOnQueueFull(t *testing.T) {
	logger := slog.Default()
	mp := &mockPublisher{err: errors.New("downstream down")}
	cb := resilience.NewCircuitBreaker(1, 50*time.Millisecond)
	p := queue.NewCircuitBreakerPublisher(mp, cb, logger)

	err := p.Publish(context.Background(), "src", []byte("body"), nil)
	require.Error(t, err)
	assert.Equal(t, "open", cb.State())

	// Recovery elapses; the probe gets through Allow but downstream is
	// backpressured rather than failing.
	time.Sleep(100 * time.Millisecond)
	mp.err = queue.ErrQueueFull
	err = p.Publish(context.Background(), "src", []byte("body"), nil)
	require.ErrorIs(t, err, queue.ErrQueueFull)
	assert.Equal(t, "closed", cb.State(), "QueueFull probe must resolve the half-open probe")

	// Breaker closed again: normal publishes flow.
	mp.err = nil
	require.NoError(t, p.Publish(context.Background(), "src", []byte("body"), nil))
}

type panickingPublisher struct{}

func (p *panickingPublisher) Publish(context.Context, string, []byte, map[string]string) error {
	panic("downstream exploded")
}

func (p *panickingPublisher) Close() error { return nil }

func (p *panickingPublisher) HealthCheck(context.Context) error { return nil }

// A downstream panic must be recorded as a failure (resolving the probe)
// and then re-panicked.
func TestCircuitBreakerPublisherPanicRecordsFailure(t *testing.T) {
	cb := resilience.NewCircuitBreaker(1, time.Minute)
	p := queue.NewCircuitBreakerPublisher(&panickingPublisher{}, cb, slog.Default())

	require.Panics(t, func() {
		_ = p.Publish(context.Background(), "src", []byte("body"), nil)
	})
	assert.Equal(t, "open", cb.State())
	assert.False(t, cb.Allow())
}
