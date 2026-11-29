// Command render-worker executes ONE page render and exits.
//
// It is a deliberate companion to the Core binary, not a general-purpose
// program: the parent starts it per render, feeds a single JSON frame on stdin
// and reads a single JSON frame on stdout. The process holds no secrets, opens
// no socket and touches no database; everything the render needs arrives in the
// frame. Its whole purpose is that the parent can kill it (ADR-0033 §3).
package main

import (
	"encoding/json"
	"html/template"
	"io"
	"os"

	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/renderworker"
	"mcp-hosting/internal/platform/dynamic/routes"
)

func main() {
	os.Exit(run(os.Stdin, os.Stdout))
}

func run(stdin io.Reader, stdout io.Writer) int {
	limit := int64(renderworker.MaxRequestBytes)
	payload, err := io.ReadAll(io.LimitReader(stdin, limit+1))
	if err != nil || int64(len(payload)) > limit {
		return fail(stdout, "request_unreadable", "the request frame could not be read")
	}
	var req renderworker.Request
	if err := json.Unmarshal(payload, &req); err != nil {
		return fail(stdout, "request_invalid", "the request frame is not valid JSON")
	}
	sources := make([]render.Source, 0, len(req.Templates))
	for _, template := range req.Templates {
		sources = append(sources, render.Source{Path: template.Path, Body: template.Body})
	}
	params := make(map[string]string, len(req.Helpers.RouteParams))
	for name, value := range req.Helpers.RouteParams {
		params[name] = value
	}
	media := make(map[string]struct{}, len(req.Helpers.PublicMedia))
	for _, id := range req.Helpers.PublicMedia {
		media[id] = struct{}{}
	}
	routeList := make([]routes.Route, 0, len(req.Helpers.Routes))
	for _, ref := range req.Helpers.Routes {
		routeList = append(routeList, routes.Route{Name: ref.Name, Path: ref.Path})
	}
	helpers := &render.HelperContext{
		SiteLanguage:    req.Helpers.SiteLanguage,
		RouteName:       req.Helpers.RouteName,
		Routes:          routeList,
		PublicMedia:     media,
		PreviewPrefix:   req.Helpers.PreviewPrefix,
		PaginationParam: req.Helpers.PaginationParam,
		QueryValues:     req.Helpers.QueryValues,
		RouteParams:     params,
	}

	registry, err := render.Build(sources)
	if err != nil {
		return fail(stdout, "build_failed", err.Error())
	}
	html, err := registry.ExecuteWithFuncs(req.Page, decodeData(req.Data), template.FuncMap(helpers.FuncMap()))
	if err != nil {
		// The message is a validation or render error about the release itself;
		// it never contains site data or secrets, which the frame does not carry.
		return fail(stdout, "render_failed", err.Error())
	}
	return write(stdout, renderworker.Response{HTML: string(html)})
}

// decodeData turns the frame's JSON into the map a template iterates.
func decodeData(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return map[string]any{}
	}
	return data
}

func fail(stdout io.Writer, code, message string) int {
	_ = write(stdout, renderworker.Response{Code: code, Error: message})
	return 1
}

func write(stdout io.Writer, resp renderworker.Response) int {
	encoded, err := json.Marshal(resp)
	if err != nil {
		return 1
	}
	if _, err := stdout.Write(encoded); err != nil {
		return 1
	}
	return 0
}
