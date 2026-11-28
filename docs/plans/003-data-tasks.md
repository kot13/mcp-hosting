# 003 — Data: декомпозиция на задачи

**Статус:** выполнено · **План:** [003-data-technical-plan.md](./003-data-technical-plan.md)

Нумерация продолжает 001/002. `FR` — [spec.md](../../specs/003-data/spec.md), `A003` — критерии приёмки.

## Эпик A. Контракт схемы

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-049 | `schemacontract`: Go-структуры v1 (9 типов), strict-декодер, валидация имён/полей/access; JSON Schema `schemas/collections/v1.schema.json` + drift-тест | FR-043 | T-028 |
| T-050 | Валидация значений: string/text/integer/decimal/boolean/datetime/json/file/relation, canonical decimal, лимиты, `null` vs missing, default | FR-043 | T-049 |
| T-051 | Diff и планирование: additive/запрещённые изменения, unique-проверка, impact, confirmations, `plan_id` с TTL | FR-045 | T-049 |
| T-052 | Публичная политика: allowlist полей, predicate `where`, filterable/sortable, валидация «нельзя выйти за пределы» | FR-044 | T-049 |

## Эпик B. Site DB и Database Manager

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-053 | `sitedb`: lazy init `sites/<id>/data.sqlite` с per-site lock, служебные таблицы, pragmas (WAL/FK/busy), revision | FR-041/042 | T-025 |
| T-054 | Database Manager: bounded LRU + refcount + idle close, лимит handles, per-site write lock, метрики; unit-тесты eviction | FR-042; A003-07 | T-053 |
| T-055 | DDL: генерация таблиц/колонок из схемы, индексы, FK для relation, транзакционные миграции ревизий | FR-041/043/045 | T-053 |
| T-056 | Репозиторий записей: create/update/delete/list с параметризованными значениями, стабильная сортировка, пагинация, batch-транзакции | FR-043/048 | T-055 |
| T-057 | Квоты и мониторинг: размер БД+WAL, busy, disk full, лимит времени запроса | FR-042 | T-054 |

## Эпик C. Management API

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-058 | `content.Service`: коллекции, effective schema, plan/apply с expected revision и идемпотентностью | FR-045/048 | T-051/T-055 |
| T-059 | Записи: list/get/upsert/delete (batch ≤100, atomic, idempotency для create, impact+confirm для delete), аудит | FR-048 | T-056/T-058 |
| T-060 | HTTP: `/collections`, `/schema`, `/schema/plan`, `/schema/apply`, `/records*` + DTO/ошибки | FR-048 | T-058/T-059 |

## Эпик D. Public Data API

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-061 | `dataapi`: построение безопасного запроса (проекция, where, фильтры, sort, limit/offset), envelope, 404-политика | FR-044/049 | T-052/T-056 |
| T-062 | HTTP `/_api/v1/collections/...`, same-origin, CORS по allowlist, no-cache, таймаут | FR-049 | T-061 |
| T-063 | Непротекание: скрытые записи, непубличные поля, чужие коллекции, инъекции фильтров/сортировок | A003-02/03 | T-062 |

## Эпик E. Media

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-064 | `media.Service`: prepare/upload (streaming, checksum, TTL), метаданные в Site DB, квота | FR-050 | T-053 |
| T-065 | Публикация/удаление: public flag, ссылки из `file`-полей, запрет delete при ссылках, MIME-политика (SVG reject) | FR-050; A003-06 | T-064 |
| T-066 | HTTP: management media endpoints + публичный `GET /_media/{id}` с nosniff/attachment | FR-050 | T-065 |

## Эпик F. Bundle, recovery, CLI

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-067 | Bundle: `backend.collections` → желаемая схема, конфликт ревизий, отсутствие backend не удаляет данные | FR-046 | T-058 |
| T-068 | Journal schema/publish: шаги, crash recovery, запрет расширения прав при незавершённом переходе | FR-047; A003-05 | T-067 |
| T-069 | CLI: `collections list`, `schema show/plan/apply`, `records list/get/upsert/delete`, `media upload/list/publish/delete` | DoD | T-060/T-066 |

## Эпик G. Контракты и приёмка

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-070 | OpenAPI 3.1 + JSON Schema (collections, records, media, public API), контрактные тесты | FR-048/049 | T-060/T-062/T-066 |
| T-071 | Тесты A003-01…A003-07 (изоляция, динамика, валидация, миграции, crash, media, LRU) | A003 | T-049…T-070 |
| T-072 | E2E fixture каталога: bundle+`backend.collections` → CRUD → публичное чтение → обновление без деплоя | DoD | T-071 |
| T-073 | Отчёт приёмки 003, README, сквозной smoke, финальный CI | DoD | T-072 |

## Матрица трассировки

| Требование | Задачи |
|---|---|
| FR-041 site db/lazy init | T-053, T-055 |
| FR-042 manager/LRU/квоты | T-054, T-057 |
| FR-043 типы/валидация | T-049, T-050, T-055 |
| FR-044 доступ по умолчанию/allowlist | T-052, T-061, T-063 |
| FR-045 безопасные миграции | T-051, T-058 |
| FR-046 bundle/effective config | T-067 |
| FR-047 journal/recovery | T-068 |
| FR-048 management API | T-058, T-059, T-060 |
| FR-049 public API | T-061, T-062 |
| FR-050 media | T-064, T-065, T-066 |

## Отчёт о выполнении

Все задачи T-049…T-073 выполнены; A003-01…A003-07 покрыты автотестами, E2E-сценарий (bundle с `backend/collections.json` → validate → publish → запись → публичное чтение) проходит.

Отклонения и уточнения по ходу реализации:

- Схема из Bundle применяется на шаге **validate** (а не publish), но публично видна только после `release_activated` в `_journal`; так конфликт обнаруживается до материализации релиза, а окно расширения прав отсутствует (ADR-0018 §8, ADR-0021 §4).
- `_revision_log` получил суррогатный первичный ключ, чтобы откат ревизии (abandon) не конфликтовал с уже существующей записью той же ревизии.
- `sitedb` не импортирует драйвер напрямую: открытие БД сайта идёт через `internal/storage/sqlite.OpenSiteDB`, архитектурный инвариант сохранён.
- `Diff.Additive()` учитывает и изменения публичной политики: изменение `access` через schema-миграцию запрещено, нужен отдельный вызов `POST .../access` с `confirm`.
- Планы схемы хранятся в памяти процесса с TTL 10 минут; после рестарта план нужно пересчитать (повторный plan идемпотентен по декларации, данные не меняются).
- CLI реализует `collections/schema/records/media`; `backend.forms` по-прежнему `capability_unavailable` до этапа 005.