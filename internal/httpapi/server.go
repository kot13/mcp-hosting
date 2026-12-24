// Package httpapi is the management HTTP adapter. It owns origin policy,
// authentication, idempotency, rate limiting and the error contract; domain
// logic lives in internal/platform services.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"mcp-hosting/internal/platform/analytics"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/platform/dynamic/renderworker"
	"mcp-hosting/internal/platform/formsapi"
	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/mcpapi"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/ops"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/security"
)

// Deps are the dependencies of the HTTP adapter.
type Deps struct {
	Config       config.Config
	Sites        *site.Service
	Deployments  *deploy.Service
	Content      *content.Service
	DataAPI      *dataapi.Service
	Media        *media.Service
	MCP          *mcpapi.Service
	Identity     *identity.Service
	OAuth        *identity.OAuth
	Forms        *formsapi.Service
	Commerce     *commerce.Service
	Integrations *integrations.Service
	SecretSetup  *integrations.SecretSetup
	// RenderPool runs dynamic pages in supervised child processes.
	RenderPool                   *renderworker.Pool
	AllowInProcessRenderForTests bool
	AllowManagementMCPForTests   bool

	Domains       *domain.Service
	Analytics     *analytics.Service
	Backup        *backup.Service
	Ops           *ops.Service
	Authenticator *security.Authenticator
	Catalog       capabilities.Catalog
	// Readiness reports whether migrations succeeded and storage is usable.
	Readiness func() (bool, string)
	// PingStorage checks storage availability for /readyz.
	PingStorage func(ctx context.Context) error
	Logger      *slog.Logger
	Metrics     *Metrics
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Route describes a registered HTTP route. It is used by the contract test that
// keeps OpenAPI and the implementation in sync.
type Route struct {
	Method      string
	Pattern     string
	Scope       security.Scope
	Description string
}

// Server is the management HTTP adapter.
type Server struct {
	deps           Deps
	policy         *HostPolicy
	limiter        *rateLimiter
	formMu         sync.Mutex
	formLimiters   map[string]*rateLimiter
	commerceLimits map[string]*commerceLimiterSet
	now            func() time.Time
	routes         []Route
	// renderPool renders pages in supervised child processes; nil keeps the
	// in-process renderer (A010-10).
	renderPool *renderworker.Pool
	// dynamicCache holds compiled dynamic releases (bounded LRU, F3).
	dynamicCache     *dynamicCacheStore
	dynamicAdmission dynamicAdmission
}

// New builds the adapter. It fails on invalid host policy configuration rather
// than starting with an ambiguous origin model.
func New(deps Deps) (*Server, error) {
	if deps.Sites == nil || deps.Authenticator == nil {
		return nil, errors.New("httpapi: Sites and Authenticator are required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Metrics == nil {
		deps.Metrics = NewMetrics(deps.Now)
	}

	policy, err := NewHostPolicy(deps.Config.ManagementHosts, deps.Config.SiteBaseDomain, deps.Config.TrustedProxyCIDRs)
	if err != nil {
		return nil, err
	}

	s := &Server{
		deps:         deps,
		policy:       policy,
		limiter:      newRateLimiter(deps.Config.RateLimitPerMinute, time.Minute, deps.Now),
		formLimiters: make(map[string]*rateLimiter),
		commerceLimits: map[string]*commerceLimiterSet{
			"cart":     newCommerceLimiterSetForDuration(5000, 1000, 300, 120, time.Minute, deps.Now),
			"read":     newCommerceLimiterSetForDuration(20000, 5000, 1200, 300, time.Minute, deps.Now),
			"checkout": newCommerceLimiterSetForDuration(1000, 300, 120, 30, 10*time.Minute, deps.Now),
		},
		now:          deps.Now,
		dynamicCache: newDynamicCacheStore(dynamicCacheCapacity),
		renderPool:   deps.RenderPool,
	}
	s.dynamicCache.metrics = deps.Metrics
	s.routes = []Route{
		{Method: http.MethodGet, Pattern: "/healthz", Description: "Liveness probe."},
		{Method: http.MethodGet, Pattern: "/readyz", Description: "Readiness probe (storage and migrations)."},
		{Method: http.MethodGet, Pattern: "/management/v1/capabilities", Description: "Built-in capability catalog."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites", Scope: security.ScopeSitesRead, Description: "List sites visible to the credential."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites", Scope: security.ScopeSitesWrite, Description: "Create a site."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}", Scope: security.ScopeSitesRead, Description: "Read one site."},
		{Method: http.MethodPatch, Pattern: "/management/v1/sites/{site_id}", Scope: security.ScopeSitesWrite, Description: "Update a site name or slug."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/deployments", Scope: security.ScopeSitesWrite, Description: "Prepare a deployment and issue a scoped upload credential."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/deployments", Scope: security.ScopeSitesRead, Description: "List deployments of a site."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/deployments/{deployment_id}", Scope: security.ScopeSitesRead, Description: "Read one deployment."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/deployments/{deployment_id}/validate", Scope: security.ScopeSitesWrite, Description: "Validate the uploaded bundle and materialize the release."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/deployments/{deployment_id}/publish", Scope: security.ScopeSitesWrite, Description: "Activate the deployment with CAS."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/deployments/{deployment_id}/rollback", Scope: security.ScopeSitesWrite, Description: "Activate a previous deployment with CAS."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/deployments/{deployment_id}/preview", Scope: security.ScopeSitesRead, Description: "Issue a signed preview URL."},
		{Method: http.MethodPut, Pattern: "/management/v1/uploads/{token}", Description: "Upload bundle bytes using a scoped credential."},

		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/collections", Scope: security.ScopeSitesRead, Description: "List collections and the effective schema revision."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/schema", Scope: security.ScopeSitesRead, Description: "Read the effective collections schema."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/collections/{collection}/schema", Scope: security.ScopeSitesRead, Description: "Read one collection declaration."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/schema/plan", Scope: security.ScopeSitesWrite, Description: "Plan a schema change without writing."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/schema/apply", Scope: security.ScopeSitesWrite, Description: "Apply a planned schema change."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/collections/{collection}/access", Scope: security.ScopeSitesWrite, Description: "Explicitly change public read policy."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/collections/{collection}/records", Scope: security.ScopeSitesRead, Description: "List records of a collection."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/collections/{collection}/records/{record_id}", Scope: security.ScopeSitesRead, Description: "Read one record."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/collections/{collection}/records:upsert", Scope: security.ScopeSitesWrite, Description: "Create or update up to 100 records atomically."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/collections/{collection}/records:delete", Scope: security.ScopeSitesWrite, Description: "Delete up to 100 records atomically."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/media", Scope: security.ScopeSitesWrite, Description: "Prepare a media upload and issue a scoped credential."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/media", Scope: security.ScopeSitesRead, Description: "List media objects of a site."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/media/{media_id}/publish", Scope: security.ScopeSitesWrite, Description: "Publish or unpublish a media object."},
		{Method: http.MethodDelete, Pattern: "/management/v1/sites/{site_id}/media/{media_id}", Scope: security.ScopeSitesWrite, Description: "Delete an unreferenced media object."},
		{Method: http.MethodPut, Pattern: "/management/v1/media-uploads/{token}", Description: "Upload media bytes using a scoped credential."},
		{Method: http.MethodGet, Pattern: "/_api/v1/collections/{collection}", Description: "Public read of an allowlisted collection."},
		{Method: http.MethodGet, Pattern: "/_api/v1/collections/{collection}/{record_id}", Description: "Public read of one allowlisted record."},
		{Method: http.MethodGet, Pattern: "/_media/{media_id}", Description: "Public read of a published media object."},
		{Method: http.MethodPost, Pattern: "/_forms/v1/{name}", Description: "Public form submission on a site origin."},
		{Method: http.MethodGet, Pattern: "/_api/commerce/v1/cart", Description: "Read the anonymous server-side cart."},
		{Method: http.MethodPost, Pattern: "/_api/commerce/v1/cart/items", Description: "Add a product to the anonymous cart."},
		{Method: http.MethodPatch, Pattern: "/_api/commerce/v1/cart/items/{id}", Description: "Set the exact quantity of a cart item."},
		{Method: http.MethodDelete, Pattern: "/_api/commerce/v1/cart/items/{id}", Description: "Remove a cart item."},
		{Method: http.MethodDelete, Pattern: "/_api/commerce/v1/cart", Description: "Clear the anonymous cart."},
		{Method: http.MethodPost, Pattern: "/_api/commerce/v1/checkout", Description: "Confirm current prices and create an order idempotently."},
		{Method: http.MethodGet, Pattern: "/_platform/commerce/v1.js", Description: "Headless Commerce REST wrapper."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/domains", Scope: security.ScopeSitesRead, Description: "List custom domains."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/domains", Scope: security.ScopeSitesWrite, Description: "Add a custom domain."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/domains/{hostname}/verify", Scope: security.ScopeSitesWrite, Description: "Verify a domain via DNS TXT and TLS."},
		{Method: http.MethodDelete, Pattern: "/management/v1/sites/{site_id}/domains/{hostname}", Scope: security.ScopeSitesWrite, Description: "Remove a custom domain."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/domains/{hostname}/primary", Scope: security.ScopeSitesWrite, Description: "Set the primary domain."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/seo", Scope: security.ScopeSitesRead, Description: "SEO audit of the active release."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/analytics", Scope: security.ScopeSitesRead, Description: "Bounded first-party analytics report."},
		{Method: http.MethodPatch, Pattern: "/management/v1/sites/{site_id}/analytics", Scope: security.ScopeSitesWrite, Description: "Enable or disable analytics collection."},
		{Method: http.MethodGet, Pattern: "/management/v1/usage", Scope: security.ScopeAdmin, Description: "Installation usage and degraded-state snapshot."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/logs", Scope: security.ScopeSitesRead, Description: "Bounded sanitized operational events for a site."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/forms", Scope: security.ScopeSitesRead, Description: "Effective forms of the active release."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/forms/{form}/submissions", Scope: security.ScopeSitesRead, Description: "Submissions of one form."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/commerce", Scope: security.ScopeSitesRead, Description: "Active Commerce declaration."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/orders", Scope: security.ScopeCommerceOrdersRead, Description: "List order summaries without customer data."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/orders/{order_id}", Scope: security.ScopeCommerceOrdersRead, Description: "Read one order; PII additionally requires commerce:pii:read."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/orders/{order_id}/status", Scope: security.ScopeCommerceOrdersWrite, Description: "Apply the Commerce order status state machine."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/orders/{order_id}/redact", Scope: security.ScopeCommercePIIErase, Description: "Irreversibly erase customer data from an order."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/integrations", Scope: security.ScopeIntegrationsRead, Description: "List active integrations without secret values."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/integrations/{integration_id}/test", Scope: security.ScopeIntegrationsWrite, Description: "Validate one integration, optionally sending a synthetic confirmed probe."},
		{Method: http.MethodGet, Pattern: "/management/v1/sites/{site_id}/integration-deliveries", Scope: security.ScopeIntegrationsRead, Description: "List the delivery journal without payloads or secrets."},
		{Method: http.MethodPost, Pattern: "/management/v1/sites/{site_id}/integration-deliveries/{delivery_id}/retry", Scope: security.ScopeIntegrationsWrite, Description: "Explicitly requeue one failed integration delivery."},
		{Method: http.MethodPost, Pattern: "/mcp", Description: "MCP Streamable HTTP endpoint (tools, resources, discovery)."},
		{Method: http.MethodGet, Pattern: "/.well-known/oauth-protected-resource", Description: "OAuth protected resource metadata for MCP (RFC 9728)."},
		{Method: http.MethodGet, Pattern: "/.well-known/oauth-authorization-server", Description: "OAuth authorization server metadata (RFC 8414)."},
		{Method: http.MethodPost, Pattern: "/oauth/register", Description: "Dynamic client registration for MCP clients (RFC 7591)."},
		{Method: http.MethodGet, Pattern: "/oauth/authorize", Description: "Authorization endpoint with login and consent."},
		{Method: http.MethodPost, Pattern: "/oauth/authorize", Description: "Consent submission for the authorization endpoint."},
		{Method: http.MethodPost, Pattern: "/oauth/token", Description: "Token endpoint (authorization_code with PKCE, refresh_token)."},
		{Method: http.MethodPost, Pattern: "/oauth/revoke", Description: "Token revocation endpoint (RFC 7009)."},
		{Method: http.MethodGet, Pattern: "/portal", Description: "Account Portal dashboard."},
		{Method: http.MethodGet, Pattern: "/portal/login", Description: "Account Portal login form."},
		{Method: http.MethodPost, Pattern: "/portal/login", Description: "Account Portal login submission."},
		{Method: http.MethodGet, Pattern: "/portal/register", Description: "Account Portal registration form."},
		{Method: http.MethodPost, Pattern: "/portal/register", Description: "Account Portal registration submission."},
		{Method: http.MethodPost, Pattern: "/portal/logout", Description: "Account Portal logout."},
		{Method: http.MethodPost, Pattern: "/portal/tokens", Description: "Create a personal or service token."},
		{Method: http.MethodPost, Pattern: "/portal/tokens/revoke", Description: "Revoke a token."},
		{Method: http.MethodPost, Pattern: "/portal/grants/revoke", Description: "Revoke an OAuth grant."},
		{Method: http.MethodPost, Pattern: "/portal/members", Description: "Add an account member."},
		{Method: http.MethodPost, Pattern: "/portal/members/role", Description: "Change a member role."},
		{Method: http.MethodPost, Pattern: "/portal/accounts", Description: "Create an account."},
		{Method: http.MethodPost, Pattern: "/portal/accounts/status", Description: "Block or unblock account management access."},
		{Method: http.MethodGet, Pattern: "/portal/invitations", Description: "Show a pending account invitation link."},
		{Method: http.MethodGet, Pattern: mcpapi.SecretSetupPortalPath, Description: "Show a pending integration secret setup form."},
		{Method: http.MethodPost, Pattern: mcpapi.SecretSetupPortalPath, Description: "Save an integration secret from the Account Portal."},
		{Method: http.MethodPost, Pattern: "/portal/orders/status", Description: "Account Portal order status update with CSRF and role check."},
	}
	return s, nil
}

// Routes returns the registered routes in stable order.
func (s *Server) Routes() []Route { return append([]Route{}, s.routes...) }

// MigrationsDone is a convenience readiness predicate for callers that only
// need the migration state.
func MigrationsDone(err error) (bool, string) {
	if err != nil {
		return false, "migrations_failed"
	}
	return true, ""
}

// Handler returns the management/site handler with the full middleware chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", s.managementOriginOnly(s.handleHealthz))
	mux.Handle("GET /readyz", s.managementOriginOnly(s.handleReadyz))
	mux.Handle("GET /management/v1/capabilities", s.management("", s.handleCapabilities))
	mux.Handle("GET /management/v1/sites", s.management(security.ScopeSitesRead, s.handleListSites))
	mux.Handle("POST /management/v1/sites", s.management(security.ScopeSitesWrite, s.handleCreateSite))
	mux.Handle("GET /management/v1/sites/{site_id}", s.management(security.ScopeSitesRead, s.handleGetSite))
	mux.Handle("PATCH /management/v1/sites/{site_id}", s.management(security.ScopeSitesWrite, s.handleUpdateSite))

	mux.Handle("POST /management/v1/sites/{site_id}/deployments", s.management(security.ScopeSitesWrite, s.handlePrepareDeployment))
	mux.Handle("GET /management/v1/sites/{site_id}/deployments", s.management(security.ScopeSitesRead, s.handleListDeployments))
	mux.Handle("GET /management/v1/sites/{site_id}/deployments/{deployment_id}", s.management(security.ScopeSitesRead, s.handleGetDeployment))
	mux.Handle("POST /management/v1/sites/{site_id}/deployments/{deployment_id}/validate", s.management(security.ScopeSitesWrite, s.handleValidateDeployment))
	mux.Handle("POST /management/v1/sites/{site_id}/deployments/{deployment_id}/publish", s.management(security.ScopeSitesWrite, s.handlePublishDeployment))
	mux.Handle("POST /management/v1/sites/{site_id}/deployments/{deployment_id}/rollback", s.management(security.ScopeSitesWrite, s.handleRollbackDeployment))
	mux.Handle("GET /management/v1/sites/{site_id}/deployments/{deployment_id}/preview", s.management(security.ScopeSitesRead, s.handleIssuePreview))
	mux.Handle("PUT /management/v1/uploads/{token}", s.uploadHandler())

	mux.Handle("GET /management/v1/sites/{site_id}/collections", s.management(security.ScopeSitesRead, s.handleListCollections))
	mux.Handle("GET /management/v1/sites/{site_id}/schema", s.management(security.ScopeSitesRead, s.handleGetSchema))
	mux.Handle("GET /management/v1/sites/{site_id}/collections/{collection}/schema", s.management(security.ScopeSitesRead, s.handleGetCollectionSchema))
	mux.Handle("POST /management/v1/sites/{site_id}/schema/plan", s.management(security.ScopeSitesWrite, s.handlePlanSchema))
	mux.Handle("POST /management/v1/sites/{site_id}/schema/apply", s.management(security.ScopeSitesWrite, s.handleApplySchema))
	mux.Handle("POST /management/v1/sites/{site_id}/collections/{collection}/access", s.management(security.ScopeSitesWrite, s.handleSetAccess))
	mux.Handle("GET /management/v1/sites/{site_id}/collections/{collection}/records", s.management(security.ScopeCollectionsRead, s.handleListRecords))
	mux.Handle("GET /management/v1/sites/{site_id}/collections/{collection}/records/{record_id}", s.management(security.ScopeCollectionsRead, s.handleGetRecord))
	mux.Handle("POST /management/v1/sites/{site_id}/collections/{collection}/records:upsert", s.management(security.ScopeCollectionsWrite, s.handleUpsertRecords))
	mux.Handle("POST /management/v1/sites/{site_id}/collections/{collection}/records:delete", s.management(security.ScopeSitesWrite, s.handleDeleteRecords))
	mux.Handle("POST /management/v1/sites/{site_id}/media", s.management(security.ScopeSitesWrite, s.handlePrepareMedia))
	mux.Handle("GET /management/v1/sites/{site_id}/media", s.management(security.ScopeSitesRead, s.handleListMedia))
	mux.Handle("POST /management/v1/sites/{site_id}/media/{media_id}/publish", s.management(security.ScopeSitesWrite, s.handlePublishMedia))
	mux.Handle("DELETE /management/v1/sites/{site_id}/media/{media_id}", s.management(security.ScopeSitesWrite, s.handleDeleteMedia))
	mux.Handle("PUT /management/v1/media-uploads/{token}", s.mediaUploadHandler())
	mux.Handle("GET /_api/v1/collections/{collection}", s.publicDataHandler())
	mux.Handle("GET /_api/v1/collections/{collection}/{record_id}", s.publicDataHandler())
	mux.Handle("GET /_media/{media_id}", s.publicMediaHandler())
	mux.Handle("POST /_forms/v1/{name}", s.formsSubmissionHandler())
	mux.Handle("GET /_api/commerce/v1/cart", s.commerceHandler(s.commerceGetCart))
	mux.Handle("POST /_api/commerce/v1/cart/items", s.commerceHandler(s.commerceAddItem))
	mux.Handle("PATCH /_api/commerce/v1/cart/items/{id}", s.commerceHandler(s.commerceUpdateItem))
	mux.Handle("DELETE /_api/commerce/v1/cart/items/{id}", s.commerceHandler(s.commerceRemoveItem))
	mux.Handle("DELETE /_api/commerce/v1/cart", s.commerceHandler(s.commerceClearCart))
	mux.Handle("POST /_api/commerce/v1/checkout", s.commerceHandler(s.commerceCheckout))
	mux.Handle("GET /_platform/commerce/v1.js", s.commerceSDKHandler())
	mux.Handle("GET /management/v1/sites/{site_id}/domains", s.management(security.ScopeSitesRead, s.handleListDomains))
	mux.Handle("POST /management/v1/sites/{site_id}/domains", s.management(security.ScopeSitesWrite, s.handleAddDomain))
	mux.Handle("POST /management/v1/sites/{site_id}/domains/{hostname}/verify", s.management(security.ScopeSitesWrite, s.handleVerifyDomain))
	mux.Handle("DELETE /management/v1/sites/{site_id}/domains/{hostname}", s.management(security.ScopeSitesWrite, s.handleRemoveDomain))
	mux.Handle("POST /management/v1/sites/{site_id}/domains/{hostname}/primary", s.management(security.ScopeSitesWrite, s.handleSetPrimaryDomain))
	mux.Handle("GET /management/v1/sites/{site_id}/seo", s.management(security.ScopeSitesRead, s.handleSEOReport))
	mux.Handle("GET /management/v1/sites/{site_id}/analytics", s.management(security.ScopeSitesRead, s.handleAnalyticsReport))
	mux.Handle("PATCH /management/v1/sites/{site_id}/analytics", s.management(security.ScopeSitesWrite, s.handleAnalyticsSettings))
	mux.Handle("GET /management/v1/usage", s.management(security.ScopeAdmin, s.handleUsage))
	mux.Handle("GET /management/v1/sites/{site_id}/logs", s.management(security.ScopeSitesRead, s.handleSiteLogs))
	mux.Handle("GET /management/v1/sites/{site_id}/forms", s.management(security.ScopeSitesRead, s.handleListForms))
	mux.Handle("GET /management/v1/sites/{site_id}/forms/{form}/submissions", s.management(security.ScopeSitesRead, s.handleListSubmissions))
	mux.Handle("GET /management/v1/sites/{site_id}/commerce", s.management(security.ScopeSitesRead, s.handleGetCommerceConfig))
	mux.Handle("GET /management/v1/sites/{site_id}/orders", s.management(security.ScopeCommerceOrdersRead, s.handleListOrders))
	mux.Handle("GET /management/v1/sites/{site_id}/orders/{order_id}", s.management(security.ScopeCommerceOrdersRead, s.handleGetOrder))
	mux.Handle("POST /management/v1/sites/{site_id}/orders/{order_id}/status", s.management(security.ScopeCommerceOrdersWrite, s.handleUpdateOrderStatus))
	mux.Handle("POST /management/v1/sites/{site_id}/orders/{order_id}/redact", s.management(security.ScopeCommercePIIErase, s.handleRedactOrder))
	mux.Handle("GET /management/v1/sites/{site_id}/integrations", s.management(security.ScopeIntegrationsRead, s.handleListIntegrations))
	mux.Handle("POST /management/v1/sites/{site_id}/integrations/{integration_id}/test", s.management(security.ScopeIntegrationsWrite, s.handleTestIntegration))
	mux.Handle("GET /management/v1/sites/{site_id}/integration-deliveries", s.management(security.ScopeIntegrationsRead, s.handleListIntegrationDeliveries))
	mux.Handle("POST /management/v1/sites/{site_id}/integration-deliveries/{delivery_id}/retry", s.management(security.ScopeIntegrationsWrite, s.handleRetryIntegrationDelivery))
	mux.Handle("POST /mcp", s.management("", s.mcpHandler().ServeHTTP))
	mux.Handle("GET /.well-known/oauth-protected-resource", s.managementPublic(s.handleProtectedResourceMetadata))
	mux.Handle("GET /.well-known/oauth-authorization-server", s.managementPublic(s.handleAuthorizationServerMetadata))
	mux.Handle("POST /oauth/register", s.managementPublic(s.handleOAuthRegister))
	mux.Handle("GET /oauth/authorize", s.managementPublic(s.handleOAuthAuthorize))
	mux.Handle("POST /oauth/authorize", s.managementPublic(s.handleOAuthAuthorize))
	mux.Handle("POST /oauth/token", s.managementPublic(s.handleOAuthToken))
	mux.Handle("POST /oauth/revoke", s.managementPublic(s.handleOAuthRevoke))
	mux.Handle("GET /portal", s.managementPublic(s.handlePortal))
	mux.Handle("GET /portal/login", s.managementPublic(s.handlePortalLogin))
	mux.Handle("POST /portal/login", s.managementPublic(s.handlePortalLogin))
	mux.Handle("GET /portal/register", s.managementPublic(s.handlePortalRegister))
	mux.Handle("POST /portal/register", s.managementPublic(s.handlePortalRegister))
	mux.Handle("POST /portal/logout", s.managementPublic(s.handlePortalLogout))
	mux.Handle("POST /portal/tokens", s.managementPublic(s.handlePortalCreateToken))
	mux.Handle("POST /portal/tokens/revoke", s.managementPublic(s.handlePortalRevokeToken))
	mux.Handle("POST /portal/grants/revoke", s.managementPublic(s.handlePortalRevokeGrant))
	mux.Handle("POST /portal/members", s.managementPublic(s.handlePortalAddMember))
	mux.Handle("POST /portal/members/role", s.managementPublic(s.handlePortalSetRole))
	mux.Handle("POST /portal/accounts", s.managementPublic(s.handlePortalCreateAccount))
	mux.Handle("POST /portal/accounts/status", s.managementPublic(s.handlePortalAccountStatus))
	mux.Handle("GET /portal/invitations", s.managementPublic(s.handlePortalInvitation))
	mux.Handle("POST /portal/orders/status", s.managementPublic(s.handlePortalOrderStatus))
	mux.Handle("GET "+mcpapi.SecretSetupPortalPath, s.managementPublic(s.handlePortalSecretSetup))
	mux.Handle("POST "+mcpapi.SecretSetupPortalPath, s.managementPublic(s.handlePortalSecretSetup))
	mux.Handle(deploy.PreviewPathPrefix, s.previewHandler())
	mux.Handle("/", http.HandlerFunc(s.handleFallback))

	var handler http.Handler = mux
	handler = s.withRequestLog(handler)
	handler = s.withCrossOriginGuard(handler)
	handler = s.withHost(handler)
	handler = s.withRequestID(handler)
	handler = s.withRecover(handler)
	return handler
}

// OperatorHandler serves metrics on the internal listener only.
func (s *Server) OperatorHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		s.deps.Metrics.WritePrometheus(w)
		if s.deps.Integrations != nil {
			s.deps.Integrations.WriteMetrics(r.Context(), w)
		}
		if s.renderPool != nil {
			cache := s.renderPool.Stats()
			fmt.Fprintf(w, "mcp_hosting_ssr_compiled_workers %d\n", cache.Workers)
			fmt.Fprintf(w, "mcp_hosting_ssr_compiled_idle_workers %d\n", cache.Idle)
			fmt.Fprintf(w, "mcp_hosting_ssr_compiled_bytes %d\n", cache.EstimatedBytes)
			fmt.Fprintf(w, "mcp_hosting_ssr_compiled_hits_total %d\n", cache.Hits)
			fmt.Fprintf(w, "mcp_hosting_ssr_compiled_misses_total %d\n", cache.Misses)
			fmt.Fprintf(w, "mcp_hosting_ssr_compiled_evictions_total %d\n", cache.Evictions)
			fmt.Fprintf(w, "mcp_hosting_ssr_worker_recycles_total %d\n", cache.Recycled)
			fmt.Fprintf(w, "mcp_hosting_ssr_worker_failures_total %d\n", cache.Killed)
		}

	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	return mux
}

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if state := stateFrom(r.Context()); state != nil && state.status == 0 {
					state.status = http.StatusInternalServerError
				}
				s.deps.Logger.Error("panic_recovered",
					"request_id", requestIDFrom(r.Context()),
					"error", recovered,
				)
				s.writeError(w, r, &APIError{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "internal error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID(r.Header.Get("X-Request-Id"))
		ctx := withRequestID(r.Context(), id)
		ctx = withRequestState(ctx, &requestState{})
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) withHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, err := s.policy.Classify(r)
		if err != nil {
			s.deps.Logger.Warn("unknown_host",
				"request_id", requestIDFrom(r.Context()),
				"host", r.Host,
				"client_ip", s.policy.ClientIP(r),
			)
			if wantsHTML(r) {
				// A visitor reached a URL that is not a site. Answer with a page;
				// a JSON envelope looks like a broken deployment to a human.
				w.Header().Set("X-MCP-Hosting", "1")
				s.serveDefaultNotFound(w, r, false)
				return
			}
			s.writeError(w, r, errNotFound("unknown host"))
			return
		}
		if s.deps.Domains != nil {
			if info.Custom {
				if site, _, err := s.deps.Domains.ResolveSite(r.Context(), info.Host); err == nil {
					info.Slug = site.Slug
					info.SiteID = site.ID
				}
			} else if info.Slug != "" {
				// One site, one domain (ADR-0032): once the site is served under
				// its own custom domain, the slug host redirects there instead of
				// serving a second copy — or answering with a JSON error that
				// meant nothing to a visitor.
				if shadowed := s.deps.Domains.ShadowedHost(r.Context(), info.Slug); shadowed != "" {
					s.redirectRetiredHost(w, r, shadowed)
					return
				}
			}
		}
		next.ServeHTTP(w, r.WithContext(withHostInfo(r.Context(), info)))
	})
}

// wantsHTML reports whether the client is a browser navigation rather than an
// API client, judged from the Accept header alone (no User-Agent sniffing).
func wantsHTML(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html")
}

// redirectRetiredHost answers a slug host whose site moved to a custom domain
// with a permanent redirect to that single public domain (ADR-0032). The path
// and query are preserved; only GET/HEAD are redirected, because a 301 on a
// POST would silently drop the submission (browsers replay it as GET).
func (s *Server) redirectRetiredHost(w http.ResponseWriter, r *http.Request, host string) {
	w.Header().Set("X-MCP-Hosting", "1")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		target := s.deps.Config.HostURL(host) + r.URL.RequestURI()
		// Canonicalisation only: never let a redirect become a cacheable copy of
		// a page that the custom domain serves itself.
		w.Header().Set("Cache-Control", "public, max-age=300")
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	w.Header().Set("Allow", "GET, HEAD")
	s.writeError(w, r, errNotFound("site moved to its own domain; use "+s.deps.Config.HostURL(host)))
}

// withCrossOriginGuard rejects browser requests from site origins to the
// management origin (ADR-0004). Bearer credentials are used, so this is defense
// in depth rather than the primary authorization mechanism.
func (s *Server) withCrossOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			next.ServeHTTP(w, r)
			return
		}
		if !s.policy.isSameOrigin(r, info.Host) {
			s.deps.Logger.Warn("cross_origin_management_request",
				"request_id", requestIDFrom(r.Context()),
				"origin", r.Header.Get("Origin"),
			)
			s.writeError(w, r, errForbidden())
			return
		}
		switch r.Header.Get("Sec-Fetch-Site") {
		case "cross-site", "same-site":
			s.writeError(w, r, errForbidden())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// secretPathPrefixes are path roots whose next segment is a credential.
var secretPathPrefixes = []string{
	"/management/v1/uploads/",
	"/management/v1/media-uploads/",
	deploy.PreviewPathPrefix,
}

// redactPath removes one-time credentials from paths before logging (A004-06).
func redactPath(path string) string {
	for _, prefix := range secretPathPrefixes {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(path, prefix)
		token, tail, found := strings.Cut(rest, "/")
		if token == "" {
			return path
		}
		redacted := prefix + "<redacted>"
		if found {
			redacted += "/" + tail
		}
		return redacted
	}
	return path
}

func (s *Server) withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		state := stateFrom(r.Context())
		if state == nil {
			state = &requestState{}
		}
		recorder := &responseRecorder{ResponseWriter: w, state: state}

		next.ServeHTTP(recorder, r)

		status := state.status
		if status == 0 {
			status = http.StatusOK
		}
		duration := s.now().Sub(start)
		s.deps.Metrics.ObserveRequest(status, duration)
		s.deps.Metrics.SetReady(s.isReady())

		info := hostInfoFrom(r.Context())
		attrs := []any{
			"request_id", requestIDFrom(r.Context()),
			"method", r.Method,
			"host", info.Host,
			"origin", string(info.Origin),
			"status", status,
			"duration_ms", duration.Milliseconds(),
			"bytes", state.bytes,
		}
		if state.dynamicSite != "" {
			attrs = append(attrs, "site_id", state.dynamicSite, "release_id", state.dynamicRelease, "route", state.dynamicRoute)
		} else {
			attrs = append(attrs, "path", redactPath(r.URL.Path), "client_ip", s.policy.ClientIP(r))
		}
		if state.principalID != "" {
			attrs = append(attrs, "principal_id", state.principalID)
		}
		s.deps.Logger.Info("http_request", attrs...)
	})
}

