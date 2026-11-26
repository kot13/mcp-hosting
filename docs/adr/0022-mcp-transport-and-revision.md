# ADR-0022 — MCP: ревизия протокола, транспорт и матрица клиентов

**Статус:** принято · **Дата:** 2026-11-25 · **Требования:** FR-061, FR-062; A004-01

## Контекст

Нужно, чтобы coding agent публиковал и обновлял сайт по стандартному протоколу, а не по самодельному RPC. Требуется зафиксировать SDK, поддерживаемые ревизии MCP, транспорт, модель сессии/аутентификации и честно перечислить клиентов, с которыми проверена совместимость. Ошибка здесь означает либо несовместимость с клиентами, либо скрытую дыру в авторизации (сессия как credential).

## Решение

1. **SDK.** `github.com/modelcontextprotocol/go-sdk v1.8.0` — официальный Go SDK, единственная новая зависимость этапа 004 (плюс транзитивные `google/jsonschema-go`, `segmentio/*`). Собственный JSON-RPC не пишется.
2. **Транспорт.** Streamable HTTP на management origin по пути `/mcp`, режим **stateless** (`StreamableHTTPOptions.Stateless = true`) с `JSONResponse = true`. GET/DELETE возвращают 405 — серверных SSE-потоков и resumability в 004 нет.
3. **Ревизии протокола.** Поддерживаются `2025-06-18`, `2025-11-25` и `2026-07-28` (все реализованы SDK; набор явно сужен через `ServerOptions.SupportedProtocolVersions`, ревизии 2024-11-05/2025-03-26 отклоняются). Более старые ревизии, включая legacy HTTP+SSE, не поддерживаются: initialize с несовместимой версией отклоняется с `unsupported_protocol_version`, и клиент обязан выбрать поддерживаемую. `initialize`/`tools/list`/`tools/call`/`resources/list`/`resources/read`/`ping` — обязательный минимум.
4. **Сессия ≠ credential.** Каждый HTTP-запрос к `/mcp` проходит обычную bearer-аутентификацию (`Authorization: Bearer mch_…`) и rate limit; `Mcp-Session-Id` не выдаётся. Principal, собранный из токена, замыкается в сервере, который обслуживает конкретный запрос. Это исключает ситуацию «сессия пережила отзыв токена».
5. **Origin/Host.** `/mcp` доступен только на management origin: site-origin запрос получает 404; Host должен входить в `MANAGEMENT_HOSTS`; readiness обязательна. Токены принимаются только в заголовке (не в query/URI), логируют только `token_prefix`.
6. **Ограничения.** тело ≤ 1 MiB (`MCP_MAX_REQUEST_BYTES`), таймаут tool call 30 s, ответ ≤ 256 KiB, страницы ≤ 100. Таймаут и отмена пробрасываются в контекст доменных вызовов.
7. **Матрица клиентов (проверено/не проверено).**
   - Проверено автотестами: официальный Go SDK-клиент (`mcp.Client` + `StreamableClientTransport`) — initialize, tools/list, tools/call, resources/read.
   - Поддерживается по дизайну (токен в заголовке, HTTP): Claude Code, Cursor, Codex CLI, Continue и любые token-capable MCP-клиенты с Streamable HTTP.
   - Не поддержано и не заявлено: клиенты, требующие OAuth/remote authorization server; legacy SSE-only клиенты; чаты без файлового/сетевого доступа (см. §6.4 спецификации). Для клиентов без HTTP-заголовков есть stdio bridge (ADR-0023 §6).
8. **OAuth.** Не реализуется в 004 и не симулируется. Отдельный ADR + compatibility gate потребуются до любых заявлений о поддержке OAuth-клиентов; до этого remote-режим — только HTTPS с токеном (TLS — этап 006).

## Почему так

| Вариант | Почему нет |
|---|---|
| Собственный JSON-RPC «по мотивам MCP» | прямо запрещено FR-061, ломает совместимость |
| Stateful-сессии с `Mcp-Session-Id` как носителем auth | сессия переживает отзыв токена, нарушает FR-062 |
| Legacy HTTP+SSE | лишняя поверхность и поддержка; SDK её не требует |
| OAuth «заглушкой» | ложное заявление о совместимости, запрещено |
| Отдельный порт для MCP | второй origin обходит единые policy/audit/rate limit |

## Последствия

- Каждый tool call — отдельный HTTP-запрос с полной аутентификацией: медленнее stateful-сессий на round-trip, зато нет утечки сессий и проще горизонтальное масштабирование.
- Server→client notifications (например `notifications/tools/list_changed`) в stateless-режиме не доставляются; клиент должен перечитывать `tools/list`. Реестр tools статический на время сборки.
- Клиенты, которым нужен SSE, не смогут подключиться; это осознанное ограничение 004.
- SDK — единственная новая внешняя зависимость; `govulncheck` и SBOM-шаги (007) её учитывают.

## Проверка

`tests/a004_01_protocol_test.go`: Go SDK-клиент проходит initialize/list/call; несовместимая версия и битый JSON дают корректные ошибки; GET/DELETE → 405; site-origin `/mcp` → 404; без токена → 401. `tests/a004_04_scopes_test.go`: токен без scope получает `forbidden`, чужой токен не видит ресурсы.

## Совместимость с этапом 009

ADR-0031 расширяет `get_development_contract` обратно совместимо: добавляются optional-аргументы `profile`/`topics`/`response_mode`/`known_knowledge_digest`/`locale` и поля ответа `contract_version`/`knowledge_revision`/`knowledge_digest`/`runtime`/`topics`/`project_instructions`/`unchanged`. Вызов с `{}` и существующие поля/URI сохраняются минимум одну major-версию `contract_version`. Новые versioned resources (`platform://knowledge/v1/<topic>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1`) добавляются без изменения транспорта/авторизации; `platform://instructions` переопределяется как короткий bootstrap.
