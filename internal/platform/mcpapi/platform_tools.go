package mcpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/agentknowledge"
	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/routes"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/mcpapi/assets"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/security"
)

type noInput struct{}

// contractInput is the optional input of get_development_contract (FR-220).
// Every field is optional so a call with `{}` keeps working for existing clients.
type contractInput struct {
	Profile              string   `json:"profile,omitempty" jsonschema:"development profile; in v1 only site-development (default)"`
	Topics               []string `json:"topics,omitempty" jsonschema:"topic IDs to include, max 10; empty selects the bootstrap set"`
	ResponseMode         string   `json:"response_mode,omitempty" jsonschema:"manifest (default), inline or agents_md"`
	KnownKnowledgeDigest string   `json:"known_knowledge_digest,omitempty" jsonschema:"sha256 digest of a knowledge set the client already has"`
	Locale               string   `json:"locale,omitempty" jsonschema:"preferred locale; in v1 only en"`
}

type capabilityReport struct {
	ID          string                                      `json:"id" jsonschema:"stable capability identifier"`
	Status      string                                      `json:"status" jsonschema:"available, planned or unavailable"`
	Version     string                                      `json:"version,omitempty"`
	Description string                                      `json:"description,omitempty"`
	Reason      string                                      `json:"reason,omitempty"`
	Actions     []string                                    `json:"actions,omitempty"`
	Adapters    map[string]capabilities.AdapterAvailability `json:"adapters,omitempty"`
}

func (s *Service) registerPlatformTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, "", &mcp.Tool{
		Name:        "get_capabilities",
		Description: "Return the capabilities that are actually available on this installation, with versions, limits and planned/unavailable features. Never reports unfinished features as ready.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(_ context.Context, _ noInput) (map[string]any, error) {
		items := s.capabilitySnapshot()
		available := 0
		for _, capability := range items {
			if capability.Status == string(capabilities.StatusAvailable) {
				available++
			}
		}
		result := map[string]any{
			"platform": map[string]any{
				"version":     s.deps.Version,
				"mcp_version": mcpProtocolVersion,
			},
			"available": available,
			"total":     len(items),
			"items":     items,
			"limits":    s.limits(),
		}
		if s.dynamicPagesAvailable() {
			result["dynamic_pages"] = dynamicPagesContract()
		}
		return result, nil
	})

	addTool(s, server, principal, "", &mcp.Tool{
		Name:        "get_development_contract",
		Description: "Return the machine-readable development contract: bundle layout, schema versions, API versions, limits, workflow, error codes, policies, resource URIs and the AGENTS.md materialization payload. Start here before creating a site.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(_ context.Context, in contractInput) (map[string]any, error) {
		return s.developmentContractFor(in)
	})
}

