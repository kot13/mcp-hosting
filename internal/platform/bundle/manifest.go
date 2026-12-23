// Package bundle implements Website Bundle v1: manifest parsing, path and MIME
// policy, safe ZIP inspection and extraction. It has no HTTP or database
// dependencies and never executes anything from the archive (FR-022, ADR-0011,
// ADR-0012).
package bundle

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"mcp-hosting/internal/platform/jsonpath"
	"mcp-hosting/internal/platform/model"
)

// ManifestSchemaVersion is the only accepted manifest version in stage 002.
const ManifestSchemaVersion = 1

// MaxNameLength bounds the site name in the manifest.
const MaxNameLength = 120

// Manifest is the strict v1 manifest. Unknown fields are rejected by the decoder,
// so fields such as build_command or runtime cannot be smuggled in.
type Manifest struct {
	SchemaVersion int       `json:"schema_version"`
	Name          string    `json:"name"`
	PublicDir     string    `json:"public_dir,omitempty"`
	Backend       *Backend  `json:"backend,omitempty"`
	Routing       *Routing  `json:"routing,omitempty"`
	Site          *SiteMeta `json:"site,omitempty"`
	Features      *Features `json:"features,omitempty"`
}

// Backend references backend configuration. Stage 003 supports collections;
// forms are reserved for stage 005 (FR-021, FR-046) and routes for stage 010
// (declarative SSR, ADR-0033). Routes are rejected with capability_unavailable
// until the dynamic_pages capability is available.
type Backend struct {
	Collections string `json:"collections,omitempty"`
	Forms       string `json:"forms,omitempty"`
	Commerce    string `json:"commerce,omitempty"`
	Routes      string `json:"routes,omitempty"`
	// Integrations references the strict backend/integrations.json declaration
	// of stage 012. It is read only from the release, never executed.
	Integrations string `json:"integrations,omitempty"`
}

// Routing controls clean URL handling and the site 404 page.
type Routing struct {
	CleanURLs *bool  `json:"clean_urls,omitempty"`
	NotFound  string `json:"not_found,omitempty"`
}

// SiteMeta is declarative metadata used by later SEO stages.
type SiteMeta struct {
	Language     string `json:"language,omitempty"`
	Title        string `json:"title,omitempty"`
	Description  string `json:"description,omitempty"`
	BusinessType string `json:"business_type,omitempty"`
}

// Features declares desired behaviour. Stage 002 reports them as planned.
type Features struct {
	Analytics bool  `json:"analytics,omitempty"`
	SEO       bool  `json:"seo,omitempty"`
	Sitemap   *bool `json:"sitemap,omitempty"`
}

// CleanURLsEnabled reports the effective clean_urls value (default true).
func (m Manifest) CleanURLsEnabled() bool {
	if m.Routing == nil || m.Routing.CleanURLs == nil {
		return true
	}
	return *m.Routing.CleanURLs
}

// NotFoundPath returns the configured 404 path relative to public/.
func (m Manifest) NotFoundPath() string {
	if m.Routing == nil {
		return ""
	}
	return m.Routing.NotFound
}

// DynamicSitemapAllowed lets explicit route declarations enable the sitemap
// unless the manifest opts out.
func (m Manifest) DynamicSitemapAllowed() bool {
	return m.Features == nil || m.Features.Sitemap == nil || *m.Features.Sitemap
}

