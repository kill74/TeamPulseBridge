package failstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"teampulsebridge/services/ingestion-gateway/internal/platform/resilience"
	"teampulsebridge/services/ingestion-gateway/internal/platform/storeutil"
)

type CircuitBreakerStore struct {
	wrapped Store
	breaker *resilience.CircuitBreaker
	logger  *slog.Logger
}

func NewCircuitBreakerStore(wrapped Store, breaker *resilience.CircuitBreaker, logger *slog.Logger) *CircuitBreakerStore {
	return &CircuitBreakerStore{
		wrapped: wrapped,
		breaker: breaker,
		logger:  logger,
	}
}

func (s *CircuitBreakerStore) Save(ctx context.Context, in SaveInput) (FailedEvent, error) {
	if storeutil.IsNil(s) || storeutil.IsNil(s.wrapped) {
		return FailedEvent{}, unavailableError("save failed event (circuit breaker)")
	}
	result, err := resilience.Execute(ctx, s.breaker, func(ctx context.Context) (FailedEvent, error) {
		return s.wrapped.Save(ctx, in)
	})
	if err != nil {
		s.logBreakerFastFail("save", in.Source, in.EventID, err)
		return FailedEvent{}, fmt.Errorf("circuit breaker save: %w", err)
	}
	return result, nil
}

func (s *CircuitBreakerStore) GetByID(ctx context.Context, eventID string) (FailedEvent, error) {
	if storeutil.IsNil(s) || storeutil.IsNil(s.wrapped) {
		return FailedEvent{}, unavailableError("get failed event (circuit breaker)")
	}
	// Reads go through the breaker too: when the backend is failing, admin
	// list/detail and health-check reads would otherwise hammer it at full
	// rate while the breaker is open for writes.
	event, err := resilience.Execute(ctx, s.breaker, func(ctx context.Context) (FailedEvent, error) {
		return s.wrapped.GetByID(ctx, eventID)
	})
	if err != nil {
		s.logBreakerFastFail("get", "", eventID, err)
		return FailedEvent{}, fmt.Errorf("circuit breaker get by id: %w", err)
	}
	return event, nil
}

func (s *CircuitBreakerStore) ListRecent(ctx context.Context, limit int) ([]FailedEvent, error) {
	if storeutil.IsNil(s) || storeutil.IsNil(s.wrapped) {
		return nil, unavailableError("list recent failed events (circuit breaker)")
	}
	events, err := resilience.Execute(ctx, s.breaker, func(ctx context.Context) ([]FailedEvent, error) {
		return s.wrapped.ListRecent(ctx, limit)
	})
	if err != nil {
		s.logBreakerFastFail("list", "", "", err)
		return nil, fmt.Errorf("circuit breaker list recent: %w", err)
	}
	return events, nil
}

func (s *CircuitBreakerStore) Delete(ctx context.Context, eventID string) error {
	if storeutil.IsNil(s) || storeutil.IsNil(s.wrapped) {
		return unavailableError("delete failed event (circuit breaker)")
	}
	_, err := resilience.Execute(ctx, s.breaker, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.wrapped.Delete(ctx, eventID)
	})
	if err != nil {
		return fmt.Errorf("circuit breaker delete: %w", err)
	}
	return nil
}

func (s *CircuitBreakerStore) UpdateRetryCount(ctx context.Context, eventID string, retryCount int) error {
	if storeutil.IsNil(s) || storeutil.IsNil(s.wrapped) {
		return unavailableError("update failed event retry count (circuit breaker)")
	}
	_, err := resilience.Execute(ctx, s.breaker, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.wrapped.UpdateRetryCount(ctx, eventID, retryCount)
	})
	if err != nil {
		s.logBreakerFastFail("update-retry-count", "", eventID, err)
		return fmt.Errorf("circuit breaker update retry count: %w", err)
	}
	return nil
}

// logBreakerFastFail records a fast-fail caused by an OPEN breaker (not a
// backend error), so operators can see dropped failed-event writes while
// the circuit is open instead of only inferring them from missing records.
func (s *CircuitBreakerStore) logBreakerFastFail(op, source, eventID string, err error) {
	if s == nil || s.logger == nil || !errors.Is(err, resilience.ErrCircuitOpen) {
		return
	}
	s.logger.Warn("failed-event store operation fast-failed: circuit breaker open",
		"operation", op,
		"source", source,
		"event_id", eventID,
	)
}
