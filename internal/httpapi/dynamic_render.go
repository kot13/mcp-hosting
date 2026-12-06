package httpapi

import (
	"context"
	"encoding/json"
	"errors"

	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/renderworker"
	"mcp-hosting/internal/platform/dynamic/routes"
)

// renderPage renders one page. When a render worker pool is configured the page
// is rendered by a supervised child process, which the pool kills when the
// deadline expires: html/template cannot be interrupted in-process, so a
// template that computes without emitting output would otherwise run to
// completion (ADR-0033 §3, A010-10).
//
// Without a pool the render stays in-process, bounded by the writer, and the
// capability must not be advertised as available.
func (s *Server) renderDynamicHTML(ctx context.Context, site *dynamicSite, page string, data map[string]any, helper *render.HelperContext) ([]byte, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if len(encoded) > s.dynamicLimits().MaxContextBytes {
		return nil, render.ErrBudgetExceeded
	}
	if s.renderPool == nil {
		if s.deps.AllowInProcessRenderForTests {
			return site.registry.ExecuteWithFuncsContext(ctx, page, data, helper.FuncMap())
		}
		return nil, errDynamicUnavailable
	}
	timeout := s.dynamicLimits().RequestTimeout
	request := renderworker.Request{
		Templates:  make([]renderworker.Template, 0, len(site.sources)),
		Page:       page,
		Data:       encoded,
		DeadlineMS: timeout.Milliseconds(),
		Helpers: renderworker.Helpers{
			SiteLanguage:    helper.SiteLanguage,
			RouteName:       helper.RouteName,
			Routes:          routeRefs(helper.Routes),
			PublicMedia:     setKeys(helper.PublicMedia),
			StaticAssets:    setKeys(helper.StaticAssets),
			PreviewPrefix:   helper.PreviewPrefix,
			PaginationParam: helper.PaginationParam,
			PaginationMax:   helper.PaginationMax,
			QueryValues:     helper.QueryValues,
			RouteParams:     helper.RouteParams,
		},
	}
	for _, source := range site.sources {
		request.Templates = append(request.Templates, renderworker.Template{Path: source.Path, Body: source.Body})
	}
	html, err := s.renderPool.Render(ctx, request)
	if err != nil {
		if errors.Is(err, renderworker.ErrTimeout) {
			return nil, render.ErrDeadlineExceeded
		}
		return nil, err
	}
	return html, nil
}

// routeRefs reduces the route registry to what url() needs in the child.
func routeRefs(entries []routes.Route) []renderworker.RouteRef {
	out := make([]renderworker.RouteRef, 0, len(entries))
	for _, entry := range entries {
		out = append(out, renderworker.RouteRef{Name: entry.Name, Path: entry.Path})
	}
	return out
}

// setKeys encodes an allowlist for the worker.
func setKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}
