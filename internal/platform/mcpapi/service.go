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
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/agentknowledge"
	"mcp-hosting/internal/platform/analytics"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/platform/formsapi"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/ops"
	"mcp-hosting/internal/platform/seo"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/platform/sitedb"
	"mcp-hosting/internal/security"
)

// Deps are the domain services used by the tools.
type Deps struct {
	Config       config.Config
	Sites        *site.Service
	Deployments  *deploy.Service
	Content      *content.Service
	Media        *media.Service
	Forms        *formsapi.Service
	Commerce     *commerce.Service
	Integrations *integrations.Service
	SecretSetup  *integrations.SecretSetup
	Domains      *domain.Service
	Backup       *backup.Service
	Analytics    *analytics.Service
	Ops          *ops.Service
	Catalog      capabilities.Catalog
	// Knowledge is the single owner of agent-facing instruction text (ADR-0031).
	Knowledge *agentknowledge.Package
	// SigningKey authenticates confirmation tokens.
	SigningKey []byte
	Logger     *slog.Logger
	Metrics    ContractMetrics
	Now        func() time.Time
	Version    string
	Commit     string
}

// ContractMetrics is the narrow observability seam used by the MCP adapter.
// httpapi.Metrics implements it without making mcpapi depend on the HTTP layer.
type ContractMetrics interface {
	ObserveMCPContract(status string, responseBytes int, unchanged bool)
}

// supportedProtocolVersions is the advertised and enforced protocol set.
var supportedProtocolVersions = []string{"2025-06-18", "2025-11-25", "2026-07-28"}

// Service builds one MCP server per authenticated request.
type Service struct {
	deps      Deps
	sdkLogger *slog.Logger
	auditSEO  func(context.Context, model.Site, *deploy.Release) (seo.Report, error)

	// tool registry: the set of tool names actually registered, guarded to be
	// safe across concurrent ServerFor invocations. It is the single source of
	// the contract's runtime tools list (FR-216).
	toolMu          sync.Mutex
	registeredTools map[string]struct{}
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
	if deps.Knowledge == nil {
		deps.Knowledge = agentknowledge.New()
	}
	return &Service{
		deps:            deps,
		sdkLogger:       slog.New(newLevelFilter(deps.Logger.Handler(), slog.LevelInfo)),
		registeredTools: make(map[string]struct{}),
	}, nil
}

// Capabilities reports whether the MCP endpoint is enabled.
func (s *Service) Enabled() bool { return s.deps.Config.MCPEnabled }

// Instructions is the optional server-level instruction string.
func (s *Service) Instructions() string { return s.deps.Knowledge.Bootstrap() }

// ServerFor builds an MCP server bound to one authenticated principal.
func (s *Service) ServerFor(principal security.Principal) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "mcp-hosting",
		Title:   "MCP-native Hosting",
		Version: s.deps.Version,
	}, &mcp.ServerOptions{
		Instructions: s.deps.Knowledge.Bootstrap(),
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
	s.registerCommerceTools(server, principal)
	s.registerIntegrationTools(server, principal)
	s.registerIntegrationSecretTools(server, principal)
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
	s.recordToolName(tool.Name)
	mcp.AddTool(server, tool, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, map[string]any, error) {
		if timeout := s.deps.Config.MCPToolTimeout; timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		started := s.deps.Now()
		requestID := requestIDFromContext(ctx)
		contractIn, isContract := any(in).(contractInput)
		var requestAttrs []any
		if isContract {
			requestAttrs = s.contractRequestLogAttrs(contractIn)
		}
		if scope != "" {
			if scopeErr := principal.Require(scope); scopeErr != nil {
				apiErr := toAPIError(scopeErr, requestID)
				s.observeContract(isContract, "error", 0, false)
				s.logCall(tool.Name, principal.ID, "", requestID, "error", started, scopeErr, requestAttrs...)
				return errorResult(apiErr), map[string]any{"error": apiErr}, nil
			}
		}
		payload, err := handler(ctx, in)
		if err != nil {
			apiErr := toAPIError(err, requestID)
			s.observeContract(isContract, "error", 0, false)
			s.logCall(tool.Name, principal.ID, "", requestID, "error", started, err, requestAttrs...)
			return errorResult(apiErr), map[string]any{"error": apiErr}, nil
		}
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			apiErr := apiError{Code: "internal", Message: "result could not be encoded", RequestID: requestID}
			s.observeContract(isContract, "error", 0, false)
			s.logCall(tool.Name, principal.ID, "", requestID, "error", started, marshalErr, requestAttrs...)
			return errorResult(apiErr), map[string]any{"error": apiErr}, nil
		}
		if len(encoded) > s.deps.Config.MCPMaxResponseBytes {
			apiErr := apiError{Code: "response_too_large", Message: "result exceeds the response limit; request a smaller topic selection", RequestID: requestID}
			s.observeContract(isContract, "error", 0, false)
			s.logCall(tool.Name, principal.ID, "", requestID, "error", started, apiErr, requestAttrs...)
			return errorResult(apiErr), map[string]any{"error": apiErr}, nil
		}
		var extra []any
		if isContract {
			extra = s.contractLogAttrs(payload, len(encoded))
			unchanged, _ := payload["unchanged"].(bool)
			s.observeContract(true, "ok", len(encoded), unchanged)
		}
		s.logCall(tool.Name, principal.ID, siteIDOf(payload), requestID, "ok", started, nil, extra...)
		// Returning the payload as the typed output lets the SDK populate both
		// structuredContent and the JSON text content consistently.
		_ = encoded
		return nil, payload, nil
	})
}