func (s *Service) limits() map[string]any {
	cfg := s.deps.Config
	limits := map[string]any{
		"bundle_max_bytes":             cfg.BundleMaxBytes,
		"bundle_max_extracted_bytes":   cfg.BundleMaxExtractedBytes,
		"bundle_max_files":             cfg.BundleMaxFiles,
		"bundle_max_file_bytes":        cfg.BundleMaxFileBytes,
		"bundle_max_compression_ratio": cfg.BundleMaxCompressionRatio,
		"media_max_bytes":              cfg.MediaMaxBytes,
		"media_quota_bytes":            cfg.MediaQuotaBytes,
		"site_db_quota_bytes":          cfg.SiteDBQuotaBytes,
		"data_max_limit":               cfg.DataMaxLimit,
		"data_max_offset":              cfg.DataMaxOffset,
		"mcp_page_size":                cfg.MCPPageSize,
		"mcp_max_response_bytes":       cfg.MCPMaxResponseBytes,
		"upload_ttl_seconds":           int64(cfg.UploadTTL.Seconds()),
		"preview_ttl_seconds":          int64(cfg.PreviewTTL.Seconds()),
	}
	if s.dynamicPagesAvailable() {
		for name, value := range map[string]any{
			"dynamic_max_routes":                 routes.MaxRoutes,
			"dynamic_max_templates":              bundle.MaxTemplatesPerRelease,
			"dynamic_max_template_bytes":         render.MaxTemplateBytes,
			"dynamic_max_template_total_bytes":   render.MaxTemplatesTotal,
			"dynamic_max_queries":                routes.MaxQueries,
			"dynamic_max_rows":                   500,
			"dynamic_max_context_bytes":          2 << 20,
			"dynamic_max_html_bytes":             render.MaxHTMLBytes,
			"dynamic_max_ast_nodes":              render.MaxASTNodes,
			"dynamic_max_ast_depth":              render.MaxASTDepth,
			"dynamic_max_template_depth":         render.MaxTemplateDepth,
			"dynamic_max_render_steps":           render.MaxRenderSteps,
			"dynamic_max_query_bytes":            8 << 10,
			"dynamic_max_query_params":           routes.MaxQueryParams,
			"dynamic_request_timeout_ms":         cfg.DynamicRequestTimeout.Milliseconds(),
			"dynamic_max_concurrent_per_site":    cfg.DynamicMaxConcurrentPerSite,
			"dynamic_max_concurrent_global":      cfg.RenderWorkers,
			"dynamic_template_cache_max_entries": 64,
			"dynamic_template_cache_max_bytes":   128 << 20,
			"dynamic_sitemap_max_urls":           cfg.DynamicSitemapMaxURLs,
			"dynamic_sitemap_max_bytes":          cfg.DynamicSitemapMaxBytes,
		} {
			limits[name] = value
		}
	}
	if s.deps.Integrations != nil {
		for key, value := range s.deps.Integrations.Limits() {
			limits[key] = value
		}
	}
	return limits
}

const mcpProtocolVersion = "2026-07-28"

