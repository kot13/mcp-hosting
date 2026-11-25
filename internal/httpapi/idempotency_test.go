package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestIdempotencyFor covers the request-level contract: missing/invalid keys and
// the payload/path/method components of the request hash (ADR-0005).
func TestIdempotencyFor(t *testing.T) {
	server := testServer()

	build := func(method, path, key string, body []byte) *http.Request {
		request := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		if key != "" {
			request.Header.Set("Idempotency-Key", key)
		}
		return request
	}

	idem, apiErr := server.idempotencyFor(build(http.MethodPost, "/management/v1/sites", "", []byte(`{"name":"a","slug":"a"}`)), []byte(`{"name":"a","slug":"a"}`), routeCreateSite)
	if apiErr != nil || idem != nil {
		t.Fatalf("missing header must disable idempotency: idem=%+v err=%+v", idem, apiErr)
	}

	invalid := []string{"bad key", strings.Repeat("x", 129), "ключ", "a\tb"}
	for _, key := range invalid {
		_, apiErr := server.idempotencyFor(build(http.MethodPost, "/management/v1/sites", key, []byte(`{}`)), []byte(`{}`), routeCreateSite)
		if apiErr == nil || apiErr.Status != http.StatusBadRequest || apiErr.Code != CodeValidation {
			t.Fatalf("invalid key %q was accepted: %+v", key, apiErr)
		}
	}

	body := []byte(`{"name":"a","slug":"a"}`)
	first, apiErr := server.idempotencyFor(build(http.MethodPost, "/management/v1/sites", "key-1", body), body, routeCreateSite)
	if apiErr != nil || first == nil {
		t.Fatalf("valid key rejected: %+v", apiErr)
	}
	if first.Operation != routeCreateSite || first.Key != "key-1" {
		t.Fatalf("unexpected idempotency: %+v", first)
	}
	if len(first.RequestHash) != 64 {
		t.Fatalf("request hash is not a hex sha256: %q", first.RequestHash)
	}

	same, _ := server.idempotencyFor(build(http.MethodPost, "/management/v1/sites", "key-1", body), body, routeCreateSite)
	if same.RequestHash != first.RequestHash {
		t.Fatal("identical requests must produce the same hash")
	}

	otherBody, _ := server.idempotencyFor(build(http.MethodPost, "/management/v1/sites", "key-1", []byte(`{"name":"b","slug":"b"}`)), []byte(`{"name":"b","slug":"b"}`), routeCreateSite)
	if otherBody.RequestHash == first.RequestHash {
		t.Fatal("different payload must produce a different hash")
	}

	otherPath, _ := server.idempotencyFor(build(http.MethodPost, "/management/v1/sites/other", "key-1", body), body, routeCreateSite)
	if otherPath.RequestHash == first.RequestHash {
		t.Fatal("different path must produce a different hash")
	}

	otherMethod, _ := server.idempotencyFor(build(http.MethodPatch, "/management/v1/sites", "key-1", body), body, routeCreateSite)
	if otherMethod.RequestHash == first.RequestHash {
		t.Fatal("different method must produce a different hash")
	}
}
