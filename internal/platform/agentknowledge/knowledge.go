// Package agentknowledge is the single owner of the platform's agent-facing
// knowledge: a versioned manifest, an index of topics, embedded canonical
// Markdown materials, the AGENTS.md managed-block renderer and the pure
// materialization function (ADR-0031). The MCP adapter (mcpapi) only queries
// this package; it holds no private copies of instruction text.
//
// Static rules live here. Runtime facts (capabilities, limits, tools, origins,
// schema/OpenAPI versions) are produced by the caller from the capabilities
// catalog and configuration, never hard-coded into the topics.
package agentknowledge

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

//go:embed content/*.md
var contentFS embed.FS

// Version fields are independent (FR-213): ContractVersion versions the shape
// of the development-contract response, KnowledgeRevision versions the
// semantics of the instructions, KnowledgeDigest is the sha256 of the canonical
// byte set, and the platform version is supplied separately by the installation.
const (
	// ContractVersion is the version of the get_development_contract response
	// shape (and of resource URIs). Additive changes stay within 1.x.
	ContractVersion = "1.0"
	// KnowledgeRevision is bumped on any semantic change to the instructions.
	KnowledgeRevision = "2026-12-23.1"
	// Profile is the only supported contract profile in v1.
	Profile = "site-development"
	// SupportedLocale is the only canonical locale in v1.
	SupportedLocale = "en"
)

// TopicID is a stable topic identifier from the canonical index.
type TopicID string

// Canonical topic identifiers (FR-214).
const (
	TopicQuickstart      TopicID = "quickstart"
	TopicWebsiteBundle   TopicID = "website-bundle"
	TopicDeployment      TopicID = "deployment"
	TopicDataAndForms    TopicID = "data-and-forms"
	TopicSecurity        TopicID = "security"
	TopicSEOAndAnalytics TopicID = "seo-and-analytics"
	TopicErrors          TopicID = "errors"
	TopicVerification    TopicID = "verification"
	TopicExamples        TopicID = "examples"
	TopicDynamicPages    TopicID = "dynamic-pages"
	TopicTemplateSyntax  TopicID = "template-syntax"
	TopicRouteConfig     TopicID = "route-configuration"
	TopicQueryBindings   TopicID = "query-bindings"
	TopicTemplateFuncs   TopicID = "template-functions"
	TopicPagination      TopicID = "pagination"
	TopicDynamicSEO      TopicID = "dynamic-seo"
)

// BootstrapTopics is the default set returned when a caller requests no topics.
var BootstrapTopics = []TopicID{
	TopicQuickstart,
	TopicWebsiteBundle,
	TopicDeployment,
	TopicSecurity,
}

// topic is the internal definition of one knowledge topic.
type topic struct {
	id          TopicID
	title       string
	description string
	mime        string
	file        string
	// render, when non-nil, generates the topic body from canonical structured
	// data (contract.go) instead of reading a hand-edited markdown file. This
	// keeps facts single-sourced (FR-211/225).
	render func(*Package) string
}

// topicOrder is the canonical, deterministic order of the index.
var topicOrder = []TopicID{
	TopicQuickstart,
	TopicWebsiteBundle,
	TopicDeployment,
	TopicDataAndForms,
	TopicSecurity,
	TopicSEOAndAnalytics,
	TopicErrors,
	TopicVerification,
	TopicExamples,
	TopicDynamicPages,
	TopicTemplateSyntax,
	TopicRouteConfig,
	TopicQueryBindings,
	TopicTemplateFuncs,
	TopicPagination,
	TopicDynamicSEO,
}