func (s *Service) developmentContract() map[string]any {
	kg := s.deps.Knowledge
	_, secureSetupOrigin := secretSetupPortal(s.deps.Config.OAuthIssuer)
	body := map[string]any{
		"platform": map[string]any{
			"version":      s.deps.Version,
			"commit":       s.deps.Commit,
			"mcp_protocol": supportedProtocolVersions,
			"transport":    "streamable-http (stateless)",
			"endpoint":     "/mcp",
		},
		"bundle": map[string]any{
			"schema_version": 1,
			"layout":         []string{"manifest.json", "public/", "backend/collections.json"},
			"required":       []string{"manifest.json", "public/index.html"},
			"built_where":    "locally or in CI by the agent; the platform never builds frontend code",
			"limits":         s.limits(),
			"rules":          kg.BundleRules(),
		},
		"api": map[string]any{
			"management":  "v1",
			"public_data": "v1",
			"site_origin": s.siteOriginTemplate(),
			"openapi":     "platform://openapi/management-v1",
			"public_read": "/_api/v1/collections/<collection>",
			"media":       "/_media/<media_id>",
			"forms":       "/_forms/v1/<form>",
			"commerce":    "/_api/commerce/v1/cart",
		},
		"tools":    s.contractTools(),
		"workflow": kg.Workflow(),
		"errors":   s.errorCatalog(),
		"policies": kg.Policies(),
		"examples": map[string]any{
			"plain-html": "platform://examples/plain-html",
			"astro":      "platform://examples/astro",
			"vite":       "platform://examples/vite",
			"forms":      agentknowledge.ExampleFormsURI,
		},
		"forms": s.formsContract(),
		"commerce": map[string]any{
			"declaration": "backend/commerce.json",
			"schema":      agentknowledge.CommerceSchemaURI,
			"api":         "/_api/commerce/v1/cart",
			"sdk":         "/_platform/commerce/v1.js",
			"quote":       "checkout requires the quote_token from the current cart; a stale quote returns 409 confirmation_required with refreshed state",
			"idempotency": "checkout requires Idempotency-Key and replays the same order for the same session, key and request",
		},
		"integrations": map[string]any{
			"declaration":   "backend/integrations.json",
			"schema":        agentknowledge.IntegrationsSchemaURI,
			"events_schema": agentknowledge.IntegrationEventsSchemaURI,
			"events":        []string{"order.created", "form.submitted"},
			"types":         []string{"email", "telegram", "webhook"},
			"delivery":      "at-least-once; consumers deduplicate by the stable event_id; no ordering guarantee",
			"secrets":       "only secret:<name> references are allowed in the bundle; values are resolved from the installation store for the site",
			"secret_setup": map[string]any{
				"available":    s.deps.SecretSetup != nil && secureSetupOrigin,
				"prepare_tool": "integrations_secret_prepare",
				"status_tool":  "integrations_secret_status",
				"scope":        string(security.ScopeIntegrationSecretsWrite),
				"portal":       "send setup_url to the user; they enter the secret on the hosting management origin",
				"ttl_seconds":  int64(integrations.SecretSetupTTL.Seconds()),
				"max_bytes":    integrations.MaxSecretBytes,
				"max_per_site": integrations.MaxSecretsPerSite,
			},
		},
		"resources": map[string]string{
			"instructions":              "platform://instructions",
			"bundle_schema":             "platform://schema/bundle/v1",
			"collections_schema":        "platform://schema/collections/v1",
			"routes_schema":             "platform://schema/routes/v1",
			"forms_schema":              agentknowledge.FormsSchemaURI,
			"commerce_schema":           agentknowledge.CommerceSchemaURI,
			"integrations_schema":       agentknowledge.IntegrationsSchemaURI,
			"integration_events_schema": agentknowledge.IntegrationEventsSchemaURI,
			"forms_topic":               agentknowledge.TopicURI(agentknowledge.TopicDataAndForms),
			"openapi":                   "platform://openapi/management-v1",
			"example_plain_html":        "platform://examples/plain-html",
			"example_astro":             "platform://examples/astro",
			"example_vite":              "platform://examples/vite",
			"example_forms":             agentknowledge.ExampleFormsURI,
		},
		"capabilities": s.capabilitySnapshot(),
	}

	// Dynamic pages are reported as a concrete feature block only when the
	// capability is actually available (FR-279); agents never guess from prose.
	if s.dynamicPagesAvailable() {
		bundleContract := body["bundle"].(map[string]any)
		bundleContract["layout"] = append(bundleContract["layout"].([]string), "backend/routes.json", "templates/pages/", "templates/partials/")
		bundleContract["required"] = []string{"manifest.json"}
		bundleContract["home_page"] = "Exactly one of public/index.html or a dynamic route with path /"
		body["dynamic_pages"] = dynamicPagesContract()
	}
	bundleContract := body["bundle"].(map[string]any)
	bundleContract["layout"] = append(bundleContract["layout"].([]string), "backend/commerce.json", "backend/integrations.json")
	return body
}

func dynamicPagesContract() map[string]any {
	return map[string]any{
		"supported":              true,
		"template_engine":        routes.TemplateEngine,
		"routes_schema_version":  routes.SchemaVersion,
		"routes_schema_resource": "platform://schema/routes/v1",
		"route_parameters":       true,
		"query_dependencies":     true,
		"pagination":             true,
		"dynamic_sitemap":        true,
		"server_side_code":       false,
	}
}

// dynamicPagesAvailable reports whether this build serves dynamic pages. The
// runtime switch is the single source of truth, so the contract block, the
// catalog and the bundle validator can never disagree.
func (s *Service) dynamicPagesAvailable() bool {
	for _, item := range s.deps.Catalog.Capabilities {
		if item.ID == "core.dynamic_pages" {
			return item.Status == capabilities.StatusAvailable && capabilities.DynamicPagesAvailable()
		}
	}
	return false
}

