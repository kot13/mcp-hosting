# 010 — Dynamic pages: отчёт этапа

**Дата:** 2026-11-27 · **Статус:** реализовано; часть release-гейтов не закрыта (см. §6).

> ⛔ **Заблокировано ревью (2026-11-28).** Ревью ветки против `main` дало 15
> замечаний (9 P1, 6 P2); все воспроизведены на объединённом дереве.
> Слияние в `main` заблокировано, capability `core.dynamic_pages` понижена до
> `planned`, агенты получают `capability_unavailable` на bundle с
> `backend.routes`. Статус «реализовано» ниже описывает объём работ этапа, а не
> готовность к выпуску. Перечень и трекинг — в описании PR ветки.

Спецификация: [specs/010-dynamic-pages/spec.md](../../specs/010-dynamic-pages/spec.md) · Решение: [ADR-0033](../adr/0033-dynamic-pages-declarative-ssr.md) · План: [010-dynamic-pages-technical-plan.md](../plans/010-dynamic-pages-technical-plan.md) · Задачи: [010-dynamic-pages-tasks.md](../plans/010-dynamic-pages-tasks.md).

## 1. Что реализовано

| Область | Модуль | Ключевое |
|---|---|---|
| Контракт | `schemas/routes/v1.schema.json`, `bundle.Manifest.Backend.Routes` | строгий allowlist, optional-поле; bundle без routes не меняется |
| Маршруты | `internal/platform/dynamic/routes` | DTO + семантическая валидация, `CheckAgainstSchema` |
| Планировщик | `internal/platform/dynamic/planner` | matching, пересечения, reserved/static-конфликты |
| Данные | `internal/platform/dynamic/resolver`, `dataapi.ListKeyset`, `sitedb.ListQuery.AfterID` | `one`/`many`, DAG-bindings, пагинация без COUNT, keyset-итератор |
| Рендер | `internal/platform/dynamic/render` | registry, позитивный AST-allowlist, bound execution, helpers |
| Доставка | `internal/httpapi/dynamic.go`, `sitemap.go` | router, статусы, canonical 301, типизация query, `/sitemap.xml` |
| Публикация | `deploy.Service` + `DynamicChecker` | перепроверка routes против схемы/ACL, `dynamic_incompatible` |
| Контракт для агента | `capabilities`, `mcpapi`, `agentknowledge` | `core.dynamic_pages`, блок `dynamic_pages`, 7 тем, resource `platform://schema/routes/v1` |

## 2. Проверки

- `go test ./...` — все пакеты зелёные (22 пакета + `tests/` 001–009 регрессия).
- `go vet ./...`, `gofmt -l` — чисто.
- `go test -race` по всем `dynamic/*` и `internal/httpapi` — чисто.

### Fuzz (без падений)

| Target | Executions |
|---|---:|
| `FuzzParseRoutes` + schema check | 338 873 |
| `FuzzSplitPath` | 825 103 |
| `FuzzValidSlugValue` (с независимым оракулом) | 908 579 |
| `FuzzBuild` (parse + AST allowlist) | 380 011 |
| `FuzzHelperFormatting` | 397 651 |

### Stress / adversarial

- 32 горутины × 50 рендеров против одного регистра — без контаминации.
- 20 000 строк × 200 байт — отклонено бюджетом выхода.
- Глубина AST > лимита — отклонено на validate.
- 7 XSS-payload'ов в text/attribute/URL/JSON-LD — данные не становятся кодом.
- 500 законных строк (`DYNAMIC_MAX_ROWS`) — рендерятся полностью.

## 3. Дефекты, найденные собственными гейтами

Нагрузочный прогон и валидация выявили три реальных дефекта, все исправлены:

1. **`VerifyRelease` требовал `index.html`** у динамического релиза с `/`-маршрутом. Исправлено: `bundle.VerifyDynamicRelease` с учётом root-маршрута (FR-248).
2. **Валидация routes шла против *текущей* схемы**, а не против схемы, которая станет действующей после publish, — динамический bundle с новыми коллекциями отвергался. Исправлено: `CheckRoutes(..., desiredSchema)`, проверка против bundle-схемы (FR-270).
3. **`many` с `limit` на границе (100) запрашивал 101 строку** и получал `invalid pagination` → 503 на всей странице. Исправлено: lookahead не превышает `DATA_MAX_LIMIT`, `has_next` берётся из `HasMore`. Добавлен регрессионный тест `TestManyAtBackendLimit`.

## 4. Нагрузочный harness (A010-17)

`tests/load_dynamic_test.go` (`-tags load`), по образцу 007:

```
LOAD_DYN_PRODUCTS=10000 LOAD_DYN_CATEGORIES=100 LOAD_DYN_CONCURRENCY=16 \
LOAD_DYN_SECONDS=10 go test -tags load ./tests -run TestLoadDynamicPages -v
```

Профиль: 10 000 товаров / 100 категорий, `page_size=24`, 3 тенанта (2 здоровых, 1 атакующий) + писатель, смесь catalog/product/category/home, 25 % HEAD, атакующие запросы (overflow page, не-slug, повтор ключа, NUL, длинный сегмент, отрицательный page).