var topics = map[TopicID]topic{
	TopicQuickstart: {
		id:          TopicQuickstart,
		title:       "Quickstart and golden path",
		description: "Discovery and the golden path from MCP URL to a published, verified site.",
		mime:        "text/markdown",
		render:      (*Package).renderQuickstart,
	},
	TopicWebsiteBundle: {
		id:          TopicWebsiteBundle,
		title:       "Website Bundle v1",
		description: "Bundle layout, manifest, local build, ZIP rules and forbidden files.",
		mime:        "text/markdown",
		render:      (*Package).renderWebsiteBundle,
	},
	TopicDeployment: {
		id:          TopicDeployment,
		title:       "Deployment and publishing",
		description: "prepare/upload/validate/publish/rollback and idempotency.",
		mime:        "text/markdown",
		file:        "deployment.md",
	},
	TopicDataAndForms: {
		id:          TopicDataAndForms,
		title:       "Data and forms",
		description: "Collections, the public Data API, forms and media.",
		mime:        "text/markdown",
		// Rendered so the working form example and the key-path dialect come
		// from one canonical source (contract.go), not a second copy.
		render: (*Package).renderDataAndForms,
	},
	TopicSecurity: {
		id:          TopicSecurity,
		title:       "Security and trust boundaries",
		description: "Credentials, PII, scopes, tenant isolation and trust boundaries.",
		mime:        "text/markdown",
		render:      (*Package).renderSecurity,
	},
	TopicSEOAndAnalytics: {
		id:          TopicSEOAndAnalytics,
		title:       "SEO and analytics",
		description: "Requirements for the built HTML and honest limitations.",
		mime:        "text/markdown",
		render:      (*Package).renderSEOAndAnalytics,
	},
	TopicErrors: {
		id:          TopicErrors,
		title:       "Error codes and recovery",
		description: "Stable error codes and self-correction strategies.",
		mime:        "text/markdown",
		render:      (*Package).renderErrors,
	},
	TopicVerification: {
		id:          TopicVerification,
		title:       "Verification",
		description: "Local checks, validation report and HTTP verification of the result.",
		mime:        "text/markdown",
		file:        "verification.md",
	},
	TopicExamples: {
		id:          TopicExamples,
		title:       "Examples",
		description: "Minimal plain HTML, Astro and Vite examples.",
		mime:        "text/markdown",
		render:      (*Package).renderExamples,
	},
	TopicDynamicPages: {
		id:          TopicDynamicPages,
		title:       "Dynamic pages",
		description: "Declarative server-side rendering of collections: when to use it and what it guarantees.",
		mime:        "text/markdown",
		file:        "dynamic-pages.md",
	},
	TopicTemplateSyntax: {
		id:          TopicTemplateSyntax,
		title:       "Template syntax (go-html-v1)",
		description: "Context variables, allowed constructs, rejected constructs and escaping.",
		mime:        "text/markdown",
		file:        "template-syntax.md",
	},
	TopicRouteConfig: {
		id:          TopicRouteConfig,
		title:       "Route configuration",
		description: "backend/routes.json: paths, parameters, templates, conflicts and request handling.",
		mime:        "text/markdown",
		file:        "route-configuration.md",
	},
	TopicQueryBindings: {
		id:          TopicQueryBindings,
		title:       "Queries and bindings",
		description: "one/many queries, projections, filters, bindings and pagination metadata.",
		mime:        "text/markdown",
		file:        "query-bindings.md",
	},
	TopicTemplateFuncs: {
		id:          TopicTemplateFuncs,
		title:       "Template functions",
		description: "Builtins, formatting helpers and link/asset helpers.",
		mime:        "text/markdown",
		file:        "template-functions.md",
	},
	TopicPagination: {
		id:          TopicPagination,
		title:       "Pagination",
		description: "Declaring a page parameter, rendering navigation and edge cases.",
		mime:        "text/markdown",
		file:        "pagination.md",
	},
	TopicDynamicSEO: {
		id:          TopicDynamicSEO,
		title:       "Dynamic SEO",
		description: "Canonical URLs, metadata, JSON-LD and the merged dynamic sitemap.",
		mime:        "text/markdown",
		file:        "dynamic-seo.md",
	},
}

// Topic is a single entry of the knowledge index, safe to serialize.
type Topic struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	MIME        string `json:"mime_type"`
	Revision    string `json:"revision"`
	Digest      string `json:"digest"`
	SizeBytes   int    `json:"size_bytes"`
	URI         string `json:"uri"`
}

// Manifest is the identity and version of the whole knowledge base.
type Manifest struct {
	ContractVersion   string `json:"contract_version"`
	KnowledgeRevision string `json:"knowledge_revision"`
	KnowledgeDigest   string `json:"knowledge_digest"`
	Profile           string `json:"profile"`
	Locale            string `json:"locale"`
	TopicCount        int    `json:"topic_count"`
}

// Package is an immutable view over the embedded knowledge base.
type Package struct{}

