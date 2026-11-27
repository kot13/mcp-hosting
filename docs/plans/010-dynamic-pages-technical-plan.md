# 010 — Dynamic Websites: технический план реализации

**Статус:** предлагается · **Дата:** 2026-11-27 · **Документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md), [spec.md](../../specs/010-dynamic-pages/spec.md), [ADR-0032](../adr/0032-dynamic-pages-declarative-ssr.md), [ADR-0010](../adr/0010-releases-and-atomic-publish.md), [ADR-0019](../adr/0019-public-data-access.md), [ADR-0021](../adr/0021-bundle-versus-effective-schema.md), [ADR-0028](../adr/0028-seo-processing.md)

Этап добавляет collection-driven декларативный SSR: динамические маршруты (URL + запросы к коллекциям + `html/template`), общий Public Query Resolver поверх существующего Data Engine, динамический sitemap и capability `dynamic_pages`. Задачи — [010-dynamic-pages-tasks.md](./010-dynamic-pages-tasks.md).

## 1. Границы

**Входит:** расширение `manifest-v1` полем `backend.routes`; схема `schemas/routes/v1.schema.json`; строгие DTO route/query/sitemap; безопасная материализация `templates/`; route planner + overlap/conflict/slug validation; общий Public Query Resolver (projection, one/required lookup, DAG bindings, page metadata, keyset sitemap-итератор); registry + рендер `go-html-v1` с AST-allowlist и bounded execution; подключение dynamic router в host/release resolution (statuses/HEAD/canonical/405/preview-aware helpers); расширение publish/rollback/restore validation; dynamic sitemap; runtime capability + limits; темы базы знаний 009; release gates.

**Не входит:** произвольный server-side код/рантаймы, Data Engine v2 (FTS5/range/facets/aggregations/JOIN/many-to-many/public write), что-либо кроме `go-html-v1`, HTML/page cache или ISR, sitemap sharding, auto-redirect при смене slug, preview отдельной staging БД, multi-node HA, e-commerce/checkout.

## 2. Модель данных и конфигурации (new deep modules)

### 2.1. Схема маршрутов (`schemas/routes/v1.schema.json`)

Два новых deep-модуля под `internal/platform/dynamic/`:

```
internal/platform/dynamic/
  routes/
    routes.go          — строгие DTO: RoutesDoc, Route, QuerySpec, QueryParam, SitemapSpec, Binding
    validate.go        — strict decode (DisallowUnknownFields) + семантическая валидация
    dto_test.go
  planner/
    planner.go         — canonical path parse, matching, overlap detection, DAG/toposort
    planner_test.go
  resolver/
    resolver.go        — Public Query Resolver над read service dataapi/content
    iterate.go         — keyset sitemap iterator
    resolver_test.go
  registry/
    registry.go        — компиляция templates → immutable profile registry (кэш)
    allowlist.go       — AST allowlist + call graph + budget
    registry_test.go
  render/
    render.go          — bounded context/output, helpers, execution
    funcs.go           — money/number/date/upper/lower/truncate/default/mediaURL/assetURL/url/pageURL
    render_test.go     — golden tests
```

Расширяется `bundle.Manifest`/`Backend` (поля `Routes`), `deploy.Release` (поля `TemplatesDir`, `RoutesDoc *routes.Doc`), `deploy` lifecycle/publish — materialize `templates/` + компилированный registry в immutable release.

### 2.2. Строгие DTO и контракт

