package routes

import (
	"fmt"
	"sort"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/schemacontract"
)

// CheckAgainstSchema validates a routes document against the effective site
// schema and current public access policy (FR-270). It returns structured
// issues; the first error means the release is incompatible and must not be
// activated (publish) or must fail closed (rollback).
//
// Every query is checked for: the collection exists; every projected field is
// public (public_read.fields); every filter key is public AND filterable; the
// sort field is public AND sortable; and a `one` query has a unique-equality
// lookup (a unique public field, or `id`).
func CheckAgainstSchema(doc Doc, schema *schemacontract.Schema) []model.ValidationIssue {
	var issues []model.ValidationIssue
	add := func(code, path, message string) {
		issues = append(issues, model.ValidationIssue{Code: code, Path: path, Message: message, Severity: "error"})
	}

	for i, route := range doc.Routes {
		prefix := fmt.Sprintf("routes[%d]", i)
		aliases := make([]string, 0, len(route.Queries))
		for alias := range route.Queries {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			q := route.Queries[alias]
			path := prefix + ".queries." + alias
			collection, ok := schema.Find(q.Collection)
			if !ok {
				add("query_not_public", path, "collection "+q.Collection+" does not exist in the effective schema")
				continue
			}
			read := collection.Access.PublicRead
			if read == nil || len(read.Fields) == 0 {
				add("query_not_public", path, "collection "+q.Collection+" is not publicly readable")
				continue
			}
			publicFields := toSet(read.Fields)
			filterable := toSet(read.Filterable)
			sortable := toSet(read.Sortable)

			for _, field := range q.Fields {
				if _, ok := publicFields[field]; !ok {
					add("query_not_public", path, "field "+field+" is not in public_read.fields")
				}
			}
			for field := range q.Filter {
				if _, ok := publicFields[field]; !ok {
					add("query_not_public", path, "filter field "+field+" is not public")
					continue
				}
				if _, ok := filterable[field]; !ok && field != "id" {
					add("query_not_public", path, "filter field "+field+" is not filterable")
				}
			}
			if q.Sort != "" {
				if _, ok := sortable[q.Sort]; !ok {
					add("query_not_public", path, "sort field "+q.Sort+" is not sortable")
				}
			}
			if q.Mode == "one" {
				if !hasUniqueLookup(q, collection) {
					add("invalid_query_binding", path,
						"one query requires an equality filter on a unique public field")
				}
			}
		}

		// Sitemap source must remain a required one query on a unique field.
		if route.Sitemap != nil && route.Sitemap.IsObject {
			src, ok := route.Queries[route.Sitemap.Query]
			if !ok || src.Mode != "one" || (src.Required != nil && !*src.Required) {
				add("invalid_sitemap_binding", prefix+".sitemap", "sitemap source is not a required one query")
			}
		}
	}
	return issues
}

// hasUniqueLookup reports whether a one query filters by a unique public field
// (or by id), which guarantees at most one record.
func hasUniqueLookup(q Query, collection *schemacontract.Collection) bool {
	for field := range q.Filter {
		if field == "id" {
			return true
		}
		if f, ok := collection.Fields[field]; ok && f.Unique {
			return true
		}
	}
	return false
}

func toSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, v := range values {
		set[v] = struct{}{}
	}
	return set
}
