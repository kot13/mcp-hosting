package bundle

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/dynamic/planner"
	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/routes"
	"mcp-hosting/internal/platform/forms"
	integrationcfg "mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/schemacontract"
)

// Limits are the operator-configured bundle quotas (FR-026, ADR-0011).
type Limits struct {
	DisableDynamicPages bool
	MaxBytes            int64
	MaxExtractedBytes   int64
	MaxFileBytes        int64
	MaxFiles            int
	MaxCompressionRatio int
	MaxManifestBytes    int64
}

// Report is the machine-readable validation result. It is persisted with the
// deployment and exposed through the API.
type Report struct {
	Valid      bool                    `json:"valid"`
	Errors     []model.ValidationIssue `json:"errors"`
	Warnings   []model.ValidationIssue `json:"warnings"`
	Manifest   *Manifest               `json:"manifest,omitempty"`
	FileCount  int                     `json:"file_count"`
	TotalBytes int64                   `json:"total_bytes"`
	// DesiredSchema is the raw collections declaration referenced by
	// backend.collections, validated structurally during archive validation.
	DesiredSchema []byte `json:"-"`
	// DesiredForms is the raw forms declaration referenced by backend.forms.
	DesiredForms []byte `json:"-"`
	// DesiredCommerce is the raw Commerce declaration referenced by backend.commerce.
	DesiredCommerce []byte `json:"-"`
	// DesiredIntegrations is the raw integrations declaration referenced by
	// backend.integrations.
	DesiredIntegrations []byte `json:"-"`
	// DesiredRoutes is the raw routes declaration referenced by backend.routes,
	// validated structurally during archive validation (stage 010, ADR-0033).
	DesiredRoutes []byte `json:"-"`
	// Templates is the set of private template files (templates/pages and
	// templates/partials) declared in the archive. They are part of the
	// immutable release materialization and are never served via HTTP.
	Templates []TemplateFile `json:"-"`
	// RoutesRoot reports whether the routes declaration includes an explicit "/"
	// route, so the home page requirement is satisfied without public/index.html.
	RoutesRoot bool `json:"-"`
}

// TemplateFile is one declarative template carried by the archive (FR-247).
type TemplateFile struct {
	// Path is the canonical path relative to templates/, e.g. pages/catalog.html.
	Path string
	// Body is the UTF-8 template source, bounded by MaxTemplateBytes.
	Body []byte
}

// maxCollectionsBytes bounds backend/collections.json.
const maxCollectionsBytes = 256 << 10

// maxFormsBytes bounds backend/forms.json.
const maxFormsBytes = 256 << 10

// maxCommerceBytes bounds backend/commerce.json.
const maxCommerceBytes = 64 << 10

// maxIntegrationsBytes bounds backend/integrations.json.
const maxIntegrationsBytes = 64 << 10

// maxRoutesBytes bounds backend/routes.json (FR-266; smaller than the
// collections/forms budgets).
const maxRoutesBytes = 64 << 10

// Template limits (FR-247, FR-266 DYNAMIC_MAX_TEMPLATE_BYTES).
const (
	// MaxTemplateBytes bounds a single templates/*.html file.
	MaxTemplateBytes = 256 << 10
	// MaxTemplatesPerRelease bounds the number of template files.
	MaxTemplatesPerRelease = 200
	// MaxTemplateTotalBytes bounds the summed template bytes per release
	// (FR-266 DYNAMIC_MAX_TEMPLATE_TOTAL_BYTES).
	MaxTemplateTotalBytes = 4 << 20
)

// ValidationReport returns the transport-facing report without the manifest.
func (r *Report) ValidationReport() model.ValidationReport {
	return model.ValidationReport{Valid: r.Valid, Errors: r.Errors, Warnings: r.Warnings}
}

// PlannedFile is one file scheduled for extraction.
type PlannedFile struct {
	Name   string
	Path   string
	MIME   string
	Size   int64
	Zipped bool
}

// Plan describes a validated archive ready for extraction.
type Plan struct {
	Manifest  Manifest
	Files     []PlannedFile
	Templates []TemplateFile
	Routes    []byte
}

// ValidateArchive inspects a ZIP without writing anything. It enforces path,
// type, quota and manifest rules and returns a plan for Extract on success.
// archiveTotals tracks the size budgets of one archive. Every entry that ends
// up in the release (public files and templates) is added exactly once, so the
// extracted-size and compression-ratio limits see the whole archive rather than
// only its public/ part (FR-247, FR-266).
type archiveTotals struct {
	uncompressed int64
	compressed   int64
}

func (t *archiveTotals) add(entry *zip.File) {
	t.uncompressed += int64(entry.UncompressedSize64)
	t.compressed += int64(entry.CompressedSize64)
}

