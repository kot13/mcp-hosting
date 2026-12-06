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

// Serve processes one IPC frame. The executable installs OS isolation before
// calling Serve, so it never parses bundle input with Core's privileges.
func Serve(stdin io.Reader, stdout io.Writer) int {
	limit := int64(MaxRequestBytes)
	payload, err := io.ReadAll(io.LimitReader(stdin, limit+1))
	if err != nil || int64(len(payload)) > limit {
		return fail(stdout, "request_unreadable")
	}
	var req Request
	if err := json.Unmarshal(payload, &req); err != nil {
		return fail(stdout, "request_invalid")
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

	registry, err := render.Build(sources)
	if err != nil {
		return fail(stdout, "build_failed")
	}
	data, err := decodeData(req.Data)
	if err != nil {
		return fail(stdout, "context_invalid")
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
			return fail(stdout, "deadline_exceeded")
		}
		return fail(stdout, "render_failed")
	}
	return write(stdout, Response{HTML: string(html)})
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

func fail(stdout io.Writer, code string) int {
	return write(stdout, Response{Code: code})
}

func write(stdout io.Writer, resp Response) int {
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(resp); err != nil {
		return 1
	}
	return 0
}
