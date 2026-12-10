package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"teampulsebridge/services/ingestion-gateway/internal/platform/resilience"
)

var ErrCircuitOpen = resilience.ErrCircuitOpen

type CircuitBreakerPublisher struct {
	wrapped Publisher
	breaker *resilience.CircuitBreaker
	logger  *slog.Logger
}

func NewCircuitBreakerPublisher(wrapped Publisher, breaker *resilience.CircuitBreaker, logger *slog.Logger) *CircuitBreakerPublisher {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &CircuitBreakerPublisher{
		wrapped: wrapped,
		breaker: breaker,
		logger:  logger,
	}
}

func (p *CircuitBreakerPublisher) Publish(ctx context.Context, source string, body []byte, headers map[string]string) error {
	if !p.breaker.Allow() {
		p.logger.Warn("circuit breaker open, rejecting publish", "source", source)
		return ErrCircuitOpen
	}
	// A panic downstream must resolve the probe (record failure) before
	// propagating, otherwise halfOpenInFlight wedges the breaker open.
	defer func() {
		if r := recover(); r != nil {
			p.breaker.RecordFailure()
			panic(r)
		}
	}()
	err := p.wrapped.Publish(ctx, source, body, headers)
	if err != nil {
		// Backpressure (full/throttled) is a load signal, not a downstream
		// fault — don't trip the breaker on it or a burst amplifies into
		// a 30s outage. RecordSuccess resolves a half-open probe (the
		// downstream responded) instead of leaving it stuck in flight.
		if errors.Is(err, ErrQueueFull) || errors.Is(err, ErrQueueThrottled) || errors.Is(err, ErrCircuitOpen) {
			p.breaker.RecordSuccess()
			return fmt.Errorf("circuit breaker wrapped publish: %w", err)
		}
		p.breaker.RecordFailure()
		return fmt.Errorf("circuit breaker wrapped publish: %w", err)
	}
	p.breaker.RecordSuccess()
	return nil
}

func (p *CircuitBreakerPublisher) Close() error {
	_ = p.breaker.Close()
	if err := p.wrapped.Close(); err != nil {
		return fmt.Errorf("circuit breaker wrapped close: %w", err)
	}
	return nil
}

func (p *CircuitBreakerPublisher) HealthCheck(ctx context.Context) error {
	if err := p.wrapped.HealthCheck(ctx); err != nil {
		return fmt.Errorf("circuit breaker wrapped health check: %w", err)
	}
	return nil
}

func (p *CircuitBreakerPublisher) Snapshot() PublisherSnapshot {
	if sp, ok := p.wrapped.(SnapshotProvider); ok {
		return sp.Snapshot()
	}
	return PublisherSnapshot{}
}
