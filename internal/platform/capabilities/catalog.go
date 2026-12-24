// Package capabilities is the static, typed catalog of built-in platform
// capabilities (ADR-0006). It is data, not a loader: no external code is ever
// loaded in stage 001.
package capabilities

import (
	"fmt"
	"regexp"
	"strings"
)

// Status reports whether a capability works in this build.
type Status string

const (
	// StatusAvailable means the capability is implemented and usable.
	StatusAvailable Status = "available"
	// StatusPlanned means a later stage implements it; it is not emulated.
	StatusPlanned Status = "planned"
	// StatusUnavailable means the capability is intentionally absent.
	StatusUnavailable Status = "unavailable"
)

// CatalogVersion is the version of the catalog format itself.
const CatalogVersion = "1"

// Capability is one namespaced, versioned capability.
type Capability struct {
	ID              string                         `json:"id"`
	Version         string                         `json:"version"`
	Status          Status                         `json:"status"`
	Description     string                         `json:"description"`
	Actions         []string                       `json:"actions,omitempty"`
	Events          []string                       `json:"events,omitempty"`
	ConfigSchemaRef string                         `json:"config_schema_ref,omitempty"`
	Reason          string                         `json:"reason,omitempty"`
	Adapters        map[string]AdapterAvailability `json:"adapters,omitempty"`
}

type AdapterAvailability struct {
	Available          bool   `json:"available"`
	RequiresSiteSecret bool   `json:"requires_site_secret,omitempty"`
	Reason             string `json:"reason,omitempty"`
}

// Catalog is the response body of GET /management/v1/capabilities.
type Catalog struct {
	CatalogVersion string       `json:"catalog_version"`
	Capabilities   []Capability `json:"capabilities"`
}

// Default returns the catalog of stage 001. Capabilities of later stages are
// listed as planned with an explicit reason so agents do not guess (FR-012).
func Default() Catalog {
	return Catalog{
		CatalogVersion: CatalogVersion,
		Capabilities: []Capability{
			{
				ID:          "core.capabilities",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Machine-readable catalog of built-in capabilities and their availability.",
				Actions:     []string{"core.capabilities.read"},
			},
			{
				ID:          "core.sites",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Site registry: create, list, read and rename site records with tenant isolation.",
				Actions:     []string{"core.site.create", "core.site.read", "core.site.update"},
			},
			{
				ID:          "core.bundle",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Website Bundle v1 upload, validation, immutable releases, static serving, preview and rollback.",
				Actions: []string{
					"core.bundle.upload", "core.bundle.validate", "core.bundle.publish",
					"core.bundle.rollback", "core.bundle.preview",
				},
			},
			{
				ID:          "core.collections",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Typed collections, additive schema revisions, record CRUD, media and the public read Data API.",
				Actions: []string{
					"core.collections.list", "core.collections.schema", "core.collections.plan",
					"core.collections.apply", "core.collections.list_records", "core.collections.upsert_records",
					"core.collections.delete_records", "core.collections.public_read",
					"core.media.prepare", "core.media.publish", "core.media.delete",
				},
			},
			{
				ID:          "core.mcp",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "MCP Streamable HTTP endpoint with typed tools, resources, OAuth 2.1 authorization and a development contract.",
				Actions: []string{
					"core.mcp.initialize", "core.mcp.list_tools", "core.mcp.call_tool",
					"core.mcp.read_resource", "core.mcp.development_contract",
				},
			},
			{
				ID:          "core.forms",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Validated public forms, transactional submissions and a durable notification outbox.",
				Actions:     []string{"core.record.create", "core.owner.notify"},
				Events:      []string{"core.forms.submitted"},
			},
			{
				ID:          "core.commerce",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Declarative Commerce over collections: server-side anonymous carts, quote-confirmed checkout, immutable order snapshots and order management.",
				Actions: []string{
					"core.commerce.cart", "core.commerce.checkout", "core.commerce.orders_read",
					"core.commerce.orders_update_status", "core.commerce.pii_redact",
				},
			},
			{
				ID:              "core.integrations",
				Version:         "1.0.0",
				Status:          StatusAvailable,
				Description:     "Declarative event delivery: transactional outbox for order.created and form.submitted, bounded retries, delivery journal and Email, Telegram and Webhook adapters.",
				Actions:         []string{"core.integrations.deliver", "core.integrations.test", "core.integrations.retry", "core.integrations.secret_setup"},
				Events:          []string{"core.integrations.order_created", "core.integrations.form_submitted"},
				ConfigSchemaRef: "platform://schema/integrations/v1",
			},
			{
				ID:          "core.domains",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Verified custom domains with fail-closed on-demand TLS eligibility.",
				Actions:     []string{"core.domains.add", "core.domains.verify", "core.domains.remove"},
			},
			{
				ID:          "core.backup",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Consistent installation snapshots, checksummed manifests, encrypted external copies and portable exports.",
				Actions:     []string{"core.backup.create", "core.backup.restore", "core.backup.export"},
			},
			{
				ID:          "core.seo",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "Deterministic technical SEO: audit, conservative metadata completion, justified JSON-LD, sitemap and robots.",
				Actions:     []string{"core.seo.audit", "core.seo.generate"},
			},
			{
				ID:          "core.analytics",
				Version:     "1.0.0",
				Status:      StatusAvailable,
				Description: "First-party server-side navigation and submission analytics with opt-out and bounded reports.",
				Actions:     []string{"core.analytics.report", "core.analytics.configure"},
			},
			{
				ID:      "core.dynamic_pages",
				Version: "1.0.0",
				Status:  DynamicPagesStatus,
				Reason:  DynamicPagesHoldReason(),
				Description: "Declarative collection-driven server-side rendering: dynamic routes (backend/routes.json), " +
					"a restricted go-html-v1 template profile, bounded query resolution and a dynamic sitemap. " +
					"The server never executes user code, SQL or arbitrary template engines.",
				Actions: []string{"core.dynamic_pages.render", "core.dynamic_pages.sitemap"},
			},
			{
				ID:          "core.marketplace",
				Version:     "0.0.0",
				Status:      StatusUnavailable,
				Description: "Third-party modules and marketplace.",
				Reason:      "explicitly out of MVP scope; no external code is loaded (constitution §5)",
			},
		},
	}
}