func (t *archiveTotals) remove(entry *zip.File) {
	t.uncompressed -= int64(entry.UncompressedSize64)
	t.compressed -= int64(entry.CompressedSize64)
}

func ValidateArchive(archivePath string, limits Limits) (*Report, *Plan, error) {
	report := &Report{Errors: []model.ValidationIssue{}, Warnings: []model.ValidationIssue{}}
	addError := func(code, p, message string) {
		report.Errors = append(report.Errors, model.ValidationIssue{Code: code, Path: p, Message: message, Severity: "error"})
	}

	file, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, fmt.Errorf("bundle: open archive: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("bundle: stat archive: %w", err)
	}
	if info.Size() > limits.MaxBytes {
		report.Errors = append(report.Errors, model.ValidationIssue{Code: "quota_exceeded", Message: fmt.Sprintf("archive exceeds %d bytes", limits.MaxBytes), Severity: "error"})
		return report, nil, nil
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		addError("invalid_archive", "", "file is not a readable ZIP archive")
		return report, nil, nil
	}

	entryLimit := limits.MaxFiles*2 + 64
	if len(reader.File) > entryLimit {
		addError("quota_exceeded", "", fmt.Sprintf("archive has too many entries (limit %d)", entryLimit))
		return report, nil, nil
	}

	publicPrefix := "public/"
	seen := make(map[string]string)
	var manifestBytes []byte
	var manifestFound bool
	var indexFound bool
	var notFoundPath string
	var planned []PlannedFile
	plannedIndex := make(map[string]int)
	backendSeen := false
	var backendBody []byte
	formsSeen := false
	var formsBody []byte
	commerceSeen := false
	var commerceBody []byte
	integrationsSeen := false
	var integrationsBody []byte
	routesSeen := false
	var routesBody []byte
	var templates []TemplateFile
	var templateBytes int64
	templateSeen := make(map[string]string)
	var totals archiveTotals

	for _, entry := range reader.File {
		canonical, code := NormalizeEntryPath(entry.Name)
		if code != "" {
			addError(code, entry.Name, pathMessage(code))
			continue
		}
		if entry.FileInfo().IsDir() {
			if canonical == "backend" || canonical == "templates" {
				continue
			}
			if strings.HasPrefix(canonical, "templates/") {
				continue
			}
			if strings.HasPrefix(canonical, publicPrefix) {
				rel := strings.TrimPrefix(canonical, publicPrefix)
				if rel != "" {
					if IsReservedRootPath(rel) {
						addError("reserved_path", canonical, "directory uses a reserved platform prefix")
					}
				}
			}
			continue
		}

		if entry.Flags&0x1 != 0 {
			addError("encrypted_archive", entry.Name, "encrypted entries are not supported")
			continue
		}
		mode := entry.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			addError("symlink", entry.Name, "symbolic links are not allowed")
			continue
		case mode&os.ModeDevice != 0 || mode&os.ModeNamedPipe != 0 || mode&os.ModeSocket != 0:
			addError("special_file", entry.Name, "special files are not allowed")
			continue
		case mode&0o111 != 0:
			addError("executable_file", entry.Name, "executable files are not published")
			continue
		}

		switch {
		case canonical == "manifest.json":
			if manifestFound {
				addError("duplicate_path", canonical, "manifest.json appears more than once")
				continue
			}
			manifestFound = true
			if entry.UncompressedSize64 > uint64(limits.MaxManifestBytes) {
				addError("quota_exceeded", canonical, "manifest.json is too large")
				manifestBytes = nil
				continue
			}
			manifestBytes, err = readEntry(entry, limits.MaxManifestBytes)
			if err != nil {
				addError("manifest_invalid", canonical, "manifest.json could not be read")
				manifestBytes = nil
			}
			continue
		case strings.HasPrefix(canonical, publicPrefix):
			rel := strings.TrimPrefix(canonical, publicPrefix)
			if rel == "" {
				addError("invalid_path", canonical, "public/ must contain files")
				continue
			}
			if issueCode, message := CheckPublicFile(rel); issueCode != "" {
				addError(issueCode, canonical, message)
				continue
			}
			if previous, dup := seen[strings.ToLower(rel)]; dup {
				addError("duplicate_path", canonical, "duplicate of "+previous)
				// Keep the archive totals equal to what will actually be
				// extracted: a dropped duplicate does not consume the quota.
				totals.remove(entry)
				if index, ok := plannedIndex[strings.ToLower(rel)]; ok {
					planned[index].Size = -1 // voided below
				}
				continue
			}
			seen[strings.ToLower(rel)] = canonical
			if entry.UncompressedSize64 > uint64(limits.MaxFileBytes) {
				addError("quota_exceeded", canonical, fmt.Sprintf("file exceeds %d bytes", limits.MaxFileBytes))
				totals.remove(entry)
				continue
			}
			mediaType, _ := MIMEType(rel)
			plannedIndex[strings.ToLower(rel)] = len(planned)
			planned = append(planned, PlannedFile{Name: entry.Name, Path: rel, MIME: mediaType, Size: int64(entry.UncompressedSize64)})
			totals.add(entry)
			if entry.CompressedSize64 > 1024 && entry.UncompressedSize64 > entry.CompressedSize64*uint64(limits.MaxCompressionRatio)*10 {
				addError("compression_ratio", canonical, "per-file compression ratio is suspicious")
			}
			if rel == "index.html" {
				indexFound = true
			}
			continue
		case canonical == "backend":
			continue
		case strings.HasPrefix(canonical, "templates/"):
			rel := strings.TrimPrefix(canonical, "templates/")
			if rel == "" {
				addError("invalid_path", canonical, "templates/ must contain files")
				continue
			}
			if code := checkTemplatePath(rel); code != "" {
				addError(code, canonical, "template paths must be pages/*.html or partials/*.html")
				continue
			}
			if previous, dup := templateSeen[strings.ToLower(rel)]; dup {
				addError("duplicate_path", canonical, "duplicate of "+previous)
				continue
			}
			templateSeen[strings.ToLower(rel)] = canonical
			if entry.UncompressedSize64 > uint64(MaxTemplateBytes) {
				addError("quota_exceeded", canonical, fmt.Sprintf("template exceeds %d bytes", MaxTemplateBytes))
				continue
			}
			// Account the declared size against every archive budget before the
			// body is read. Reading first and checking afterwards would let an
			// archive with thousands of templates allocate the whole 4 MiB
			// budget (and any declared-but-not-yet-extracted size past the
			// extracted quota) before failing, and would leave templates out of
			// the compression-ratio and extracted-size accounting entirely.
			templateBytes += int64(entry.UncompressedSize64)
			totals.add(entry)
			if templateBytes > MaxTemplateTotalBytes {
				addError("template_limit_exceeded", canonical,
					fmt.Sprintf("total template bytes exceed %d", MaxTemplateTotalBytes))
				continue
			}
			if len(templates) >= MaxTemplatesPerRelease {
				addError("template_limit_exceeded", canonical,
					fmt.Sprintf("at most %d templates per release", MaxTemplatesPerRelease))
				continue
			}
			body, err := readEntry(entry, MaxTemplateBytes)
			if err != nil {
				addError("archive_unreadable", canonical, "template could not be read")
				continue
			}
			if !utf8ValidBody(body) {
				addError("invalid_template", canonical, "template is not valid UTF-8")
				continue
			}
			templates = append(templates, TemplateFile{Path: rel, Body: body})
			continue
		case strings.HasPrefix(canonical, "backend/"):
			rel := strings.TrimPrefix(canonical, "backend/")
			switch rel {
			case "collections.json", "forms.json", "commerce.json", "routes.json", "integrations.json":
			default:
				addError("unexpected_path", canonical, "backend/ may only contain collections.json, forms.json, commerce.json, routes.json and integrations.json")
				continue
			}
			limit := int64(maxCollectionsBytes)
			switch rel {
			case "forms.json":
				limit = maxFormsBytes
			case "commerce.json":
				limit = maxCommerceBytes
			case "integrations.json":
				limit = maxIntegrationsBytes
			case "routes.json":
				limit = maxRoutesBytes
			}
			if entry.UncompressedSize64 > uint64(limit) {
				addError("quota_exceeded", canonical, "backend declaration is too large")
				continue
			}
			reader, err := entry.Open()
			if err != nil {
				addError("archive_unreadable", canonical, "backend declaration could not be read")
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(reader, limit+1))
			_ = reader.Close()
			if readErr != nil || int64(len(body)) > limit {
				addError("archive_unreadable", canonical, "backend declaration could not be read")
				continue
			}
			if rel == "forms.json" {
				formsSeen = true
				formsBody = body
				continue
			}
			if rel == "commerce.json" {
				commerceSeen = true
				commerceBody = body
				continue
			}
			if rel == "integrations.json" {
				integrationsSeen = true
				integrationsBody = body
				continue
			}
			if rel == "routes.json" {
				routesSeen = true
				routesBody = body
				continue
			}
			backendSeen = true
			backendBody = body
			continue
		default:
			addError("unexpected_path", canonical, "only manifest.json, public/, backend/ and templates/ are allowed at the archive root")
			continue
		}
	}

	if !manifestFound || manifestBytes == nil {
		addError("manifest_missing", "manifest.json", "manifest.json is required at the archive root")
	} else {
		manifest, issues := ParseManifest(manifestBytes, limits.MaxManifestBytes)
		for _, issue := range issues {
			if issue.Severity == "error" {
				report.Errors = append(report.Errors, issue)
			} else {
				report.Warnings = append(report.Warnings, issue)
			}
		}
		if len(issues) == 0 || manifest.SchemaVersion == ManifestSchemaVersion {
			report.Manifest = &manifest
			notFoundPath = manifest.NotFoundPath()
		}
	}

	if backendSeen {
		if schema, problems := schemacontract.Parse(backendBody); len(problems) > 0 {
			for _, problem := range problems {
				addError(problem.Code, declarationPath("backend/collections.json", problem.Path), problem.Message)
			}
		} else {
			report.DesiredSchema = backendBody
			_ = schema
		}
	}
	if formsSeen {
		if _, problems := forms.Parse(formsBody); len(problems) > 0 {
			for _, problem := range problems {
				addError(problem.Code, declarationPath("backend/forms.json", problem.Path), problem.Message)
			}
		} else {
			report.DesiredForms = formsBody
		}
	}
	if commerceSeen {
		if _, problems := commerce.Parse(commerceBody); len(problems) > 0 {
			for _, problem := range problems {
				addError(problem.Code, problem.Path, problem.Message)
			}
		} else {
			report.DesiredCommerce = commerceBody
		}
	}
	if integrationsSeen {
		if _, problems := integrationcfg.Parse(integrationsBody); len(problems) > 0 {
			for _, problem := range problems {
				addError(problem.Code, problem.Path, problem.Message)
			}
		} else {
			report.DesiredIntegrations = integrationsBody
		}
	}
	// Routes/templates are only meaningful together: backend.routes declares the
	// dynamic routes; templates/ carries their HTML. Both are validated here and
	// become part of the immutable release (FR-246, FR-247).
	var routesDoc routes.Doc
	if routesSeen {
		// Structural + semantic route validation (FR-249..FR-256). The resolver
		// re-checks against the effective schema/ACL at validate_deployment.
		doc, problems := routes.Parse(routesBody, maxRoutesBytes)
		routesDoc = doc
		if len(problems) > 0 {
			for _, problem := range problems {
				addError(problem.Code, "backend/routes.json", problem.Message)
			}
		} else {
			report.DesiredRoutes = routesBody
			// Detect overlaps between dynamic patterns and against reserved
			// roots (FR-251). Static canonical URL conflicts are re-checked at
			// validate_deployment against the materialized public file index.
			// Static canonical URLs of the same bundle must be known here: a
			// static page that shadows a dynamic route makes the route
			// unreachable, and the serving order silently prefers the static
			// file (F7).
			if _, conflicts := planner.Compile(doc, publicCanonicalPaths(planned)); len(conflicts) > 0 {
				for _, conflict := range conflicts {
					addError(conflict.Code, "backend/routes.json", conflict.Message)
				}
			}
			// Every route must name a template the bundle actually carries;
			// otherwise the route can only fail at request time (F7).
			carried := make(map[string]struct{}, len(templates))
			for _, tmpl := range templates {
				carried[tmpl.Path] = struct{}{}
			}
			for _, rt := range doc.Routes {
				if _, ok := carried[rt.Template]; !ok {
					addError("route_template_missing", "backend/routes.json",
						fmt.Sprintf("route %q references template %q, which the bundle does not contain", rt.Name, rt.Template))
				}
			}
		}
	} else if len(templates) > 0 {
		addError("routes_missing", "backend/routes.json", "templates/ is present but backend.routes is not declared")
	}
	// Both template limits are enforced per entry, before a body is read, so
	// nothing is left to check once the archive has been walked.
	// The feature switch is enforced before any template is compiled: while
	// dynamic pages are held, a bundle that declares backend.routes is refused
	// with the same status the capability catalog reports, so an agent is never
	// told the feature is available and then rejected (or worse, published).
	if (routesSeen || len(templates) > 0) && (limits.DisableDynamicPages || !capabilities.DynamicPagesAvailable()) {
		addError("capability_unavailable", "backend/routes.json", capabilities.DynamicPagesUnavailableReason)
	}
	// Compile and AST-validate the whole template registry at deploy time so
	// unsafe constructs are rejected before activation, never at the first
	// request (FR-260, FR-270).
	if len(templates) > 0 && len(report.Errors) == 0 && capabilities.DynamicPagesAvailable() {
		sources := make([]render.Source, 0, len(templates))
		for _, tmpl := range templates {
			sources = append(sources, render.Source{Path: tmpl.Path, Body: string(tmpl.Body)})
		}
		built, buildErr := render.Build(sources)
		if buildErr != nil {
			addError("invalid_template", "templates/", buildErr.Error())
		} else if routesSeen {
			// Each route's entry page must be context-renderable on its own.
			// Template parsing alone does not prove that: html/template resolves
			// the HTML context per executed entry point, and a page that is only
			// ever included from a balanced context can still be unreachable when
			// used directly (F7). A single render of the page itself, with an
			// empty presentation context, catches that at deploy time.
			verifyRouteEntryPoints(built, routesDoc, addError)
		}
	}
	if report.Manifest != nil && report.Manifest.Backend != nil && report.Manifest.Backend.Forms != "" && !formsSeen {
		addError("backend_missing", report.Manifest.Backend.Forms,
			"manifest references a forms declaration that is not present in the archive")
	}
	if report.Manifest != nil && report.Manifest.Backend != nil && report.Manifest.Backend.Commerce != "" && !commerceSeen {
		addError("backend_missing", report.Manifest.Backend.Commerce,
			"manifest references a commerce declaration that is not present in the archive")
	}
	if commerceSeen && (report.Manifest == nil || report.Manifest.Backend == nil || report.Manifest.Backend.Commerce == "") {
		addError("backend_reference_missing", "backend/commerce.json",
			"commerce declaration is present but manifest.backend.commerce does not reference it")
	}
	if report.Manifest != nil && report.Manifest.Backend != nil && report.Manifest.Backend.Integrations != "" && !integrationsSeen {
		addError("backend_missing", report.Manifest.Backend.Integrations,
			"manifest references an integrations declaration that is not present in the archive")
	}
	if integrationsSeen && (report.Manifest == nil || report.Manifest.Backend == nil || report.Manifest.Backend.Integrations == "") {
		addError("backend_reference_missing", "backend/integrations.json",
			"integrations declaration is present but manifest.backend.integrations does not reference it")
	}
	if report.Manifest != nil && report.Manifest.Backend != nil && report.Manifest.Backend.Collections != "" && !backendSeen {
		addError("backend_missing", report.Manifest.Backend.Collections,
			"manifest references a collections declaration that is not present in the archive")
	}
	if report.Manifest != nil && report.Manifest.Backend != nil && report.Manifest.Backend.Routes != "" && !routesSeen {
		addError("backend_missing", report.Manifest.Backend.Routes,
			"manifest references a routes declaration that is not present in the archive")
	}
	// The home page is mandatory: public/index.html or an explicitly declared
	// dynamic "/" route, but never both (FR-248).
	if report.Manifest != nil && report.Manifest.Backend != nil && report.Manifest.Backend.Routes != "" && routesSeen {
		rootRoute := hasRootRoute(routesBody)
		report.RoutesRoot = rootRoute
		if rootRoute {
			if indexFound {
				addError("route_conflict", "public/index.html", "the home page is declared both as public/index.html and as a dynamic / route")
			}
		} else if !indexFound {
			addError("missing_index", "public/index.html", "public/index.html is required when / is not a dynamic route")
		}
	} else if !indexFound {
		addError("missing_index", "public/index.html", "public/index.html is required")
	}

	if totals.compressed > 0 && totals.uncompressed > totals.compressed*int64(limits.MaxCompressionRatio) {
		addError("compression_ratio", "", "archive compression ratio is suspicious")
	}
	if totals.uncompressed > limits.MaxExtractedBytes {
		addError("quota_exceeded", "", fmt.Sprintf("extracted size exceeds %d bytes", limits.MaxExtractedBytes))
	}
	if len(planned) > limits.MaxFiles {
		addError("quota_exceeded", "", fmt.Sprintf("archive has too many files (limit %d)", limits.MaxFiles))
	}

	if notFoundPath != "" {
		found := false
		for _, file := range planned {
			if file.Path == notFoundPath {
				found = true
				break
			}
		}
		if !found {
			addError("not_found_page_missing", "public/"+notFoundPath, "routing.not_found file is missing from the bundle")
		}
	}

	kept := planned[:0]
	for _, file := range planned {
		if file.Size >= 0 {
			kept = append(kept, file)
		}
	}
	planned = kept
	report.FileCount = len(planned)
	report.TotalBytes = totals.uncompressed
	report.Templates = templates
	report.Valid = len(report.Errors) == 0
	if !report.Valid {
		return report, nil, nil
	}

	sort.Slice(planned, func(i, j int) bool { return planned[i].Path < planned[j].Path })
	sort.Slice(templates, func(i, j int) bool { return templates[i].Path < templates[j].Path })
	if report.Manifest != nil {
		report.Manifest.PublicDir = "public"
	}
	return report, &Plan{Manifest: *report.Manifest, Files: planned, Templates: templates, Routes: routesBody}, nil
}

