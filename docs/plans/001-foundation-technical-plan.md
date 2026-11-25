# 001 — Foundation: технический план реализации

**Статус:** принят к реализации · **Дата:** 2026-11-24 · **Базовые документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md) §2–3, 10–13, [spec.md](../../specs/001-foundation/spec.md)

Документ описывает, **как** реализуется этап 001. Задачи и их порядок — в [001-foundation-tasks.md](./001-foundation-tasks.md). Решения, требующие обоснования, — в [ADR](../adr/).

## 1. Границы этапа

### Входит в 001

- Go-монолит: `cmd/server`, `cmd/cli`, доменные сервисы, SQLite платформы, миграции.
- Auth/RBAC: installation admin, owner, scoped service credential; bootstrap и токены через CLI.
- Реестр сайтов: create/list/get/patch с tenant-изоляцией и идемпотентностью.
- Management HTTP API v1 на отдельном origin; единый контракт ошибок; OpenAPI.
- Jobs foundation (lease/attempt/next_run/dedup, ограниченный worker pool).
- Аудит management-операций; health/readiness/metrics; структурные логи.
- Docker Compose (Core + Caddy), non-root, no-new-privileges, loopback-only публикация.
- CI: gofmt, vet, тесты, race, dependency scan.
- ADR по нерешённым вопросам, документация запуска.

### Не входит (реализуется в 002+, здесь только задел/явный отказ)

| Возможность | Этап | Поведение в 001 |
|---|---|---|
| Website Bundle, upload, static serving, preview, rollback | 002 | нет endpoint’ов; site origin отвечает `not_found`; каталог возможностей помечает `planned` |
| Site SQLite, collections, Data API, media | 003 | нет кода и таблиц |
| MCP transport и инструменты | 004 | нет; доменные сервисы транспортонезависимы |
| Forms, notifications | 005 | нет |
| TLS/домены, backup/restore, SEO, analytics | 006 | нет; `potential_url` только вычисляется, DNS/TLS не трогаются |
| Benchmark, OCI release, installer | 007 | нет |
| Лимиты архивов, ZIP-валидация, quota enforcement | 002 | нет |

Запрещено заранее создавать пустые подсистемы (таблицы `deployments`, `domains`, upload-код, MCP-адаптер, backup-код). Каталог возможностей честно сообщает `planned`/`unavailable`, но ничего не эмулирует.

## 2. Архитектура решения

```
                    ┌──────────────────────────── Core (один процесс) ─────────────────────────┐
HTTP :8080 (Caddy)  │  internal/httpapi: маршрутизация, host/origin policy, auth, idempotency,  │
  management host ──┼─▶ rate limit, error contract, OpenAPI-совместимые DTO                    │
  <slug>.host     ──┼─▶ site stub (404 not_found до 002)                                        │
                    │        │                                                                 │
                    │        ▼                                                                 │
                    │  internal/platform: sites.Service, account.Service, audit, capabilities   │
                    │        │                                   ▲                             │
                    │        ▼                                   │                             │
                    │  internal/security: Principal, Scope, Authenticator, token hashing        │
                    │        │                                                                 │
                    │        ▼                                                                 │
                    │  internal/storage/sqlite: pool, pragmas, migrations, repositories         │
                    │        ▲                                    ▲                            │
                    │  internal/jobs: worker pool (lease) ────────┘                             │
                    └──────────────────────────────────────────────────────────────────────────┘
                                  │
                          platform.sqlite (WAL)
CLI (hosting) → тот же слой сервисов, offline-доступ к platform.sqlite (ADR-0007)
```

Правила зависимостей: `httpapi → platform → security → storage`; доменный слой не импортирует `net/http` и не знает про MCP. Хранение скрыто за интерфейсами, которые объявляет потребитель (ports & adapters в минимальном объёме).

### Поток management-запроса