var (
	capabilityIDPattern = regexp.MustCompile(`^core\.[a-z][a-z0-9_]*$`)
	semverPattern       = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	actionPattern       = regexp.MustCompile(`^core\.[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)
	eventPattern        = regexp.MustCompile(`^core\.[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)
)

// Validate checks catalog invariants. It runs in tests so a future capability
// cannot be added with a malformed ID or a silently "available" stub.
func (c Catalog) Validate() error {
	if c.CatalogVersion == "" {
		return fmt.Errorf("capabilities: empty catalog version")
	}
	seenID := make(map[string]struct{}, len(c.Capabilities))
	seenAction := make(map[string]struct{})
	for _, capability := range c.Capabilities {
		if !capabilityIDPattern.MatchString(capability.ID) {
			return fmt.Errorf("capabilities: id %q must be namespaced under core.", capability.ID)
		}
		if _, dup := seenID[capability.ID]; dup {
			return fmt.Errorf("capabilities: duplicate id %q", capability.ID)
		}
		seenID[capability.ID] = struct{}{}

		if !semverPattern.MatchString(capability.Version) {
			return fmt.Errorf("capabilities: %s has non-semver version %q", capability.ID, capability.Version)
		}
		if strings.TrimSpace(capability.Description) == "" {
			return fmt.Errorf("capabilities: %s has no description", capability.ID)
		}
		switch capability.Status {
		case StatusAvailable, StatusPlanned, StatusUnavailable:
		default:
			return fmt.Errorf("capabilities: %s has unknown status %q", capability.ID, capability.Status)
		}
		if capability.Status != StatusAvailable && strings.TrimSpace(capability.Reason) == "" {
			return fmt.Errorf("capabilities: %s is %q but has no reason", capability.ID, capability.Status)
		}
		for _, action := range capability.Actions {
			if !actionPattern.MatchString(action) {
				return fmt.Errorf("capabilities: %s has malformed action %q", capability.ID, action)
			}
			if _, dup := seenAction[action]; dup {
				return fmt.Errorf("capabilities: duplicate action %q", action)
			}
			seenAction[action] = struct{}{}
		}
		for _, event := range capability.Events {
			if !eventPattern.MatchString(event) {
				return fmt.Errorf("capabilities: %s has malformed event %q", capability.ID, event)
			}
		}
	}
	return nil
}
