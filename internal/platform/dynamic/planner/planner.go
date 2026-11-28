// Package planner compiles a validated routes document into a match table and
// detects path overlaps between dynamic patterns and against reserved/static
// canonical URLs (FR-250, FR-251). It has no HTTP, database or template
// dependencies and never reads the filesystem; matching operates on already-
// normalized, exactly-once-decoded URL paths.
package planner

import (
	"fmt"
	"strings"

	"mcp-hosting/internal/platform/dynamic/routes"
	"mcp-hosting/internal/platform/model"
)

// ReservedRootSegments mirror the platform data/API roots that a dynamic route
// must never shadow. Matches bundle.ReservedSegments plus the SEO endpoints
// (/sitemap.xml, /robots.txt) that are served by the system router.
var ReservedRootSegments = map[string]struct{}{
	"_api": {}, "_forms": {}, "_media": {}, "_analytics": {}, "_platform": {},
	"sitemap.xml": {}, "robots.txt": {},
}

// CompiledRoute is one route prepared for matching.
type CompiledRoute struct {
	routes.Route
	segments []routes.Segment
	paramSet map[string]struct{}
}

// ParamCount returns the number of path parameters in the route.
func (c *CompiledRoute) ParamCount() int { return len(c.paramSet) }

// HasParam reports whether name is a path parameter of this route.
func (c *CompiledRoute) HasParam(name string) bool {
	_, ok := c.paramSet[name]
	return ok
}

// Literal reports whether the route has no path parameters.
func (c *CompiledRoute) Literal() bool { return len(c.paramSet) == 0 }

// Table is an immutable compiled route set for one release.
type Table struct {
	routes []CompiledRoute
	byName map[string]int
	byPath map[string]int // literal canonical path -> index (for literal routes)
}

// Compile builds a match table and returns any overlap/conflict validation
// issues. Static canonical paths and reserved roots are checked per-segment.
func Compile(doc routes.Doc, staticPaths []string) (*Table, []model.ValidationIssue) {
	var issues []model.ValidationIssue
	add := func(code, path, message string) {
		issues = append(issues, model.ValidationIssue{Code: code, Path: path, Message: message, Severity: "error"})
	}

	t := &Table{byName: map[string]int{}, byPath: map[string]int{}}
	t.routes = make([]CompiledRoute, 0, len(doc.Routes))

	// Static canonical URL set (lowercased segments) for conflict checks.
	staticSegs := make([][]string, 0, len(staticPaths))
	for _, p := range staticPaths {
		if segs, ok := canonicalSegments(p); ok {
			staticSegs = append(staticSegs, segs)
		}
	}

	for i, r := range doc.Routes {
		segments, ok := routes.SplitPath(r.Path)
		if !ok {
			add("invalid_dynamic_route", "routes["+fmt.Sprint(i)+"].path", "path "+r.Path+" is not canonical")
			continue
		}
		cr := CompiledRoute{Route: r, segments: segments, paramSet: map[string]struct{}{}}
		for _, s := range segments {
			if s.Param != "" {
				cr.paramSet[s.Param] = struct{}{}
			}
		}

		// Reserved root: a dynamic route whose first literal segment is a
		// platform root is rejected (FR-251).
		if len(segments) > 0 && segments[0].Literal != "" {
			if _, reserved := ReservedRootSegments[strings.ToLower(segments[0].Literal)]; reserved {
				add("route_conflict", "routes["+fmt.Sprint(i)+"].path", "path "+r.Path+" shadows a reserved platform route")
			}
		}

		// Overlap against static canonical URLs (literal vs literal or literal
		// vs parameter on the same segment count).
		for _, ss := range staticSegs {
			if segmentsOverlap(segments, ss) {
				add("route_conflict", "routes["+fmt.Sprint(i)+"].path", "path "+r.Path+" overlaps a static canonical URL")
				break
			}
		}

		// Overlap against earlier dynamic routes (per-segment, no implicit
		// ordering from JSON).
		for j := range t.routes {
			if segmentsOverlapSegs(segments, t.routes[j].segments) {
				add("route_conflict", "routes["+fmt.Sprint(i)+"].path",
					"path "+r.Path+" overlaps route "+t.routes[j].Name+" ("+t.routes[j].Path+")")
				break
			}
		}

		if _, dup := t.byName[r.Name]; dup {
			add("invalid_dynamic_route", "routes["+fmt.Sprint(i)+"].name", "duplicate route name "+r.Name)
		}
		t.byName[r.Name] = i
		if cr.Literal() {
			t.byPath[r.Path] = i
		}
		t.routes = append(t.routes, cr)
	}
	return t, issues
}

