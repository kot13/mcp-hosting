// Package seo performs deterministic technical SEO processing on a release's
// derived HTML: audit, conservative metadata completion, justified JSON-LD and
// sitemap/robots generation (stage 006C). It never executes bundle JavaScript
// and never invents content that is not present in the manifest or the page.
package seo

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/net/html"

	"mcp-hosting/internal/platform/bundle"
)

// Report is the machine-readable SEO audit of a release.
type Report struct {
	DynamicLinksSkipped int          `json:"dynamic_links_skipped,omitempty"`
	Valid               bool         `json:"valid"`
	Pages               []PageReport `json:"pages"`
	Errors              int          `json:"errors"`
	Warnings            int          `json:"warnings"`
	Sitemap             []string     `json:"sitemap"`
	Robots              bool         `json:"robots"`
	JSONLD              int          `json:"jsonld_blocks"`
}

// PageReport describes one HTML page.
type PageReport struct {
	Path      string   `json:"path"`
	Route     string   `json:"route"`
	Indexable bool     `json:"indexable"`
	Errors    []string `json:"errors,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}

// businessTypes is the fixed schema.org allowlist. Unknown types are ignored.
var businessTypes = map[string]string{
	"local_business": "LocalBusiness",
	"organization":   "Organization",
	"store":          "Store",
	"restaurant":     "Restaurant",
	"person":         "Person",
	"website":        "WebSite",
}

const markerAttribute = `data-mch-seo="1"`

// Process audits the release and writes enriched HTML plus sitemap/robots into
// overlayDir. The original bundle output stays untouched, so integrity checks
// and rollback keep working (FR-111, FR-113).
func Process(publicDir, overlayDir string, manifest bundle.Manifest, publicURL string) (Report, error) {
	files, err := htmlFiles(publicDir)
	if err != nil {
		return Report{}, err
	}
	title := strings.TrimSpace(manifestTitle(manifest))
	description := ""
	language := ""
	businessType := ""
	if manifest.Site != nil {
		description = strings.TrimSpace(manifest.Site.Description)
		language = strings.TrimSpace(manifest.Site.Language)
		businessType = strings.TrimSpace(manifest.Site.BusinessType)
	}
	if title == "" {
		title = strings.TrimSpace(manifest.Name)
	}
	jsonldBlocks := 0
	for _, file := range files {
		changed, injected, err := processFile(publicDir, file, title, description, language, publicURL, businessType)
		if err != nil {
			return Report{}, err
		}
		if !changed {
			continue
		}
		rel, relErr := filepath.Rel(publicDir, file)
		if relErr != nil {
			return Report{}, relErr
		}
		target := filepath.Join(overlayDir, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return Report{}, err
		}
		if err := os.WriteFile(target, injected, 0o600); err != nil {
			return Report{}, err
		}
		if containsJSONLD(injected) {
			jsonldBlocks++
		}
	}
	if err := os.MkdirAll(overlayDir, 0o700); err != nil {
		return Report{}, err
	}
	report, err := Audit(publicDir)
	if err != nil {
		return Report{}, err
	}
	report.JSONLD = jsonldBlocks
	sitemap := renderSitemap(report, publicURL)
	if (len(report.Sitemap) > 0 || !HasAuthoredDiscoveryFile(publicDir, "sitemap.xml")) && writeDerived(filepath.Join(overlayDir, "sitemap.xml"), sitemap) {
		report.Sitemap = sitemapRoutes(report)
	}
	robots := RenderRobots(publicURL)
	if !HasAuthoredDiscoveryFile(publicDir, "robots.txt") && writeDerived(filepath.Join(overlayDir, "robots.txt"), robots) {
		report.Robots = true
	}
	return report, nil
}

// AuditEffective audits the served output: the overlay file wins over the
// original when present.
func AuditEffective(publicDir, overlayDir string, dynamicLinkExists func(string) bool) (Report, error) {
	files, err := htmlFiles(publicDir)
	if err != nil {
		return Report{}, err
	}
	all := make(map[string]bool, len(files)+2)
	for _, file := range files {
		rel, relErr := filepath.Rel(publicDir, file)
		if relErr == nil {
			all[filepath.ToSlash(rel)] = true
		}
	}
	report := Report{Valid: true}
	for _, file := range files {
		source := file
		rel, relErr := filepath.Rel(publicDir, file)
		if relErr != nil {
			return Report{}, relErr
		}
		if overlayDir != "" {
			if candidate := filepath.Join(overlayDir, rel); fileExists(candidate) {
				source = candidate
			}
		}
		body, readErr := os.ReadFile(source)
		if readErr != nil {
			return Report{}, readErr
		}
		route := routeFor(publicDir, file)
		page := auditPage(file, route, body, all, dynamicLinkExists)
		page.Path = route
		if len(page.Errors) > 0 {
			report.Valid = false
		}
		report.Errors += len(page.Errors)
		report.Warnings += len(page.Warnings)
		report.Pages = append(report.Pages, page)
		if page.Indexable {
			report.Sitemap = append(report.Sitemap, page.Route)
		}
	}
	sort.Strings(report.Sitemap)
	return report, nil
}

func HasAuthoredDiscoveryFile(publicDir, name string) bool {
	return fileExists(filepath.Join(publicDir, name))
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Audit inspects existing files without modifying them.
func Audit(publicDir string) (Report, error) {
	files, err := htmlFiles(publicDir)
	if err != nil {
		return Report{}, err
	}
	all := make(map[string]bool, len(files)+2)
	for _, file := range files {
		rel, relErr := filepath.Rel(publicDir, file)
		if relErr == nil {
			all[filepath.ToSlash(rel)] = true
		}
	}
	report := Report{Valid: true}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			return Report{}, err
		}
		route := routeFor(publicDir, file)
		page := auditPage(file, route, body, all, nil)
		if len(page.Errors) > 0 {
			report.Valid = false
		}
		report.Errors += len(page.Errors)
		report.Warnings += len(page.Warnings)
		report.Pages = append(report.Pages, page)
		if page.Indexable {
			report.Sitemap = append(report.Sitemap, page.Route)
		}
	}
	sort.Strings(report.Sitemap)
	return report, nil
}

// AuditDynamicPage checks the rendered public document from a sampled SSR URL.
func AuditDynamicPage(route string, body []byte) (PageReport, int) {
	page := auditPage(route, route, body, nil, nil)
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return page, 0
	}
	validBlocks := 0
	canonicalCount := 0
	var visit func(*html.Node)
	visit = func(node *html.Node) {
		if node.Type == html.ElementNode {
			if node.Data == "script" && strings.EqualFold(attribute(node, "type"), "application/ld+json") {
				if json.Valid([]byte(nodeText(node))) {
					validBlocks++
				} else {
					page.Errors = append(page.Errors, "invalid JSON-LD")
				}
			}
			if node.Data == "link" && strings.EqualFold(attribute(node, "rel"), "canonical") {
				canonicalCount++
				canonical, err := url.Parse(attribute(node, "href"))
				if err != nil || canonical.Host == "" || canonical.User != nil ||
					(canonical.Scheme != "https" && canonical.Scheme != "http") {
					page.Errors = append(page.Errors, "canonical URL must be an absolute site URL")
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(document)
	if canonicalCount > 1 {
		page.Errors = append(page.Errors, "duplicate canonical URLs")
	}
	return page, validBlocks
}

func auditPage(file, route string, body []byte, all map[string]bool, dynamicLinkExists func(string) bool) PageReport {
	page := PageReport{Path: file, Route: route, Indexable: true}
	if strings.Contains(path.Base(route), "404") {
		page.Indexable = false
	}
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		page.Errors = append(page.Errors, "page is not valid HTML")
		return page
	}
	title, description, canonical, lang, noindex, javascriptOnly := inspect(document)
	if noindex {
		page.Indexable = false
	}
	if strings.TrimSpace(title) == "" {
		page.Errors = append(page.Errors, "missing or empty <title>")
	}
	if strings.TrimSpace(description) == "" {
		page.Warnings = append(page.Warnings, "missing meta description")
	}
	if strings.TrimSpace(canonical) == "" {
		page.Warnings = append(page.Warnings, "missing canonical URL")
	}
	if strings.TrimSpace(lang) == "" {
		page.Warnings = append(page.Warnings, "missing html lang")
	}
	if javascriptOnly {
		page.Warnings = append(page.Warnings, "page looks like a JavaScript-only shell: indexed content may be empty")
	}
	for _, link := range internalLinks(document) {
		target := link
		if relative, err := url.Parse(link); err == nil {
			target = (&url.URL{Path: route}).ResolveReference(relative).String()
		}
		if all != nil && !linkExists(target, all) && (dynamicLinkExists == nil || !dynamicLinkExists(target)) {
			page.Errors = append(page.Errors, "broken internal link: "+link)
		}
	}
	return page
}

func inspect(document *html.Node) (title, description, canonical, lang string, noindex, javascriptOnly bool) {
	var text bytes.Buffer
	textLen := 0
	scripts := 0
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode {
			switch node.Data {
			case "html":
				lang = attribute(node, "lang")
			case "title":
				title = nodeText(node)
			case "meta":
				name := strings.ToLower(attribute(node, "name"))
				property := strings.ToLower(attribute(node, "property"))
				content := attribute(node, "content")
				if name == "description" {
					description = content
				}
				if name == "robots" && strings.Contains(strings.ToLower(content), "noindex") {
					noindex = true
				}
				if property == "og:title" && content != "" && description == "" {
					// og:title is a weak fallback; recorded for completeness only.
					_ = content
				}
			case "link":
				if strings.EqualFold(attribute(node, "rel"), "canonical") {
					canonical = attribute(node, "href")
				}
			case "script":
				scripts++
			}
			if node.Data == "script" || node.Data == "style" {
				// Script/style payload is not visible content.
				return
			}
		}
		if node.Type == html.TextNode {
			trimmed := strings.TrimSpace(node.Data)
			if trimmed != "" {
				textLen += len(trimmed)
				text.WriteString(trimmed)
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(document)
	javascriptOnly = scripts > 0 && textLen < 40
	return title, description, canonical, lang, noindex, javascriptOnly
}

func internalLinks(document *html.Node) []string {
	var links []string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "a" {
			href := strings.TrimSpace(attribute(node, "href"))
			if href != "" && !strings.HasPrefix(href, "http://") && !strings.HasPrefix(href, "https://") &&
				!strings.HasPrefix(href, "mailto:") && !strings.HasPrefix(href, "tel:") &&
				!strings.HasPrefix(href, "#") && !strings.HasPrefix(href, "//") {
				links = append(links, href)
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(document)
	return links
}

func linkExists(link string, all map[string]bool) bool {
	clean := strings.SplitN(link, "#", 2)[0]
	clean = strings.SplitN(clean, "?", 2)[0]
	if clean == "" || clean == "/" {
		return true
	}
	trimmed := strings.TrimPrefix(clean, "/")
	if !strings.Contains(trimmed, ".") {
		trimmed = strings.TrimSuffix(trimmed, "/") + ".html"
	}
	for _, file := range []string{trimmed, path.Join(strings.TrimSuffix(trimmed, ".html"), "index.html")} {
		if all[file] {
			return true
		}
	}
	return false
}

func processFile(publicDir, file, title, description, language, publicURL, businessType string) (bool, []byte, error) {
	body, err := os.ReadFile(file)
	if err != nil {
		return false, nil, err
	}
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return false, nil, err
	}
	head := findElement(document, "head")
	if head == nil {
		return false, body, nil
	}
	changed := false
	existingTitle, existingDescription, existingCanonical, existingLang, noindex, _ := inspect(document)
	route := routeFor(publicDir, file)
	routeURL := strings.TrimSuffix(publicURL, "/") + route
	// Remove our own previous derived metadata so URLs follow the current
	// primary domain; user-provided tags never carry the marker.
	removeDerived(head)
	existingDescription, existingCanonical = "", ""
	if strings.TrimSpace(existingTitle) == "" && title != "" {
		head.AppendChild(textElement("title", title))
		changed = true
	}
	if strings.TrimSpace(existingDescription) == "" && description != "" {
		head.AppendChild(voidElement("meta", map[string]string{"name": "description", "content": description, "data-mch-seo": "1"}))
		changed = true
	}
	if strings.TrimSpace(existingCanonical) == "" && !noindex && publicURL != "" {
		head.AppendChild(voidElement("link", map[string]string{"rel": "canonical", "href": routeURL, "data-mch-seo": "1"}))
		head.AppendChild(voidElement("meta", map[string]string{"property": "og:url", "content": routeURL, "data-mch-seo": "1"}))
		changed = true
	}
	if strings.TrimSpace(existingLang) == "" && language != "" {
		if htmlNode := findElement(document, "html"); htmlNode != nil {
			setAttribute(htmlNode, "lang", language)
			changed = true
		}
	}
	if !noindex && !containsJSONLD(body) {
		if kind, ok := businessTypes[strings.ToLower(businessType)]; ok && title != "" {
			payload := map[string]any{
				"@context": "https://schema.org",
				"@type":    kind,
				"name":     title,
				"url":      routeURL,
			}
			if description != "" {
				payload["description"] = description
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return false, nil, err
			}
			safe := strings.ReplaceAll(strings.ReplaceAll(string(encoded), "<", "\\u003c"), ">", "\\u003e")
			script := &html.Node{Type: html.ElementNode, Data: "script", Attr: []html.Attribute{
				{Key: "type", Val: "application/ld+json"},
				{Key: "data-mch-seo", Val: "1"},
			}}
			script.AppendChild(&html.Node{Type: html.TextNode, Data: safe})
			head.AppendChild(script)
			changed = true
		}
	}
	if !changed {
		return false, body, nil
	}
	var output bytes.Buffer
	if err := html.Render(&output, document); err != nil {
		return false, nil, err
	}
	return true, output.Bytes(), nil
}

// derivedMarker distinguishes generated files from user-provided ones.
const derivedMarker = "<!-- generated by mcp-hosting; do not edit -->"

// writeDerived writes generated sitemap/robots, replacing our own previous
// output but never a user-provided file (FR-113).
func writeDerived(path, content string) bool {
	existing, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return false
	case bytes.Contains(existing, []byte(derivedMarker)), bytes.HasPrefix(existing, []byte("User-agent: *\nAllow: /\n")) && filepath.Base(path) == "robots.txt":
	default:
		return false
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".seo-*")
	if err != nil {
		return false
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(content)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return false
	}
	return os.Rename(file.Name(), path) == nil
}

func renderSitemap(report Report, publicURL string) string {
	var builder strings.Builder
	// The XML declaration must be the very first bytes of the document: an XML
	// comment before it makes the file unparseable ("XML or text declaration
	// not at start of entity"). The derived marker therefore follows it.
	builder.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	builder.WriteString(derivedMarker + "\n")
	builder.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, page := range report.Pages {
		if !page.Indexable {
			continue
		}
		builder.WriteString("  <url><loc>" + xmlEscape(strings.TrimSuffix(publicURL, "/")+page.Route) + "</loc></url>\n")
	}
	builder.WriteString("</urlset>\n")
	return builder.String()
}

func RenderRobots(publicURL string) string {
	return "User-agent: *\nAllow: /\nDisallow: /_api/\nDisallow: /_forms/\nDisallow: /_media/\nDisallow: /_platform/\nSitemap: " +
		strings.TrimSuffix(publicURL, "/") + "/sitemap.xml\n"
}

func sitemapRoutes(report Report) []string {
	var routes []string
	for _, page := range report.Pages {
		if page.Indexable {
			routes = append(routes, page.Route)
		}
	}
	return routes
}

func htmlFiles(publicDir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(publicDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(entry.Name()), ".html") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}

func routeFor(publicDir, file string) string {
	rel, err := filepath.Rel(publicDir, file)
	if err != nil {
		return "/"
	}
	slashed := filepath.ToSlash(rel)
	if slashed == "index.html" {
		return "/"
	}
	if strings.HasSuffix(slashed, "/index.html") {
		return "/" + strings.TrimSuffix(slashed, "index.html")
	}
	// Only index files map to clean routes; the server does not rewrite
	// /name to /name.html, so the canonical route keeps the file name.
	if strings.HasSuffix(slashed, ".html") {
		return "/" + slashed
	}
	return "/" + slashed
}

func manifestTitle(manifest bundle.Manifest) string {
	if manifest.Site != nil && manifest.Site.Title != "" {
		return manifest.Site.Title
	}
	return manifest.Name
}

func containsJSONLD(body []byte) bool {
	return bytes.Contains(body, []byte(`application/ld+json`)) && bytes.Contains(body, []byte(markerAttribute))
}

func removeDerived(head *html.Node) {
	var keep []*html.Node
	for child := head.FirstChild; child != nil; child = child.NextSibling {
		generated := false
		for _, attr := range child.Attr {
			if attr.Key == "data-mch-seo" {
				generated = true
			}
		}
		if generated {
			continue
		}
		keep = append(keep, child)
	}
	for child := head.FirstChild; child != nil; {
		next := child.NextSibling
		head.RemoveChild(child)
		child = next
	}
	for _, child := range keep {
		head.AppendChild(child)
	}
}

func findElement(node *html.Node, name string) *html.Node {
	if node.Type == html.ElementNode && node.Data == name {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if found := findElement(child, name); found != nil {
			return found
		}
	}
	return nil
}

func attribute(node *html.Node, key string) string {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func setAttribute(node *html.Node, key, value string) {
	for index := range node.Attr {
		if node.Attr[index].Key == key {
			node.Attr[index].Val = value
			return
		}
	}
	node.Attr = append(node.Attr, html.Attribute{Key: key, Val: value})
}

func voidElement(name string, attrs map[string]string) *html.Node {
	node := &html.Node{Type: html.ElementNode, Data: name}
	for key, value := range attrs {
		node.Attr = append(node.Attr, html.Attribute{Key: key, Val: value})
	}
	return node
}

func textElement(name, text string) *html.Node {
	node := &html.Node{Type: html.ElementNode, Data: name}
	node.AppendChild(&html.Node{Type: html.TextNode, Data: text})
	return node
}

func nodeText(node *html.Node) string {
	var builder strings.Builder
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.TextNode {
			builder.WriteString(child.Data)
		} else {
			builder.WriteString(nodeText(child))
		}
	}
	return builder.String()
}

func xmlEscape(value string) string {
	parsed, err := url.Parse(value)
	if err == nil && parsed.Host != "" {
		value = parsed.String()
	}
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return replacer.Replace(value)
}
