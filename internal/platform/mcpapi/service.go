// Package mcpapi exposes platform management as an MCP server. Tool handlers
// call the same domain services as the HTTP API and the CLI: they never open a
// database or build SQL (ADR-0023 §1).
package mcpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/analytics"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/platform/formsapi"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/ops"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/platform/sitedb"
	"mcp-hosting/internal/security"
)

// Deps are the domain services used by the tools.
type Deps struct {
	Config      config.Config
	Sites       *site.Service
	Deployments *deploy.Service
	Content     *content.Service
	Media       *media.Service
	Forms       *formsapi.Service
	Domains     *domain.Service
	Backup      *backup.Service
	Analytics   *analytics.Service
	Ops         *ops.Service
	Catalog     capabilities.Catalog
	// SigningKey authenticates confirmation tokens.
	SigningKey []byte
	Logger     *slog.Logger
	Now        func() time.Time
	Version    string
	Commit     string
}

// supportedProtocolVersions is the advertised and enforced protocol set.
var supportedProtocolVersions = []string{"2025-06-18", "2025-11-25", "2026-07-28"}

// Service builds one MCP server per authenticated request.
type Service struct {
	deps      Deps
	sdkLogger *slog.Logger
}

// New validates dependencies.
func New(deps Deps) (*Service, error) {
	if deps.Sites == nil || deps.Deployments == nil || deps.Content == nil || deps.Media == nil {
		return nil, errors.New("mcpapi: sites, deployments, content and media services are required")
	}
	if len(deps.SigningKey) < 32 {
		return nil, errors.New("mcpapi: confirmation signing key must be at least 32 bytes")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Version == "" {
		deps.Version = "dev"
	}
	return &Service{
		deps:      deps,
		sdkLogger: slog.New(newLevelFilter(deps.Logger.Handler(), slog.LevelInfo)),
	}, nil
}

// Capabilities reports whether the MCP endpoint is enabled.
func (s *Service) Enabled() bool { return s.deps.Config.MCPEnabled }

// Instructions is the optional server-level instruction string.
func (s *Service) Instructions() string { return instructionsText }

// ServerFor builds an MCP server bound to one authenticated principal.
func (s *Service) ServerFor(principal security.Principal) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "mcp-hosting",
		Title:   "MCP-native Hosting",
		Version: s.deps.Version,
	}, &mcp.ServerOptions{
		Instructions: instructionsText,
		Logger:       s.sdkLogger,
		// Only modern revisions: the 2024-11 x versions are too old to be useful
		// and would silently negotiate a smaller feature set.
		SupportedProtocolVersions: supportedProtocolVersions,
		PageSize:                  s.deps.Config.MCPPageSize,
		Capabilities: &mcp.ServerCapabilities{
			Tools:     &mcp.ToolCapabilities{ListChanged: false},
			Resources: &mcp.ResourceCapabilities{Subscribe: false, ListChanged: false},
		},
	})
	s.registerPlatformTools(server, principal)
	s.registerSiteTools(server, principal)
	s.registerDeploymentTools(server, principal)
	s.registerContentTools(server, principal)
	s.registerMediaTools(server, principal)
	s.registerFormTools(server, principal)
	s.registerDomainTools(server, principal)
	s.registerBackupTools(server, principal)
	s.registerSEOTools(server, principal)
	s.registerAnalyticsTools(server, principal)
	s.registerOpsTools(server, principal)
	s.registerResources(server)
	return server
}

// --- tool registration helpers --------------------------------------------

// addTool registers a typed tool whose handler returns a JSON payload. Domain
// failures become structured tool errors so the agent can self-correct.
func addTool[In any](s *Service, server *mcp.Server, principal security.Principal, scope security.Scope, tool *mcp.Tool,
	handler func(ctx context.Context, in In) (map[string]any, error)) {
	mcp.AddTool(server, tool, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, map[string]any, error) {
		if timeout := s.deps.Config.MCPToolTimeout; timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		started := s.deps.Now()
		requestID := requestIDFromContext(ctx)
		if scope != "" {
			if scopeErr := principal.Require(scope); scopeErr != nil {
				apiErr := toAPIError(scopeErr, requestID)
				s.logCall(tool.Name, principal.ID, "", requestID, "error", started, scopeErr)
				return errorResult(apiErr), map[string]any{"error": apiErr}, nil
			}
		}
		payload, err := handler(ctx, in)
		if err != nil {
			apiErr := toAPIError(err, requestID)
			s.logCall(tool.Name, principal.ID, "", requestID, "error", started, err)
			return errorResult(apiErr), map[string]any{"error": apiErr}, nil
		}
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			apiErr := apiError{Code: "internal", Message: "result could not be encoded", RequestID: requestID}
			return errorResult(apiErr), map[string]any{"error": apiErr}, nil
		}
		if len(encoded) > s.deps.Config.MCPMaxResponseBytes {
			apiErr := apiError{Code: "too_large", Message: "result exceeds the response limit; request a smaller page", RequestID: requestID}
			return errorResult(apiErr), map[string]any{"error": apiErr}, nil
		}
		s.logCall(tool.Name, principal.ID, siteIDOf(payload), requestID, "ok", started, nil)
		// Returning the payload as the typed output lets the SDK populate both
		// structuredContent and the JSON text content consistently.
		_ = encoded
		return nil, payload, nil
	})
}

