package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestA009PackagedBinaryServesKnowledgeAfterRestart is intentionally gated: it
// builds and starts the real release binaries from a directory containing no
// source checkout, reads every advertised resource with the official protocol
// client, restarts Core, and repeats the read (AC-11).
func TestA009PackagedBinaryServesKnowledgeAfterRestart(t *testing.T) {
	if os.Getenv("MCP_HOSTING_PACKAGED_SMOKE") != "1" {
		t.Skip("set MCP_HOSTING_PACKAGED_SMOKE=1 to run packaged-binary smoke")
	}
	if runtime.GOOS == "windows" {
		t.Skip("packaged process smoke uses Unix interrupt semantics")
	}

	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	serverBin := filepath.Join(runDir, "hosting-server")
	cliBin := filepath.Join(runDir, "hosting")
	buildBinary(t, repoRoot, serverBin, "./cmd/server")
	buildBinary(t, repoRoot, cliBin, "./cmd/cli")

	httpAddr := reserveTCPAddress(t)
	operatorAddr := reserveTCPAddress(t)
	_, publicPort, _ := net.SplitHostPort(httpAddr)
	dataDir := filepath.Join(runDir, "data")
	environment := append(os.Environ(),
		"DATA_DIR="+dataDir,
		"HTTP_ADDR="+httpAddr,
		"OPERATOR_ADDR="+operatorAddr,
		"MANAGEMENT_HOSTS=localhost,127.0.0.1",
		"SITE_BASE_DOMAIN=localhost",
		"PUBLIC_SCHEME=http",
		"PUBLIC_PORT="+publicPort,
		"TLS_ENABLE=false",
		"LOG_LEVEL=error",
	)

	bootstrap := exec.Command(cliBin, "bootstrap", "--json")
	bootstrap.Dir = runDir
	bootstrap.Env = environment
	output, err := bootstrap.Output()
	if err != nil {
		t.Fatalf("bootstrap packaged binary: %v", err)
	}
	var credentials struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(output, &credentials); err != nil || credentials.Token == "" {
		t.Fatalf("decode bootstrap output: %v, output=%s", err, output)
	}

	endpoint := "http://" + httpAddr
	for restart := 0; restart < 2; restart++ {
		process, logPath := startPackagedServer(t, serverBin, runDir, environment)
		waitForPackagedReady(t, endpoint, process, logPath)
		readAllPackagedKnowledge(t, endpoint+"/mcp", credentials.Token)
		stopPackagedServer(t, process, logPath)
	}
}

func buildBinary(t *testing.T, repoRoot, output, pkg string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-trimpath", "-o", output, pkg)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, raw)
	}
}

func reserveTCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve address: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release address: %v", err)
	}
	return address
}

func startPackagedServer(t *testing.T, binary, dir string, environment []string) (*exec.Cmd, string) {
	t.Helper()
	logPath := filepath.Join(dir, fmt.Sprintf("server-%d.log", time.Now().UnixNano()))
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create server log: %v", err)
	}
	cmd := exec.Command(binary)
	cmd.Dir = dir
	cmd.Env = environment
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start packaged server: %v", err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	return cmd, logPath
}

func waitForPackagedReady(t *testing.T, endpoint string, process *exec.Cmd, logPath string) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		request, _ := http.NewRequest(http.MethodGet, endpoint+"/readyz", nil)
		request.Host = "localhost"
		if response, err := client.Do(request); err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = process.Process.Kill()
	_, _ = process.Process.Wait()
	raw, _ := os.ReadFile(logPath)
	t.Fatalf("packaged server did not become ready:\n%s", raw)
}

func readAllPackagedKnowledge(t *testing.T, endpoint, token string) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "packaged-smoke", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: endpoint,
		HTTPClient: &http.Client{
			Transport: mcpAuthTransport{token: token},
			Timeout:   15 * time.Second,
		},
		DisableStandaloneSSE: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect packaged MCP: %v", err)
	}
	defer session.Close()

	listed, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("list packaged resources: %v", err)
	}
	read := 0
	for _, resource := range listed.Resources {
		if !strings.HasPrefix(resource.URI, "platform://knowledge/") &&
			!strings.HasPrefix(resource.URI, "platform://templates/") &&
			!strings.HasPrefix(resource.URI, "platform://schema/development-contract/") {
			continue
		}
		result, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: resource.URI})
		if err != nil {
			t.Fatalf("read packaged resource %s: %v", resource.URI, err)
		}
		if len(result.Contents) == 0 || result.Contents[0].Text == "" {
			t.Fatalf("packaged resource %s is empty", resource.URI)
		}
		read++
	}
	if read < 10 {
		t.Fatalf("read only %d packaged knowledge resources", read)
	}
}

func stopPackagedServer(t *testing.T, process *exec.Cmd, logPath string) {
	t.Helper()
	if err := process.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("interrupt packaged server: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- process.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			raw, _ := os.ReadFile(logPath)
			t.Fatalf("packaged server exit: %v\n%s", err, raw)
		}
	case <-time.After(10 * time.Second):
		_ = process.Process.Kill()
		<-done
		t.Fatal("packaged server did not stop after interrupt")
	}
}