// ParseManifest strictly validates a manifest document. Errors are returned as
// validation issues with stable codes; warnings do not block publication.
func ParseManifest(body []byte, maxBytes int64) (Manifest, []model.ValidationIssue) {
	var issues []model.ValidationIssue
	fail := func(code, message string) (Manifest, []model.ValidationIssue) {
		issues = append(issues, model.ValidationIssue{Code: code, Path: "manifest.json", Message: message, Severity: "error"})
		return Manifest{}, issues
	}

	if int64(len(body)) > maxBytes {
		return fail("quota_exceeded", fmt.Sprintf("manifest.json exceeds %d bytes", maxBytes))
	}
	if !utf8.Valid(body) {
		return fail("manifest_invalid", "manifest.json is not valid UTF-8")
	}

	var manifest Manifest
	if problem := jsonpath.Decode(body, "manifest.json", DecodeProblemCode, &manifest); problem.Code != "" {
		if problem.Code == jsonpath.CodeTrailingContent {
			return fail("manifest_invalid", "manifest.json must contain exactly one JSON object")
		}
		return fail(problem.Code, problemMessage(problem))
	}

	if manifest.SchemaVersion != ManifestSchemaVersion {
		return fail("unsupported_schema_version", fmt.Sprintf("schema_version %d is not supported; expected %d", manifest.SchemaVersion, ManifestSchemaVersion))
	}
	name := strings.TrimSpace(manifest.Name)
	if name == "" {
		return fail("manifest_invalid", "name must not be empty")
	}
	if utf8.RuneCountInString(name) > MaxNameLength {
		return fail("manifest_invalid", fmt.Sprintf("name must be at most %d characters", MaxNameLength))
	}

	publicDir := strings.TrimSpace(manifest.PublicDir)
	if publicDir == "" {
		publicDir = "public"
	}
	if publicDir != "public" {
		return fail("unsupported_field", `public_dir must be "public" in manifest v1`)
	}
	manifest.PublicDir = publicDir

	if manifest.Backend != nil && strings.TrimSpace(manifest.Backend.Forms) != "" {
		if manifest.Backend.Forms != "backend/forms.json" {
			return fail("unsupported_field", `backend.forms must reference "backend/forms.json"`)
		}
	}
	if manifest.Backend != nil && strings.TrimSpace(manifest.Backend.Routes) != "" {
		if manifest.Backend.Routes != "backend/routes.json" {
			return fail("unsupported_field", `backend.routes must reference "backend/routes.json"`)
		}
	}
	if manifest.Backend != nil && strings.TrimSpace(manifest.Backend.Commerce) != "" {
		if manifest.Backend.Commerce != "backend/commerce.json" {
			return fail("unsupported_field", `backend.commerce must reference "backend/commerce.json"`)
		}
	}
	if manifest.Backend != nil && strings.TrimSpace(manifest.Backend.Integrations) != "" {
		if manifest.Backend.Integrations != "backend/integrations.json" {
			return fail("unsupported_field", `backend.integrations must reference "backend/integrations.json"`)
		}
	}

	if manifest.Routing != nil && manifest.Routing.NotFound != "" {
		cleaned, ok := NormalizePublicPath(manifest.Routing.NotFound)
		if !ok {
			return fail("manifest_invalid", "routing.not_found must be a safe relative path inside public/")
		}
		manifest.Routing.NotFound = cleaned
	}

	if manifest.Features != nil {
		if manifest.Features.Analytics {
			issues = append(issues, model.ValidationIssue{Code: "capability_planned", Path: "manifest.json",
				Message: "features.analytics is accepted but analytics is implemented in stage 006", Severity: "warning"})
		}
		if manifest.Features.SEO {
			issues = append(issues, model.ValidationIssue{Code: "capability_planned", Path: "manifest.json",
				Message: "features.seo is accepted but SEO generation is implemented in stage 006", Severity: "warning"})
		}
		if manifest.Features.Sitemap != nil && *manifest.Features.Sitemap {
			issues = append(issues, model.ValidationIssue{Code: "capability_planned", Path: "manifest.json",
				Message: "features.sitemap is accepted but sitemap generation is implemented in stage 006", Severity: "warning"})
		}
	}
	return manifest, issues
}

// DecodeProblemCode is the stable validation code for a manifest that is not a
// decodable declaration (unknown field, wrong value type, malformed JSON).
const DecodeProblemCode = "unsupported_field"

// decodeMessage is the decode problem dialect: the exact key path is appended
// so an unknown field is never reported without its location. Values are never
// echoed (the archive is untrusted).
const decodeMessage = "manifest.json is invalid or contains unsupported fields"

// problemMessage renders a decode problem for the report.
func problemMessage(problem jsonpath.JSONProblem) string {
	if problem.Path == "" {
		return decodeMessage + ": " + problem.Message
	}
	return decodeMessage + " at " + problem.Path + ": " + problem.Message
}