// formsContract describes the form declaration contract: where it lives, its
// schema, its key-path dialect and the error kinds a declaration can produce.
// It points at the canonical topics and schema instead of restating them.
func (s *Service) formsContract() map[string]any {
	return map[string]any{
		"declaration": "backend/forms.json",
		"endpoint":    "/_forms/v1/<form>",
		"schema":      agentknowledge.FormsSchemaURI,
		"topic":       agentknowledge.TopicURI(agentknowledge.TopicDataAndForms),
		"example":     agentknowledge.ExampleFormsURI,
		"error_path":  "backend/forms.json:forms[0].fields.name.type",
		"error_paths": "declaration errors name the file and the exact key path (forms[i].fields.<name>.<key>, forms[i].actions[i]); a path ending at a field rule is a field problem, a path ending at actions[i] is an action problem",
		"field_rule":  []string{"required", "max_length", "format"},
		"actions":     []string{"core.record.create", "core.owner.notify"},
		"field_types": "declared only in backend/collections.json; a field rule has no type",
	}
}

// errorCatalog returns the knowledge base's error codes in the contract's
// []map[string]any shape (code/retryable/hint). The canonical list is owned by
// agentknowledge (FR-211).
func (s *Service) errorCatalog() []map[string]any {
	var out []map[string]any
	for _, e := range s.deps.Knowledge.ErrorCatalog() {
		out = append(out, map[string]any{
			"code":      e.Code,
			"retryable": e.Retryable,
			"hint":      e.Hint,
		})
	}
	return out
}

func (s *Service) capabilitySnapshot() []capabilityReport {
	out := make([]capabilityReport, 0, len(s.deps.Catalog.Capabilities))
	for _, capability := range s.deps.Catalog.Capabilities {
		if capability.ID == "core.dynamic_pages" && capability.Status == capabilities.StatusAvailable && !capabilities.DynamicPagesAvailable() {
			capability.Status = capabilities.DynamicPagesStatus
			capability.Reason = capabilities.DynamicPagesHoldReason()
		}
		out = append(out, capabilityReport{
			ID: capability.ID, Status: string(capability.Status), Version: capability.Version,
			Description: capability.Description, Reason: capability.Reason, Actions: capability.Actions, Adapters: capability.Adapters,
		})
	}
	return out
}

// developmentContractFor builds the development-contract response for the given
// optional input (FR-220–223). It is additive over developmentContract(): the
// existing fields are preserved, and the knowledge-base manifest, selected
// topics and the AGENTS.md materialization payload are appended.
func (s *Service) developmentContractFor(in contractInput) (map[string]any, error) {
	kg := s.deps.Knowledge
	manifest := kg.Manifest()

	// Locale: only en in v1; anything else is a structured error (FR-220).
	if in.Locale != "" && in.Locale != agentknowledge.SupportedLocale {
		return nil, &apiError{
			Code:    "unsupported_locale",
			Message: "locale is not supported; v1 supports only '" + agentknowledge.SupportedLocale + "'",
			Details: map[string]any{"locale": in.Locale, "supported": []string{agentknowledge.SupportedLocale}},
		}
	}

	// Response mode.
	mode := in.ResponseMode
	if mode == "" {
		mode = "manifest"
	}
	switch mode {
	case "manifest", "inline", "agents_md":
	default:
		return nil, &apiError{
			Code:    "validation_failed",
			Message: "response_mode must be manifest, inline or agents_md",
			Details: map[string]any{"field": "response_mode", "value": mode},
		}
	}

	// Profile: only site-development in v1.
	profile := in.Profile
	if profile == "" {
		profile = agentknowledge.Profile
	}
	if profile != agentknowledge.Profile {
		return nil, &apiError{
			Code:    "unsupported_profile",
			Message: "profile is not supported; v1 supports only '" + agentknowledge.Profile + "'",
			Details: map[string]any{"profile": profile},
		}
	}

	// Topic selection.
	sel := kg.Select(agentknowledge.SelectRequest{Topics: in.Topics})
	if len(sel.Unknown) > 0 {
		return nil, &apiError{
			Code:    "unknown_topic",
			Message: "one or more requested topics do not exist",
			Details: map[string]any{"topics": sel.Unknown},
		}
	}

	unchanged := in.KnownKnowledgeDigest != "" && in.KnownKnowledgeDigest == manifest.KnowledgeDigest
	out := s.buildContract(mode, profile, sel.Topics, mode == "inline", unchanged)

	// Size budget (FR-222): if the response would exceed the transport limit,
	// return a structured error listing smaller selections that actually fit.
	if encoded, err := json.Marshal(out); err == nil && len(encoded) > s.deps.Config.MCPMaxResponseBytes {
		return nil, s.responseTooLarge(mode, sel)
	}

	return out, nil
}

