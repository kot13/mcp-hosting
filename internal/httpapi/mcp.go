package httpapi

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/mcpapi"
)

// mcpHandler serves the Streamable HTTP MCP endpoint. It is mounted behind the
// management middleware, so origin policy, readiness and bearer authentication
// already ran; the authenticated principal selects the tool set (ADR-0022 §4).
func (s *Server) mcpHandler() http.Handler {
	streamable := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if s.deps.MCP == nil {
			return nil
		}
		principal := principalFrom(r.Context())
		if principal.ID == "" {
			return nil
		}
		return s.deps.MCP.ServerFor(principal)
	}, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: s.deps.Config.MCPMaxRequestBytes,
		Logger:              s.deps.MCP.SDKLogger(),
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if s.deps.MCP == nil || !s.deps.MCP.Enabled() {
			s.writeError(w, r, errNotFound("mcp endpoint is disabled"))
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			s.writeError(w, r, errNotFound("only POST is supported"))
			return
		}
		principal := principalFrom(r.Context())
		ctx := mcpapi.WithRequestID(r.Context(), requestIDFrom(r.Context()))
		ctx = content.WithActor(ctx, principal.ID, requestIDFrom(r.Context()))
		streamable.ServeHTTP(w, r.WithContext(ctx))
	})
}
