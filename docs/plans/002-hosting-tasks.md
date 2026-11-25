# 002 — Hosting: декомпозиция на задачи

**Статус:** выполнено · **План:** [002-hosting-technical-plan.md](./002-hosting-technical-plan.md)

Нумерация продолжает этап 001. `FR` — [spec.md](../../specs/002-hosting/spec.md), `A002` — критерии приёмки. Задачи выполняются сверху вниз; зависимости указаны.

## Эпик A. Данные и конфигурация

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-025 | Миграция 0002: `deployments`, `platform_settings`, поля `sites.active/previous_deployment_id`, `status ∈ {unpublished,published}` с пересборкой таблицы и сохранением данных | FR-023/027; ADR-0010 | T-005 (001) |
| T-026 | Storage: repo deployments/settings, расширение scan site, CAS-операции, выборки по site/slug, проверка upload-токена | FR-023/024/027 | T-025 |
| T-027 | Config 002: лимиты bundle/upload/preview/retention/concurrency/disk reserve, валидация, redaction; unit-тесты | FR-026/032; ADR-0009 | T-002 |

## Эпик B. Bundle и безопасность архива

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-028 | `manifest v1`: Go-структура, strict-декодер, JSON Schema `schemas/website-bundle/manifest-v1.schema.json`, drift-тест struct↔schema | FR-021; ADR-0012 | T-001 |
| T-029 | Политика путей/типов: нормализация, `..`/абсолютные/Windows/NUL/дубликаты (в т.ч. case-fold), symlink/hardlink/спецфайлы, вложенные архивы, MIME allowlist/deny, reserved-пути | FR-022/026/030; ADR-0011 | T-028 |
| T-030 | ZIP-инспекция и извлечение: лимиты файлов/байт/файла/ratio, счёт фактически прочитанных байт, staging, `files.json`, `fsync`, отчёт валидации `{code,path,message,severity}`; unit + граничные тесты | FR-025/026/027; A002-03 | T-029 |
| T-031 | Capability-gating: `backend`/`backend/` и `features` вне 002 → явные ошибки/предупреждения, без эмуляции | FR-021; A002-01 | T-028 |
| T-032 | Три фикстуры: plain HTML, Astro static, Vite build (+ README об внешней сборке), helper упаковки в ZIP | A002-01; DoD | T-028 |

## Эпик C. Deploy pipeline

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-033 | `deploy.Service`: prepare (disk preflight, scoped token, TTL), upload (streaming, hash, лимит, идемпотентность), state machine, аудит | FR-023/024/032; A002-03 | T-026/T-027/T-030 |
| T-034 | validate: CAS `uploaded→validating`, распаковка/материализация релиза, `ready/failed`, отчёт, очистка staging | FR-025/026/027; A002-01/03 | T-033 |
| T-035 | publish/rollback: `BEGIN IMMEDIATE`, CAS по `expected_active_deployment_id`, атомарная смена active/previous/superseded, идемпотентность, аудит | FR-027/028; A002-04 | T-034 |
| T-036 | Recovery и cleanup: stale `pending/uploaded/validating/publishing`, проверка целостности active, fallback на previous, retention/GC (не трогать active/previous), job `core.deployment.cleanup` | FR-026/027/028; A002-05/07 | T-035 |
| T-037 | Preview: `platform_settings` ключ, HMAC-токен (site+deployment+exp), выдача URL, проверка, noindex/no-store | FR-029; A002-06 | T-035 |

## Эпик D. HTTP и serving

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-038 | Deployment endpoints (prepare/list/get/validate/publish/rollback/preview), upload endpoint, новые коды ошибок, DTO, идемпотентность, лимит upload | FR-023/024/025/029 | T-033…T-037 |
| T-039 | Static serving: маршрутизация по Host/slug, clean URLs + redirect, 404-страница, MIME, ETag/304/Last-Modified, cache policy, reserved paths, GET/HEAD, защита путей | FR-030/031/032; A002-02 | T-034 |
| T-040 | Preview serving (`/_platform/preview/<token>/...`), отсутствие production-write, метрики/логи | FR-029; A002-06 | T-037/T-039 |
| T-041 | Site DTO: `published/unpublished`, `active_deployment_id`, public URL; обновление контрактных тестов | FR-006/030 | T-026 |

## Эпик E. CLI и контракты

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-042 | CLI: `bundle validate`, `deploy` (prepare→upload→validate→publish), `deployments list`, `rollback` через management API (ADR-0015) | DoD; E2E | T-038 |
| T-043 | OpenAPI 3.1 + JSON Schema (deployment/validation/preview), обновление contract-тестов (маршруты, коды, поля) | FR-023/025 | T-038 |
| T-044 | Метрики upload bytes/duration/failures, аудит всех переходов, документация формата Bundle (README/schemas) | FR-032 | T-038 |

## Эпик F. Приёмка

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-045 | Тесты A002-01…A002-07 (fixtures, serving, безопасность архива, CAS/rollback, recovery, preview, изоляция/cleanup) | A002 | T-030…T-044 |
| T-046 | Fault injection: disk full (инъекция), ошибка записи, битый checksum, «crash»-состояния; прогон `-race` | A002-03/05 | T-045 |
| T-047 | Compose smoke: deploy реального ZIP через Caddy, отдача сайта, rollback; обновление `scripts/smoke.sh` | DoD | T-046 |
| T-048 | Отчёт приёмки 002, README (команды/лимиты/формат), обновление статуса этапов, финальный прогон CI | DoD | T-047 |

## Матрица трассировки

| Требование | Задачи |
|---|---|
| FR-021 manifest/schema/backend | T-028, T-031, T-043 |
| FR-022 отсутствие build/исполнения | T-029, T-030, T-039 |
| FR-023 endpoints/prepare | T-033, T-038, T-043 |
| FR-024 upload credential/hash | T-033, T-038, T-042 |
| FR-025 состояния/ошибки/идемпотентность | T-033, T-034, T-035, T-038 |
| FR-026 безопасная распаковка/квоты/cleanup | T-029, T-030, T-036 |
| FR-027 immutable release/CAS/journal | T-025, T-034, T-035, T-036 |
| FR-028 rollback/retention | T-035, T-036 |
| FR-029 preview | T-037, T-038, T-040 |
| FR-030 routing/reserved | T-039 |
| FR-031 404/ETag/304/cache | T-039 |
| FR-032 security/quota/audit/metrics | T-027, T-033, T-039, T-044 |

## Отчёт о выполнении

Все задачи T-025…T-048 выполнены. Итоговый прогон: 106 test-функций, 194 PASS, 0 FAIL; `-race` и `govulncheck` чистые; Compose smoke с deploy/serve/rollback — PASS. Команды, фактические результаты, покрытие A002-01…A002-07 и ограничения — в [отчёте приёмки 002](../reports/002-acceptance-report.md) и [README](../../README.md).

Отклонения от исходного плана по ходу реализации:

- миграция 0002 добавляет `sites.active_deployment_id/previous_deployment_id` через `ALTER TABLE`, а не пересобирает таблицу: пересборка ломает FK `tokens.site_id`; `status` остаётся legacy, `published` вычисляется API (ADR-0010);
- cleanup запускается синхронно при старте и после операций, а не отдельным периодическим job’ом; job `core.deployment.cleanup` зарегистрирован для операторских сценариев;
- upload-токен сохраняется после загрузки до истечения срока, чтобы повтор тех же байтов был безопасным и идемпотентным (ADR-0013).