1. `request_id` + структурный лог + recover.
2. Классификация Host: management / site / unknown (ADR-0004). Неизвестный — 404, дальше не идём.
3. Проверка Origin/`Sec-Fetch-Site` для management — 403 при cross-origin.
4. Readiness guard: если миграции не применились — 503 (кроме health).
5. Bearer-аутентификация: hash → token row → principal → account. Нет/просрочен/отозван — 401.
6. Scope check (`sites:read`/`sites:write`) — 403. Для admin действует scope `admin`.
7. Валидация тела (strict JSON, лимит размера) — 400/413.
8. Опциональная идемпотентность по `Idempotency-Key` (ADR-0005).
9. Доменный сервис: проверка tenant (`site.account_id == principal.account_id` или admin), запись, аудит.
10. DTO + `X-Request-Id`, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`.

## 3. Технологические решения

| Область | Решение | Обоснование |
|---|---|---|
| Язык | Go (toolchain хоста), один модуль `mcp-hosting` | конституция §6 |
| HTTP | `net/http` + `ServeMux` (Go 1.22+ patterns) | ноль зависимостей, достаточно для 4 маршрутов |
| Роутер | stdlib | chi/gorilla не нужны |
| SQLite | `modernc.org/sqlite` (pure Go) через `database/sql` | ADR-0002: без CGO, воспроизводимые статические бинарники, non-root scratch-образ |
| Логи | `log/slog` JSON | stdlib |
| Метрики | ручной Prometheus text на internal listener | без prometheus/client_golang |
| Конфигурация | JSON-файл + env, без библиотек | stdlib, ADR-0009 |
| Токены | `crypto/rand` 32 байта, SHA-256 hash в БД | ADR-0003 |
| Идемпотентность | таблица в platform.sqlite | ADR-0005 |
| Jobs | таблица + worker pool в процессе | ADR-0008 |
| Контейнер | multi-stage → `scratch`, UID 65532 | минимальная поверхность атаки |
| Proxy | Caddy 2 (пин `2.10-alpine`) | конституция, SPEC §2.2 |

**Единственная внешняя зависимость этапа — `modernc.org/sqlite`** (и её транзитивные модули `modernc.org/libc`, `mathutil`, `memory`, `sys` и т.п.). Всё остальное — stdlib. Зависимость зафиксирована в ADR-0002 и `go.mod`/`go.sum`; проверяется `govulncheck` в CI.

## 4. Модель данных

`platform.sqlite` (WAL). Все временные метки — UTC, фиксированный формат `2006-01-02T15:04:05.000Z` (лексикографическая сортировка = хронологическая). Идентификаторы — opaque: `<prefix>_<base32(random 16B)>`.

| Таблица | Назначение | Ключевые ограничения |
|---|---|---|
| `accounts` | installation admin и владельцы | `kind IN (installation_admin, owner)`; уникальный частичный индекс на единственного admin; `name` уникально |
| `principals` | идентичность (account/service) | `account_id → accounts`; `kind`; в 001 principal 1:1 с account (ADR-0003) |
| `tokens` | credentials | `token_hash` (SHA-256, уникальный), `token_prefix`, `scopes` JSON, `expires_at`, `revoked_at`, `site_id` (nullable scope) |
| `sites` | реестр сайтов | `id` PK opaque, `slug` уникален и является DNS label, `account_id`, `status`, timestamps |
| `audit_events` | аудит management-операций | actor, site, action, result, request_id, occurred_at; без payload/PII |
| `jobs` | durable jobs | `state`, `lease_owner`, `lease_until`, `attempt`, `max_attempts`, `next_run_at`, `dedup_key` (уникальный nullable), `last_error` |
| `idempotency_keys` | повторные запросы | PK `(principal_id, operation, key)`, `request_hash`, `status_code`, `resource_id` |
| `schema_migrations` | ревизии | `version`, `name`, `checksum`, `applied_at` |

Таблицы `domains`, `deployments` **не создаются** до этапов 006/002 (FR-002: «по мере использования»). `memberships` не создаётся: в 001 membership выражается `principals.account_id` + `accounts.kind` (ADR-0003); таблица появится, когда principal сможет состоять в нескольких аккаунтах.

Файловая структура данных: `/var/lib/mcp-hosting/platform.sqlite` (+ `-wal`, `-shm`). Каталог данных задаётся `DATA_DIR`; web root в 001 отсутствует, поэтому данные по определению не публикуются.

## 5. Контракты

### 5.1. Management HTTP v1

Префикс `/management/v1`, только на management origin.

| Метод | Путь | Назначение |
|---|---|---|
| `GET` | `/management/v1/sites` | список сайтов, доступных principal |
| `POST` | `/management/v1/sites` | создать сайт (`name`, `slug`), 201 + потенциальный URL |
| `GET` | `/management/v1/sites/{site_id}` | чтение своего сайта |
| `PATCH` | `/management/v1/sites/{site_id}` | изменение `name`/`slug` |
| `GET` | `/management/v1/capabilities` | каталог встроенных возможностей и версий |

Служебные: `GET /healthz` (200 всегда при живом процессе), `GET /readyz` (200/503), `GET /metrics` **только** на internal listener.

Hard delete, upload, publish, deployments, MCP, forms, collections отсутствуют.

### 5.2. Ошибки

`{"error":{"code","message","request_id","details?"}}`, коды стабильны, без SQL/stack/секретов:

| HTTP | `code` |
|---|---|
| 400 | `validation_failed` |
| 401 | `unauthorized` |
| 403 | `forbidden` |
| 404 | `not_found` |
| 409 | `conflict` |
| 413 | `too_large` |
| 429 | `rate_limit` |
| 503 | `unavailable` |

`details` — только машинно-читаемые поля (`field`, `reason`), не HTML и не фрагменты SQL.

### 5.3. Аутентификация

`Authorization: Bearer <token>`; токен показывается один раз при выдаче, в БД хранится SHA-256. Отсутствие/отзыв/истечение — 401. Недостаточный scope — 403. Чужой `site_id` — 404 (непротекающий). Секреты не логируются (middleware не пишет заголовок `Authorization`).

### 5.4. Идемпотентность

`Idempotency-Key` (1–128 символов `[A-Za-z0-9._:-]`) на `POST /sites` и `PATCH /sites/{id}`. Ключ привязан к principal + операции (`method path`). Одинаковый payload → сохранённый статус и текущее представление того же `resource_id` (тот же сайт). Другой payload → 409 `conflict`. Хранится только успешный 2xx-ответ, чтобы ретрай после сбоя оставался возможным (ADR-0005). Сайт, аудит и запись ключа коммитятся одной транзакцией; запись переживает рестарт.

### 5.5. OpenAPI и JSON Schema

`schemas/openapi-management-v1.json` — самодостаточный OpenAPI 3.1 в JSON (не YAML, чтобы валидировать stdlib-ом). `schemas/*.schema.json` — канонические JSON Schema для Site/Create/Patch/Error. Контрактный тест сверяет набор путей OpenAPI с реально зарегистрированными маршрутами и проверяет обязательные поля ответов.

## 6. Безопасность и изоляция

| Требование | Решение |
|---|---|
| FR-004 tenant isolation | `site.account_id` из проверенного токена; admin — отдельная роль; чужой объект → 404 |
| FR-007 management origin | отдельный host; management пути недоступны на site origin; site stub не маршрутизирует management |
| FR-007 forwarded headers | по умолчанию игнорируются; принимаются только от CIDR из `TRUSTED_PROXY_CIDRS` (ADR-0004) |
| FR-007 XSS/CSRF | Bearer-only, без cookies; cross-origin management запросы → 403; `Cache-Control: no-store` |
| FR-009 limits | таймауты сервера, `MaxBytesReader`, per-principal/IP rate limit, graceful shutdown |
| FR-009 redaction | логгер пишет allowlist полей; конфиг редактируется при выводе |
| FR-012 CI | gofmt/vet/test/race/vulncheck |
| Zip/SSRF/upload | вне 001 (нет кода) |

Host-политика:
- `MANAGEMENT_HOSTS` (default `localhost,127.0.0.1`) — management origin (порт игнорируется при сравнении).
- `<dns-label>.<SITE_BASE_DOMAIN>` (default `localhost`) — site origin; label = slug.
- Иное → 404 `not_found`, без маршрутизации.
- `Host` нормализуется: lowercase, обрезка порта и завершающей точки; пустой/невалидный — 404. Client IP доверенного прокси определяется из `RemoteAddr`; `X-Forwarded-For` используется только для логов при доверенном proxy.

## 7. Конфигурация (ADR-0009)

Precedence: **defaults < config file (`CONFIG_FILE`, JSON) < env**. Валидация при старте: при ошибке процесс завершается с кодом 1 и сообщением без секретов. Значения:

| Переменная | Default | Смысл |
|---|---|---|
| `DATA_DIR` | `/var/lib/mcp-hosting` | каталог platform.sqlite и будущих данных |
| `HTTP_ADDR` | `127.0.0.1:8080` (в контейнере `0.0.0.0:8080` через env) | management/site listener |
| `OPERATOR_ADDR` | `127.0.0.1:9090` | internal listener (/metrics) |
| `MANAGEMENT_HOSTS` | `localhost,127.0.0.1` | список management hosts |
| `SITE_BASE_DOMAIN` | `localhost` | базовый домен сайтов |
| `PUBLIC_SCHEME`, `PUBLIC_PORT` | `http`, `8080` | формирование `potential_url` |
| `TRUSTED_PROXY_CIDRS` | пусто | доверенные прокси |
| `HTTP_*_TIMEOUT` | 5s/30s/30s | read header/read/write |
| `HTTP_MAX_BODY_BYTES` | 262144 | лимит JSON-запроса |
| `RATE_LIMIT_PER_MINUTE` | 600 (0 = off) | лимит management-запросов |
| `JOBS_WORKERS` | 2 | размер worker pool |
| `JOBS_LEASE` | 60s | lease job’а |
| `SQLITE_BUSY_TIMEOUT` | 5s | busy timeout |
| `SQLITE_SYNCHRONOUS` | `NORMAL` | durability |
| `LOG_LEVEL` | `info` | уровень логов |

Секретов в конфиге 001 нет; механизм redaction (ключи, содержащие `token/secret/password/key`) реализован и протестирован заранее для 006.

## 8. Jobs foundation (ADR-0008)

- Состояния `pending → running → completed|failed`; `failed` при исчерпании `max_attempts`.
- Атомарный claim: один `UPDATE ... WHERE id = (SELECT ...) RETURNING`, predicate `(pending AND next_run_at<=now) OR (running AND lease_until<=now)`.
- Истёкший lease перехватывается: `attempt` инкрементируется, `lease_owner` перезаписывается (A001-06).
- `dedup_key` — уникальный nullable; повторная постановка идемпотентна.
- В 001 зарегистрирован обработчик `core.system.noop` (payload валидируется), других системных job’ов нет. Универсальный event bus/DSL не строится.

## 9. Эксплуатация

- `deploy/compose.yaml`: `core` (build из `Dockerfile`, `expose 8080`, non-root 65532, `no-new-privileges`, `read_only`, `tmpfs /tmp`, `cap_drop ALL`, healthcheck через `/hosting healthcheck`) и `caddy` (пин `2.10-alpine`, публикует `127.0.0.1:${HTTP_PORT}:8080` только loopback, `admin off`, `auto_https off`).
- Caddyfile проксирует весь трафик в `core:8080`, сохраняя `Host`; Core сам классифицирует origin. Management не публикуется отдельным портом, `/metrics` остаётся на internal listener контейнера.
- `docker compose up -d --wait` поднимает среду; bootstrap — `docker compose exec -T core /hosting bootstrap`.
- Graceful shutdown по SIGINT/SIGTERM: перестать принимать соединения, дождаться in-flight запросов (10s), остановить worker pool.

## 10. Стратегия тестирования и маппинг приёмки

| A001 | Как проверяется | Где |
|---|---|---|
| 01 | `go test -tags smoke ./tests/smoke` поднимает реальный Compose (`up -d --build --wait`), проверяет health/ready без внешних сервисов | `tests/smoke/compose_test.go` + `scripts/smoke.sh` |
| 02 | bootstrap выдаёт токен ровно один раз, повтор не сбрасывает; отозванный/просроченный токен → 401 | `tests/a001_02_bootstrap_test.go` |
| 03 | два аккаунта: create/list/get, перебор чужого ID → 404, PATCH чужого → 404 | `tests/a001_03_tenant_isolation_test.go` |
| 04 | рестарт процесса на том же `DATA_DIR`: аккаунты/сайты/scopes живы; повтор create с тем же ключом → прежний ответ | `tests/a001_04_restart_test.go` |
| 05 | неизвестный Host → 404; подмена `X-Forwarded-Host` от недоверенного peer → 404; management на site origin → 404; cross-origin Origin → 403 | `tests/a001_05_host_policy_test.go`, unit `internal/httpapi` |
| 06 | миграции идемпотентны; битая миграция → `/readyz` 503 и management 503; job с истёкшим lease перехвачен | `tests/a001_06_migrations_jobs_test.go` |
| 07 | логи и тела ошибок не содержат сырых токенов; `/metrics` недоступен на management listener; CI-команды зелёные | `tests/a001_07_no_leak_test.go`, `scripts/ci.sh` |

Unit-тесты (package-level): config (precedence/redaction), scope/token (hash, expiry, revoke, constant-time), slug/ID validation, error mapping, host normalization, idempotency (missing/invalid key, hash components), job claim/retry. Отдельно: конкурентные create/patch (`tests/concurrency_test.go`) — один сайт на повтор ключа и отсутствие lost update при параллельном изменении разных полей. Integration — реальная SQLite в `t.TempDir()`, `httptest.Server` с реальным стеком. Security — негативные сценарии выше. `-race` прогоняется в CI и локально.

## 11. Риски и открытые вопросы

| Риск/вопрос | Решение |
|---|---|
| Драйвер SQLite, durability, пул | ADR-0002, тесты параллельной записи |
| Формат credentials/роли/scope, отсутствие memberships | ADR-0003 |
| Границы origin и доверие forwarded headers | ADR-0004 |
| Семантика идемпотентности и replay | ADR-0005 |
| Граница «capabilities» и будущих расширений | ADR-0006 |
| Роль локального CLI (offline admin) | ADR-0007 |
| Lease/retry/dedup jobs | ADR-0008 |
| Precedence конфигурации и redaction | ADR-0009 |
| Лицензия проекта | решено (ADR-0001): `AGPL-3.0-only` для ядра, `Apache-2.0` для спецификаций, схем и SDK |
| Токен-хранение без KMS, шифрование backup | вне 001, ADR-0006/006 |
| Production TLS, DNS, домены | этап 006; в 001 только HTTP loopback |

## 12. Definition of Done этапа 001

1. `go build ./...`, `gofmt -l` пусто, `go vet ./...`, `go test ./...`, `go test -race ./...` — зелёные.
2. `docker compose up -d --wait` + smoke-сценарий (bootstrap → два аккаунта → сайты → рестарт → изоляция) проходит на Docker-хосте.
3. Все A001-01…A001-07 покрыты автоматическими тестами, отчёт о прогоне приложен.
4. OpenAPI/JSON Schema соответствуют реализованным маршрутам (контрактный тест).
5. README содержит команды запуска (локально и Compose), bootstrap и тестов; ADR оформлены.
6. Ни одна функция этапов 002+ не реализована; каталог возможностей сообщает их как `planned`.
7. `LICENSE`, `LICENSE-APACHE-2.0`, `specs/LICENSE`, `schemas/LICENSE`, `NOTICE` присутствуют, разделение лицензий соответствует ADR-0001 и проверяется тестом.