- `routes.json` — strict JSON object: `schema_version: 1`, `template_engine: "go-html-v1"`, `routes[]`. У маршрута обязательны `name`, `path`, `template`; optional `queries` (object по alias, default `{}`), `query_parameters` (object, default `{}`), `sitemap` (default `false`). Неизвестные поля/верcии/aliases/expressions/capability → validation error (FR-249).
- `name`/alias: `[a-z][a-z0-9_]{0,63}`, уникальны в scope; alias не совпадает с зарезервированными `site`/`page`/`route`/`query`. `template` — путь относительно `templates/`, только `pages/*.html`.
- Query v1 (FR-254 таблица): `collection`, `mode` (`one`/`many`), `fields` (обязательная непустая projection, без `*`), optional `filter` (field → literal scalar или `{"from":...}`), `required` (только `one`, default true), `sort` (только `many`), `limit` (только `many` без pagination, default 20/max 100), `pagination` (`type:"page"`, `page_size`, `parameter`; взаимоисключающее с `limit`).
- Binding: `route.<param>`, `query.<param>` (объявленный route param), `queries.<alias>.<field>`. Типы сверяются при validation; DAG + topological sort; отсутствующая ссылка/цикл/несовместимые типы/зависимость от `many` → reject. `optional: true` только для `query.*`, никогда для unique lookup в `one` (FR-256).

## 3. Data: Public Query Resolver (FR-253–258)

### 3.1. Единый read service

`internal/platform/content/service.go` уже инкапсулирует Acquire/ListRecords/GetRecord и policy; `internal/platform/dataapi` уже имеет ACL-aware `List`/`Get` (projection + publicFiles + where). Resolver строится **поверх** этого, а не дублированием:

- Извлечь общий read path в `internal/platform/dynamic/resolver` (или тонкий фасад над `dataapi`/`sitedb`), чтобы `/_api` list/get, SSR lookup и sitemap iterator делили валидатор, planner, parameterized SQL, access predicate, projection и public media policy.
- Resolver принимает доверенный `SiteContext` (site ID из release, **не** из URL/шаблона), snapshot schema revision + public policy, deadline/budget. Никаких SQL identifiers/table names/прав из шаблона.
- Все queries страницы — последовательно в согласованной read transaction, закрытой до render; долгие — отмена по deadline.

### 3.2. Query semantics

- `one` + required → 404 при отсутствии; optional → `null`. `many` → `{items, pagination:{page,page_size,has_next,has_previous}}` (пустой `items` при отсутствии, не `null`).
- `has_next` — lookahead +1 без выдачи extra row; без COUNT/total_pages. Несуществующая пустая страница `page>1` → 404; некорректный page → 400.
- Projection — subset `public_read.fields`; filter keys — публичные и `filterable`; sort — публичный и `sortable`; стабильный ID tie-breaker не раскрывает непубличные ID. Политика — фактическая текущая, не из старого релиза.

### 3.3. Sitemap iterator

Ограниченный keyset/stable-ID итератор: те же predicates/literal filters/projection/policy, что и SSR; чанки, общий deadline+limit; нет произвольного SQL API; не материализует всю коллекцию. Предупреждение о неиндексированных filter/sort на крупных коллекциях (используя существующие schema/index операции, без авто-создания индексов).

## 4. Renderer: registry + allowlist + bounded execution (FR-259–267)

### 4.1. Registry

- Строки из `templates/pages/*.html` и `templates/partials/*.html` после safe archive validation. Page name = canonical `pages/...html`; partial = только top-level `{{ define "name" }}...{{ end }}` + whitespace/comments. Имена definitions глобально уникальны, не пересекаются с page names; запрет duplicate/override.
- `{{ template "name" . }}` — literal name, без dynamic include. Парсинг + validation **всего** registry на validate; каждая page — контекстная проверка escape analysis `html/template` (включая execution на synthetic context при необходимости). Parsed/validated registry immutable после активации.

### 4.2. AST allowlist и call graph

Позитивный allowlist по AST (не denylist строк), как в ADR-0032 §3: literals/actions/pipelines/dot/variables, `if/else`, `with/else`, `range/else` только по `.alias.items`, `:=`, `define`, literal `template`. Запрет `call`, dynamic invocation, `=`, произвольных range-generator, integer range, рекурсии/циклов, `block`, dynamic names, `break/continue`, вложенных range (в т.ч. транзитивно через partial). Ограничения pipeline length/AST size/depth/invocation graph; unknown AST-узлы после обновления Go — reject.

Bounded execution: acyclic call graph + консервативный upper bound; bounded output writer с проверкой deadline; стоимость функций до allocation.

### 4.3. Helpers и builtins

