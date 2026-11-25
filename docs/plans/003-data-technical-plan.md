# 003 — Data: технический план реализации

**Статус:** реализован (A003-01…A003-07 пройдены) · **Дата:** 2026-11-25 · **Базовые документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md) §3–5, 12, [spec.md](../../specs/003-data/spec.md), [планы 001](./001-foundation-technical-plan.md) и [002](./002-hosting-technical-plan.md)

Этап 003 делает сайт динамическим: типизированные коллекции в собственной SQLite сайта, публичное чтение через same-origin API, медиа и безопасные additive-миграции схемы. Задачи — в [003-data-tasks.md](./003-data-tasks.md), решения — в ADR-0016…0021.

## 1. Границы

### Входит

- `sites/<site-id>/data.sqlite`: schema revision, служебные таблицы, типизированные таблицы коллекций; lazy init для сайтов из 001/002 с per-site lock.
- Database Manager: соединения по требованию, bounded LRU с reference counting, per-site write coordination, WAL/FK/busy timeout, метрики открытых handles.
- Schema contract `collections/v1`: 9 типов, required/default/unique/index/limits, FK для `relation`, валидация значений.
- Schema plan/apply: ревизии, additive-only изменения, diff/impact, expected revision, идемпотентность, откат несовместимых изменений.
- Management API: коллекции, схема, plan/apply, записи (list/get/upsert/delete, batch ≤100, атомарность, idempotency), impact и подтверждение удаления.
- Public Data API `/_api/v1/collections/...`: allowlist полей, server predicate, equality-фильтры, сортировка, пагинация, непротекающий 404, лимиты времени/объёма.
- Media: prepare/upload (streaming, checksum, квота), list, публикация, public `GET /_media/{id}`, delete с проверкой ссылок.
- Интеграция Bundle: `backend.collections` больше не `capability_unavailable`, а задаёт желаемую схему; конфликт ревизий требует merge.
- Тесты A003-01…A003-07, OpenAPI/JSON Schema, CLI для записей и медиа.

### Не входит (004+)

- MCP-транспорт (004), формы и публичная запись (005), TLS/домены/бэкапы/SEO/аналитика (006), SSR и серверная генерация HTML, произвольный SQL/JOIN, публичная авторизация посетителей, платежи, полнотекстовый поиск, кэширование с инвалидацией.

## 2. Архитектура

```
internal/platform/schemacontract   типы, валидация схемы и значений, diff, планирование миграций
internal/platform/sitedb           Database Manager (LRU, refcount, per-site lock), DDL/DML, миграции
internal/platform/content          сервис коллекций и записей поверх sitedb
internal/platform/dataapi          публичная проекция/фильтры/сортировка/пагинация (без HTTP)
internal/platform/media            blob storage, MIME policy, квоты, public flag
internal/httpapi                   management + public endpoints, same-origin/CORS
internal/platform/deploy           интеграция backend.collections и schema journal
```

Зависимости: `httpapi → content/dataapi/media → sitedb → schemacontract`. `sitedb` — единственный пакет, знающий `database/sql` для сайтов; `schemacontract` не импортирует ничего из транспорта или СУБД.

## 3. Модель данных сайта (`data.sqlite`)

Служебные таблицы (префикс `_` зарезервирован, пользовательские имена туда не попадают):

| Таблица | Назначение |
|---|---|
| `_schema` | одна строка: `revision`, `collections_json`, `updated_at` |
| `_revision_log` | история применённых ревизий: `revision`, `applied_at`, `source` (`bundle`/`management`), `diff_json` |
| `_media` | `id`, `mime`, `size`, `sha256`, `public`, `created_at`, `published_at`, `ref_count` |
| `_journal` | durable journal переходов schema/publish: `id`, `release_id`, `target_revision`, `steps`, `state` |
| `c_<collection>` | `id` PK, `created_at`, `updated_at`, `f_<field>`… |

Идентификаторы: имя коллекции `^[a-z][a-z0-9_]{0,62}$`, не из зарезервированного списка (`schema`, `media`, `journal`, `revision`, `id`, `created_at`, `updated_at`, `sqlite_*`); таблица — `c_` + имя, колонка — `f_` + имя. Реальные имена не принимаются от клиента как SQL: они выводятся из валидированных имён, значения всегда parameterized.

Типы → SQLite:

| Тип | Хранение | Валидация |
|---|---|---|
| `string` | TEXT | длина ≤ `max_length` (по умолчанию 1000) |
| `text` | TEXT | длина ≤ `max_length` (по умолчанию 65535) |
| `integer` | INTEGER | `min`/`max`, 64-bit |
| `decimal` | TEXT | каноническая строка со `scale` (0–9), без float; `min`/`max` как decimal |
| `boolean` | INTEGER 0/1 | строгий bool |
| `datetime` | TEXT | RFC3339 UTC (`Z`), хранится нормализованным |
| `json` | TEXT | глубина ≤ 8, размер ≤ 64 КиБ, валидный JSON |
| `file` | TEXT | media ID этого сайта (FK на `_media`) |
| `relation` | TEXT | ID записи целевой коллекции (FK, RESTRICT) |