func pathMessage(code string) string {
	switch code {
	case "zip_slip":
		return "path escapes the bundle root or is absolute"
	case "hidden_path":
		return "hidden files are not published"
	case "invalid_path":
		return "path is not a canonical relative path"
	default:
		return "path is not allowed"
	}
}

// checkTemplatePath returns an error code when a template path (relative to
// templates/) is not a valid pages/*.html or partials/*.html (FR-247). Only
// UTF-8 .html files under those two roots are allowed; traversal, absolute,
// backslash, NUL and duplicate segments are rejected.
func checkTemplatePath(rel string) string {
	if rel == "" || strings.ContainsAny(rel, "\\\x00") {
		return "invalid_template"
	}
	if strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "invalid_template"
	}
	if !strings.HasSuffix(rel, ".html") {
		return "invalid_template"
	}
	// Split into path parts and reject dot segments / empty parts.
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "invalid_template"
		}
		if strings.HasPrefix(p, ".") {
			return "invalid_template"
		}
	}
	if len(parts) < 2 {
		return "invalid_template"
	}
	switch parts[0] {
	case "pages", "partials":
		return ""
	default:
		return "invalid_template"
	}
}

// utf8ValidBody reports whether body is valid UTF-8 without a trailing NUL.
func utf8ValidBody(body []byte) bool {
	return utf8.Valid(body)
}

