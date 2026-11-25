# 004 — MCP: технический план реализации

**Статус:** реализован (A004-01…A004-07 пройдены) · **Дата:** 2026-11-25 · **Документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md) §6, 10, 12, [spec.md](../../specs/004-mcp/spec.md), планы [001](./001-foundation-technical-plan.md)–[003](./003-data-technical-plan.md)

Этап делает платформу управляемой агентом: MCP-сервер на management origin, 23 tool'а поверх тех же доменных сервисов, development contract и resources, stdio bridge для клиентов без HTTP-заголовков. Задачи — [004-mcp-tasks.md](./004-mcp-tasks.md), решения — ADR-0022/0023.

## 1. Границы

**Входит:** Streamable HTTP `/mcp` (stateless), bearer-аутентификация на каждый запрос, tool registry с типизированными схемами, structured errors, идемпотентность мутаций, confirmation-токены для удаления, resources `platform://…`, `get_development_contract`, CLI stdio bridge, тесты A004-01…A004-07, smoke-сценарий agent→URL.

**Не входит:** OAuth (отдельный ADR и compatibility gate), собственный LLM/чат, инструменты форм (005) и эксплуатации (006), legacy HTTP+SSE transport, загрузка файлов через MCP (только capability + CLI/HTTP), пользовательские плагины.

## 2. Transport и ревизия

- SDK: `github.com/modelcontextprotocol/go-sdk v1.8.0` (ADR-0022), protocol revisions `2025-06-18`, `2025-11-25`, `2026-07-28` (реализованы SDK и явно разрешены), транспорт — **Streamable HTTP**, режим `Stateless: true` + `JSONResponse: true`.
- Stateless означает: каждый HTTP-запрос несёт свой `Authorization: Bearer …`; `Mcp-Session-Id` не выдаётся и не принимается как credential; GET/DELETE → 405. Это прямое исполнение FR-062 («MCP session не является credential»).
- Endpoint `/mcp` живёт на management origin: origin policy, Host allowlist, readiness, rate limit и аутентификация — те же middleware, что у `/management/v1/*`. Site origin `/mcp` не обслуживает.
- Ограничения: тело запроса ≤ 1 MiB, таймаут tool call ≤ 30 s (контекст), ответы обрезаются до 256 KiB, лимиты страниц ≤ 100.

## 3. Авторизация и изоляция

- Principal берётся из bearer-токена в контексте запроса; `ServerFor(principal)` строит сервер с замыканиями на этот principal.
- Каждый tool вызывает доменный сервис, который сам проверяет scope и владельца (`site.Service.Get`, `deploy.*`, `content.*`). Прямого доступа к SQLite из tool-хендлеров нет — архитектурный тест.
- `site_id` обязателен в каждом tool'е (кроме platform/sites-list); session/default site не существует, поэтому «забыть проверить» нельзя.
- Чужой site/deployment/media ID → `not_found` без раскрытия существования.
- Scope-матрица: `sites:read` — list/get/records list/get/collections schema/media list/deployments list/get; `sites:write` — create/update/prepare/validate/publish/rollback/plan/apply/upsert/delete/media prepare/delete; `admin` не даёт обхода tenant-изоляции (проверка владельца выполняется всегда).

## 4. Набор tools (23)

| Группа | Tools |
|---|---|
| Platform | `get_capabilities`, `get_development_contract` |
| Sites | `create_site`, `list_sites`, `get_site`, `update_site` |
| Deployment | `prepare_deployment`, `validate_deployment`, `get_deployment`, `list_deployments`, `publish_deployment`, `rollback_deployment` |
| Schema | `list_collections`, `get_collection_schema`, `plan_schema_change`, `apply_schema_change` |
| Content | `list_records`, `get_record`, `upsert_records`, `delete_records` |
| Media | `prepare_media_upload`, `list_media`, `delete_media` |

Для каждого tool: типизированный `inputSchema` (структура Go + `jsonschema`-теги, required-поля, описания), `outputSchema`/`structuredContent`, аннотации `readOnlyHint`/`destructiveHint`/`idempotentHint`/`openWorldHint`. Ответы: компактный JSON без секретов; upload URL и токены редактируются в логах.

### Ошибки

```json
{"error":{"code":"invalid_bundle","message":"…","request_id":"req_…",
          "details":{"issues":[{"code":"missing_index","path":"public/index.html"}]},
          "retryable":false}}
```

`IsError: true` (ошибка видна агенту), текст — тот же JSON. `retryable=true` только для `rate_limit`, `unavailable`, `conflict` при повторной попытке с новым чтением состояния. Коды — те же, что в HTTP (`validation_failed`, `not_found`, `invalid_state`, `checksum_mismatch`, `stale_active_deployment`, `schema_conflict`, `unsupported_change`, `media_referenced`, …) плюс MCP-specific `confirmation_required`, `confirmation_invalid`.

