package integrations

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestEgressPolicyBlocksPrivateAndLinkLocalTargets(t *testing.T) {
	policy := &EgressPolicy{}
	for _, raw := range []string{
		"https://127.0.0.1/hook", "https://10.1.2.3/hook", "https://169.254.169.254/latest",
		"https://[::1]/hook", "https://[fe80::1]/hook", "https://100.64.0.1/hook",
		"https://example.com/hook?token=x", "http://example.com/hook", "https://user:pass@example.com/h",
	} {
		if err := policy.ValidateWebhookURL(raw); err == nil {
			t.Fatalf("accepted forbidden webhook URL %q", raw)
		}
	}
	if err := policy.ValidateWebhookURL("https://example.com/hook"); err != nil {
		t.Fatalf("rejected public deterministic host: %v", err)
	}
	if !isPublicAddr(netip.MustParseAddr("93.184.216.34")) {
		t.Fatal("public address was rejected")
	}
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fc00::1", "fe80::1"} {
		if isPublicAddr(netip.MustParseAddr(raw)) {
			t.Fatalf("special address %s was treated as public", raw)
		}
	}
	allow := &EgressPolicy{AllowPrivate: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
	if err := allow.ValidateWebhookURL("https://127.0.0.1/hook"); err != nil {
		t.Fatalf("explicit operator allowlist did not permit loopback: %v", err)
	}
}

func TestWebhookPolicyUsesPublicIPv6Allocations(t *testing.T) {
	policy := &EgressPolicy{}
	for _, host := range []string{"2001:db8::1", "3fff::1", "100::1", "2e00::1", "::ffff:192.0.2.1"} {
		if err := policy.ValidateWebhookURL("https://[" + host + "]/hook"); ErrorCode(err) != "egress_forbidden" {
			t.Fatalf("expected reserved address to be rejected, got %v", err)
		}
	}
	if err := policy.ValidateWebhookURL("https://[2600::1]/hook"); err != nil {
		t.Fatalf("public allocation was rejected: %v", err)
	}
}

func TestWebhookAdapterSignsExactBody(t *testing.T) {
	var gotBody []byte
	var got http.Header
	status := http.StatusNoContent
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		got = r.Header.Clone()
		w.WriteHeader(status)
	}))
	defer server.Close()
	policy := &EgressPolicy{AllowPrivate: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	adapter := &webhookAdapter{policy: policy, client: client, now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}
	event := Event{
		SchemaVersion: 1, EventID: "evt_test", EventType: EventFormSubmitted,
		OccurredAt: "2026-12-23T12:00:00Z", SiteID: "site_a",
		Data: json.RawMessage(`{"form_name":"contact","submission_id":"sub_a","record_id":"rec_a","values":{"name":"Ada"}}`),
	}
	event.Raw, _ = json.Marshal(event)
	config := Config(`{"url":"` + server.URL + `/hook","secret":"synthetic-signing-secret"}`)
	if err := adapter.Deliver(context.Background(), event, config); err != nil {
		t.Fatal(err)
	}
	if string(gotBody) != string(event.Raw) {
		t.Fatalf("body changed:\n got=%s\nwant=%s", gotBody, event.Raw)
	}
	if got.Get("X-MCP-Hosting-Event-Id") != event.EventID || got.Get("X-MCP-Hosting-Event-Type") != EventFormSubmitted {
		t.Fatalf("event headers = %v", got)
	}
	timestamp := got.Get("X-MCP-Hosting-Delivery-Timestamp")
	mac := hmac.New(sha256.New, []byte("synthetic-signing-secret"))
	mac.Write([]byte(timestamp + "."))
	mac.Write(gotBody)
	want := "v1=" + hex.EncodeToString(mac.Sum(nil))
	if got.Get("X-MCP-Hosting-Signature") != want {
		t.Fatalf("signature = %q, want %q", got.Get("X-MCP-Hosting-Signature"), want)
	}

	status = http.StatusBadRequest
	if err := adapter.Deliver(context.Background(), event, config); err == nil || classifiable(err).Retryable {
		t.Fatalf("400 must be a permanent error: %v", err)
	}
	status = http.StatusInternalServerError
	if err := adapter.Deliver(context.Background(), event, config); err == nil || !classifiable(err).Retryable {
		t.Fatalf("500 must be retryable: %v", err)
	}
}

func TestTelegramAdapterUsesFixedSendMethod(t *testing.T) {
	var path string
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&payload)
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()
	adapter := &telegramAdapter{client: server.Client(), baseURL: server.URL}
	event := Event{SchemaVersion: 1, EventID: "evt_tg", EventType: EventFormSubmitted, OccurredAt: "2026-12-23T12:00:00Z", SiteID: "site_a", Data: json.RawMessage(`{"form_name":"contact","submission_id":"s","record_id":"r","values":{"name":"Ada"}}`)}
	event.Raw, _ = json.Marshal(event)
	config := Config(`{"chat_id":"-100123","bot_token":"synthetic-token"}`)
	if err := adapter.Deliver(context.Background(), event, config); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(path, "synthetic-token") || !strings.HasSuffix(path, "/sendMessage") {
		t.Fatalf("telegram path = %q", path)
	}
	if payload["chat_id"] != "-100123" || !strings.Contains(payload["text"].(string), "evt_tg") {
		t.Fatalf("telegram payload = %+v", payload)
	}
}