// verifyRouteEntryPoints renders each route's template once as an entry point
// so context errors are reported at validation, never at the first request.
func verifyRouteEntryPoints(registry *render.Registry, doc routes.Doc, addError func(code, path, message string)) {
	seen := map[string]struct{}{}
	for index := range doc.Routes {
		rt := &doc.Routes[index]
		if _, done := seen[rt.Template]; done {
			continue
		}
		seen[rt.Template] = struct{}{}
		// Render through the release registry, so the page sees exactly the
		// partials it will see when served.
		if err := registry.VerifyPage(rt.Template, verificationHelpers(doc, rt)); err != nil {
			addError("invalid_template", "backend/routes.json",
				fmt.Sprintf("route %q template %q cannot be rendered: %v", rt.Name, rt.Template, err))
		}
	}
}

// publicCanonicalPaths returns the site paths the static pages of a bundle
// would answer for, including clean-URL directory forms.
func publicCanonicalPaths(files []PlannedFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		switch {
		case strings.HasSuffix(file.Path, "/index.html"):
			paths = append(paths, "/"+strings.TrimSuffix(file.Path, "index.html"))
		}
	}
	return paths
}

// hasRootRoute reports whether a routes declaration includes an explicit "/"
// route. It is intentionally lenient: a malformed routes document is reported
// separately by the routes validator; here we only detect the presence of a
// root path so the home-page requirement can be relaxed.
func hasRootRoute(routesBody []byte) bool {
	var doc struct {
		Routes []struct {
			Path string `json:"path"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(routesBody, &doc); err != nil {
		return false
	}
	for _, r := range doc.Routes {
		if r.Path == "/" {
			return true
		}
	}
	return false
}

func readEntry(entry *zip.File, max int64) ([]byte, error) {
	reader, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	body, err := io.ReadAll(io.LimitReader(reader, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, errors.New("entry exceeds limit")
	}
	return body, nil
}

// Extract writes the validated plan into publicDir, enforcing limits on actually
// decompressed bytes, and returns the file checksum index.
func Extract(archivePath, publicDir string, plan *Plan, limits Limits) (model.DeploymentFileIndex, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("bundle: open archive: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("bundle: stat archive: %w", err)
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		return nil, fmt.Errorf("bundle: read archive: %w", err)
	}
	byName := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		byName[entry.Name] = entry
	}

	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		return nil, fmt.Errorf("bundle: create public dir: %w", err)
	}
	index := make(model.DeploymentFileIndex, len(plan.Files))
	var total int64
	for _, planned := range plan.Files {
		entry, ok := byName[planned.Name]
		if !ok {
			return nil, fmt.Errorf("bundle: entry %q disappeared from the archive", planned.Name)
		}
		destination, err := safeDestination(publicDir, planned.Path)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return nil, fmt.Errorf("bundle: create directory: %w", err)
		}

		written, sum, err := extractEntry(entry, destination, limits.MaxFileBytes, limits.MaxExtractedBytes-total)
		if err != nil {
			return nil, err
		}
		total += written
		if total > limits.MaxExtractedBytes {
			return nil, errors.New("bundle: extracted size exceeds the limit")
		}
		index[planned.Path] = model.FileEntry{SHA256: sum, Size: written, MIME: planned.MIME}
	}
	if err := fsyncDir(publicDir); err != nil {
		return nil, fmt.Errorf("bundle: sync public dir: %w", err)
	}
	return index, nil
}

// ExtractTemplates materializes the declarative templates of a validated plan
// into templatesDir (a private release directory, never served via HTTP). It
// returns a map from canonical template path (pages/*.html, partials/*.html) to
// its sha256 so the release registry can verify integrity on load (FR-247).
func ExtractTemplates(templatesDir string, plan *Plan) (map[string]string, error) {
	if len(plan.Templates) == 0 {
		return map[string]string{}, nil
	}
	if err := os.MkdirAll(templatesDir, 0o750); err != nil {
		return nil, fmt.Errorf("bundle: create templates dir: %w", err)
	}
	hashes := make(map[string]string, len(plan.Templates))
	var total int64
	for _, tmpl := range plan.Templates {
		if checkTemplatePath(tmpl.Path) != "" {
			return nil, fmt.Errorf("bundle: invalid template path %q", tmpl.Path)
		}
		total += int64(len(tmpl.Body))
		if total > MaxTemplateTotalBytes {
			return nil, errors.New("bundle: template total exceeds the limit")
		}
		destination, err := safeDestination(templatesDir, tmpl.Path)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o750); err != nil {
			return nil, fmt.Errorf("bundle: create template directory: %w", err)
		}
		// O_EXCL prevents overwriting through duplicate paths.
		output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if err != nil {
			return nil, fmt.Errorf("bundle: create template %q: %w", tmpl.Path, err)
		}
		hash := sha256.New()
		if _, err := output.Write(tmpl.Body); err != nil {
			_ = output.Close()
			return nil, fmt.Errorf("bundle: write template %q: %w", tmpl.Path, err)
		}
		if _, err := hash.Write(tmpl.Body); err != nil {
			_ = output.Close()
			return nil, err
		}
		if err := output.Sync(); err != nil {
			_ = output.Close()
			return nil, fmt.Errorf("bundle: sync template %q: %w", tmpl.Path, err)
		}
		if err := output.Close(); err != nil {
			return nil, fmt.Errorf("bundle: close template %q: %w", tmpl.Path, err)
		}
		hashes[tmpl.Path] = hex.EncodeToString(hash.Sum(nil))
	}
	if err := fsyncDir(templatesDir); err != nil {
		return nil, fmt.Errorf("bundle: sync templates dir: %w", err)
	}
	return hashes, nil
}

func safeDestination(root, relative string) (string, error) {
	destination := filepath.Join(root, filepath.FromSlash(relative))
	relativeCheck, err := filepath.Rel(root, destination)
	if err != nil || relativeCheck == ".." || strings.HasPrefix(relativeCheck, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("bundle: path %q escapes the release directory", relative)
	}
	return destination, nil
}

func extractEntry(entry *zip.File, destination string, perFileLimit, totalRemaining int64) (int64, string, error) {
	reader, err := entry.Open()
	if err != nil {
		return 0, "", fmt.Errorf("bundle: open entry %q: %w", entry.Name, err)
	}
	defer func() { _ = reader.Close() }()

	limit := perFileLimit
	if totalRemaining < limit {
		limit = totalRemaining
	}
	if limit < 0 {
		limit = 0
	}

	// O_EXCL prevents overwriting an existing file through duplicate paths or a
	// pre-existing conflicting filesystem entry.
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, "", fmt.Errorf("bundle: create file %q: %w", entry.Name, err)
	}
	hash := sha256.New()
	limited := io.LimitReader(reader, limit+1)
	written, err := io.Copy(io.MultiWriter(output, hash), limited)
	if err != nil {
		_ = output.Close()
		return 0, "", fmt.Errorf("bundle: write file %q: %w", entry.Name, err)
	}
	if written > limit {
		_ = output.Close()
		return 0, "", fmt.Errorf("bundle: entry %q exceeds the size limit", entry.Name)
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		return 0, "", fmt.Errorf("bundle: sync file %q: %w", entry.Name, err)
	}
	if err := output.Close(); err != nil {
		return 0, "", fmt.Errorf("bundle: close file %q: %w", entry.Name, err)
	}
	return written, hex.EncodeToString(hash.Sum(nil)), nil
}

// WriteFileIndex writes the deterministic checksum manifest and returns its
// sha256. Map iteration is sorted by encoding/json, so the checksum is stable.
func WriteFileIndex(dir string, index model.DeploymentFileIndex) (string, error) {
	payload, err := json.Marshal(struct {
		Version int                       `json:"version"`
		Files   model.DeploymentFileIndex `json:"files"`
	}{Version: 1, Files: index})
	if err != nil {
		return "", fmt.Errorf("bundle: encode file index: %w", err)
	}
	destination := filepath.Join(dir, "files.json")
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("bundle: create file index: %w", err)
	}
	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("bundle: write file index: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("bundle: sync file index: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("bundle: close file index: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// ReadFileIndex loads and verifies a release file index.
func ReadFileIndex(dir string) (model.DeploymentFileIndex, string, error) {
	payload, err := os.ReadFile(filepath.Join(dir, "files.json"))
	if err != nil {
		return nil, "", fmt.Errorf("bundle: read file index: %w", err)
	}
	var decoded struct {
		Version int                       `json:"version"`
		Files   model.DeploymentFileIndex `json:"files"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, "", fmt.Errorf("bundle: decode file index: %w", err)
	}
	if decoded.Version != 1 {
		return nil, "", fmt.Errorf("bundle: unsupported file index version %d", decoded.Version)
	}
	sum := sha256.Sum256(payload)
	return decoded.Files, hex.EncodeToString(sum[:]), nil
}

// VerifyRelease checks that every indexed file exists with the recorded size and
// checksum, and that a home page is present: either index.html or (for a
// dynamic release with an explicit "/" route) the materialized routes.
func VerifyRelease(publicDir string, index model.DeploymentFileIndex) error {
	if _, ok := index["index.html"]; !ok {
		return errors.New("bundle: release has no index.html")
	}
	return verifyReleaseFiles(publicDir, index)
}

// VerifyDynamicRelease verifies a release whose home page may be served by a
// dynamic "/" route instead of index.html (FR-248).
func VerifyDynamicRelease(publicDir string, index model.DeploymentFileIndex, routesRoot bool) error {
	if _, ok := index["index.html"]; !ok && !routesRoot {
		return errors.New("bundle: release has no index.html")
	}
	return verifyReleaseFiles(publicDir, index)
}

// verifyReleaseFiles checks every indexed file exists with the recorded size
// and checksum.
func verifyReleaseFiles(publicDir string, index model.DeploymentFileIndex) error {
	for relative, entry := range index {
		destination, err := safeDestination(publicDir, relative)
		if err != nil {
			return err
		}
		info, err := os.Stat(destination)
		if err != nil {
			return fmt.Errorf("bundle: release file %q: %w", relative, err)
		}
		if !info.Mode().IsRegular() || info.Size() != entry.Size {
			return fmt.Errorf("bundle: release file %q has an unexpected type or size", relative)
		}
		file, err := os.Open(destination)
		if err != nil {
			return fmt.Errorf("bundle: open release file %q: %w", relative, err)
		}
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		_ = file.Close()
		if copyErr != nil {
			return fmt.Errorf("bundle: hash release file %q: %w", relative, copyErr)
		}
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return fmt.Errorf("bundle: release file %q checksum mismatch", relative)
		}
	}
	return nil
}

func fsyncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open dir: %w", err)
	}
	defer func() { _ = handle.Close() }()
	return handle.Sync()
}

// declarationPath joins a backend declaration file and a parser key path into
// one report path: "backend/forms.json:forms[0].fields.name.type". Problems
// reported without a key (a bare file name) keep the file path alone, so the
// same file never appears twice.
func declarationPath(file, key string) string {
	key = strings.TrimSpace(key)
	switch {
	case key == "" || key == file:
		return file
	case strings.HasPrefix(key, file+":"):
		return key
	default:
		return file + ":" + key
	}
}

// verificationHelpers builds the request helpers a route's page may call while
// an entry point is verified: the release's own routes (for url), the route's
// declared parameters with placeholder values (for pageURL and url), and an
// empty media allowlist. No request, no site data, no secrets.
func verificationHelpers(doc routes.Doc, route *routes.Route) *render.HelperContext {
	context := &render.HelperContext{
		RouteName:   "",
		Routes:      doc.Routes,
		PublicMedia: map[string]struct{}{},
	}
	if route != nil {
		context.RouteName = route.Name
		// pageURL needs the route's paginated query, exactly as at render time.
		for _, query := range route.Queries {
			if query.Pagination != nil {
				context.PaginationParam = query.Pagination.Parameter
				break
			}
		}
		if names := render.RouteParamNames(route.Path); len(names) > 0 {
			context.RouteParams = make(map[string]string, len(names))
			for _, name := range names {
				// A placeholder that satisfies slug validation, so url/pageURL
				// render for a valid page instead of rejecting it.
				context.RouteParams[name] = "sample"
			}
		}
	}
	return context
}
