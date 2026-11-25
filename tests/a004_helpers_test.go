package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpAuthTransport injects the bearer token, because MCP clients send the
// credential in a header and never in the URL (ADR-0022 §4).
type mcpAuthTransport struct {
	token string
	base  http.RoundTripper
}

func (t mcpAuthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.Header.Set("Authorization", "Bearer "+t.token)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

// mcpConnect opens a real MCP session using the official SDK client against the
// harness HTTP server.
func (h *harness) mcpConnect(t *testing.T, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "mcp-hosting-tests", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             h.server.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: mcpAuthTransport{token: token}, Timeout: 30 * time.Second},
		DisableStandaloneSSE: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("MCP connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callTool invokes a tool and returns its structured payload plus the isError
// flag. Domain errors are surfaced as structured content, never as transport
// failures.
func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	payload := map[string]any{}
	switch structured := result.StructuredContent.(type) {
	case map[string]any:
		payload = structured
	case nil:
	default:
		encoded, err := json.Marshal(structured)
		if err == nil {
			_ = json.Unmarshal(encoded, &payload)
		}
	}
	if result.IsError && len(payload) == 0 && len(result.Content) > 0 {
		if text, ok := result.Content[0].(*mcp.TextContent); ok {
			_ = json.Unmarshal([]byte(text.Text), &payload)
		}
	}
	return payload, result.IsError
}

// callToolOK fails the test when the tool returns a domain error.
func callToolOK(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	payload, isError := callTool(t, session, name, args)
	if isError {
		t.Fatalf("%s failed: %+v", name, payload)
	}
	return payload
}

// callToolError fails the test when the tool unexpectedly succeeds.
func callToolError(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	payload, isError := callTool(t, session, name, args)
	if !isError {
		t.Fatalf("%s unexpectedly succeeded: %+v", name, payload)
	}
	envelope, _ := payload["error"].(map[string]any)
	if envelope == nil {
		t.Fatalf("%s error is not structured: %+v", name, payload)
	}
	return envelope
}

// toolNames returns the advertised tool names, sorted by the server.
func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// siteIDFrom creates a site through MCP and returns its id.
func (h *harness) siteIDFromMCP(t *testing.T, session *mcp.ClientSession, name, slug string) string {
	t.Helper()
	payload := callToolOK(t, session, "create_site", map[string]any{"name": name, "slug": slug})
	site, _ := payload["site"].(map[string]any)
	id, _ := site["id"].(string)
	if id == "" {
		t.Fatalf("create_site returned no id: %+v", payload)
	}
	return id
}

// uploadBundleURL performs the HTTP PUT the agent is expected to do with the
// scoped capability returned by prepare_deployment.
func (h *harness) uploadBundleURL(t *testing.T, uploadURL string, data []byte) (int, string) {
	t.Helper()
	if !strings.HasPrefix(uploadURL, "/") {
		uploadURL = strings.TrimPrefix(uploadURL, h.server.URL)
	}
	request, err := http.NewRequest(http.MethodPut, h.server.URL+uploadURL, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = managementHost
	request.Header.Set("Content-Type", "application/zip")
	response, err := (&http.Client{Timeout: 60 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, string(body)
}
