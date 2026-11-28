// Command cli is the operator CLI: bootstrap, accounts, credentials, site
// inspection and diagnostics. In stage 001 it is a local operator adapter over
// the same domain services as the HTTP API (ADR-0007).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/buildinfo"
	"mcp-hosting/internal/platform/config"
)

const usage = `mcp-hosting operator CLI (stage 001)

Usage:
  hosting <command> [flags]

Commands:
  init                     Create the data directory and print next steps.
  bootstrap                Create the first installation admin and its token.
  account create           Create an owner account.
  invite create            Issue a one-time Account Portal registration link.
  bundle validate          Validate a Website Bundle locally (zip or directory).
  deploy                   Upload, validate and publish a bundle (management API).
  deployments list         Show deployment history of a site.
  collections list         List collections of a site.
  schema show|plan|apply   Inspect and change the collections schema.
  records list|get|upsert|delete
                           Read and write collection records.
  media upload|list|publish|delete
                           Manage site media.
  mcp serve                Stdio bridge to the Core MCP endpoint (token via env).
  rollback                 Activate a previous release (management API).
  token create             Issue a scoped credential for an account.
  token revoke             Revoke a credential immediately.
  token list               List credential metadata (never secrets).
  sites list               List all registered sites (operator view).
  jobs enqueue-test        Enqueue the core.system.noop test job.
  doctor                   Check configuration, storage, disk, migrations, backup.
  status                   Installation status (offline, or --url for a live probe).
  healthcheck              Probe /readyz (used by container healthchecks).
  version                  Print version information.

Configuration is read from defaults, then CONFIG_FILE (JSON), then environment
(ADR-0009). Offline commands share the same configuration as the server; run them
with DATA_DIR pointing at the server data directory.

Examples:
  hosting bootstrap --json
  hosting account create --name "Bike Store"
  hosting token create --account acc_... --scope sites:read,sites:write --expires 720h
  hosting token revoke --id tok_...
  hosting sites list
  hosting healthcheck --url http://127.0.0.1:8080/readyz --host localhost
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv))
}

// run is the testable entry point. It never calls os.Exit.
func run(args []string, stdout, stderr io.Writer, getenv func(string) (string, bool)) int {
	return runWithInput(args, nil, stdout, stderr, getenv)
}

// runWithInput is run plus stdin, used by the stdio MCP bridge.
func runWithInput(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) (string, bool)) int {
	e := &env{stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv}

	if len(args) == 0 {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}

	command, rest := args[0], args[1:]
	switch command {
	case "help", "-h", "--help":
		_, _ = io.WriteString(stdout, usage)
		return 0
	case "version", "--version":
		return e.cmdVersion(rest)
	case "init":
		return e.cmdInit(rest)
	case "status":
		return e.cmdStatus(rest)
	case "backup":
		return e.cmdBackup(rest)
	case "export":
		return e.cmdExport(rest)
	case "bootstrap":
		return e.cmdBootstrap(rest)
	case "account":
		return e.cmdAccount(rest)
	case "invite":
		if len(rest) == 0 || rest[0] != "create" {
			fmt.Fprintln(e.stderr, "usage: hosting invite create --email <email>")
			return 2
		}
		return e.cmdInviteCreate(rest[1:])
	case "bundle":
		return e.cmdBundle(rest)
	case "deploy":
		return e.cmdDeploy(rest)
	case "deployments":
		return e.cmdDeployments(rest)
	case "rollback":
		return e.cmdRollback(rest)
	case "collections":
		return e.cmdCollections(rest)
	case "schema":
		return e.cmdSchema(rest)
	case "records":
		return e.cmdRecords(rest)
	case "media":
		return e.cmdMedia(rest)
	case "mcp":
		if len(rest) == 0 || rest[0] != "serve" {
			fmt.Fprintln(e.stderr, "usage: hosting mcp serve --api <url> [--token <token>]")
			return 2
		}
		return e.cmdMCPServe(rest[1:])
	case "token":
		return e.cmdToken(rest)
	case "sites":
		return e.cmdSites(rest)
	case "jobs":
		return e.cmdJobs(rest)
	case "doctor":
		return e.cmdDoctor(rest)
	case "healthcheck":
		return e.cmdHealthcheck(rest)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", command, usage)
		return 2
	}
}

type env struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	getenv func(string) (string, bool)
}

func (e *env) fail(err error) int {
	fmt.Fprintf(e.stderr, "error: %v\n", err)
	return 1
}

func (e *env) failf(format string, args ...any) int {
	fmt.Fprintf(e.stderr, "error: %s\n", fmt.Sprintf(format, args...))
	return 1
}

func (e *env) loadConfig(dataDirOverride string) (config.Config, error) {
	cfg, err := config.Load(e.getenv)
	if err != nil {
		return config.Config{}, err
	}
	if strings.TrimSpace(dataDirOverride) != "" {
		absolute, err := filepath.Abs(filepath.Clean(dataDirOverride))
		if err != nil {
			return config.Config{}, fmt.Errorf("resolve --data-dir: %w", err)
		}
		cfg.DataDir = absolute
		if err := cfg.Validate(); err != nil {
			return config.Config{}, err
		}
	}
	return cfg, nil
}

// openApp wires the platform, applies migrations and returns a closer.
func (e *env) openApp(ctx context.Context, cfg config.Config) (*app.App, func(), error) {
	logger := slog.New(slog.NewJSONHandler(e.stderr, &slog.HandlerOptions{Level: slog.LevelWarn})).
		With("service", "cli", "version", buildinfo.Version)
	// Deploy/bundle commands use HTTP; offline commands must never run startup
	// recovery against a database that a running Core may be using.
	application, err := app.Open(ctx, cfg, app.Options{Logger: logger, SkipRecovery: true})
	if err != nil {
		return nil, nil, err
	}
	return application, func() { _ = application.Close() }, nil
}

func printJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	return flags
}

func (e *env) cmdVersion(args []string) int {
	flags := newFlagSet("version", e.stderr)
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *jsonOut {
		_ = printJSON(e.stdout, map[string]string{
			"version": buildinfo.Version,
			"commit":  buildinfo.Commit,
			"date":    buildinfo.Date,
		})
		return 0
	}
	fmt.Fprintln(e.stdout, buildinfo.String())
	return 0
}

func (e *env) cmdInit(args []string) int {
	flags := newFlagSet("init", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return e.failf("create data directory %s: %v", cfg.DataDir, err)
	}
	probe := filepath.Join(cfg.DataDir, ".write-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return e.failf("data directory %s is not writable: %v", cfg.DataDir, err)
	}
	_ = os.Remove(probe)

	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{
			"data_dir": cfg.DataDir,
			"next":     "hosting bootstrap",
		})
		return 0
	}
	fmt.Fprintf(e.stdout, "data directory ready: %s\n", cfg.DataDir)
	fmt.Fprintln(e.stdout, "next: hosting bootstrap   (creates the installation admin and prints its token once)")
	return 0
}

func (e *env) cmdHealthcheck(args []string) int {
	flags := newFlagSet("healthcheck", e.stderr)
	url := flags.String("url", "http://127.0.0.1:8080/readyz", "readiness URL")
	host := flags.String("host", "localhost", "Host header to send (management origin)")
	timeout := flags.Duration("timeout", 5*time.Second, "request timeout")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	client := &http.Client{Timeout: *timeout}
	request, err := http.NewRequest(http.MethodGet, *url, nil)
	if err != nil {
		return e.failf("build request: %v", err)
	}
	request.Host = *host

	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintf(e.stderr, "not ready: %v\n", err)
		return 1
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		fmt.Fprintf(e.stderr, "not ready: status=%d body=%s\n", response.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	fmt.Fprintf(e.stdout, "ready: status=%d body=%s\n", response.StatusCode, strings.TrimSpace(string(body)))
	return 0
}

func contextWithSignals() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

var errUsage = errors.New("usage")