Builtins: `and`/`or`/`not`/`eq`/`ne`/`lt`/`le`/`gt`/`ge`/`len`/`index` (literal key). Запрет `printf`/`print`/`println`, escape-bypass helpers, Sprig. Функции профиля по FR-262 таблице: `money`, `number`, `date` (allowlist `date`/`datetime`/`iso`), `upper`/`lower`, `truncate` (n ≤ 4096), `default`, `mediaURL`, `assetURL`, `url`, `pageURL`. Ничего не принимает/не возвращает trusted types, не делает network/I/O/sql/random/time-now; golden tests для `money`/`number`/`date`.

Per-request helpers — через clone прототипа до первого Execute; не кешировать request closures/data/preview credentials; не менять FuncMap закешированного шаблона.

### 4.4. Кэш и admission (FR-268–269)

- Кэш компилированных registries по `(site_id, release_id, template_engine_version, content_digest)`; route plans + effective schema/access revision. LRU/weighted bounded + singleflight cold load + refcount in-flight snapshot.
- Глобальный и per-site лимит параллелизма (bounded admission queue), чтобы не было unbounded goroutines/DB waits. 429 (Retry-After) при per-site overload, 503 глобальный/deadline/temporary DB, 500 при нарушении render contract (без частичного 200).

## 5. Serving (FR-250–252, FR-270–274)

### 5.1. Dynamic router в host/release resolution

В `internal/httpapi/serving.go` после статического serving и перед 404: dynamic route matching по нормализованному/ровно-однажды декодированному пути. GET/HEAD → тот же status/headers без тела на HEAD; другие methods → 405 `Allow: GET, HEAD`. Отсутствие записи после matching → 404 (без fallback на другой route/static). Типизация path params до query; некорректный slug → 404, malformed percent → 400. 301 canonical redirect для dynamic path без `/` с сохранением query string.

### 5.2. Response contract

`Content-Type: text/html; charset=utf-8`, существующие security headers, `Cache-Control: no-store`. HTML в bounded buffer до headers/body. Статусы: 404 (обязательная отсутствующая/скрытая), 400 (невалидный declared query), 405 (method), 429/503/500 по FR-269. Static routes не меняются. Preview-helpers префиксуют preview; canonical — production URL, без preview token.

### 5.3. Publish/preview/rollback

- `validate_deployment` расширяется: strict schema + manifest/paths + route conflicts + query typing/ACL + dependency DAG + template AST/escape + budget + sitemap bindings (FR-270). Validation codes: `invalid_dynamic_route`, `route_conflict`, `invalid_query_binding`, `query_not_public`, `invalid_template`, `template_budget_exceeded`, `invalid_sitemap_binding`; отчёт под существующим `validation_failed`.
- Publish: per-site lock, перепроверка schema/access revision + checksums + limits; CAS `expected_active_deployment_id`; materialization включает templates/routes; атомарная смена registry. Неудачный publish не меняет active release.
- Preview: registry конкретного ready deployment по scoped signed preview, актуальные публичные данные, `preview_schema_not_applied` при не применённой additive-схеме; `no-store`/`noindex`/`no-referrer`; нет production analytics/sitemap/form writes.
- Rollback: перепроверка старых routes против текущей схемы/ACL/profile; несовместимый → `conflict`. Права не восстанавливаются автоматически; runtime fail-closed немедленно.

## 6. SEO и sitemap (FR-275–277)

- SEO-контекст из site config (title/language/base_url), не выдумывать бизнес-данные; canonical для paginated `page>1`, опускать для `page=1`; preview canonical — production URL. Существующая SEO post-processing 006 — только совместимая форма, не уничтожает template meta, не дублирует canonical, не модифицирует templates.
- `/sitemap.xml` — системный endpoint, объединяет static + dynamic entries активного релиза. `sitemap: true` только для literal route; parameterized route — явный object `{"query","params"}` (§4). Iterator — те же predicates. Вывод: dedup normalized URL, stable ordering, XML escaping, verified base URL; `lastmod` — только достоверное время. Превышение лимита — 503 `sitemap_limit_exceeded`, не частичный 200.

## 7. Capability и база знаний (FR-279–280)