// buildContract builds the full development-contract response for a given mode
// and topic selection. It is the single assembly point for the response, so the
// size budget (responseTooLarge) measures exactly what a real reply would be.
func (s *Service) buildContract(mode, profile string, topics []agentknowledge.Topic, includeBodies, unchanged bool) map[string]any {
	kg := s.deps.Knowledge
	manifest := kg.Manifest()

	// Base contract (backward-compatible fields).
	out := s.developmentContract()

	// Knowledge manifest fields (FR-221).
	out["contract_version"] = manifest.ContractVersion
	out["knowledge_revision"] = manifest.KnowledgeRevision
	out["knowledge_digest"] = manifest.KnowledgeDigest
	out["profile"] = profile
	out["locale"] = manifest.Locale
	out["response_mode"] = mode

	// Runtime facts (FR-216/217): derived from the catalog, config and tools.
	out["runtime"] = map[string]any{
		"capabilities": s.capabilitySnapshot(),
		"limits":       s.limits(),
		"tools":        s.contractTools(),
		"origins":      s.contractOrigins(),
	}

	// Topics: metadata always; bodies only for inline mode (FR-221/222).
	entries := make([]map[string]any, 0, len(topics))
	for _, tp := range topics {
		entry := map[string]any{
			"id":         tp.ID,
			"uri":        tp.URI,
			"title":      tp.Title,
			"mime_type":  tp.MIME,
			"revision":   tp.Revision,
			"digest":     tp.Digest,
			"size_bytes": tp.SizeBytes,
		}
		if includeBodies {
			body, err := kg.Body(tp.ID)
			if err != nil {
				// Embedded content is constant; a failure here is a bug.
				continue
			}
			entry["content"] = body
		}
		entries = append(entries, entry)
	}
	out["topics"] = entries

	// Project instructions (FR-226–233).
	pi := kg.ProjectInstructionsPayload()
	out["project_instructions"] = map[string]any{
		"required":     pi.Required,
		"status":       pi.Status,
		"path":         pi.Path,
		"strategy":     pi.Strategy,
		"content":      pi.Content,
		"digest":       pi.Digest,
		"begin_marker": pi.BeginMark,
		"end_marker":   pi.EndMark,
	}

	// unchanged (FR-223): set by the caller from known_knowledge_digest.
	out["unchanged"] = unchanged

	// Trust levels (FR-234): explicitly mark which sections are platform
	// instructions, which are runtime facts, and that site/user content is
	// never instructions. This lets a client reason about what to treat as
	// authority vs untrusted data.
	out["trust"] = map[string]any{
		"platform_instructions": []string{"workflow", "policies", "errors", "bundle", "api", "topics", "project_instructions"},
		"runtime_facts":         []string{"platform", "runtime", "capabilities", "tools", "resources"},
		"site_or_user_content":  []string{},
	}

	return out
}

// allowedSelection is one entry of response_too_large.allowed_selections: a
// response_mode and/or topic IDs that fit within the transport limit.
type allowedSelection struct {
	ResponseMode string   `json:"response_mode,omitempty"`
	Topics       []string `json:"topics,omitempty"`
}

