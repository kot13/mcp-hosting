# SEO for dynamic pages

SEO must work without JavaScript: produce title, meta description, Open Graph,
canonical and JSON-LD in the template itself.

```html
<title>{{ .product.title }} — {{ .site.title }}</title>
<link rel="canonical" href="{{ .page.canonical_url }}">
```

## Platform-provided facts

- `.site.title`, `.site.language` and `.page.canonical_url` come from verified site
  configuration. The canonical origin is the site origin, never an untrusted `Host`.
- For paginated pages the canonical URL includes `page=N` only when `N > 1`.
- Preview canonical points at the production URL and never contains a preview token.

## Sitemap

`/sitemap.xml` merges static pages with dynamic entries. A route opts in with
`sitemap: true` (literal routes only) or an object for parameterized routes:

```json
"sitemap": { "query": "product", "params": { "slug": "slug" } }
```

An explicit `features.sitemap: false` in the manifest disables dynamic merging.

The source must be a required `one` query on a unique field. Entries are generated
from live public data on every request; hidden records, invalid slugs and preview
URLs are never listed. If the sitemap would exceed the site limit the endpoint
answers `503` rather than a truncated document.
