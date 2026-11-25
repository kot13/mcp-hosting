# Отчёт о приёмке этапа 004 — MCP

**Дата:** 2026-11-25 · **Версия кода:** `dev` (рабочее дерево) · **Статус:** A004-01…A004-07 пройдены

## Окружение и версии

| Компонент | Значение |
|---|---|
| Хост | macOS (Darwin 25.6.0, arm64), Docker Desktop 29.6.1, Compose v5.2.0 |
| Go | 1.26.11 |
| MCP SDK | `github.com/modelcontextprotocol/go-sdk v1.8.0` (единственная новая зависимость этапа; транзитивно `google/jsonschema-go`, `segmentio/*`) |
| Ревизии протокола | `2025-06-18`, `2025-11-25`, `2026-07-28` (явно разрешены; 2024-11/2025-03 отклоняются) |
| Транспорт | Streamable HTTP, `stateless`, `JSONResponse`, endpoint `POST /mcp` на management origin |
| Проверенный клиент | официальный Go SDK-клиент (`mcp.Client` + `StreamableClientTransport`) в автотестах |

## Команды и результаты

```bash
scripts/ci.sh      # gofmt, vet, build, test, -race, govulncheck
scripts/smoke.sh   # Compose: MCP discovery/contract + deploy + data через Caddy
```

| Проверка | Результат |
|---|---|
| `gofmt -l` / `go vet ./...` / `go build ./...` | чисто |
| `go test ./...` | **14 packages ok, 167 test-функций, 292 PASS (с подтестами), 0 FAIL** |
| `go test -race ./...` | все пакеты `ok` |
| `govulncheck ./...` | `No vulnerabilities found.` |
| Compose smoke | **PASS, 56.5 s**: health, bootstrap, MCP `tools/list` и `get_development_contract` через Caddy, deploy/rollback, data CRUD, публичное чтение, изоляция, рестарт |

## Критерии приёмки

| ID | Критерий | Результат | Доказательство |
|---|---|---|---|
| A004-01 | Поддерживаемый клиент проходит initialize/discovery и вызывает tools; несовместимые версии и невалидные сообщения обрабатываются корректно | **PASS** | `TestA004_01_InitializeAndDiscovery` (23 tools, resources, вызов tool), `TestA004_01_TransportNegatives` (битый JSON, нет токена, site-origin, GET/DELETE, чужой `MCP-Protocol-Version`), `TestA004_01_Cancellation` |
| A004-02 | Агент получает contract, публикует fixture с API-данными, проверяет URL; без серверной сборки и ручной правки nginx/CI | **PASS** | `TestA004_02_AgentPublishesFixture` (contract → create → prepare → PUT → validate → publish → реальный GET), `TestA004_02_DataFlowThroughMCP` (schema/records через MCP) |
| A004-03 | Изменение через MCP видно в public API без релиза; тот же результат через management HTTP | **PASS** | `TestA004_03_MCPMutationVisibleInPublicAPI`, `TestA004_03_DeploymentAndSiteParity` |
| A004-04 | Токены с разными scopes и два владельца проверены для всех tools; чужие ID не раскрываются | **PASS** | `TestA004_04_ScopesAreEnforced` (12 мутаций с read-only токеном → `forbidden`), `TestA004_04_TenantIsolation` (10 tools → `not_found`, без утечки идентификаторов) |
| A004-05 | Invalid bundle даёт исправимые ошибки; повтор publish/create не дублирует; конфликт revision видим | **PASS** | `TestA004_05_InvalidBundleIsActionable` (issues с `code`/`path`), `TestA004_05_IdempotentMutations` (create/publish replay, conflict при другом payload), `TestA004_05_StaleRevisionIsVisible` (stale/retryable, идемпотентный apply, destructive diff, superseded publish) |
| A004-06 | Удаление без подтверждения отклоняется; токены, upload URL и PII не появляются в audit/logs | **PASS** | `TestA004_06_DeleteRequiresConfirmation` (dry-run, impact, подделка/расширение ids/смена ревизии), `TestA004_06_DeletionRequiresSamePrincipal` (привязка к principal, tenant-изоляция), `TestA004_06_NoSecretsInLogsOrAudit` |
| A004-07 | Contract и tools соответствуют реальным capabilities; planned-функции не заявлены | **PASS** | `TestA004_07_ContractMatchesImplementation` (набор tools = реестр, статусы capabilities, политики, коды ошибок, лимиты), `TestA004_07_EmbeddedResourcesMatchRepo` (drift), `TestA004_07_ProtocolVersionIsSupported` |

