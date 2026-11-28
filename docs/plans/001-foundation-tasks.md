# 001 — Foundation: декомпозиция на задачи

**Статус:** выполнено (см. отчёт в конце документа) · **План:** [001-foundation-technical-plan.md](./001-foundation-technical-plan.md)

Формат: `T-001` … `T-024`. Каждая задача имеет проверяемый результат. `FR` — требования [spec.md](../../specs/001-foundation/spec.md), `A001` — критерии приёмки. Задачи выполняются в указанном порядке; зависимости отмечены.

## Эпик A. Каркас репозитория и конфигурация

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-001 | Инициализировать Go-модуль, структуру каталогов (`cmd/server`, `cmd/cli`, `internal/{platform,security,storage,jobs,httpapi}`, `migrations`, `schemas`, `tests`), `.gitignore`, версионный `buildinfo` | `go build ./...` проходит; дерево соответствует FR-001 | — |
| T-002 | Конфигурация: JSON-файл + env + defaults, precedence, валидация при старте, redaction, `doctor`-вывод | FR-009; unit-тесты precedence/валидации/redaction | T-001 |
| T-003 | Контракт ошибок (`internal/httpapi/errors.go`): коды, маппинг HTTP, `details`, `request_id`; без SQL/stack | FR-008; unit-тест маппинга | T-001 |

## Эпик B. Storage и миграции

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-004 | SQLite: DSN, прагмы на каждое соединение (WAL, synchronous, busy_timeout, foreign_keys), пул, health-ping; ADR-0002 | FR-002/003; тест применения прагм к нескольким соединениям | T-001 |
| T-005 | Ревизионные миграции: embed `migrations/*.sql`, `BEGIN EXCLUSIVE`, checksum, идемпотентность, ошибка не валит процесс | FR-003; тесты повторного запуска и битой миграции | T-004 |
| T-006 | Начальная схема: `accounts`, `principals`, `tokens`, `sites`, `audit_events`, `jobs`, `idempotency_keys`, `schema_migrations` + индексы/CHECK. Без `domains`/`deployments` | FR-002; FR-002 «по мере использования» | T-005 |
| T-007 | Репозитории accounts/principals/tokens (транзакции, уникальность), конвертация времени UTC | FR-004/005 | T-006 |
| T-008 | Репозиторий sites (уникальный slug, фильтр по account), аудит в той же транзакции | FR-004/006/009 | T-006 |
| T-009 | Репозиторий идемпотентности (PK principal+operation+key, request_hash, status_code, resource_id) | FR-006 | T-006 |
| T-010 | Репозиторий jobs (claim с lease, complete/fail, dedup) | FR-010 | T-006 |

## Эпик C. Security и доменные сервисы

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-011 | Токены: генерация `crypto/rand`, формат, SHA-256 hash, prefix, scopes, expiry/revoke; ADR-0003 | FR-005; unit-тесты | T-007 |
| T-012 | `security.Principal`, `ScopeSet`, `Authenticator` (401/403), site-scoped credential, admin role; ADR-0003 | FR-004; unit-тесты scope/admin | T-011 |
| T-013 | `account.Service`: bootstrap (ровно один admin, без default password), создание владельца, выдача/отзыв токенов, аудит | FR-005; A001-02 | T-007, T-012 |
| T-014 | `sites.Service`: create/list/get/update, валидация slug/ID, tenant-проверка, потенциальный URL, аудит | FR-004/006; A001-03 | T-008, T-012 |
| T-015 | `capabilities` каталог: `core.*` ID, версия, статус, схема, ADR-0006; честный `planned` для 002+ | FR-012 | T-001 |
| T-016 | Job foundation: worker pool, lease/retry/dedup/backoff, recovery после истечения lease, graceful stop; ADR-0008 | FR-010; A001-06 | T-010 |

