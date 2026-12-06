// Package renderworker supervises OS-isolated processes that each retain a
// compiled registry for one immutable site release (ADR-0033, FR-268).
package renderworker

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// MaxRequestBytes bounds a single render request frame.
const MaxRequestBytes = 32 << 20

const maxResponseBytes = 16 << 20

// ErrTimeout reports a render killed because it exceeded its deadline.
var ErrTimeout = errors.New("render: exceeded the deadline")

// ErrCrashed reports a worker that exited without a result.
var ErrCrashed = errors.New("render: worker exited without a result")

// RegistryKey identifies one immutable, site-scoped template registry.
type RegistryKey struct {
	SiteID, ReleaseID, Engine, Digest string
}

// Request is one render job, sent as a single JSON frame on stdin.
type Request struct {
	Key RegistryKey `json:"-"`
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
	HTML   string `json:"html,omitempty"`
	Retire bool   `json:"retire,omitempty"`
	// Code is a stable machine-readable failure code (never a message).
	Code string `json:"code,omitempty"`
}

const (
	MaxCacheEntries = 64
	MaxCacheBytes   = 128 << 20
)

// Pool bounds live workers and retains one compiled registry per release.
// An acquired worker is pinned until its request and IPC complete.
type Pool struct {
	Path          string
	Timeout       time.Duration
	MaxConcurrent int

	mu      sync.Mutex
	byKey   map[RegistryKey]*worker
	idle    list.List
	changed chan struct{}
	closed  bool
	stats   PoolStats
}

type worker struct {
	key     RegistryKey
	weight  int
	process *childProcess
	idle    *list.Element
}

// PoolStats contains aggregate cache counters, independent of site identities.
type PoolStats struct {
	Workers        int    `json:"workers"`
	Idle           int    `json:"idle"`
	EstimatedBytes int    `json:"estimated_bytes"`
	Hits           uint64 `json:"hits"`
	Misses         uint64 `json:"misses"`
	Evictions      uint64 `json:"evictions"`
	Recycled       uint64 `json:"recycled"`
	Killed         uint64 `json:"killed"`
}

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
	return &Pool{
		Path: path, Timeout: timeout, MaxConcurrent: min(maxConcurrent, MaxCacheEntries),
		byKey: make(map[RegistryKey]*worker), changed: make(chan struct{}),
	}, nil
}

func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	stats := p.stats
	stats.Idle = p.idle.Len()
	return stats
}

// Render runs a fresh request in the process assigned to its immutable release.
// The caller supplies sources for a cold load. A zero key runs without caching.
func (p *Pool) Render(ctx context.Context, req Request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	w, err := p.acquire(ctx, req.Key, registryWeight(req.Templates))
	if err != nil {
		return nil, err
	}
	reuse := false
	defer func() { p.release(w, reuse) }()

	if w.process == nil {
		w.process, err = startChild(ctx, p.Path)
		if err != nil {
			return nil, err
		}
	} else {
		req.Templates = nil
	}
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline).Milliseconds()
	if remaining <= 0 {
		return nil, ErrTimeout
	}
	if req.DeadlineMS <= 0 || req.DeadlineMS > remaining {
		req.DeadlineMS = remaining
	}
	resp, err := w.process.exchange(ctx, req)
	if err != nil {
		p.mu.Lock()
		p.stats.Killed++
		p.mu.Unlock()
		return nil, err
	}
	if resp.Retire {
		p.mu.Lock()
		p.stats.Recycled++
		p.mu.Unlock()
	}
	switch resp.Code {
	case "deadline_exceeded":
		return nil, ErrTimeout
	case "":
		reuse = !resp.Retire && req.Key != (RegistryKey{})
		return []byte(resp.HTML), nil
	case "render_failed", "context_invalid":
		reuse = !resp.Retire && req.Key != (RegistryKey{})
		return nil, ErrCrashed
	default:
		return nil, ErrCrashed
	}
}

// Bound the estimated heap of retained parse trees and their source strings.
func registryWeight(templates []Template) int {
	weight := 1 << 20
	for _, template := range templates {
		weight += 16 * (len(template.Path) + len(template.Body))
	}
	return weight
}

func (p *Pool) acquire(ctx context.Context, key RegistryKey, weight int) (*worker, error) {
	if weight > MaxCacheBytes {
		return nil, errors.New("renderworker: registry exceeds cache weight limit")
	}
	for ctx.Err() == nil {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrCrashed
		}
		if w := p.byKey[key]; w != nil {
			if w.idle != nil {
				p.take(w)
				p.stats.Hits++
				p.mu.Unlock()
				return w, nil
			}
		} else if p.stats.Workers < p.MaxConcurrent && p.stats.EstimatedBytes+weight <= MaxCacheBytes {
			w := &worker{key: key, weight: weight}
			if key != (RegistryKey{}) {
				p.byKey[key] = w
			}
			p.stats.Workers++
			p.stats.EstimatedBytes += weight
			p.stats.Misses++
			p.mu.Unlock()
			return w, nil
		} else if oldest := p.idle.Back(); oldest != nil {
			w := oldest.Value.(*worker)
			p.take(w)
			p.stats.Evictions++
			p.mu.Unlock()
			p.drop(w)
			continue
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	return nil, ErrTimeout
}

// take removes an idle worker from the LRU while the pool lock is held.
func (p *Pool) take(w *worker) {
	p.idle.Remove(w.idle)
	w.idle = nil
}

func (p *Pool) release(w *worker, reuse bool) {
	p.mu.Lock()
	if reuse && !p.closed {
		w.idle = p.idle.PushFront(w)
		p.notify()
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	p.drop(w)
}

func (p *Pool) drop(w *worker) {
	if w.process != nil {
		w.process.close()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.byKey, w.key)
	p.stats.Workers--
	p.stats.EstimatedBytes -= w.weight
	p.notify()
}

func (p *Pool) notify() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// Close drains the pool and reaps each child. Active requests keep their deadline.
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	p.notify()
	for p.stats.Workers > 0 {
		if oldest := p.idle.Back(); oldest != nil {
			w := oldest.Value.(*worker)
			p.take(w)
			p.mu.Unlock()
			p.drop(w)
			p.mu.Lock()
			continue
		}
		changed := p.changed
		p.mu.Unlock()
		<-changed
		p.mu.Lock()
	}
	p.mu.Unlock()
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
