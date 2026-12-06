package renderworker

import (
	"bytes"
	"context"
	"encoding/json"
	"html/template"
	"io"
	"time"

	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/routes"
)

// Serve owns the compiled template prototype for one release. Each frame
// gets a fresh context and clone. The executable isolates itself before Serve.
func Serve(stdin io.Reader, stdout io.Writer) int {
	var registry *render.Registry
	for {
		var req Request
		if err := readFrame(stdin, &req, MaxRequestBytes); err != nil {
			if err == io.EOF {
				return 0
			}
			return 1
		}
		if registry == nil {
			sources := make([]render.Source, 0, len(req.Templates))
			for _, template := range req.Templates {
				sources = append(sources, render.Source{Path: template.Path, Body: template.Body})
			}
			compiled, err := render.Build(sources)
			if err != nil {
				_ = writeFrame(stdout, Response{Code: "build_failed"}, maxResponseBytes)
				return 0
			}
			registry = compiled
		} else if len(req.Templates) != 0 {
			return 1
		}

		response := renderRequest(registry, req)
		// Recycle ahead of the hard lifetime CPU limit. The parent still
		// applies a separate hard wall deadline for each request.
		response.Retire = workerCPUTime() >= 1500*time.Millisecond
		if err := writeFrame(stdout, response, maxResponseBytes); err != nil {
			return 1
		}
		if response.Retire || response.Code == "deadline_exceeded" {
			return 0
		}
	}
}

func renderRequest(registry *render.Registry, req Request) Response {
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
	assets := make(map[string]struct{}, len(req.Helpers.StaticAssets))
	for _, path := range req.Helpers.StaticAssets {
		assets[path] = struct{}{}
	}
	helpers := &render.HelperContext{
		StaticAssets:    assets,
		SiteLanguage:    req.Helpers.SiteLanguage,
		RouteName:       req.Helpers.RouteName,
		Routes:          routeList,
		PublicMedia:     media,
		PreviewPrefix:   req.Helpers.PreviewPrefix,
		PaginationParam: req.Helpers.PaginationParam,
		PaginationMax:   req.Helpers.PaginationMax,
		QueryValues:     req.Helpers.QueryValues,
		RouteParams:     params,
	}

	data, err := decodeData(req.Data)
	if err != nil {
		return Response{Code: "context_invalid"}
	}
	ctx := context.Background()
	if req.DeadlineMS > 0 && req.DeadlineMS <= int64(time.Minute/time.Millisecond) {
		bounded, cancel := context.WithTimeout(ctx, time.Duration(req.DeadlineMS)*time.Millisecond)
		defer cancel()
		ctx = bounded
	}
	html, err := registry.ExecuteWithFuncsContext(ctx, req.Page, data, template.FuncMap(helpers.FuncMap()))
	if err != nil {
		if ctx.Err() != nil {
			return Response{Code: "deadline_exceeded"}
		}
		return Response{Code: "render_failed"}
	}
	return Response{HTML: string(html)}
}

func decodeData(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var data map[string]any
	if err := decoder.Decode(&data); err != nil {
		return nil, err
	}
	restoreNumbers(data)
	return data, nil
}

func restoreNumbers(value any) any {
	switch value := value.(type) {
	case json.Number:
		if integer, err := value.Int64(); err == nil {
			return integer
		}
	case map[string]any:
		for key, item := range value {
			value[key] = restoreNumbers(item)
		}
	case []any:
		for i, item := range value {
			value[i] = restoreNumbers(item)
		}
	}
	return value
}
