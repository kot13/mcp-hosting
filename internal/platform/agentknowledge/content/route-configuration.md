# Route configuration (`backend/routes.json`)

Strict JSON, schema `platform://schema/routes/v1`:

```json
{
  "schema_version": 1,
  "template_engine": "go-html-v1",
  "routes": [
    {
      "name": "product",
      "path": "/products/{slug}/",
      "template": "pages/product.html",
      "query_parameters": { "page": { "type": "integer", "min": 1, "default": 1 } },
      "queries": {
        "product": {
          "collection": "products",
          "mode": "one",
          "fields": ["id", "slug", "title", "price_minor"],
          "filter": { "slug": { "from": "route.slug" } },
          "required": true
        }
      },
      "sitemap": { "query": "product", "params": { "slug": "slug" } }
    }
  ]
}
```

## Rules

- `path`: absolute canonical path ending in `/`. A `{param}` occupies a whole segment.
  Literals and parameter values are `[A-Za-z0-9_-]{1,128}`. No wildcards, regex,
  optional segments or catch-all. At most 8 segments and 4 parameters.
- `name`: `[a-z][a-z0-9_]{0,63}`, unique. Aliases may not be `site`, `page`, `route`
  or `query`.
- `template`: `pages/*.html` relative to `templates/`.
- Two routes must never match the same path (literal vs parameter counts), and a
  route may not shadow `/_api`, `/_forms`, `/_media`, `/_analytics`, `/_platform`,
  `/sitemap.xml` or `/robots.txt`.
- Unknown fields, versions or template engines are rejected.

## Request handling

- Only `GET`/`HEAD`; other methods answer `405` with `Allow: GET, HEAD`.
- `/products/bike` redirects `301` to `/products/bike/` preserving the query string.
- Unknown or invalid query values answer `400`; unknown query keys are ignored.
