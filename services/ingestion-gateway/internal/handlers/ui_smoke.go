package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"teampulsebridge/services/ingestion-gateway/internal/httpx"
)

const (
	uiSmokeMaxBodyBytes         = 256 * 1024
	uiSmokeResponseBodyMaxBytes = 16 * 1024
	uiSmokeMaxRequestsPerMinute = 20
)

type uiSmokeRequest struct {
	Endpoint string            `json:"endpoint"`
	Payload  json.RawMessage   `json:"payload"`
	Headers  map[string]string `json:"headers"`
}

type uiSmokeResponse struct {
	Endpoint string            `json:"endpoint"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`
	Body     string            `json:"body"`
}

func isAllowedSmokeEndpoint(endpoint string) bool {
	switch endpoint {
	case "/webhooks/slack", "/webhooks/teams", "/webhooks/github", "/webhooks/gitlab":
		return true
	default:
		return false
	}
}

func sanitizeUISmokeHeaders(headers map[string]string) map[string]string {
	clean := map[string]string{}
	for k, v := range headers {
		key := strings.TrimSpace(k)
		value := strings.TrimSpace(v)
		if key == "" || value == "" {
			continue
		}
		lower := strings.ToLower(key)
		// Denylist: credentials/identity headers, plus proxy/trace headers a
		// smoke caller must never spoof into the internal request (the
		// forwarded-for/real-ip values would poison ClientIP attribution
		// and the request-id would forge trace correlation).
		if lower == "authorization" || lower == "cookie" || lower == "x-operator" || lower == "x-user" ||
			lower == "x-forwarded-for" || lower == "x-real-ip" || lower == "x-request-id" || lower == "x-real-id" {
			continue
		}
		if lower == "content-type" || strings.HasPrefix(lower, "x-") {
			clean[key] = value
		}
	}
	if _, ok := clean["Content-Type"]; !ok {
		clean["Content-Type"] = "application/json"
	}
	return clean
}

// NewUISmokeTestProxy returns an internal proxy for controlled webhook smoke testing.
// It accepts a wrappedHandler that includes the full middleware chain (rate limiting, auth, etc.)
// to ensure smoke tests accurately represent production traffic patterns.
func NewUISmokeTestProxy(wrappedHandler http.Handler, trustedProxyCIDRs []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		setUISecurityHeaders(w)
		w.Header().Set("Cache-Control", "no-store")

		// The smoke proxy always issues an internal POST; accepting other
		// methods would let a caller drive the wrapped handler with
		// GET/PUT/DELETE semantics it never asked for.
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
				"error": "method not allowed",
			})
			return
		}

		if !allowUISmokeRequest(httpx.ClientIP(r, trustedProxyCIDRs), time.Now().UTC()) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error": "rate limit exceeded for UI smoke tests",
			})
			return
		}

		bodyReader := io.LimitReader(r.Body, uiSmokeMaxBodyBytes)
		defer func() {
			_ = r.Body.Close()
		}()

		var req uiSmokeRequest
		if err := json.NewDecoder(bodyReader).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}

		req.Endpoint = strings.TrimSpace(req.Endpoint)
		if !isAllowedSmokeEndpoint(req.Endpoint) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "endpoint not allowed"})
			return
		}
		if len(req.Payload) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payload is required"})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()

		internalReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.Endpoint, bytes.NewReader(req.Payload))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build internal request"})
			return
		}
		internalReq.RemoteAddr = r.RemoteAddr
		for k, v := range sanitizeUISmokeHeaders(req.Headers) {
			internalReq.Header.Set(k, v)
		}

		rr := httptest.NewRecorder()
		wrappedHandler.ServeHTTP(rr, internalReq)

		respBody := rr.Body.String()
		if len(respBody) > uiSmokeResponseBodyMaxBytes {
			respBody = respBody[:uiSmokeResponseBodyMaxBytes] + "\n...truncated"
		}

		resp := uiSmokeResponse{
			Endpoint: req.Endpoint,
			Status:   rr.Code,
			Headers: map[string]string{
				"Content-Type": rr.Header().Get("Content-Type"),
				"X-Request-Id": rr.Header().Get("X-Request-Id"),
			},
			Body: respBody,
		}

		writeJSON(w, http.StatusOK, resp)
	}
}
