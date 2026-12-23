package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/seo"
)

var hashedAssetPattern = regexp.MustCompile(`[.-][0-9a-f]{8,}\.`)

// handleSiteRequest serves the active release of a site origin.
func (s *Server) handleSiteRequest(w http.ResponseWriter, r *http.Request) {
	// Identifies responses from this installation; the TLS probe requires it so
	// an arbitrary listener on :443 cannot fake a healthy custom domain.
	w.Header().Set("X-MCP-Hosting", "1")
	info := hostInfoFrom(r.Context())
	if info.Origin != OriginSite {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	if bundle.IsReservedRootPath(r.URL.Path) {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	release, err := s.deps.Deployments.ResolveActive(r.Context(), info.Slug)
	if err != nil {
		if errors.Is(err, deploy.ErrNotPublished) || errors.Is(err, deploy.ErrNotFound) {
			if wantsHTML(r) {
				// A custom host with no site behind it is a missing site, not an
				// API error: a visitor must see a page, not a JSON envelope.
				s.serveDefaultNotFound(w, r, false)
				return
			}
			s.writeError(w, r, errNotFound("site is not published"))
			return
		}
		s.deps.Logger.Error("site_release_unavailable", "request_id", requestIDFrom(r.Context()),
			"slug", info.Slug, "error", err.Error())
		s.writeError(w, r, errUnavailable("release_unavailable"))
		return
	}
	s.serveRelease(w, r, release, r.URL.Path, false)
}

// previewHandler serves a signed preview release under the reserved platform
// prefix (ADR-0014).
func (s *Server) previewHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// Preview documents share an origin with production. Treat them as an
		// opaque sandbox so their scripts cannot read the Commerce CSRF token or
		// mutate a production cart/order (FR-313). They can still execute and
		// get their own subresources.
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts")
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginSite {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, deploy.PreviewPathPrefix)
		token, tail, _ := strings.Cut(rest, "/")
		if token == "" {
			s.writeError(w, r, deploy.ErrPreviewInvalid)
			return
		}
		release, err := s.deps.Deployments.ResolvePreview(r.Context(), token, info.Slug)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			// A preview URL already grants read access to this release. Module
			// scripts and fetch from its opaque origin need credentialless CORS.
			w.Header().Set("Access-Control-Allow-Origin", "*")
			if strings.HasPrefix(tail, "_api/v1/collections/") || strings.HasPrefix(tail, "_media/") {
				previewRead := r.Clone(r.Context())
				previewRead.URL.Path = "/" + tail
				previewRead.URL.RawPath = ""
				if strings.HasPrefix(tail, "_media/") {
					s.publicMediaHandler().ServeHTTP(w, previewRead)
				} else {
					s.publicDataHandler().ServeHTTP(w, previewRead)
				}
				return
			}
		}
		s.serveRelease(w, r, release, "/"+tail, true)
	})
}

