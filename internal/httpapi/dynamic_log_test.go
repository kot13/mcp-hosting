package httpapi

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/dynamic/render"
)

// F6: render errors can quote record values (money quotes a rejected currency
// code). The operator log must carry a stable code, never the value
// (FR-281: logs contain site/release, route name, a stable error code,
// duration and request_id — no data).
func TestRenderFailureIsLoggedAsAStableCode(t *testing.T) {
	// The error the renderer produces for {{ money .price "EURR" }}: the
	// record's currency value is embedded in the message.
	renderErr := fmt.Errorf("render: execute %q: %w: %q", "pages/p.html", render.ErrUnknownCurrency, "EUR-SECRET-CURRENCY")

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logDynamicFailure(logger, dynamicFailure{
		Event:       eventRenderFailed,
		RequestID:   "req-1",
		SiteID:      "site_1",
		Route:       "post",
		ReleaseID:   "dep_1",
		Error:       renderErr,
		StatusClass: "5xx",
	})

	out := buf.String()
	for _, leaked := range []string{"EUR-SECRET-CURRENCY", "money"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("log leaked %q: %s", leaked, out)
		}
	}
	for _, want := range []string{`"error_code":"render_failed"`, `"route":"post"`, `"request_id":"req-1"`, `"site_id":"site_1"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("log is missing %s: %s", want, out)
		}
	}
}

// F6: query failures must not log the wrapped detail either.
func TestQueryFailureIsLoggedAsAStableCode(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logDynamicFailure(logger, dynamicFailure{
		Event:       eventQueryFailed,
		RequestID:   "req-2",
		SiteID:      "site_1",
		Route:       "catalog",
		Error:       fmt.Errorf("%w: customer_email", dataapi.ErrUnknownFilter),
		StatusClass: "5xx",
	})
	if out := buf.String(); strings.Contains(out, "customer_email") {
		t.Fatalf("log leaked a field/value from the request: %s", out)
	} else if !strings.Contains(out, `"error_code":"internal_error"`) {
		t.Fatalf("log has no stable code: %s", out)
	}
}