// siteIDOf reads the site id from a tool payload for audit logging.
func siteIDOf(payload map[string]any) string {
	if value, ok := payload["site_id"].(string); ok {
		return value
	}
	if nested, ok := payload["site"].(map[string]any); ok {
		if value, ok := nested["id"].(string); ok {
			return value
		}
	}
	return ""
}

func (s *Service) logCall(tool, principalID, siteID, requestID, status string, started time.Time, err error) {
	attrs := []any{
		"tool", tool,
		"principal_id", principalID,
		"request_id", requestID,
		"status", status,
		"duration_ms", s.deps.Now().Sub(started).Milliseconds(),
	}
	if siteID != "" {
		attrs = append(attrs, "site_id", siteID)
	}
	if err != nil {
		var apiErr apiError
		if errors.As(err, &apiErr) {
			attrs = append(attrs, "code", apiErr.Code)
		}
		s.deps.Logger.Warn("mcp_tool_call_failed", attrs...)
		return
	}
	s.deps.Logger.Info("mcp_tool_call", attrs...)
}

// --- request/response helpers ---------------------------------------------

type requestIDKey struct{}

// WithRequestID carries the request id into tool handlers.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func requestIDFromContext(ctx context.Context) string {
	if value, ok := ctx.Value(requestIDKey{}).(string); ok {
		return value
	}
	return ""
}

func (s *Service) requireScope(principal security.Principal, scope security.Scope) error {
	if err := principal.Require(scope); err != nil {
		return err
	}
	return nil
}

// authorizeSite enforces tenant isolation through the site service.
func (s *Service) authorizeSite(ctx context.Context, principal security.Principal, siteID string) (model.Site, error) {
	if strings.TrimSpace(siteID) == "" {
		return model.Site{}, &apiError{Code: "validation_failed", Message: "site_id is required", Details: map[string]any{"field": "site_id"}}
	}
	found, err := s.deps.Sites.Get(ctx, principal, siteID, requestIDFromContext(ctx))
	if err != nil {
		return model.Site{}, err
	}
	return found, nil
}

func (s *Service) idempotency(principal security.Principal, operation string, args map[string]any) *site.Idempotency {
	key, _ := args["idempotency_key"].(string)
	if key == "" {
		return nil
	}
	return &site.Idempotency{
		Key:         key,
		Operation:   operation,
		RequestHash: canonicalHash(args),
	}
}

func (s *Service) deployIdempotency(principal security.Principal, operation string, args map[string]any) *deploy.Idempotency {
	key, _ := args["idempotency_key"].(string)
	if key == "" {
		return nil
	}
	return &deploy.Idempotency{
		PrincipalID: principal.ID,
		Key:         key,
		Operation:   operation,
		RequestHash: canonicalHash(args),
	}
}

func canonicalHash(args map[string]any) string {
	copied := make(map[string]any, len(args))
	for key, value := range args {
		if key == "idempotency_key" || key == "confirm_token" {
			continue
		}
		copied[key] = value
	}
	encoded, err := json.Marshal(sortedValue(copied))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func sortedValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(typed))
		for _, key := range keys {
			out[key] = sortedValue(typed[key])
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = sortedValue(item)
		}
		return out
	default:
		return value
	}
}

func siteDTO(site model.Site) map[string]any {
	out := map[string]any{
		"id":            site.ID,
		"slug":          site.Slug,
		"name":          site.Name,
		"status":        site.Status,
		"account_id":    site.AccountID,
		"created_at":    site.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at":    site.UpdatedAt.UTC().Format(time.RFC3339),
		"potential_url": potentialURL(site.Slug),
	}
	if site.ActiveDeploymentID != "" {
		out["active_deployment_id"] = site.ActiveDeploymentID
		out["status"] = model.SiteStatusPublished
	}
	if site.PreviousDeploymentID != "" {
		out["previous_deployment_id"] = site.PreviousDeploymentID
	}
	return out
}

func deploymentDTO(dep model.Deployment) map[string]any {
	out := map[string]any{
		"id":                   dep.ID,
		"site_id":              dep.SiteID,
		"state":                dep.State,
		"requested_size_bytes": dep.RequestedSizeBytes,
		"requested_sha256":     dep.RequestedSHA256,
		"file_count":           dep.FileCount,
		"total_bytes":          dep.TotalBytes,
		"created_at":           dep.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at":           dep.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if dep.ManifestName != "" {
		out["manifest_name"] = dep.ManifestName
	}
	if dep.ErrorCode != "" {
		out["error"] = map[string]any{"code": dep.ErrorCode, "message": dep.ErrorMessage}
	}
	if dep.ValidatedAt != nil {
		out["validated_at"] = dep.ValidatedAt.UTC().Format(time.RFC3339)
	}
	if dep.PublishedAt != nil {
		out["published_at"] = dep.PublishedAt.UTC().Format(time.RFC3339)
	}
	if dep.ValidationReport != "" {
		var report any
		if json.Unmarshal([]byte(dep.ValidationReport), &report) == nil {
			out["validation"] = trimValidation(report)
		}
	}
	return out
}

// trimValidation bounds the size of embedded reports returned to agents.
func trimValidation(report any) any {
	object, ok := report.(map[string]any)
	if !ok {
		return report
	}
	for _, key := range []string{"errors", "warnings"} {
		if issues, ok := object[key].([]any); ok && len(issues) > 32 {
			object[key] = issues[:32]
			object["truncated"] = true
		}
	}
	return object
}

func potentialURL(slug string) string {
	return "http://" + slug + ".localhost:8080"
}

var _ = fmt.Sprintf
var _ = sitedb.ErrNotFound