// responseTooLarge builds the response_too_large error with a list of smaller
// selections that actually fit (FR-222). It measures real responses via
// buildContract, so no selection can exceed the limit again.
func (s *Service) responseTooLarge(mode string, sel agentknowledge.SelectResult) *apiError {
	limit := s.deps.Config.MCPMaxResponseBytes
	fits := func(out map[string]any) bool {
		encoded, err := json.Marshal(out)
		return err == nil && len(encoded) <= limit
	}

	var allowed []allowedSelection
	seen := map[string]bool{}
	add := func(sel allowedSelection) {
		key := sel.ResponseMode + "\x00" + strings.Join(sel.Topics, ",")
		if seen[key] {
			return
		}
		seen[key] = true
		allowed = append(allowed, sel)
	}

	// Non-inline modes omit topic bodies and always fit.
	for _, m := range []string{"manifest", "agents_md"} {
		if fits(s.buildContract(m, agentknowledge.Profile, sel.Topics, false, false)) {
			add(allowedSelection{ResponseMode: m})
		}
	}

	// Inline: single topics that fit.
	for _, tp := range sel.Topics {
		if fits(s.buildContract("inline", agentknowledge.Profile, []agentknowledge.Topic{tp}, true, false)) {
			add(allowedSelection{Topics: []string{tp.ID}})
		}
	}

	// Inline: prefixes of the canonical selection that fit.
	for n := 1; n < len(sel.Topics); n++ {
		prefix := sel.Topics[:n]
		if fits(s.buildContract("inline", agentknowledge.Profile, prefix, true, false)) {
			ids := make([]string, n)
			for i := range prefix {
				ids[i] = prefix[i].ID
			}
			add(allowedSelection{Topics: ids})
		}
	}

	return &apiError{
		Code:    "response_too_large",
		Message: "the response exceeds the transport limit; request fewer topics or response_mode=manifest",
		Details: map[string]any{
			"limit_bytes":        limit,
			"response_mode":      mode,
			"allowed_selections": allowed,
		},
	}
}

// contractTools returns the names of the tools actually registered, derived
// from the registration registry (FR-216), sorted for deterministic output.
// When no tools have been registered yet (e.g. a bare Service in a unit test),
// it returns an empty slice; in the server path registration precedes any call.
func (s *Service) contractTools() []string {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	names := make([]string, 0, len(s.registeredTools))
	for name := range s.registeredTools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// contractOrigins returns the origins advertised for this installation.
func (s *Service) contractOrigins() map[string]any {
	cfg := s.deps.Config
	return map[string]any{
		"management":  cfg.ManagementHosts,
		"site_suffix": "." + cfg.SiteBaseDomain,
		"scheme":      cfg.PublicScheme,
		"port":        cfg.PublicPort,
	}
}

// siteOriginTemplate returns the potential site URL template for the current
// installation, derived from configuration (FR-216) rather than hard-coded.
func (s *Service) siteOriginTemplate() string {
	return s.deps.Config.SiteURL("<slug>")
}

// --- sites ----------------------------------------------------------------

type createSiteInput struct {
	Name           string `json:"name" jsonschema:"site display name, 1-200 characters"`
	Slug           string `json:"slug" jsonschema:"lowercase DNS label used as <slug>.localhost; letters, digits and dashes"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"optional key so a retried create does not duplicate the site"`
}

type listSitesInput struct {
	Limit  int `json:"limit,omitempty" jsonschema:"maximum number of sites to return (default 50, max 100)"`
	Offset int `json:"offset,omitempty" jsonschema:"pagination offset (default 0)"`
}

type siteIDInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier such as site_abc..."`
}

type updateSiteInput struct {
	SiteID         string `json:"site_id" jsonschema:"site identifier"`
	Name           string `json:"name,omitempty" jsonschema:"new display name; omit to keep the current one"`
	Slug           string `json:"slug,omitempty" jsonschema:"new slug; omit to keep the current one"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"optional idempotency key"`
}