`id` — opaque `rec_<26 base32>`; `created_at`/`updated_at` — UTC RFC3339. `null` vs отсутствие: отсутствующее необязательное поле хранится как `NULL`, default применяется при создании; обязательное поле без значения и без default → `400`. Сортировка: `NULL` считаются меньше значений; tie-breaker всегда `id`.

## 4. Schema contract v1

`schemas/collections/v1.schema.json` — JSON Schema; Go-структуры в `schemacontract` с drift-тестом.

```json
{
  "schema_version": 1,
  "collections": [{
    "name": "products",
    "fields": {
      "title": {"type": "string", "required": true, "max_length": 200},
      "slug": {"type": "string", "required": true, "unique": true},
      "price_minor": {"type": "integer", "min": 0}
    },
    "access": {
      "public_read": {"fields": ["id","title","slug","price_minor"], "where": {"published": true},
                      "filterable": ["slug"], "sortable": ["title","price_minor"]},
      "public_write": false
    }
  }]
}
```

`access.public_read` по умолчанию отсутствует = коллекция приватна. `public_write` в 003 всегда `false`; `true` → `capability_unavailable` (появится в 005).

### Планирование изменений (FR-045)

`POST /schema/plan` принимает `expected_revision` и полную декларацию; возвращает:

```json
{"plan_id":"plan_…","base_revision":3,"target_revision":4,
 "diff":{"collections_added":["reviews"],"fields_added":[{"collection":"products","field":"subtitle"}],
         "indexes_added":["products.slug"],"rejected":[]},
 "impact":{"existing_records":12,"requires_backfill":false},
 "confirmations":["schema.add_collection:reviews"],
 "expires_at":"…"}
```

`POST /schema/apply` принимает `plan_id` + `expected_revision`; проверяет, что план построен на этой ревизии и не устарел, применяет в одной транзакции Site DB, увеличивает ревизию, пишет `_revision_log`, возвращает `effective_schema` и новую ревизию. Повтор apply того же плана идемпотентен (200 с тем же результатом).

**Разрешено:** новая коллекция; новое необязательное поле; новое `required`-поле с `default`; добавление индекса (unique — только после проверки на дубликаты, иначе `plan` возвращает `unique_violation_conflict`); ослабление ограничений (`max_length` ↑, `min` ↓, `max` ↑, `required: true → false`).
**Запрещено:** удаление коллекции/поля, смена типа, ужесточение ограничений, переименование, изменение `public_read.where` — `destructive_change`/`unsupported_change`. Изменение публичной политики выполняется отдельным явным запросом с собственным подтверждением и ревизией (не «миграцией»), сохраняется в effective schema.

## 5. Management API

| Метод | Путь | Назначение |
|---|---|---|
| GET | `/management/v1/sites/{site_id}/collections` | список коллекций + ревизия |
| GET | `.../collections/{name}/schema` | схема коллекции |
| GET | `.../schema` | effective schema целиком + revision |
| POST | `.../schema/plan` | план изменений |
| POST | `.../schema/apply` | применение плана |
| GET | `.../collections/{name}/records` | список (limit/offset/sort/filters) |
| GET | `.../collections/{name}/records/{record_id}` | запись |
| POST | `.../collections/{name}/records:upsert` | batch ≤100, atomic |
| POST | `.../collections/{name}/records:delete` | batch ≤100, impact + confirm |
| POST | `.../media` | prepare upload |
| PUT | `/management/v1/media-uploads/{token}` | streaming upload |
| GET | `.../media` | список |
| POST | `.../media/{id}/publish` | сделать публичным |
| DELETE | `.../media/{id}` | удалить (запрещено при ссылках) |

Upsert: элемент с `id` — обновление (полная или частичная замена указанных полей), без `id` — создание с `Idempotency-Key` (обязателен для создания в batch). Ошибка любого элемента → весь batch откатывается (`400` с `index`/`field`/`code`). Значения не логируются.

Delete: возвращает impact (`referenced_by`, количество), требует `confirm: true` и не удаляет, если есть ссылки (FK RESTRICT).

## 6. Public Data API

```
GET /_api/v1/collections/{name}?limit=20&offset=0&sort=title&slug=city-bike
GET /_api/v1/collections/{name}/{id}
```

- Только `public_read`-коллекции; иначе `404 not_found` (неотличимо от отсутствующей).
- Проекция — только `fields`; фильтры — только `filterable` (равенство); сортировка — только `sortable`; серверный `where` добавляется всегда и не переопределяется.
- `limit` ≤ 100 (default 20), `offset` ≤ 10 000, `sort` — `field` или `-field`, tie-breaker `id`.
- Envelope: `{"items":[],"pagination":{"limit":20,"offset":0,"has_more":false}}`; get — `{"item":{...}}`.
- Скрытая запись (не проходит `where`) → `404`.
- Таймаут запроса (2 s), отмена по контексту; `Cache-Control: no-cache`, `X-Content-Type-Options: nosniff`.
- CORS: только origin, явно разрешённые `public_read.cors_origins` (default пусто = same-origin only); без credentials.

