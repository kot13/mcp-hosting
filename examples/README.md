# Примеры Website Bundle v1

| Пример | Проверяет |
|---|---|
| `plain-html/` | минимальный статический сайт без сборки |
| `astro-static/` | исходники Astro и собранный `public/` (сборка выполняется локально, не на сервере) |
| `vite-static/` | SPA-подобная статика; SEO-аудит предупредит о JS-only shell |
| `catalog/` | коллекции, публичный Data API с allowlist и `where` |
| `contact-form/` | форма, honeypot, idempotency, уведомление владельцу |

Проверка без сервера:

```bash
scripts/examples.sh
```

Сборка выполняется разработчиком/CI (Astro/Vite), на хостинг загружается только
готовый `public/` внутри ZIP; серверная сборка не поддерживается.

## Dynamic catalog

[`dynamic-catalog/`](dynamic-catalog/) uses the `go-html-v1` profile for the
catalog, category and product pages. Publish it on an installation that reports
`core.dynamic_pages` as available. Preview pages that use its schema after the
schema has been applied.

After publication, create a category with a title and slug using the collection
tools. Create a product with a title, slug, integer `price_minor`,
`published: true`, and the category record ID in `category_id`. Read the product
and category pages and `/sitemap.xml`. Edits to public records appear without a
new deployment.