// serveRelease routes one site request within a release. The method is not
// checked here: routing decides between a dynamic route (405, FR-252), a
// redirect (303) and a static file (404), which is what a matched URL owes the
// client (F14).
func (s *Server) serveRelease(w http.ResponseWriter, r *http.Request, release *deploy.Release, virtualPath string, preview bool) {
	unpin, ok := s.deps.Deployments.PinRelease(release)
	if !ok {
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return
	}
	defer unpin()
	// Static files have no method semantics: a read of a file by any other
	// method is a 404, exactly as before. Only a matched dynamic route answers
	// 405 (FR-252), so the method is decided there.
	if len(release.RoutesJSON) != 0 {
		path := strings.ToLower(r.URL.EscapedPath())
		if strings.Contains(path, "%2f") || strings.Contains(path, "%5c") || strings.Contains(path, "%00") {
			s.writeDynamicError(w, r, http.StatusBadRequest, preview)
			return
		}
	}
	readMethod := r.Method == http.MethodGet || r.Method == http.MethodHead
	cleaned, trailing, ok := parseSitePath(virtualPath)
	if !ok {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	if bundle.IsReservedRootPath(cleaned) {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if preview && rel == "sitemap.xml" {
		s.serveNotFound(w, r, release, true)
		return
	}

	if rel == "" {
		// The home page is either a static index.html or an explicit dynamic "/"
		// route (FR-248); the bundle validator guarantees exactly one.
		if _, ok := release.Index["index.html"]; ok && readMethod {
			s.serveReleaseFile(w, r, release, "index.html", http.StatusOK, preview)
			return
		}
		if s.serveDynamic(w, r, release, "/", preview) {
			return
		}
		s.serveNotFound(w, r, release, preview)
		return
	}
	// Canonicalize the explicit index.html URL to its directory form so a site
	// never exposes the same page under both /index.html and /.
	if rel == "index.html" {
		if !readMethod {
			s.serveNotFound(w, r, release, preview)
			return
		}
		target := previewPrefix(preview, r) + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	if !trailing {
		// sitemap.xml is handled below: a dynamic release must go through the
		// merge and its budget even when the bundle ships public/sitemap.xml.
		if _, exists := release.Index[rel]; exists && readMethod && rel != "sitemap.xml" && rel != "robots.txt" {
			s.serveReleaseFile(w, r, release, rel, http.StatusOK, preview)
			return
		}
		// Derived files (sitemap.xml, robots.txt) are generated after upload and
		// therefore are not part of the original file index.
		if (rel == "sitemap.xml" || rel == "robots.txt") && readMethod {
			// A dynamic release contributes current-data sitemap entries on top
			// of the static ones (FR-276/277); it is computed per request.
			if rel == "sitemap.xml" {
				if s.serveDynamicSitemap(w, r, release, preview) {
					return
				}
			}
			for _, root := range []string{release.PublicDir, release.OverlayDir} {
				if root == "" {
					continue
				}
				if candidate, ok := siteSafeJoin(root, rel); ok {
					if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
						if root == release.OverlayDir && rel == "sitemap.xml" {
							s.serveGeneratedSitemap(w, r, release)
							return
						}
						if root == release.OverlayDir && rel == "robots.txt" {
							body := seo.RenderRobots(s.siteBaseURL(release, r))
							w.Header().Set("Content-Type", "text/plain; charset=utf-8")
							w.Header().Set("X-Content-Type-Options", "nosniff")
							w.Header().Set("Cache-Control", "no-store")
							w.Header().Set("Content-Length", strconv.Itoa(len(body)))
							if r.Method == http.MethodGet {
								_, _ = io.WriteString(w, body)
							}
							return
						}
						s.serveReleaseFile(w, r, release, rel, http.StatusOK, preview)
						return
					}
				}
			}
		}
	}
	if release.Manifest.CleanURLsEnabled() {
		if _, exists := release.Index[rel+"/index.html"]; exists {
			if trailing {
				if readMethod {
					s.serveReleaseFile(w, r, release, rel+"/index.html", http.StatusOK, preview)
					return
				}
				s.serveNotFound(w, r, release, preview)
				return
			}
			if !readMethod {
				// Static pages have no method semantics: a non-read method on a
				// static clean URL is the same 404 it always was (review: the
				// earlier guard missed this branch).
				s.serveNotFound(w, r, release, preview)
				return
			}
			// The canonical redirect must stay inside the signed preview prefix,
			// otherwise preview navigation jumps to the published release.
			target := previewPrefix(preview, r) + cleaned + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
	}
	// Dynamic routes are consulted only after the static/clean URL contract
	// misses; a matched route owns the path even when it renders 404 (FR-251).
	dynamicPath := cleaned
	if trailing && cleaned != "/" {
		dynamicPath = cleaned + "/"
	}
	if s.serveDynamic(w, r, release, dynamicPath, preview) {
		return
	}
	s.serveNotFound(w, r, release, preview)
}

func (s *Server) serveDynamicNotFound(w http.ResponseWriter, r *http.Request, release *deploy.Release, preview bool) {
	r = r.WithContext(context.WithValue(r.Context(), dynamicNotFoundKey{}, true))
	s.serveNotFound(w, r, release, preview)
}

type dynamicNotFoundKey struct{}

func (s *Server) serveNotFound(w http.ResponseWriter, r *http.Request, release *deploy.Release, preview bool) {
	if notFound := release.Manifest.NotFoundPath(); notFound != "" && notFound != "index.html" {
		if _, exists := release.Index[notFound]; exists {
			s.serveReleaseFile(w, r, release, notFound, http.StatusNotFound, preview)
			return
		}
	}
	s.serveDefaultNotFound(w, r, preview)
}

// serveDefaultNotFound renders a minimal HTML 404 page when a release ships no
// (usable) not_found page. A custom not_found pointing at index.html is treated
// as unusable: returning the home page with a 404 status is never correct, and
// would leak the shell of the site onto an error URL.
func (s *Server) serveDefaultNotFound(w http.ResponseWriter, r *http.Request, preview bool) {
	body := `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Not found</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>body{font-family:system-ui,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem;color:#1d1d1f;line-height:1.5}code{background:#f0f0f0;padding:.1rem .35rem;border-radius:4px}</style>
</head><body><h1>404 — page not found</h1><p>The page you requested does not exist.</p></body></html>`
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	if preview {
		header.Set("Cache-Control", "no-store")
		header.Set("X-Robots-Tag", "noindex, nofollow")
		header.Set("Referrer-Policy", "no-referrer")
	} else if r.Context().Value(dynamicNotFoundKey{}) != nil {
		header.Set("Cache-Control", "no-store")
	} else {
		header.Set("Cache-Control", "no-cache")
	}
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// writePreviewHTML keeps root-relative script and stylesheet references on the
// signed release. The absolute origin keeps the preview URL on the verified
// host even when the document specifies a different base URL.
func writePreviewHTML(w io.Writer, source io.Reader, prefix string, release *deploy.Release) {
	writer := bufio.NewWriter(w)
	defer writer.Flush()
	tokens := html.NewTokenizer(source)
	for {
		kind := tokens.Next()
		raw := tokens.Raw()
		if kind == html.ErrorToken {
			_, _ = writer.Write(raw)
			return
		}
		startTag := kind == html.StartTagToken || kind == html.SelfClosingTagToken
		script := len(raw) >= 7 && bytes.EqualFold(raw[1:7], []byte("script"))
		link := len(raw) >= 5 && bytes.EqualFold(raw[1:5], []byte("link"))
		if !startTag || (!script && !link) {
			if _, err := writer.Write(raw); err != nil {
				return
			}
			continue
		}
		output := string(raw)
		token := tokens.Token()
		if token.Data == "link" && !previewAssetLink(token.Attr) {
			if _, err := writer.WriteString(output); err != nil {
				return
			}
			continue
		}
		for i, attr := range token.Attr {
			if (token.Data != "script" || attr.Key != "src") && (token.Data != "link" || attr.Key != "href") {
				continue
			}
			asset, err := url.Parse(attr.Val)
			if err != nil || asset.IsAbs() || asset.Host != "" || !strings.HasPrefix(asset.Path, "/") {
				continue
			}
			if _, exists := release.Index[strings.TrimPrefix(asset.Path, "/")]; exists {
				token.Attr[i].Val = prefix + asset.String()
				output = token.String()
			}
		}
		if _, err := writer.WriteString(output); err != nil {
			return
		}
	}
}

func previewAssetLink(attributes []html.Attribute) bool {
	for _, attribute := range attributes {
		if attribute.Key != "rel" {
			continue
		}
		switch strings.ToLower(attribute.Val) {
		case "stylesheet", "modulepreload", "preload", "icon":
			return true
		}
	}
	return false
}

func (s *Server) serveReleaseFile(w http.ResponseWriter, r *http.Request, release *deploy.Release, rel string, status int, preview bool) {
	if !preview && s.deps.Analytics != nil && r.Method == http.MethodGet && status == http.StatusOK &&
		(strings.HasSuffix(rel, ".html") || rel == "") {
		s.deps.Analytics.RecordNavigation(release.SiteID, r.URL.Path, r.Referer())
	}
	destination, ok := siteSafeJoin(release.PublicDir, rel)
	// Derived SEO output overlays the original release without modifying it.
	if release.OverlayDir != "" && ((rel != "sitemap.xml" && rel != "robots.txt") || !seo.HasAuthoredDiscoveryFile(release.PublicDir, rel)) {
		if overlay, overlayOK := siteSafeJoin(release.OverlayDir, rel); overlayOK {
			if info, err := os.Stat(overlay); err == nil && info.Mode().IsRegular() {
				destination = overlay
			}
		}
	}
	if !ok {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	entry := release.Index[rel]
	file, err := os.Open(destination)
	if err != nil {
		s.deps.Logger.Error("release_file_missing", "deployment_id", release.DeploymentID,
			"path", rel, "error", err.Error())
		s.writeError(w, r, errUnavailable("release_unavailable"))
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}

	mediaType := entry.MIME
	if mediaType == "" {
		mediaType, _ = bundle.MIMEType(rel)
	}
	if bundle.IsTextMediaType(mediaType) {
		mediaType += "; charset=utf-8"
	}
	header := w.Header()
	header.Set("Content-Type", mediaType)
	header.Set("X-Content-Type-Options", "nosniff")
	if entry.SHA256 != "" && r.Context().Value(dynamicNotFoundKey{}) == nil {
		header.Set("ETag", `"sha256-`+entry.SHA256+`"`)
	}
	if preview {
		header.Set("Cache-Control", "no-store")
		header.Set("X-Robots-Tag", "noindex, nofollow")
		header.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(mediaType, "text/html") {
			header.Del("ETag")
			w.WriteHeader(status)
			if r.Method != http.MethodHead {
				origin := s.deps.Config.HostURL(hostInfoFrom(r.Context()).Host)
				writePreviewHTML(w, file, origin+previewPrefix(true, r), release)
			}
			return
		}
	} else if r.Context().Value(dynamicNotFoundKey{}) != nil {
		header.Set("Cache-Control", "no-store")
	} else {
		header.Set("Cache-Control", cacheControl(rel, mediaType))
	}

	if status == http.StatusOK {
		http.ServeContent(w, r, path.Base(rel), info.ModTime(), file)
		return
	}
	header.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, file)
	}
}

// parseSitePath validates a decoded URL path and returns its canonical form and
// whether it had a trailing slash.
func parseSitePath(raw string) (string, bool, bool) {
	if raw == "" || raw[0] != '/' {
		return "", false, false
	}
	if strings.ContainsAny(raw, "\x00\\") {
		return "", false, false
	}
	trailing := strings.HasSuffix(raw, "/") && raw != "/"
	segments := strings.Split(raw, "/")
	for index := 1; index < len(segments); index++ {
		segment := segments[index]
		if index == len(segments)-1 && segment == "" {
			continue
		}
		if segment == "" || segment == "." || segment == ".." || len(segment) > 255 {
			return "", false, false
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		cleaned = "/"
	}
	if !strings.HasPrefix(cleaned, "/") {
		return "", false, false
	}
	return cleaned, trailing, true
}

func siteSafeJoin(root, relative string) (string, bool) {
	if relative == "" || strings.Contains(relative, "\\") {
		return "", false
	}
	destination := filepath.Join(root, filepath.FromSlash(relative))
	checked, err := filepath.Rel(root, destination)
	if err != nil || checked == "." || strings.HasPrefix(checked, ".."+string(os.PathSeparator)) || checked == ".." {
		return "", false
	}
	return destination, true
}

func cacheControl(rel, mediaType string) string {
	if strings.HasPrefix(mediaType, "text/html") {
		return "no-cache"
	}
	if hashedAssetPattern.MatchString(path.Base(rel)) {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=3600"
}