### Проверенные негативные сценарии

- **Транспорт:** нет токена → 401; site-origin `/mcp` → 404; GET/DELETE → 405/404; неизвестная ревизия протокола → 400; битый JSON → JSON-RPC error, сервер остаётся работоспособным.
- **Scopes:** read-only токен не может создать сайт, изменить его, готовить деплой, планировать/применять схему, писать/удалять записи, готовить/удалять медиа — `forbidden` без ретраев.
- **Изоляция:** второй владелец не видит чужой сайт/коллекции/записи/деплой/медиа; ответы `not_found` не содержат идентификаторов и имён.
- **Идемпотентность:** повтор `create_site`/`publish_deployment` с тем же ключом не создаёт дубликатов; другой payload с тем же ключом → `conflict`; повтор `apply_schema_change` возвращает ту же ревизию.
- **Ошибки:** невалидный bundle даёт `validation.errors[]` с `code`/`path`/`message`; ZIP-slip отклоняется; `invalid_state` содержит подсказку; `stale_schema_revision` помечен retryable.
- **Подтверждения:** dry-run не удаляет; подделанный токен, расширенный набор ids, смена ревизии и другой principal отклоняются; повторное подтверждение не удаляет больше записей.
- **Секреты:** upload token, confirmation token и bearer не появляются в логах (путь `/management/v1/uploads/<token>` редактируется, SDK-логгер ограничен Info) и в audit.

## Что реализовано

- `/mcp` на management origin: Streamable HTTP, stateless, JSON-ответы, лимиты тела/таймаута/размера ответа.
- 23 tool'а с типизированными input-схемами, structured output, аннотациями (`readOnlyHint`, `destructiveHint`, `idempotentHint`).
- Structured errors `{code, message, request_id, details, retryable}`; исправимые подсказки для агента.
- Идемпотентность мутаций через `idempotency_key` с каноническим хэшем аргументов.
- Двухшаговое удаление записей с HMAC-токеном (principal/site/collection/ids/revision/expiry).
- Development contract: версии, лимиты, workflow, коды ошибок, политики, список tools, ссылки на resources.
- Resources `platform://…` (инструкции, схемы Bundle/Collections, OpenAPI, три примера) через `go:embed`.
- CLI stdio bridge `hosting mcp serve` (секрет из env, JSON-RPC ошибки при недоступности Core).
- Аудит контентных мутаций в доменном слое; редактирование одноразовых токенов в request-логах.
- Документация подключения (Claude Code/Cursor/любые token-capable клиенты, stdio bridge).

## Ограничения и риски

1. **OAuth не поддерживается** и явно не заявлен. Клиенты, требующие remote OAuth (часть hosted-клиентов), не подключатся до отдельного ADR и compatibility gate.
2. **Stateless-режим:** server→client notifications не доставляются, SSE/resumability отсутствуют; клиент перечитывает `tools/list`.
3. **Legacy HTTP+SSE не поддерживается.**
4. **MCP не передаёт файлы:** ZIP и медиа загружаются по выданному upload URL через терминал/CLI; чаты без файлового/сетевого доступа несовместимы.
5. **Проверенная совместимость** ограничена официальным Go SDK-клиентом в CI; Claude Code/Cursor/Codex проверены по дизайну (HTTP + bearer), но не в автоматических тестах.
6. **Tools не включают формы (005) и эксплуатацию (006)** — соответствующие возможности в каталоге `planned`.
7. **`delete_records`** ограничен 100 явными ID; bulk по фильтру/тексту не поддерживается (осознанно).
8. **Rate limit** общий с management HTTP (по principal), отдельного MCP-бюджета нет.
9. **Stateless-сессии** означают полную аутентификацию на каждый вызов — дополнительный round-trip к БД, что приемлемо для MVP, но измерений под нагрузкой нет (этап 007).

## Воспроизведение

```bash
scripts/ci.sh
scripts/smoke.sh
docker compose -f deploy/compose.yaml up -d --build --wait
docker compose -f deploy/compose.yaml exec -T core /hosting bootstrap --json
# tools/list и get_development_contract через POST /mcp с bearer-токеном
# затем create_site → prepare_deployment → PUT upload → validate → publish → GET URL
docker compose -f deploy/compose.yaml down -v
```