// Package renderworker runs page renders in a supervised child process.
//
// html/template cannot be interrupted: a template that computes without
// emitting output runs until it finishes, however the deadline is set
// (ADR-0033 §3). The only reliable bound is another process, so a render is
// executed by a short-lived child that the parent kills when the budget
// expires. The child runs the same binary as the server (worker mode), holds no
// secrets, and talks to the parent over stdin/stdout only.
package renderworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"
)

// MaxRequestBytes bounds a single render request frame.
const MaxRequestBytes = 32 << 20

const maxResponseBytes = 16 << 20

// ErrTimeout reports a render killed because it exceeded its deadline.
var ErrTimeout = errors.New("render: exceeded the deadline")

// ErrCrashed reports a worker that exited without a result.
var ErrCrashed = errors.New("render: worker exited without a result")

// Request is one render job, sent as a single JSON frame on stdin.
type Request struct {
	// Templates are the release's sources, exactly as shipped in the bundle.
	Templates []Template `json:"templates"`
	// Page is the entry point to render.
	Page string `json:"page"`
	// Data is the presentation context (already resolved by the parent).
	Data json.RawMessage `json:"data"`
	// Helpers carries the per-request helper values the template may use.
	Helpers Helpers `json:"helpers"`
	// DeadlineMS is advisory: the parent enforces the real deadline by killing
	// the process, and the child uses it to stop slightly earlier when it can.
	DeadlineMS int64 `json:"deadline_ms"`
}

// Template is one source file of the release registry.
type Template struct {
	Path string `json:"path"`
	Body string `json:"body"`
}

// Helpers are the request-scoped values the template helpers need. The child has
// no access to the release, the site or the database, so everything a helper may
// read travels in the frame.
type Helpers struct {
	// SiteLanguage drives locale-sensitive formatting.
	SiteLanguage string `json:"site_language,omitempty"`
	// RouteName is the current route.
	RouteName string `json:"route_name,omitempty"`
	// Routes is the release route registry, used by url().
	Routes []RouteRef `json:"routes,omitempty"`
	// PublicMedia is the confirmed public media id allowlist.
	PublicMedia  []string `json:"public_media,omitempty"`
	StaticAssets []string `json:"static_assets"`
	// PreviewPrefix is the signed preview path prefix ("" in production).
	PreviewPrefix string `json:"preview_prefix,omitempty"`
	// PaginationParam is the route's pagination parameter ("" when absent).
	PaginationParam string `json:"pagination_param,omitempty"`
	PaginationMax   int64  `json:"pagination_max,omitempty"`
	// QueryValues are the validated declared query parameters.
	QueryValues map[string]string `json:"query_values,omitempty"`
	// RouteParams are the validated path parameters.
	RouteParams map[string]string `json:"route_params,omitempty"`
}

// RouteRef is the part of a route definition url() needs.
type RouteRef struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Response is the single frame written to stdout.
type Response struct {
	HTML string `json:"html,omitempty"`
	// Code is a stable machine-readable failure code (never a message).
	Code string `json:"code,omitempty"`
}

// Pool runs renders in supervised child processes.
type Pool struct {
	// Path is the executable that serves worker mode (the server binary).
	Path string
	// Timeout bounds one render end to end, including process startup.
	Timeout time.Duration
	// MaxConcurrent bounds simultaneous child processes.
	MaxConcurrent int
	sem           chan struct{}
	// Args are extra arguments passed before worker mode.
	Args []string
}

// NewPool creates a pool. Path must be the server binary; it is required.
func NewPool(path string, timeout time.Duration, maxConcurrent int) (*Pool, error) {
	if path == "" {
		return nil, errors.New("renderworker: worker executable is required")
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 2
	}
	return &Pool{Path: path, Timeout: timeout, MaxConcurrent: maxConcurrent,
		sem: make(chan struct{}, maxConcurrent)}, nil
}

// Render runs one page render in a child process.
//
// The child is killed when the deadline expires, so a render that computes
// without producing output cannot outlive its budget. Every outcome that is not
// a complete document is an error: a killed worker never yields a partial page.
func (p *Pool) Render(ctx context.Context, req Request) ([]byte, error) {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-p.sem }()

	if req.DeadlineMS == 0 {
		req.DeadlineMS = p.Timeout.Milliseconds()
	}
	childCtx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	var payload bytes.Buffer
	encoder := json.NewEncoder(&payload)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(req); err != nil {
		return nil, fmt.Errorf("renderworker: encode request: %w", err)
	}
	if payload.Len() > MaxRequestBytes {
		return nil, errors.New("renderworker: request too large")
	}

	args := append(append([]string{}, p.Args...), WorkerModeFlag)
	cmd := exec.CommandContext(childCtx, p.Path, args...)
	cmd.Env = []string{"GOMAXPROCS=1", "GOMEMLIMIT=128MiB"}
	cmd.Dir = "/"
	cmd.Stdin = &payload
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("renderworker: stdout pipe: %w", err)
	}
	cmd.Stderr = io.Discard // never surface child output to the caller
	cmd.WaitDelay = time.Second

	if err := cmd.Start(); err != nil {
		if childCtx.Err() != nil {
			return nil, ErrTimeout
		}
		return nil, fmt.Errorf("renderworker: start: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(stdout, maxResponseBytes+1))
	if readErr != nil || len(body) > maxResponseBytes {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if childCtx.Err() != nil {
		return nil, ErrTimeout
	}
	if waitErr != nil || readErr != nil || len(body) > maxResponseBytes {
		return nil, ErrCrashed
	}

	var resp Response
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("%w: malformed result", ErrCrashed)
	}
	if resp.Code == "deadline_exceeded" {
		return nil, ErrTimeout
	}
	if resp.Code != "" {
		return nil, ErrCrashed
	}
	return []byte(resp.HTML), nil
}

// WorkerModeFlag selects worker mode in the server binary.
const WorkerModeFlag = "--render-worker"

// Probe verifies that the installed executable can render with isolation enabled.
func (p *Pool) Probe(ctx context.Context) error {
	const page = "pages/probe.html"
	result, err := p.Render(ctx, Request{Page: page, Templates: []Template{{Path: page, Body: "<p>ready</p>"}}})
	if err != nil {
		return err
	}
	if string(result) != "<p>ready</p>" {
		return errors.New("renderworker: readiness probe returned unexpected output")
	}
	return nil
}
