package httpapi

import (
	"context"
	"net/http"

	"mcp-hosting/internal/security"
)

// contextKey is the private namespace of request context values.
type contextKey string

const (
	hostInfoKey  contextKey = "host_info"
	principalKey contextKey = "principal"
	stateKey     contextKey = "request_state"
)

// Origin is the server-classified kind of request origin.
type Origin string

const (
	// OriginManagement is the management API origin (ADR-0004).
	OriginManagement Origin = "management"
	// OriginSite is a <slug>.<base-domain> site origin.
	OriginSite Origin = "site"
	// OriginInternal is an internal service origin (e.g. Caddy's on-demand TLS
	// ask client reaching <service>:8080). Only routes that authenticate by a
	// shared secret are reachable here; it is never a management or site origin.
	OriginInternal Origin = "internal"
)

// HostInfo is the result of server-side origin classification.
type HostInfo struct {
	Origin Origin
	Host   string
	Slug   string
	SiteID string
	Custom bool
}

func hostInfoFrom(ctx context.Context) HostInfo {
	info, _ := ctx.Value(hostInfoKey).(HostInfo)
	return info
}

func withHostInfo(ctx context.Context, info HostInfo) context.Context {
	return context.WithValue(ctx, hostInfoKey, info)
}

func principalFrom(ctx context.Context) security.Principal {
	principal, _ := ctx.Value(principalKey).(security.Principal)
	return principal
}

func withPrincipal(ctx context.Context, principal security.Principal) context.Context {
	return context.WithValue(ctx, principalKey, principal)
}

// requestState carries values set inside inner handlers back to outer
// middleware (logging), which cannot see context values created downstream.
type requestState struct {
	principalID string
	status      int
	bytes       int64
}

func stateFrom(ctx context.Context) *requestState {
	state, _ := ctx.Value(stateKey).(*requestState)
	return state
}

func withRequestState(ctx context.Context, state *requestState) context.Context {
	return context.WithValue(ctx, stateKey, state)
}

// responseRecorder captures the status code and response size for logging.
type responseRecorder struct {
	http.ResponseWriter
	state *requestState
}

func (r *responseRecorder) WriteHeader(status int) {
	if r.state.status == 0 {
		r.state.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *responseRecorder) Write(body []byte) (int, error) {
	if r.state.status == 0 {
		r.state.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(body)
	r.state.bytes += int64(n)
	return n, err
}

// Unwrap supports http.ResponseController.
func (r *responseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