### Измеренный smoke-прогон (не reference)

Локально, macOS arm64, 8 vCPU, Go 1.26.11, 300 товаров / 10 категорий, concurrency 8, 3 s:

| RPS | p50 | p95 | p99 | 5xx | 4xx | 200 |
|---|---:|---:|---:|---:|---:|---:|
| 4 759 | 1.17 ms | 3.74 ms | 5.06 ms | **0** | 6 661 | 9 885 |

Сырые данные: `LOAD_REPORT=path.json`. Все 4xx — ожидаемые ответы атакующего (не-slug 404, некорректный query 400).

**Reference-прогон 10 000/100 не выполнен** (см. §6): требует задокументированной Linux-VM.

## 5. Сценарий A010-17 (функциональная часть)

Пройден в нагрузочном тесте: create site → collections → upsert 10 000 записей → zip → validate → publish → GET catalog/product/category → обновление под нагрузкой.

`/sitemap.xml` в этом нагрузочном сценарии **не запрашивается** (роуты объявляют `sitemap`, но нагрузка ходит только по catalog/product/category). Бюджет sitemap, объединение со статикой и поведение при исчерпании лимита покрыты отдельными тестами, а не нагрузочным прогоном. Не покрыто автоматически: rollback и backup/restore именно динамического релиза (покрыты статическими сценариями 002/006).

## 6. Незакрытые гейты (честно)

| Гейт | Статус |
|---|---|
| Юнит/интеграция/fuzz/race/stress | **Выполнено** |
| Нагрузочный reference-прогон 10 000/100 на документированной VM | **Не выполнен** — нужна выделенная машина; методика и harness готовы. Сценарий запрашивает `/sitemap.xml` и **сверяет документ с точным ожидаемым набором URL** каждого тенанта (недостающие и лишние считаются отдельно), а не только статус. Локально на эталонном каталоге: 10 100 URL на тенанта, 0 недостающих, 0 лишних; 284 документа, 0 отказов |
| Реальный coding agent создаёт dynamic site на чистом workspace (A010-16) | **Не выполнен** — в этой сессии недоступен внешний агент; MCP-контракт и темы знаний на месте |
| Публикация индексируемого sitemap/JSON-LD-совместимости в SEO-отчёте | Частично: `/sitemap.xml` реализован, отдельного SEO-аудита динамических страниц нет |

`core.dynamic_pages` объявлена **`planned`**, и это значение принудительно действует в рантайме: `capabilities.DynamicPagesStatus` — единый переключатель, который читают каталог, development contract и валидатор бандла. Bundle с `backend.routes` отклоняется с `capability_unavailable` до компиляции шаблонов (тесты: валидатор бандла и публикация через реальный `app`).

**A010-10 закрыт по существу:** рендер выполняется в управляемом дочернем процессе (`renderworker.Pool` + `cmd/render-worker`), который родитель убивает по дедлайну и по отмене запроса. Проверено тестами: рендер, не выдающий ни одного байта, убивается за ~300 мс вместо выполнения до конца; пул восстанавливается после kill; отмена останавливает процесс; конкурентность ограничена; хелперы (`url`, `mediaURL`, `pageURL`) и allowlist медиа работают внутри воркера; сквозной HTTP-рендер динамической страницы проходит через воркер. Включается переменной `RENDER_WORKER_PATH`; без неё остаётся in-process рендер, и capability нельзя объявлять available.

Что осталось непроверенным в этом окружении: референсный прогон A010-17 на Ubuntu для 10 000 товаров и 100 категорий (методика и harness готовы; локальный прогон даёт точное совпадение набора URL), приёмка реальным coding agent (A010-16), и проверка утечки файловых дескрипторов при многократных kill — на macOS и в песочнице нет таблицы `/proc`, поэтому тест убран, а не оставлен вечно пропускаемым.

Что уже ограничено: размер вывода (`MaxHTMLBytes`), шаги исполнения (`MaxRenderSteps`, считается на каждый шаг записи), дедлайн **и отмена запроса** в writer, паника → `ErrRenderPanicked` (никогда не пустой 200), статический бюджет AST (узлы, глубина, стоимость тела `range`), отмена ожидания холодной компиляции. Что не ограничено: рендер, который считает, не порождая шагов записи, всё ещё нельзя прервать снаружи — для этого нужен пул процессов.

`MaxTemplateDepth` намеренно не применяется: Go-шаблоны не отдают глубину вложенности, а статический профиль уже отклоняет транзитивные вложенные `range` на этапе сборки — там эта граница и лежит.

## 7. Следующие шаги

1. Выполнить reference-прогон на Linux VM (16 vCPU / 16 GiB), приложить JSON к отчёту.
2. Прогнать внешний coding agent на чистом workspace по опубликованному контракту.
3. Расширить SEO post-processing на динамические страницы (canonical/JSON-LD аудит).
4. Рассмотреть sitemap index/sharding за пределами текущих лимитов — отдельной спецификацией.