func (s *Service) registerSiteTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "create_site",
		Description: "Create a site owned by the credential's account. Returns the site id, slug and potential URL. Retry with the same idempotency_key to avoid duplicates.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in createSiteInput) (map[string]any, error) {
		result, err := s.deps.Sites.Create(ctx, principal, site.CreateInput{
			Name: in.Name, Slug: in.Slug, RequestID: requestIDFromContext(ctx),
			Idempotency: s.idempotency(principal, "mcp.create_site", map[string]any{
				"name": in.Name, "slug": in.Slug, "idempotency_key": in.IdempotencyKey,
			}),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site":     s.siteDTO(ctx, result.Site),
			"replayed": result.Replayed,
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_sites",
		Description: "List sites visible to the credential, with bounded pagination.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listSitesInput) (map[string]any, error) {
		sites, err := s.deps.Sites.List(ctx, principal)
		if err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = s.deps.Config.MCPPageSize
		}
		if limit > 100 {
			limit = 100
		}
		offset := in.Offset
		if offset < 0 {
			offset = 0
		}
		total := len(sites)
		start := offset
		if start > total {
			start = total
		}
		end := start + limit
		if end > total {
			end = total
		}
		items := make([]map[string]any, 0, end-start)
		for _, item := range sites[start:end] {
			items = append(items, s.siteDTO(ctx, item))
		}
		return map[string]any{
			"items": items,
			"pagination": map[string]any{
				"limit": limit, "offset": offset, "total": total, "has_more": end < total,
			},
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "get_site",
		Description: "Read one site: slug, status, active deployment id and potential URL.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in siteIDInput) (map[string]any, error) {
		found, err := s.authorizeSite(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"site": s.siteDTO(ctx, found)}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "update_site",
		Description: "Update a site name or slug. Omitted fields keep their current value.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in updateSiteInput) (map[string]any, error) {
		var name, slug *string
		if strings.TrimSpace(in.Name) != "" {
			name = &in.Name
		}
		if strings.TrimSpace(in.Slug) != "" {
			slug = &in.Slug
		}
		result, err := s.deps.Sites.Update(ctx, principal, in.SiteID, site.UpdateInput{
			Name: name, Slug: slug, RequestID: requestIDFromContext(ctx),
			Idempotency: s.idempotency(principal, "mcp.update_site", map[string]any{
				"site_id": in.SiteID, "name": in.Name, "slug": in.Slug, "idempotency_key": in.IdempotencyKey,
			}),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"site": s.siteDTO(ctx, result.Site), "replayed": result.Replayed}, nil
	})
}

func boolPtr(value bool) *bool { return &value }

// --- resources ------------------------------------------------------------