func (s *Server) isReady() bool {
	if s.deps.Readiness == nil {
		return true
	}
	ready, _ := s.deps.Readiness()
	return ready
}

// managementOriginOnly restricts a handler to the management origin without
// requiring authentication (health probes).
func (s *Server) managementOriginOnly(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		next(w, r)
	})
}

// management enforces origin, readiness, authentication, rate limit and scope
// before invoking a management handler.
// managementPublic serves management-origin endpoints that perform their own
// authentication (OAuth protocol endpoints and the Account Portal). Origin,
// readiness and rate limits still apply; a bearer token is not required because
// these endpoints are where the browser obtains one.
func (s *Server) managementPublic(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if s.deps.Readiness != nil {
			if ready, reason := s.deps.Readiness(); !ready {
				if reason == "" {
					reason = "not_ready"
				}
				s.writeError(w, r, errUnavailable(reason))
				return
			}
		}
		if s.limiter != nil && !s.limiter.Allow("public-ip:"+s.policy.ClientIP(r)) {
			s.deps.Metrics.ObserveRateLimited()
			s.writeError(w, r, errRateLimited())
			return
		}
		next(w, r)
	})
}

func (s *Server) management(scope security.Scope, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			// Management is never reachable from a site origin, and the response
			// must not reveal that the route exists.
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if s.deps.Readiness != nil {
			if ready, reason := s.deps.Readiness(); !ready {
				if reason == "" {
					reason = "not_ready"
				}
				s.writeError(w, r, errUnavailable(reason))
				return
			}
		}

		principal, authErr := s.deps.Authenticator.Authenticate(r.Context(), r.Header.Get("Authorization"))
		if authErr != nil {
			if s.limiter != nil && !s.limiter.Allow("ip:"+s.policy.ClientIP(r)) {
				s.deps.Metrics.ObserveRateLimited()
				s.writeError(w, r, errRateLimited())
				return
			}
			// On the MCP endpoint a 401 must advertise the OAuth resource metadata
			// (RFC 9728) so a client discovers discovery/DCR without guessing.
			if r.URL.Path == "/mcp" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.deps.Config.OAuthIssuer+`/.well-known/oauth-protected-resource"`)
			}
			s.writeError(w, r, authErr)
			return
		}

		if s.limiter != nil && !s.limiter.Allow("principal:"+principal.ID) {
			s.deps.Metrics.ObserveRateLimited()
			s.writeError(w, r, errRateLimited())
			return
		}

		if r.URL.Path == "/mcp" && principal.Audience != "mcp" &&
			(!s.deps.AllowManagementMCPForTests || principal.Scopes.Granted(security.ScopeCollectionsRead) ||
				principal.Scopes.Granted(security.ScopeCollectionsWrite)) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.deps.Config.OAuthIssuer+`/.well-known/oauth-protected-resource"`)
			s.writeError(w, r, errUnauthorized())
			return
		}

		// OAuth access tokens are audience-bound to the MCP endpoint and must not
		// be usable against the management REST API (or vice versa).
		if principal.Audience == "mcp" && r.URL.Path != "/mcp" {
			s.writeError(w, r, errUnauthorized())
			return
		}
		required := scope
		switch scope {
		case security.ScopeCollectionsRead:
			if !principal.Scopes.Granted(scope) {
				required = security.ScopeSitesRead
			}
		case security.ScopeCollectionsWrite:
			if !principal.Scopes.Granted(scope) && principal.Can(security.ScopeSitesRead) {
				required = security.ScopeSitesWrite
			}
		}
		if required != "" {
			if err := principal.Require(required); err != nil {
				s.writeError(w, r, err)
				return
			}
		}

		if state := stateFrom(r.Context()); state != nil {
			state.principalID = principal.ID
		}
		r = r.WithContext(content.WithActor(r.Context(), principal.ID, requestIDFrom(r.Context())))
		next(w, r.WithContext(withPrincipal(r.Context(), principal)))
	})
}

func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	info := hostInfoFrom(r.Context())
	if info.Origin == OriginSite {
		s.handleSiteRequest(w, r)
		return
	}
	s.writeError(w, r, errNotFound("resource not found"))
}