func (s *Service) observeContract(isContract bool, status string, responseBytes int, unchanged bool) {
	if isContract && s.deps.Metrics != nil {
		s.deps.Metrics.ObserveMCPContract(status, responseBytes, unchanged)
	}
}

// recordToolName adds a tool name to the registry. The set is identical across
// principals (scopes are enforced per call, not per registration), so it fills
// to a finite, stable set on the first ServerFor and stays there.
func (s *Service) recordToolName(name string) {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	if s.registeredTools == nil {
		s.registeredTools = make(map[string]struct{})
	}
	s.registeredTools[name] = struct{}{}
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

func (s *Service) logCall(tool, principalID, siteID, requestID, status string, started time.Time, err error, extra ...any) {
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
	attrs = append(attrs, extra...)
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

// contractLogAttrs returns the knowledge-scoped audit fields required by
// FR-242 (topics, response mode, knowledge revision, unchanged and response
// bytes) for the get_development_contract tool. No topic/AGENTS.md bodies or
// project content are logged.
func (s *Service) contractLogAttrs(payload map[string]any, responseBytes int) []any {
	kg := s.deps.Knowledge
	attrs := []any{
		"knowledge_revision", kg.Manifest().KnowledgeRevision,
		"response_bytes", responseBytes,
	}
	if mode, ok := payload["response_mode"].(string); ok && mode != "" {
		attrs = append(attrs, "response_mode", mode)
	}
	attrs = append(attrs, "topics", strings.Join(topicIDsOf(payload["topics"]), ","))
	if unchanged, ok := payload["unchanged"].(bool); ok && unchanged {
		attrs = append(attrs, "unchanged", true)
	}
	return attrs
}

func (s *Service) contractRequestLogAttrs(in contractInput) []any {
	mode := in.ResponseMode
	if mode == "" {
		mode = "manifest"
	}
	ids := append([]string(nil), in.Topics...)
	if len(ids) == 0 {
		selection := s.deps.Knowledge.Select(agentknowledge.SelectRequest{})
		ids = make([]string, 0, len(selection.Topics))
		for _, topic := range selection.Topics {
			ids = append(ids, topic.ID)
		}
	}
	return []any{
		"knowledge_revision", s.deps.Knowledge.Manifest().KnowledgeRevision,
		"response_mode", mode,
		"topics", strings.Join(ids, ","),
		"response_bytes", 0,
	}
}

func topicIDsOf(value any) []string {
	var ids []string
	switch topics := value.(type) {
	case []map[string]any:
		for _, topic := range topics {
			if id, ok := topic["id"].(string); ok {
				ids = append(ids, id)
			}
		}
	case []any:
		for _, raw := range topics {
			if topic, ok := raw.(map[string]any); ok {
				if id, ok := topic["id"].(string); ok {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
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

func (s *Service) siteDTO(ctx context.Context, site model.Site) map[string]any {
	out := map[string]any{
		"id":            site.ID,
		"slug":          site.Slug,
		"name":          site.Name,
		"status":        site.PublicationStatus(),
		"account_id":    site.AccountID,
		"created_at":    site.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at":    site.UpdatedAt.UTC().Format(time.RFC3339),
		"potential_url": s.siteURL(ctx, site),
	}
	if site.ActiveDeploymentID != "" {
		out["active_deployment_id"] = site.ActiveDeploymentID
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

// siteURL returns the single public URL of a site: its active custom domain
// when one is active, otherwise its slug host. Agents report this URL, so it
// must never name a secondary domain.
func (s *Service) siteURL(ctx context.Context, site model.Site) string {
	if s.deps.Domains != nil {
		if host := s.deps.Domains.CanonicalHost(ctx, site); host != "" {
			return s.deps.Config.HostURL(host)
		}
	}
	return s.deps.Config.SiteURL(site.Slug)
}

var _ = fmt.Sprintf
var _ = sitedb.ErrNotFound