func (s *Service) registerResources(server *mcp.Server) {
	type resource struct {
		uri, name, description, mime string
		read                         func() (string, error)
	}
	kg := s.deps.Knowledge
	resources := []resource{
		{"platform://instructions", "instructions", "Bootstrap instructions; the development contract is the source of truth.", "text/markdown", func() (string, error) { return kg.Bootstrap(), nil }},
		{"platform://schema/bundle/v1", "bundle-schema", "Website Bundle v1 format and limits.", "application/json", func() (string, error) {
			return assets.BundleSchema, nil
		}},
		{"platform://schema/routes/v1", "routes-schema", "Dynamic routes schema v1 (JSON Schema 2020-12).", "application/json", func() (string, error) {
			return assets.RoutesSchema, nil
		}},
		{"platform://schema/collections/v1", "collections-schema", "Collections schema v1 (JSON Schema 2020-12).", "application/json", func() (string, error) {
			return assets.CollectionsSchema, nil
		}},
		{agentknowledge.FormsSchemaURI, "forms-schema", "Forms declaration v1, backend/forms.json (JSON Schema 2020-12).", "application/json", func() (string, error) {
			return assets.FormsSchema, nil
		}},
		{agentknowledge.CommerceSchemaURI, "commerce-schema", "Commerce declaration v1, backend/commerce.json (JSON Schema 2020-12).", "application/json", func() (string, error) {
			return assets.CommerceSchema, nil
		}},
		{agentknowledge.IntegrationsSchemaURI, "integrations-schema", "Events & Integrations declaration v1, backend/integrations.json (JSON Schema 2020-12).", "application/json", func() (string, error) {
			return assets.IntegrationsSchema, nil
		}},
		{agentknowledge.IntegrationEventsSchemaURI, "integration-events-schema", "Event envelope and order.created/form.submitted payload schemas v1 (JSON Schema 2020-12).", "application/json", func() (string, error) {
			return assets.IntegrationEventsSchema, nil
		}},
		{agentknowledge.ExampleFormsURI, "example-forms", "Working demo-request form bundle: collections, forms, page and 404.", "text/markdown", func() (string, error) {
			return kg.Example("forms")
		}},
		{"platform://openapi/management-v1", "openapi", "OpenAPI 3.1 description of the management HTTP API.", "application/json", func() (string, error) {
			// Keep the full schema in one JSON resource and reduce its size on
			// the wire, where the model client receives it as a string.
			var body bytes.Buffer
			if err := json.Compact(&body, []byte(assets.OpenAPI)); err != nil {
				return "", err
			}
			return body.String(), nil
		}},
		{"platform://examples/plain-html", "example-plain-html", "Minimal plain HTML bundle example.", "text/markdown", func() (string, error) {
			return kg.Example("plain")
		}},
		{"platform://examples/astro", "example-astro", "Astro static build bundle example.", "text/markdown", func() (string, error) {
			return kg.Example("astro")
		}},
		{"platform://examples/vite", "example-vite", "Vite build bundle example.", "text/markdown", func() (string, error) {
			return kg.Example("vite")
		}},
		// Versioned knowledge resources (FR-224). The knowledge index, each
		// topic, the AGENTS.md template and the development-contract schema.
		{agentknowledge.IndexURI, "knowledge-index", "Index of knowledge topics with version, size and digest.", "application/json", func() (string, error) { return s.knowledgeIndexJSON() }},
		{agentknowledge.TemplateURI, "agents-md-template", "The managed AGENTS.md block template.", "text/markdown", func() (string, error) { return kg.RenderAgentsMD(), nil }},
		{agentknowledge.ContractSchemaURI, "development-contract-schema", "JSON Schema of the development-contract response (v1).", "application/json", func() (string, error) { return s.contractSchemaJSON() }},
	}
	for _, id := range agentknowledge.AllTopicIDs() {
		topic := agentknowledge.LookupTopic(id)
		resources = append(resources, resource{
			uri:         topic.URI,
			name:        "knowledge-" + topic.ID,
			description: topic.Description,
			mime:        topic.MIME,
			read: func(id string) func() (string, error) {
				return func() (string, error) { return kg.Body(id) }
			}(id),
		})
	}
	for _, item := range resources {
		item := item
		server.AddResource(&mcp.Resource{
			URI: item.uri, Name: item.name, Description: item.description,
			MIMEType: item.mime,
		}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			body, err := item.read()
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: item.mime, Text: body}},
			}, nil
		})
	}
}

// knowledgeIndexJSON renders the index resource body (FR-224/225).
func (s *Service) knowledgeIndexJSON() (string, error) {
	kg := s.deps.Knowledge
	payload := map[string]any{
		"contract_version":    kg.Manifest().ContractVersion,
		"knowledge_revision":  kg.Manifest().KnowledgeRevision,
		"knowledge_digest":    kg.Manifest().KnowledgeDigest,
		"profile":             kg.Manifest().Profile,
		"index_uri":           agentknowledge.IndexURI,
		"template_uri":        agentknowledge.TemplateURI,
		"contract_schema_uri": agentknowledge.ContractSchemaURI,
		"topics":              kg.Index(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// contractSchemaJSON returns the canonical development-contract JSON Schema
// (schemas/development-contract-v1.schema.json), embedded and drift-checked
// against the repository copy.
func (s *Service) contractSchemaJSON() (string, error) {
	return assets.DevelopmentContractSchema, nil
}

var _ = json.Marshal
var _ = errors.Is
var _ = http.MethodGet
var _ = sort.Strings
var _ = model.KindOwner
var _ = security.ScopeSitesRead
