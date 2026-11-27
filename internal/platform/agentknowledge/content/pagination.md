# Pagination

Declare one integer parameter and use it from a `many` query:

```json
"query_parameters": { "page": { "type": "integer", "min": 1, "default": 1 } },
"queries": {
  "products": {
    "collection": "products", "mode": "many",
    "fields": ["id", "title", "price_minor"], "sort": "title",
    "pagination": { "type": "page", "page_size": 24, "parameter": "page" }
  }
}
```

Render navigation with `pageURL`:

```html
{{ if .products.pagination.has_previous }}<a href="{{ pageURL .products.pagination.page -1 }}">Back</a>{{ end }}
{{ if .products.pagination.has_next }}<a href="{{ pageURL .products.pagination.page 1 }}">Next</a>{{ end }}
```

## Rules

- One page parameter per route; several `many` queries may share it.
- `page` starts at 1; `offset = (page-1)*page_size`.
- `has_next` is computed with a bounded lookahead; there is no total count.
- An empty first page is `200` with empty `items`; an empty page above the first is
  `404`.
- The canonical URL keeps `page=N` only when `N > 1`.
- Offset pagination can shift between requests under concurrent writes; within one
  request the snapshot is stable.
