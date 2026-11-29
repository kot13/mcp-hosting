# 010 — Dynamic Websites: декомпозиция на задачи

**Статус:** предлагается · **План:** [010-dynamic-pages-technical-plan.md](./010-dynamic-pages-technical-plan.md)

## Эпик A. Контракт и ADR

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-133 | ADR-0033 в `docs/adr/`: go-html-v1, rendering-as-configuration trust model, bounded execution, canonical URL/sitemap, downgrade policy | Документация решения; FR-243/244/267/282 | — |
| T-134 | Обновить нормативные документы (SPECIFICATION §6/10/12, `docs/COMPATIBILITY.md`, reference) в части декларативного SSR; сверить фактические FR/ADR идентификаторы | FR-243…282; sync | T-133 |

## Эпик B. Bundle и validation

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-135 | Расширить `schemas/website-bundle/manifest-v1.schema.json` полем `backend.routes`; обновить `bundle.Manifest`/`Backend` DTO + ParseManifest | FR-246 | T-134 |
| T-136 | Добавить `schemas/routes/v1.schema.json` + embedded-копию; строгие DTO `RoutesDoc`/`Route`/`QuerySpec`/`QueryParam`/`SitemapSpec`/`Binding` с DisallowUnknownFields | FR-249 | T-135 |
| T-137 | Safe materialization `templates/` (allowlist UTF-8 `.html` pages/partials, canonical paths, лимиты, запрет traversal/NUL/dup) + включение в checksum/retention/backup/export | FR-247 | T-135 |
| T-138 | Route planner: canonical path parse, matching, overlap/conflict/reserved/static detection, slug validation, versions; семантическая валидация query/params/sitemap | FR-250/251 | T-136 |
| T-139 | Юнит-тесты DTO/planner (table-driven negative): unknown fields, cycles, несовместимые типы, пересечения (literal vs param, reserved/static) | A010-05 | T-136, T-138 |

## Эпик C. Data resolver

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-140 | Извлечь/расширить общий Public Query Resolver поверх read service (`content`/`dataapi`/`sitedb`): projection, one/required lookup, ACL-aware filters/sort, pgination metadata | FR-253/254/255/257 | T-134 |
| T-141 | Bindings `route.*`/`query.*`/`queries.*` + DAG + topological sort + optional semantics + типовая сверка; validation reject cycles/missing/from-`many` | FR-256 | T-140 |
| T-142 | Ограниченный keyset sitemap-итератор (predicates/projection/policy, чанки, deadline/limit, предупреждение об индексах) | FR-258 | T-140 |
| T-143 | Интеграция: SQLite read snapshot, ACL revoke после commit, host isolation, отсутствие расширения выборки при absent optional binding | A010-06 | T-140, T-141 |

## Эпик D. Renderer

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-144 | Registry: компиляция pages/partials, глобальная уникальность define, escape analysis всего релиза на validate, immutable после активации | FR-260 | T-137 |
| T-145 | AST-allowlist (позитивный) + call graph + budget: запрет call/inline range/dynamic/recursion; unknown AST после go upgrade — reject | FR-261/267 | T-144 |
| T-146 | Helpers + builtins: money/number/date/upper/lower/truncate/default/mediaURL/assetURL/url/pageURL; golden tests; безопасный per-request clone до Execute | FR-262/263 | T-144 |
| T-147 | Contextual escaping: text/attr/URL/JS/CSS, JSON-LD сериализация; media visibility policy; adversarial XSS/JSON parse fixtures | FR-264/265; A010-08 | T-144, T-146 |
| T-148 | Bounded context/output, admission controls, registry cache (LRU/weighted, singleflight, refcount); no request/data/token cache | FR-266/268/269 | T-145 |
| T-149 | Стресс/adversarial: timeout, overload, большие строки/JSON, без частичных ответов/unbounded heap/goroutines; при worker — kill/recovery | A010-10 | T-148 |

## Эпик E. Serving

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-150 | Dynamic router в host/release resolution: matching, GET/HEAD, 405, canonical 301, типизация params до query, 404/400/429/503/500 | FR-250/251/252 | T-138, T-148 |
| T-151 | Preview-aware helpers (assetURL/url/pageURL), canonical production URL, no-store/noindex; pending schema → `preview_schema_not_applied` | FR-263/271 | T-146, T-150 |
| T-152 | Расширить validate/publish/rollback/restore: route/template checksums, schema/access re-check, CAS, атомарная смена registry, несовместимый rollback → conflict | FR-270/272/273 | T-138, T-144 |
| T-153 | E2E serving: mixed/root fixtures, catalog/product/category HTML без JS, CRUD→HTML/sitemap без деплоя, rollback/backup/restore | A010-01/02/03/12/15 | T-150, T-152 |

## Эпик F. SEO

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-154 | Dynamic sitemap: объединение static+dynamic, `/sitemap.xml` system endpoint, XML escape/dedup/ordering/verified base URL | FR-276/277 | T-142, T-150 |
| T-155 | Canonical/meta contract, no-store, интеграция с SEO post-processing 006 без уничтожения template meta | FR-274/275 | T-150 |
| T-156 | XML/ACL/freshness тесты; sitemap на update/rename, overflow → 503 (не partial 200); `lastmod` | A010-13 | T-154 |

## Эпик G. Capability и знания

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-157 | Capability `dynamic_pages` в `capabilities.Catalog` + limits из config; `get_capabilities`/`get_development_contract` | FR-279 | T-138 |
| T-158 | Темы 009 (`dynamic-pages`, `template-syntax`, `route-configuration`, `query-bindings`, `template-functions`, `pagination`, `dynamic-seo`) + ресурсы `platform://schema/routes/v1` + AGENTS.md managed block + drift/digest | FR-280 | T-157 |
| T-159 | Обновить README/reference/COMPATIBILITY/runbooks/CHANGELOG + полный reference-пример каталога в `examples/` | FR-282; docs | T-158 |

## Эпик H. Release gates

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-160 | Полный прогон: unit/integration/fuzz/race/fault injection/regression 001–009/bare-metal smoke; ci.sh зелёный | DoD §15 | T-139…T-159 |
| T-161 | Reference-нагрузка: 10 000 records/100 категорий, page_size=24, sitemap limit=20 000, mixed GET/HEAD+writes, warm/cold, 2+ tenants, атакующий tenant; p50/p95/p99/RPS/RSS/FD зафиксированы | A010-17 | T-149, T-154 |
| T-162 | Реальный coding agent + standard MCP client создают dynamic site на чистом workspace; fallback без Resources; сайт обслуживается без MCP/AI | A010-16 | T-157, T-158 |
| T-163 | Отчёт этапа 010: выполненные/невыполненные критерии A010; P2-ограничения явно помечены; capability `available` только после обязательных гейтов | DoD §15 | T-160…T-162 |