### Идемпотентность и подтверждения

- Мутации принимают `idempotency_key`; сервер считает `sha256` канонического входа и передаёт в доменный слой (`site.Idempotency`, `deploy.Idempotency`). Повтор с тем же ключом возвращает исходный результат, другой payload → `conflict`.
- `delete_records` двухшаговый (FR-068): без `confirm_token` — dry-run с impact (`records`, `references`, `revision`) и подписанным токеном (HMAC-SHA256, TTL 5 минут, привязка к principal+site+collection+ids+revision); с токеном — удаление. Токен не расширяет полномочия: при смене ревизии/набора ids он недействителен.
- `rollback_deployment`/`publish_deployment` требуют `expected_active_deployment_id` (конфликт → `stale_active_deployment`).

## 5. Development contract и resources

`get_capabilities` возвращает каталог с реальными статусами (bundle/collections — available, forms/mcp-oauth/analytics — planned) и лимитами.

`get_development_contract` возвращает:

```json
{
  "platform": {"version":"dev","mcp_protocol":["2025-06-18","2025-11-25","2026-07-28"],"transport":"streamable-http"},
  "bundle": {"schema_version":1,"layout":["manifest.json","public/","backend/collections.json"],"limits":{...}},
  "api": {"versions":{"management":"v1","public_data":"v1"},"openapi":"platform://openapi/management-v1"},
  "workflow": ["create_site","build locally","zip + sha256","prepare_deployment","HTTP upload","validate_deployment","publish_deployment","GET url"],
  "errors": [{"code":"…","retryable":false}],
  "policies": {"seo":"…","analytics":"planned","security":"…"},
  "resources": {"instructions":"platform://instructions","examples":["platform://examples/plain-html", …]}
}
```

Resources (versioned, читаются из embedded-файлов текущей сборки): `platform://instructions`, `platform://schema/bundle/v1`, `platform://schema/collections/v1`, `platform://openapi/management-v1`, `platform://examples/plain-html`, `platform://examples/astro`, `platform://examples/vite`. Те же материалы доступны через tool, поэтому клиент без resources не блокирован.

## 6. CLI stdio bridge

`hosting mcp serve --api <url> [--token …]` — построчный JSON-RPC прокси stdio→Streamable HTTP: читает сообщения из stdin, отправляет POST `/mcp` с bearer из `--token`/`HOSTING_API_TOKEN`, пишет ответ в stdout. Секрет не попадает в argv по умолчанию (env), не логируется. Это позволяет использовать MCP-клиенты без поддержки HTTP-заголовков (FR-062), не дублируя tool-логику.

## 7. Конфигурация

| Переменная | Default | Смысл |
|---|---|---|
| `MCP_ENABLED` | true | включить `/mcp` |
| `MCP_MAX_REQUEST_BYTES` | 1 MiB | лимит тела запроса |
| `MCP_TOOL_TIMEOUT` | 30s | таймаут одного tool call |
| `MCP_MAX_RESPONSE_BYTES` | 256 KiB | обрезка ответов |
| `MCP_CONFIRM_TTL` | 5m | срок confirmation-токена |
| `MCP_PAGE_SIZE` | 50 | страница list-операций |

## 8. Тесты (A004)

| ID | Проверка |
|---|---|
| A004-01 | SDK-клиент: initialize, tools/list, tools/call; несовместимая версия протокола и битый JSON → корректные ошибки; GET/DELETE → 405 |
| A004-02 | Contract → create_site → prepare → HTTP upload → validate → publish → реальный GET URL; без серверной сборки |
| A004-03 | `upsert_records` через MCP виден в public API и совпадает с management HTTP |
| A004-04 | Матрица scopes по всем tools; два владельца; чужие ID → not_found |
| A004-05 | Invalid bundle → структурированные issues; повтор create/publish не дублирует; stale revision видим |
| A004-06 | delete без токена → confirmation_required + impact; токен привязан; секреты не в логах/аудите |
| A004-07 | Contract отражает реальные capabilities; planned-функции не заявлены готовыми |

Unit: схемы tools, error mapping, confirmation signer, contract/resource content. Integration: полный цикл через httptest + SDK-клиент, stdio bridge. Contract test: число tools и scopes совпадают с реестром; архитектурный тест запрещает SQLite в mcpapi.

## 9. DoD

1. A004-01…A004-07 покрыты автотестами; `gofmt`, `vet`, `test`, `-race`, `govulncheck` зелёные.
2. Реальный MCP-клиент (SDK) проходит полный сценарий agent→URL; stdio bridge проверен.
3. Документация подключения (Claude Code/иные token-capable клиенты, Cursor, stdio bridge), примеры запросов, development contract.
4. Capabilities и contract не заявляют нереализованное; OAuth явно не поддержан.
5. README, ADR, отчёт приёмки 004 обновлены.