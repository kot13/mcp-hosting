package routes

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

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
			for field, filter := range q.Filter {
				if _, ok := publicFields[field]; !ok {
					add("query_not_public", path, "filter field "+field+" is not public")
					continue
				}
				if _, ok := filterable[field]; !ok {
					add("query_not_public", path, "filter field "+field+" is not filterable")
					continue
				}
				target, exists := lookupField(collection, field)
				if !exists || !validFilterBinding(route, schema, target, filter) {
					add("invalid_query_binding", path+".filter."+field, "filter type or source projection is incompatible")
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

func lookupField(collection *schemacontract.Collection, name string) (schemacontract.Field, bool) {
	switch name {
	case "id":
		return schemacontract.Field{Type: schemacontract.TypeString, Unique: true}, true
	case "created_at", "updated_at":
		return schemacontract.Field{Type: schemacontract.TypeDatetime}, true
	default:
		field, ok := collection.Fields[name]
		return field, ok
	}
}

func validFilterBinding(route Route, schema *schemacontract.Schema, target schemacontract.Field, filter FilterValue) bool {
	if !filter.IsBinding {
		var source string
		switch value := filter.Literal.(type) {
		case string:
			source = schemacontract.TypeString
		case json.Number:
			source = schemacontract.TypeDecimal
			if _, err := value.Int64(); err == nil {
				source = schemacontract.TypeInteger
			}
		case bool:
			source = schemacontract.TypeBoolean
		default:
			return false
		}
		_, problem := schemacontract.ParseFilterValue(target, fmt.Sprint(filter.Literal))
		return compatibleFilterTypes(source, target.Type) && problem == nil
	}
	parts := strings.Split(filter.Binding.From, ".")
	if len(parts) < 2 {
		return false
	}
	switch parts[0] {
	case "route":
		return compatibleFilterTypes(schemacontract.TypeString, target.Type)
	case "query":
		param, ok := route.QueryParameters[parts[1]]
		return ok && compatibleFilterTypes(param.Type, target.Type)
	case "queries":
		if len(parts) != 3 {
			return false
		}
		query, ok := route.Queries[parts[1]]
		if !ok || query.Mode != "one" || !slices.Contains(query.Fields, parts[2]) {
			return false
		}
		collection, ok := schema.Find(query.Collection)
		if !ok {
			return false
		}
		field, ok := lookupField(collection, parts[2])
		return ok && compatibleFilterTypes(field.Type, target.Type)
	}
	return false
}

func compatibleFilterTypes(source, target string) bool {
	if source == target {
		return source != schemacontract.TypeJSON
	}
	switch target {
	case schemacontract.TypeString, schemacontract.TypeText:
		return source == schemacontract.TypeString || source == schemacontract.TypeText || source == schemacontract.TypeRelation
	case schemacontract.TypeDecimal:
		return source == schemacontract.TypeInteger || source == schemacontract.TypeString
	case schemacontract.TypeRelation, schemacontract.TypeDatetime, schemacontract.TypeFile:
		return source == schemacontract.TypeString
	default:
		return false
	}
}

// hasUniqueLookup reports whether a one query filters by a unique public field
// (or by id), which guarantees at most one record.
func hasUniqueLookup(q Query, collection *schemacontract.Collection) bool {
	for field, filter := range q.Filter {
		if filter.IsBinding && filter.Binding.Optional {
			continue
		}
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