- Capability `dynamic_pages` в runtime catalog (`capabilities.Catalog`): `supported`, `template_engine`, `routes_schema_version`, `route_parameters`, `query_dependencies`, `pagination`, `dynamic_sitemap`, `server_side_code: false`; лимиты из config.
- Темы 009: `dynamic-pages`, `template-syntax`, `route-configuration`, `query-bindings`, `template-functions`, `pagination`, `dynamic-seo`; ресурсы `platform://schema/routes/v1`, обновление `AGENTS.md` managed block, compatibility/digest тесты, пример полного каталога в `examples/`.

## 8. Лимиты (FR-266) и конфигурация

Операторские defaults (config precedence, validate при старте): `DYNAMIC_MAX_ROUTES=100`, `DYNAMIC_MAX_TEMPLATES=200`, `DYNAMIC_MAX_TEMPLATE_BYTES=256K`, `DYNAMIC_MAX_TEMPLATE_TOTAL_BYTES=4M`, `DYNAMIC_MAX_QUERIES=5`, `DYNAMIC_MAX_ROWS=500`, `DYNAMIC_MAX_CONTEXT_BYTES=2M`, `DYNAMIC_MAX_HTML_BYTES=2M`, `DYNAMIC_MAX_AST_NODES=20000`, `DYNAMIC_MAX_AST_DEPTH=32`, `DYNAMIC_MAX_TEMPLATE_DEPTH=8`, `DYNAMIC_MAX_RENDER_STEPS=100000`, `DYNAMIC_MAX_QUERY_BYTES=8K`, `DYNAMIC_MAX_QUERY_PARAMS=32`, `DYNAMIC_REQUEST_TIMEOUT=2s`, `DYNAMIC_MAX_CONCURRENT_PER_SITE=4`, `DYNAMIC_MAX_CONCURRENT_GLOBAL=32`, `DYNAMIC_TEMPLATE_CACHE_MAX_ENTRIES=64`, `DYNAMIC_TEMPLATE_CACHE_MAX_BYTES=128M`, `DYNAMIC_SITEMAP_MAX_URLS=10000` (max 50000), `DYNAMIC_SITEMAP_MAX_BYTES=10M` (max 50M). Существующие более строгие лимиты Data/HTTP/ZIP приоритетны.

## 9. Порядок работ (эпики соответствуют tasks)

1. **A. Контракт/ADR** — ADR-0032, carriage return normative docs (SPECIFICATION §6/12, compatibility), идентификаторы FR/ADR сверены.
2. **B. Bundle/validation** — `manifest-v1.schema.json` + `schemas/routes/v1.schema.json`, DTO, safe materialization `templates/`, route planner, overlap/paths/versions.
3. **C. Data** — общий resolver (section 3), существующие тесты зелёные.
4. **D. Renderer** — registry/allowlist/escaping/helpers/bounded/cache/admission; isolation доказана до capability.
5. **E. Serving** — dynamic router, statuses/HEAD/canonical, preview helpers, publish/rollback/restore validation.
6. **F. SEO** — dynamic sitemap, canonical/meta, no-store, XML/ACL/freshness tests.
7. **G. Knowledge** — capability/limits/schemas/topics/instructions, reference example, docs/CHANGELOG.
8. **H. Release gates** — unit/integration/fuzz/race/fault injection/real agent E2E/bare-metal smoke/нагрузочный, отчёт этапа 010; capability available только после критериев.

## 10. Definition of Done

— `go test ./...`, `scripts/ci.sh`, 001–009 regression, `scripts/smoke-bare-metal.sh` зелёные; A010 в `tests/`; один template profile, routes schema, manifest extension, stable validation codes, ADR; нет обязательных сторонних runtime/deps; сквозной сценарий (create site → collections → upsert → zip → validate → preview → publish → GET → update → GET без деплоя → sitemap → rollback → backup/restore); negative/security/adversarial тесты; нагрузочный reference test с методикой; реальный coding agent создал dynamic site на чистом workspace; docs/README/AGENTS/CHANGELOG/example обновлены; P2-несделанное явно помечено.