// Match attempts to resolve a normalized site path to a compiled route and
// bound path parameters. It returns (route, params, ok). The path must already
// be exactly-once decoded and normalized (canonical, with trailing slash);
// malformed percent-encoding and ambiguous normalization are handled by the
// caller before this point.
func (t *Table) Match(normalizedPath string) (*CompiledRoute, map[string]string, bool) {
	if t == nil {
		return nil, nil, false
	}
	segments, ok := canonicalSegments(normalizedPath)
	if !ok {
		return nil, nil, false
	}
	// Literal routes are preferred over parameterized matches at the same
	// segment count (FR-251: exact static/clean URL takes precedence, but a
	// literal dynamic route is equally exact and checked first for determinism).
	for i := range t.routes {
		cr := &t.routes[i]
		if !cr.Literal() {
			continue
		}
		if len(cr.segments) != len(segments) {
			continue
		}
		match := true
		for k := range segments {
			if !strings.EqualFold(cr.segments[k].Literal, segments[k]) {
				match = false
				break
			}
		}
		if match {
			return cr, map[string]string{}, true
		}
	}
	// Parameterized routes.
	for i := range t.routes {
		cr := &t.routes[i]
		if cr.Literal() {
			continue
		}
		if len(cr.segments) != len(segments) {
			continue
		}
		params := map[string]string{}
		okMatch := true
		for k := range segments {
			seg := cr.segments[k]
			switch {
			case seg.Param != "":
				if !routes.ValidSlugValue(segments[k]) {
					okMatch = false
				} else {
					params[seg.Param] = segments[k]
				}
			case !strings.EqualFold(seg.Literal, segments[k]):
				okMatch = false
			}
			if !okMatch {
				break
			}
		}
		if okMatch {
			return cr, params, true
		}
	}
	return nil, nil, false
}

// ByName returns a compiled route by name, or nil when absent.
func (t *Table) ByName(name string) *CompiledRoute {
	if t == nil {
		return nil
	}
	if i, ok := t.byName[name]; ok {
		return &t.routes[i]
	}
	return nil
}

// canonicalSegments splits a normalized path into lowercase segment strings.
// The root "/" yields an empty slice. Segments are expected to already be slug-
// conforming; this helper only rejects empty/dot segments and malformed forms.
func canonicalSegments(p string) ([]string, bool) {
	if p == "/" {
		return []string{}, true
	}
	if p == "" || p[0] != '/' {
		return nil, false
	}
	if !strings.HasSuffix(p, "/") {
		return nil, false
	}
	trimmed := strings.TrimPrefix(p, "/")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" {
		return []string{}, true
	}
	parts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
		// Segment values keep their case: slug values are [A-Za-z0-9_-] and are
		// compared with stored data, so folding them to lower case changed the
		// lookup key ("/products/Bike/" became slug "bike"). Literal matching is
		// case-insensitive at the comparison site instead.
		out = append(out, part)
	}
	return out, true
}

// segmentsOverlap reports whether two canonical segment sequences can match the
// same concrete path. Two literals overlap only when equal; a literal and a
// parameter at the same position always overlap; a parameter always overlaps a
// parameter. Different lengths never overlap.
func segmentsOverlap(a []routes.Segment, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		l := a[i].Literal
		if l == "" {
			// A parameter accepts any value, but it must still share every
			// literal position with the other route.
			continue
		}
		if !strings.EqualFold(l, b[i]) {
			return false
		}
	}
	return true
}

// segmentsOverlapSegs compares two compiled segment slices (both may contain
// parameters). Two routes overlap when some concrete path matches both, so
// every position where BOTH have a literal must agree. Returning true at the
// first parameter was wrong: /products/{slug}/ and /blog/{slug}/ were reported
// as conflicting although no path can match both.
func segmentsOverlapSegs(a, b []routes.Segment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Param != "" || b[i].Param != "" {
			continue
		}
		if !strings.EqualFold(a[i].Literal, b[i].Literal) {
			return false
		}
	}
	return true
}
