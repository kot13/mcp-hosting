package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// cmdMCPServe is the stdio bridge for MCP clients that cannot send HTTP headers
// (ADR-0022 §7). It forwards newline-delimited JSON-RPC messages to the Core
// `/mcp` endpoint using the token from --token or HOSTING_API_TOKEN. It does not
// re-implement tools: the platform remains the only authority.
func (e *env) cmdMCPServe(args []string) int {
	flags := newFlagSet("mcp serve", e.stderr)
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "MCP OAuth access token (prefer HOSTING_API_TOKEN)")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	bridge := &stdioBridge{client: client, stdin: e.stdin, stdout: e.stdout, stderr: e.stderr}
	if err := bridge.run(); err != nil {
		return e.fail(err)
	}
	return 0
}

type stdioBridge struct {
	client *deployClient
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

// run reads one JSON-RPC message per line and writes one response per line.
func (b *stdioBridge) run() error {
	if b.stdin == nil {
		b.stdin = os.Stdin
	}
	scanner := bufio.NewScanner(b.stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	writer := bufio.NewWriter(b.stdout)
	defer func() { _ = writer.Flush() }()

	httpClient := &http.Client{Timeout: 5 * time.Minute}
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		response, err := b.forward(httpClient, line)
		if err != nil {
			fmt.Fprintf(b.stderr, "mcp bridge: %v\n", err)
			if encoded := bridgeError(line, err); encoded != nil {
				_, _ = writer.Write(encoded)
				_, _ = writer.WriteString("\n")
				_ = writer.Flush()
			}
			continue
		}
		_, _ = writer.Write(bytes.TrimSpace(response))
		_, _ = writer.WriteString("\n")
		_ = writer.Flush()
	}
	return scanner.Err()
}

func (b *stdioBridge) forward(client *http.Client, message []byte) ([]byte, error) {
	request, err := http.NewRequest(http.MethodPost, b.client.base+"/mcp", bytes.NewReader(message))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Authorization", "Bearer "+b.client.token)
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("core returned %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// bridgeError renders a JSON-RPC error so the client sees a protocol-shaped
// failure instead of silence.
func bridgeError(request []byte, cause error) []byte {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(request, &envelope); err != nil {
		return nil
	}
	if len(envelope.ID) == 0 {
		return nil // notification: no response is allowed
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      envelope.ID,
		"error": map[string]any{
			"code":    -32000,
			"message": "mcp bridge could not reach the core: " + cause.Error(),
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return encoded
}
