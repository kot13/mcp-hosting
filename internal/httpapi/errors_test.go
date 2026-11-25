package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/security"
)

func testServer() *Server {
	return &Server{deps: Deps{
		Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}}
}

func TestMapError(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   ErrorCode
	}{
		{name: "unauthenticated", err: security.ErrUnauthenticated, wantStatus: 401, wantCode: CodeUnauthorized},
		{name: "forbidden", err: security.ErrForbidden, wantStatus: 403, wantCode: CodeForbidden},
		{name: "site not found", err: site.ErrNotFound, wantStatus: 404, wantCode: CodeNotFound},
		{name: "model not found", err: model.ErrNotFound, wantStatus: 404, wantCode: CodeNotFound},
		{name: "idempotency conflict", err: site.ErrIdempotencyConflict, wantStatus: 409, wantCode: CodeConflict},
		{name: "slug taken", err: site.ErrSlugTaken, wantStatus: 409, wantCode: CodeConflict},
		{name: "no changes", err: site.ErrNoChanges, wantStatus: 400, wantCode: CodeValidation},
		{name: "validation", err: &site.ValidationError{Field: "slug", Reason: "invalid"}, wantStatus: 400, wantCode: CodeValidation},
		{name: "unavailable", err: errUnavailable("migrations_failed"), wantStatus: 503, wantCode: CodeUnavailable},
		{name: "unknown becomes internal", err: errors.New("SQL logic error: no such table: secret"), wantStatus: 500, wantCode: CodeInternal},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			mapped := mapError(testCase.err)
			if mapped.Status != testCase.wantStatus || mapped.Code != testCase.wantCode {
				t.Fatalf("mapError = %d/%s, want %d/%s", mapped.Status, mapped.Code, testCase.wantStatus, testCase.wantCode)
			}
		})
	}
}

func TestValidationErrorDetails(t *testing.T) {
	mapped := mapError(&site.ValidationError{Field: "slug", Reason: "is reserved by the platform"})
	if mapped.Details["field"] != "slug" {
		t.Fatalf("details = %v", mapped.Details)
	}
}

func requestWithRequestID(id string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	return request.WithContext(withRequestID(context.Background(), id))
}

func TestWriteErrorContract(t *testing.T) {
	server := testServer()

	recorder := httptest.NewRecorder()
	server.writeError(recorder, requestWithRequestID("req_abc123"), &site.ValidationError{Field: "name", Reason: "must not be empty"})
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("content type = %q", got)
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("management errors must not be cached")
	}
	if recorder.Header().Get("X-Request-Id") != "req_abc123" {
		t.Fatal("request id header is missing")
	}

	var body map[string]map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	envelope := body["error"]
	if envelope["code"] != "validation_failed" || envelope["request_id"] != "req_abc123" {
		t.Fatalf("envelope = %v", envelope)
	}
	if envelope["message"] == "" {
		t.Fatal("message is required")
	}
	details, ok := envelope["details"].(map[string]any)
	if !ok || details["field"] != "name" {
		t.Fatalf("details = %v", envelope["details"])
	}
}

func TestWriteErrorHidesInternalDetails(t *testing.T) {
	server := testServer()
	recorder := httptest.NewRecorder()
	server.writeError(recorder, requestWithRequestID("req_1"), errors.New("SQL logic error: no such table: tokens (secret token value mch_leak)"))

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	for _, forbidden := range []string{"SQL", "no such table", "mch_leak", "secret"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("internal error leaked %q in %s", forbidden, body)
		}
	}
	if !strings.Contains(body, `"code":"internal"`) {
		t.Fatalf("unexpected body: %s", body)
	}
}

func TestRateLimiter(t *testing.T) {
	now := int64(0)
	limiter := newRateLimiter(2, time.Minute, func() time.Time { return time.Unix(now, 0) })

	if !limiter.Allow("principal:a") || !limiter.Allow("principal:a") {
		t.Fatal("first two requests must be allowed")
	}
	if limiter.Allow("principal:a") {
		t.Fatal("third request must be limited")
	}
	if !limiter.Allow("principal:b") {
		t.Fatal("limits must be per key")
	}
	now = 61
	if !limiter.Allow("principal:a") {
		t.Fatal("a new window must reset the limit")
	}

	disabled := newRateLimiter(0, time.Minute, nil)
	for i := 0; i < 100; i++ {
		if !disabled.Allow("any") {
			t.Fatal("limit 0 must disable limiting")
		}
	}
}
