# 004 — MCP: декомпозиция на задачи

**Статус:** выполнено · **План:** [004-mcp-technical-plan.md](./004-mcp-technical-plan.md)

## Эпик A. Транспорт и авторизация

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-074 | Подключить Go MCP SDK, ADR ревизии/клиентов, endpoint `/mcp` на management origin (stateless, JSON response) | FR-061 | T-030 |
| T-075 | Аутентификация на каждый запрос, principal per server, Origin/Host/readiness/rate limit, лимиты тела/таймаута | FR-062 | T-074 |
| T-076 | Архитектурный контроль: tool-хендлеры не открывают SQLite, используют доменные сервисы; `site_id` в каждом tool | FR-063 | T-075 |

## Эпик B. Tools

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-077 | Platform: `get_capabilities`, `get_development_contract` | FR-064/065 | T-075 |
| T-078 | Sites: `create_site`, `list_sites`, `get_site`, `update_site` | FR-067 | T-077 |
| T-079 | Deployment: `prepare_deployment`, `validate_deployment`, `get/list_deployment`, `publish_deployment`, `rollback_deployment` | FR-067/069 | T-078 |
| T-080 | Schema/content: `list_collections`, `get_collection_schema`, `plan_schema_change`, `apply_schema_change`, `list_records`, `get_record`, `upsert_records`, `delete_records` | FR-067/068 | T-079 |
| T-081 | Media: `prepare_media_upload`, `list_media`, `delete_media` | FR-067 | T-080 |
| T-082 | Structured errors (`code/message/request_id/details/retryable`), редактирование секретов в логах | FR-067 | T-077 |

## Эпик C. Идемпотентность и подтверждения

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-083 | Idempotency-Key для create/update/prepare/validate/publish/rollback/upsert/delete | FR-068 | T-080 |
| T-084 | Confirmation tokens: dry-run impact + HMAC-токен (principal/site/action/target/revision/expiry), повторное подтверждение не расширяет полномочия | FR-068; A004-06 | T-083 |
| T-085 | Expected revision/active id для schema и publish; конфликты как исправимые ошибки | A004-05 | T-084 |

## Эпик D. Contract, resources, bridge

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-086 | `get_development_contract`: версии, лимиты, workflow, ошибки, политики, примеры | FR-065 | T-077 |
| T-087 | Resources `platform://instructions`, `…/schema/bundle/v1`, `…/schema/collections/v1`, `…/examples/{plain-html,astro,vite}`, `…/openapi/management-v1` | FR-065 | T-086 |
| T-088 | CLI stdio bridge `hosting mcp serve` с секретом из env, без дублирования tool-логики | FR-062 | T-074 |
| T-089 | Документация подключения (token-capable клиенты, Cursor, Claude Code, bridge), примеры | DoD | T-087 |

## Эпик E. Приёмка

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-090 | Тесты A004-01…A004-07 через реальный SDK-клиент (initialize, list, call, негативы) | A004 | T-077…T-088 |
| T-091 | E2E fixture workflow: contract → site → ZIP → prepare/upload/validate/publish → GET URL → upsert → public API | A004-02/03 | T-090 |
| T-092 | Contract-тест: tools/scopes/annotations соответствуют реестру и capabilities; planned не заявлены | A004-07 | T-090 |
| T-093 | Отчёт приёмки 004, README, Compose smoke (JSON-RPC через Caddy), финальный CI | DoD | T-091/T-092 |

## Матрица трассировки

| Требование | Задачи |
|---|---|
| FR-061 транспорт/ревизия | T-074 |
| FR-062 auth/scopes/bridge | T-075, T-088 |
| FR-063 один доменный слой | T-076 |
| FR-064 capabilities | T-077 |
| FR-065 contract/resources | T-086, T-087 |
| FR-066 агентские инструкции | T-087, T-089 |
| FR-067 схемы/ошибки | T-078–T-082 |
| FR-068 идемпотентность/подтверждения | T-083–T-085 |
| FR-069 upload capability | T-079 |

## Отчёт о выполнении

Все задачи T-074…T-093 выполнены; A004-01…A004-07 покрыты автотестами через реальный Go SDK-клиент, Compose smoke проверяет MCP через Caddy.

Уточнения по ходу реализации:

- SDK v1.8.0 поддерживает ревизии до `2026-07-28`; набор явно сужен до `2025-06-18`, `2025-11-25`, `2026-07-28`, ревизии 2024-11 и 2025-03 отклоняются (ADR-0022 §3).
- Scope-проверки выполняются в MCP-адаптере до вызова домена, потому что доменные сервисы этапа 003 не принимают principal (HTTP-слой проверял scope middleware). Tenant-изоляция остаётся в домене (`site.Service.Get`).
- Confirmation-токены привязаны к principal, а не к конкретному токену: две credentials одного аккаунта — один principal, что соответствует модели 001.
- Обнаружена и исправлена утечка одноразовых токенов в request-логи (`/management/v1/uploads/<token>` и `media-uploads`): путь теперь редактируется, SDK-логгер ограничен уровнем Info.
- Аудит контентных мутаций добавлен в доменный слой (`content.Options.Audit` → `store.InsertAudit`), actor/request id передаются через контекст адаптерами.
- `plan_schema_change` принимает декларацию как JSON-объект (а не `json.RawMessage`, который SDK выводит как массив байт).
- Исправлен баг diff: снятие `max_length` теперь трактуется как ослабление (ранее — как ужесточение).
- Ресурсы контракта встроены через `go:embed` (копии в `internal/platform/mcpapi/assets`), drift-тест сверяет их с `schemas/`.