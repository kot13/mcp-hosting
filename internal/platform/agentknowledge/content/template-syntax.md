# Template syntax (`go-html-v1`)

Templates use Go `html/template` with a restricted profile. Context variables:

| Key | Value |
|---|---|
| `.site` | `title`, `language`, `base_url` from verified site config. |
| `.page` | `route_name`, `canonical_url`, `path`, `preview`. |
| `.route` | Validated path parameters. |
| `.query` | Declared query parameters (or `null`). |
| `.<alias>` | The public record of a `one` query, or `null`. |
| `.<alias>.items` | Records of a `many` query. |
| `.<alias>.pagination` | Pagination metadata of a `many` query. |

## Allowed

Literal HTML, comments, `{{ }}` actions, variables, `if/else`, `with/else`,
`range/else`, `:=`, `define`, and `{{ template "name" . }}` with a literal name.

## Rejected at validation

- `call`, `printf`, `print`, `printn`, `html`, `js`, `urlquery`, method chaining.
- Assignment (`=`), `break`, `continue`, `block`/override, dynamic template names.
- Nested `range` (including through a partial), integer `range`, recursion.
- Any `range` over something other than `.alias.items`.

## Escaping

Output is context-escaped automatically. Record values are never rendered as raw
HTML: `text` fields render as text even if they contain markup. Do not use any raw
escape helper; none is exposed. JSON-LD must be built with literal keys and value
placeholders, for example `{"@type":"Product","name":{{ .product.title }}}`.
