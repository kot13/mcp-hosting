# Queries and bindings

A query reads one collection with an explicit projection:

| Field | Meaning |
|---|---|
| `collection` | Existing collection name of this site. |
| `mode` | `one` (single record) or `many` (list). |
| `fields` | Non-empty projection, no `*`. Every field must be in `public_read.fields`. |
| `filter` | Equality only, combined with AND. Value is a scalar or a binding. |
| `required` | `one` only, default `true`. `false` yields `null` when absent. |
| `sort` | `many` only; must be public and `sortable`. |
| `limit` | `many` without pagination; default 20, max 100. |
| `pagination` | `many`; `{"type":"page","page_size":N,"parameter":"page"}`. |

## Bindings

```json
"filter": { "slug": { "from": "route.slug" } }
```

- `route.<param>` — path parameter.
- `query.<param>` — declared query parameter.
- `queries.<alias>.<field>` — a field of an earlier `one` query (a DAG; cycles are
  rejected). Only `one` results may be referenced.

Add `"optional": true` for `query.*` bindings when a missing value should skip the
filter. An absent required binding never widens a query: a required `one` becomes a
404 and an optional `one` becomes `null`.

## Pagination

`many` queries expose `.items` and `.pagination` with `page`, `page_size`,
`has_next` and `has_previous`. A page beyond the first that is empty answers 404.
