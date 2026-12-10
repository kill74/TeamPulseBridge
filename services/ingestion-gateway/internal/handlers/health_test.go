package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const healthInternalDetail = "secret-internal-detail postgres://db.internal:5432"

func TestLivezAlwaysOKWithoutDependencyChecks(t *testing.T) {
	// Publisher and fail store fail hard; liveness must still be 200 ok.
	pub := &adminSnapshotPublisherStub{healthCheckErr: errors.New(healthInternalDetail)}
	store := &adminStoreStub{listErr: errors.New(healthInternalDetail)}
	h := NewHealthCheckerWithRedis(pub, store, nil, NewRedisPingWrapper(func(context.Context) error {
		return errors.New(healthInternalDetail)
	}))

	req := httptest.NewRequest(http.MethodGet, "/livez", nil)
	rr := httptest.NewRecorder()
	h.Livez(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%q", rr.Code, rr.Body.String())
	}
	var payload map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal livez: %v", err)
	}
	if payload["status"] != "ok" || len(payload) != 1 {
		t.Fatalf("unexpected livez payload: %+v", payload)
	}
	if strings.Contains(rr.Body.String(), healthInternalDetail) {
		t.Fatalf("livez leaked dependency error: %q", rr.Body.String())
	}

	// Even a checker with no dependencies at all is live.
	rr2 := httptest.NewRecorder()
	NewHealthChecker(nil, nil, nil).Livez(rr2, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if rr2.Code != http.StatusOK {
		t.Fatalf("expected 200 for empty checker, got %d", rr2.Code)
	}
}

func TestReadyzErrorsAreGeneric(t *testing.T) {
	tests := []struct {
		name string
		h    *HealthChecker
	}{
		{
			name: "no publisher",
			h:    NewHealthChecker(nil, nil, nil),
		},
		{
			name: "queue failure",
			h:    NewHealthChecker(&adminSnapshotPublisherStub{healthCheckErr: errors.New(healthInternalDetail)}, nil, nil),
		},
		{
			name: "redis failure",
			h: NewHealthCheckerWithRedis(&adminSnapshotPublisherStub{}, nil, nil, NewRedisPingWrapper(func(context.Context) error {
				return errors.New(healthInternalDetail)
			})),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
			rr := httptest.NewRecorder()
			tc.h.Readyz(rr, req)

			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503, got %d body=%q", rr.Code, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), healthInternalDetail) || strings.Contains(rr.Body.String(), "db.internal") {
				t.Fatalf("readyz leaked dependency error: %q", rr.Body.String())
			}
			var payload map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal readyz: %v", err)
			}
			if payload["status"] != "not_ready" || payload["error"] != "unavailable" {
				t.Fatalf("unexpected readyz payload: %+v", payload)
			}
		})
	}
}

func TestHealthzComponentErrorsAreGeneric(t *testing.T) {
	pub := &adminSnapshotPublisherStub{healthCheckErr: errors.New(healthInternalDetail)}
	store := &adminStoreStub{listErr: errors.New(healthInternalDetail)}
	h := NewHealthCheckerWithRedis(pub, store, nil, NewRedisPingWrapper(func(context.Context) error {
		return errors.New(healthInternalDetail)
	}))

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	h.Healthz(rr, req)

	if strings.Contains(rr.Body.String(), healthInternalDetail) || strings.Contains(rr.Body.String(), "db.internal") {
		t.Fatalf("healthz leaked dependency error: %q", rr.Body.String())
	}
	var payload struct {
		Status     string                     `json:"status"`
		Components map[string]componentHealth `json:"components"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal healthz: %v body=%q", err, rr.Body.String())
	}
	if payload.Status != "degraded" {
		t.Fatalf("expected degraded, got %q", payload.Status)
	}
	for _, name := range []string{"queue", "fail_store", "redis"} {
		comp, ok := payload.Components[name]
		if !ok {
			t.Fatalf("missing component %q in %+v", name, payload.Components)
		}
		if comp.Error != "unavailable" {
			t.Fatalf("component %q: expected generic error %q, got %q", name, "unavailable", comp.Error)
		}
	}
}

func TestHealthzDisabledPublisherComponentIsGeneric(t *testing.T) {
	h := NewHealthChecker(nil, nil, nil)
	comp := h.checkQueue(context.Background())
	if comp.Error != "unavailable" {
		t.Fatalf("expected generic error, got %q", comp.Error)
	}
}