// New returns the knowledge package. It has no configuration: the embedded
// content is constant for a given release binary.
func New() *Package { return &Package{} }

// Manifest returns the version fields (FR-213) and the canonical digest.
func (p *Package) Manifest() Manifest {
	return Manifest{
		ContractVersion:   ContractVersion,
		KnowledgeRevision: KnowledgeRevision,
		KnowledgeDigest:   p.Digest(),
		Profile:           Profile,
		Locale:            SupportedLocale,
		TopicCount:        len(topicOrder),
	}
}

// Digest returns the sha256 of the canonical byte set: the ordered topic
// metadata (id, title, description, MIME), the topic bodies, the AGENTS.md
// template body, and the structured contract texts (bootstrap, bundle rules,
// workflow, error catalog, policies and examples). Covered fields must change
// the digest so a content change cannot leave unchanged=true (FR-240/223).
func (p *Package) Digest() string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, part := range parts {
			h.Write([]byte(part))
			h.Write([]byte{0})
		}
	}
	for _, id := range topicOrder {
		t := topics[id]
		body, err := p.TopicBody(id)
		if err != nil {
			// Embedded content is verified at package init; an error here is a
			// programming bug and must not be silently absorbed.
			panic("agentknowledge: digest of embedded content: " + err.Error())
		}
		write(string(id), t.title, t.description, t.mime, body)
	}

	// The AGENTS.md template is part of the knowledge base (FR-240).
	write("agents-md-template", p.agentsMDBody())

	// Structured contract texts (contract.go) are also canonical knowledge:
	// a change to bootstrap/rules/workflow/errors/policies/examples must change
	// the digest, otherwise unchanged=true would be unreliable (FR-240).
	write("bootstrap", p.Bootstrap())
	for _, rule := range p.BundleRules() {
		write("bundle-rule", rule)
	}
	for _, step := range p.Workflow() {
		write("workflow-step", step)
	}
	for _, e := range p.ErrorCatalog() {
		write("error", e.Code, boolString(e.Retryable), e.Hint)
	}
	keyOrder := make([]string, 0, len(p.Policies()))
	for key := range p.Policies() {
		keyOrder = append(keyOrder, key)
	}
	sort.Strings(keyOrder)
	for _, key := range keyOrder {
		write("policy", key)
		switch value := p.Policies()[key].(type) {
		case string:
			write("policy-value", value)
		case []string:
			for _, item := range value {
				write("policy-item", item)
			}
		}
	}
	for _, fixture := range []string{"plain", "astro", "vite"} {
		example, err := p.Example(fixture)
		if err != nil {
			panic("agentknowledge: digest of example: " + err.Error())
		}
		write("example", fixture, example)
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Index returns the topics in canonical order with per-topic metadata (FR-215).
func (p *Package) Index() []Topic {
	out := make([]Topic, 0, len(topicOrder))
	for _, id := range topicOrder {
		t := topics[id]
		body, _ := p.TopicBody(id)
		out = append(out, Topic{
			ID:          string(t.id),
			Title:       t.title,
			Description: t.description,
			MIME:        t.mime,
			Revision:    KnowledgeRevision,
			Digest:      digestOf(body),
			SizeBytes:   len(body),
			URI:         TopicURI(t.id),
		})
	}
	return out
}

// FormsSchemaURI is the versioned resource URI of the forms declaration schema.
const FormsSchemaURI = "platform://schema/forms/v1"

// ExampleFormsURI is the versioned resource URI of the working form example.
const ExampleFormsURI = "platform://examples/forms"

// CommerceSchemaURI is the versioned resource URI of the Commerce declaration schema.
const CommerceSchemaURI = "platform://schema/commerce/v1"

// IntegrationsSchemaURI is the versioned resource URI of the integrations
// declaration schema (stage 012).
const IntegrationsSchemaURI = "platform://schema/integrations/v1"

// IntegrationEventsSchemaURI is the versioned resource URI of the event
// envelope and payload schemas.
const IntegrationEventsSchemaURI = "platform://schema/integrations/events/v1"

// TopicURI returns the versioned resource URI of a topic (FR-224).
func TopicURI(id TopicID) string {
	return "platform://knowledge/v1/" + string(id)
}

// IndexURI is the versioned resource URI of the index document.
const IndexURI = "platform://knowledge/v1/index"

// TemplateURI is the versioned resource URI of the AGENTS.md template.
const TemplateURI = "platform://templates/agents-md/v1"

// ContractSchemaURI is the versioned resource URI of the development-contract schema.
const ContractSchemaURI = "platform://schema/development-contract/v1"

// Lookup returns the topic definition for a stable ID.
func Lookup(id string) (Topic, bool) {
	tid := TopicID(id)
	t, ok := topics[tid]
	if !ok {
		return Topic{}, false
	}
	b, err := topicBody(tid)
	if err != nil {
		return Topic{}, false
	}
	return Topic{
		ID:          string(t.id),
		Title:       t.title,
		Description: t.description,
		MIME:        t.mime,
		Revision:    KnowledgeRevision,
		Digest:      digestOf(b),
		SizeBytes:   len(b),
		URI:         TopicURI(tid),
	}, true
}

// AllTopicIDs returns the canonical topic identifiers in order.
func AllTopicIDs() []string {
	out := make([]string, len(topicOrder))
	for i, id := range topicOrder {
		out[i] = string(id)
	}
	return out
}

// LookupTopic returns the canonical topic definition for a stable ID. It panics
// on an unknown ID, which is a programming bug (callers should use Lookup to
// probe). It exists so resource registration can iterate the canonical IDs.
func LookupTopic(id string) Topic {
	t, ok := Lookup(id)
	if !ok {
		panic("agentknowledge: unknown canonical topic " + id)
	}
	return t
}

// TopicBody returns the exact canonical body of a topic.
func (p *Package) TopicBody(id TopicID) (string, error) {
	return topicBody(id)
}

func topicBody(id TopicID) (string, error) {
	t, ok := topics[id]
	if !ok {
		return "", &UnknownTopicError{ID: string(id)}
	}
	if t.render != nil {
		return t.render(&Package{}), nil
	}
	body, err := contentFS.ReadFile("content/" + t.file)
	if err != nil {
		return "", fmt.Errorf("agentknowledge: read %s: %w", t.file, err)
	}
	return string(body), nil
}

// Body returns the canonical body of a topic by stable string ID.
func (p *Package) Body(id string) (string, error) {
	return topicBody(TopicID(id))
}

// Select returns the topics to include, honoring the bootstrap default for an
// empty list. Unknown IDs are reported per-topic so the caller can turn them
// into a structured error without failing the whole selection.
type SelectRequest struct {
	Topics []string
	// MaxTopics bounds the selection (<=10). Zero uses the default cap.
	MaxTopics int
}

// SelectResult is the outcome of a selection.
type SelectResult struct {
	Topics  []Topic
	Unknown []string
}

// Select resolves a topic selection (FR-215). An empty list yields the bootstrap
// set; duplicates are collapsed; order follows the canonical index.
func (p *Package) Select(req SelectRequest) SelectResult {
	cap_ := req.MaxTopics
	if cap_ <= 0 || cap_ > MaxTopics {
		cap_ = MaxTopics
	}
	selected := req.Topics
	if len(selected) == 0 {
		selected = make([]string, len(BootstrapTopics))
		for i, id := range BootstrapTopics {
			selected[i] = string(id)
		}
	}
	seen := make(map[string]bool)
	var out []Topic
	var unknown []string
	for _, raw := range selected {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		t, ok := Lookup(raw)
		if !ok {
			unknown = append(unknown, raw)
			continue
		}
		out = append(out, t)
		if len(out) >= cap_ {
			break
		}
	}
	// Normalize to canonical order.
	sort.SliceStable(out, func(i, j int) bool {
		return topicRank(out[i].ID) < topicRank(out[j].ID)
	})
	return SelectResult{Topics: out, Unknown: unknown}
}

// MaxTopics is the selection cap (FR-220).
const MaxTopics = 10

func topicRank(id string) int {
	for i, tid := range topicOrder {
		if string(tid) == id {
			return i
		}
	}
	return len(topicOrder)
}

func digestOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// UnknownTopicError is returned when a topic ID is not in the canonical index.
type UnknownTopicError struct{ ID string }

func (e *UnknownTopicError) Error() string { return "unknown knowledge topic " + e.ID }
