// Package assets embeds the contract documents exposed as MCP resources so the
// server works from a scratch container without a source checkout. A delivery
// test keeps these copies byte-identical to schemas/ (no drift).
package assets

import _ "embed"

// BundleSchema is schemas/website-bundle/manifest-v1.schema.json.
//
//go:embed bundle-v1.json
var BundleSchema string

// RoutesSchema is schemas/routes/v1.schema.json.
//
//go:embed routes-v1.json
var RoutesSchema string

// CollectionsSchema is schemas/collections/v1.schema.json.
//
//go:embed collections-v1.json
var CollectionsSchema string

// FormsSchema is schemas/forms/v1.schema.json: the declarative forms
// declaration (backend/forms.json) agents validate before publishing.
//
//go:embed forms-v1.json
var FormsSchema string

// CommerceSchema is schemas/commerce/v1.schema.json: the declarative Commerce
// configuration (backend/commerce.json).
//
//go:embed commerce-v1.json
var CommerceSchema string

// IntegrationsSchema is schemas/integrations/v1.schema.json: the declarative
// outbound integrations configuration (backend/integrations.json).
//
//go:embed integrations-v1.json
var IntegrationsSchema string

// IntegrationEventsSchema is schemas/integrations/events-v1.schema.json: the
// v1 event envelope and the two event data contracts.
//
//go:embed integration-events-v1.json
var IntegrationEventsSchema string

// OpenAPI is schemas/openapi/management-v1.json.
//
//go:embed openapi-management-v1.json
var OpenAPI string

// DevelopmentContractSchema is schemas/development-contract-v1.schema.json.
//
//go:embed development-contract-v1.json
var DevelopmentContractSchema string