## 7. Media

- Хранение: `sites/<site>/media/<media-id>` (immutable blob), метаданные в `_media` Site DB.
- `prepare` принимает `mime`, `size`, `sha256`, возвращает scoped upload token (TTL) и лимит; upload потоковый, проверяет hash/размер; квота `MEDIA_QUOTA_BYTES` (default 1 GiB) на сайт.
- MIME allowlist: png, jpeg, gif, webp, avif, pdf, mp4, webm, mp3, ogg, woff/woff2, ttf/otf. SVG и активный контент отклоняются (`unsupported_media_type`).
- По умолчанию private; `POST .../media/{id}/publish` делает публичным (аудит). `GET /_media/{id}` на origin сайта отдаёт только public-объекты этого сайта, `X-Content-Type-Options: nosniff`, `Content-Disposition: inline` для изображений/PDF и `attachment` для прочих, `Cache-Control: public, max-age=31536000, immutable`.
- `DELETE` запрещён, если на объект ссылается поле `file` (`media_referenced`) или он public и закреплён; удаление снимает файл и строку.
- Приватные объекты никогда не появляются в API-ссылках: `file`-поля публичной проекции превращаются в `/_media/{id}` только для public-объектов, иначе `null` (поле не утекает).

## 8. Bundle и recovery

- `backend/collections` в Bundle больше не отклоняется: при `validate` схема сравнивается с текущей ревизией сайта; несовместимость → ошибка `schema_conflict` с diff.
- Новый Bundle без `backend` не удаляет схему и данные (FR-046).
- Публикация: journal `_journal` (Site DB) + `deployments` (Platform DB) связывают release, target revision и шаги `schema_applied → release_activated`. Crash между шагами восстанавливается: если схема применена, но релиз не активирован — данные сохранены, права не расширены (публичная политика применяется только вместе с ревизией, а ревизия — с релизом); recovery завершает или откатывает.
- Rollback frontend не меняет схему, данные и политику доступа.

## 9. Конфигурация

| Переменная | Default | Смысл |
|---|---|---|
| `SITEDB_MAX_OPEN` | 16 | максимум одновременно открытых БД сайтов (LRU) |
| `SITEDB_IDLE_TIMEOUT` | 5m | закрытие простаивающих БД при нулевом refcount |
| `SITEDB_BUSY_TIMEOUT` | 5s | busy timeout соединений сайта |
| `SITEDB_QUOTA_BYTES` | 1 GiB | квота данных сайта (файл + WAL) |
| `MEDIA_QUOTA_BYTES` | 1 GiB | квота медиа на сайт |
| `MEDIA_MAX_BYTES` | 25 MiB | максимум одного объекта |
| `MEDIA_UPLOAD_TTL` | 1h | срок upload credential |
| `DATA_QUERY_TIMEOUT` | 2s | лимит публичного запроса |
| `DATA_MAX_LIMIT` | 100 | максимум записей на страницу |
| `DATA_MAX_OFFSET` | 10000 | максимум offset |

## 10. Тесты (маппинг A003)

| Критерий | Проверка |
|---|---|
| A003-01 | два сайта с одинаковыми коллекциями/ID изолированы; management/public/media чужого сайта → 404; разные data.sqlite |
| A003-02 | публичный API читает каталог, обновление цены и новая запись видны без релиза; скрытые записи/поля не отдаются по ID/фильтрам/сортировке |
| A003-03 | типы, decimal, required, unique, FK, лимиты, batch atomicity; SQL injection и неизвестные фильтры отклонены |
| A003-04 | additive сохраняет записи; конфликт ревизии и destructive отклонены; повтор apply идемпотентен |
| A003-05 | crash между schema apply и switch восстанавливается; права не расширяются; rollback не удаляет данные |
| A003-06 | media upload/read/delete с правами, квотами, checksums, ссылками; private не публичен; SVG отклонён |
| A003-07 | LRU ограничивает handles при многих БД; параллельная запись в разные сайты не блокируется глобально |

Unit: schema validation/diff, coercion, decimal, query planner, policy, revision diff, MIME policy. Integration: реальные SQLite-файлы, WAL, конкурентные чтения/записи, eviction, миграции, медиа lifecycle, публичный контракт, изоляция. Fault injection: crash-состояния journal, disk full, busy timeout.

## 11. DoD

1. A003-01…A003-07 покрыты автотестами; `gofmt`, `vet`, `test`, `-race`, `govulncheck` зелёные.
2. OpenAPI/JSON Schema соответствуют реализации; drift-тесты схем.
3. E2E: фикстура каталога → bundle с `backend.collections` → CRUD через management → публичное чтение → обновление без деплоя.
4. Bundle с несовместимой схемой отклоняется с diff; rollback не трогает данные.
5. README/ADR/отчёт обновлены; лимиты и политики документированы.