## Эпик D. HTTP API

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-017 | Маршрутизатор и middleware: request_id, структурные логи, recover, таймауты, body limit, rate limit, readiness guard | FR-009 | T-003, T-012 |
| T-018 | Host/origin policy: классификация management/site/unknown, запрет management на site origin, `Origin`/`Sec-Fetch-Site`, доверие forwarded headers только от CIDR (ADR-0004) | FR-007; A001-05 | T-017 |
| T-019 | Sites API: 4 endpoint’а, строгий JSON, DTO, идемпотентность на create/patch (ADR-0005), 404 для чужих | FR-006; A001-03, A001-04 | T-014, T-018 |
| T-020 | Health/readiness/metrics: `/healthz`, `/readyz` (storage+migrations), `/metrics` только internal listener | FR-009; A001-01, A001-06, A001-07 | T-017 |
| T-021 | Capabilities endpoint + OpenAPI 3.1 и JSON Schema; контрактный тест маршрутов | FR-008/012; DoD | T-019, T-015 |

## Эпик E. CLI

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-022 | CLI: `init`, `bootstrap`, `account create`, `token create/revoke`, `sites list/get`, `doctor`, `healthcheck`, `jobs enqueue-test`, `version`; offline-режим через те же сервисы (ADR-0007); одноразовый вывод секрета | FR-005; A001-02; ADR-0007 | T-013, T-019 |

## Эпик F. Доставка и приёмка

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-023 | Изолированный запуск Core и healthchecks: не-root процесс, read-only рабочий каталог, loopback-only публикация, санитизированный smoke-сценарий *(исторический контейнерный профиль заменён запуском двух бинарников; см. ADR-0030)* | FR-011; A001-01 | T-019, T-020 |
| T-024 | Тесты приёмки A001-01…07 (unit/integration/security/smoke), CI workflow (gofmt, vet, test, race, vulncheck), README с командами запуска, отчёт о прогоне | FR-012; A001-01…07; DoD | T-019…T-023 |

## Матрица трассировки требований

| Требование | Задачи | Тесты (пример) |
|---|---|---|
| FR-001 структура/слои | T-001, T-014 | `go list -deps` проверка отсутствия net/http в домене (архитектурный unit-тест) |
| FR-002 данные и ID | T-006, T-008, T-014 | `tests/a001_03_tenant_isolation_test.go` |
| FR-003 миграции/прагмы | T-004, T-005 | `tests/a001_06_migrations_jobs_test.go` |
| FR-004 RBAC/tenant | T-007, T-012, T-014 | `tests/a001_03…`, `tests/a001_02…` |
| FR-005 bootstrap/токены | T-011, T-013, T-022 | `tests/a001_02_bootstrap_test.go` |
| FR-006 sites API/idempotency | T-008, T-009, T-019 | `tests/a001_04_restart_test.go` |
| FR-007 origins | T-018 | `tests/a001_05_host_policy_test.go` |
| FR-008 ошибки/OpenAPI | T-003, T-021 | `internal/httpapi/errors_test.go`, `tests/contract_test.go` |
| FR-009 конфиг/health/аудит/лимиты | T-002, T-017, T-020 | `internal/platform/config/config_test.go`, `tests/a001_07_no_leak_test.go` |
| FR-010 jobs | T-010, T-016 | `tests/a001_06_migrations_jobs_test.go` |
| FR-011 Запуск (A001-01) | T-023, T-108 | `tests/a001_02_bootstrap_test.go`, `scripts/smoke-bare-metal.sh` |
| FR-012 capabilities/CI | T-015, T-024 | `tests/contract_test.go`, CI |

## Отчёт о выполнении

Все задачи T-001…T-024 выполнены. Результаты прогона тестов, команды запуска и известные ограничения — в [README.md](../../README.md) и [отчёте приёмки](../reports/001-acceptance-report.md).

Лицензия утверждена владельцем 2026-11-25 ([ADR-0001](../adr/0001-license.md)): `AGPL-3.0-only` для ядра, `Apache-2.0` для `SPECIFICATION.md`, `specs/`, `schemas/` и будущих SDK/примеров. Артефакты: `LICENSE`, `LICENSE-APACHE-2.0`, `specs/LICENSE`, `schemas/LICENSE`, `NOTICE`; проверка — `TestLicenseArtifacts`.
