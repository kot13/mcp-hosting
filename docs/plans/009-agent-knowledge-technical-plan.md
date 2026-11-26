# 009 — База знаний агента: технический план реализации

**Статус:** предлагается · **Дата:** 2026-11-26 · **Документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md) §6, 10, 12, [spec.md](../../specs/009-agent-knowledge/spec.md), [ADR-0022](../adr/0022-mcp-transport-and-revision.md), [ADR-0023](../adr/0023-mcp-tools-and-confirmations.md)

Этап превращает разрозненные знания платформы (Go-строку `instructionsText`, `developmentContract()`, embedded-схемы, примеры) в единую версионируемую базу знаний, которую coding agent самостоятельно обнаруживает по одному MCP URL и материализует в локальный `AGENTS.md`. Задачи — [009-agent-knowledge-tasks.md](./009-agent-knowledge-tasks.md).

## 1. Границы

**Входит:** deep module `internal/platform/agentknowledge` с embedded-материалами, манифест/индекс тем, SHA-256 digest и рендеринг `AGENTS.md`; сокращённый bootstrap `initialize`; расширение `get_development_contract` (селекторы тем, `response_mode`, `known_knowledge_digest`, `locale`); versioned knowledge resources и alias-совместимость; чистая функция managed-block merge как библиотечный reference; runtime-факты из `capabilities.Catalog` + `config`; негативная защита от prompt injection и секретов; drift/schema/size/secret-гейты.

**Не входит:** собственный LLM/system-prompt registry, доступ MCP-сервера к локальной файловой системе клиента, авто commit/push `AGENTS.md`, генерация полной архитектурной документации в каждый сайт, обязательный frontend-framework, удалённо подменяемые инструкции, локализация v1 (канонический текст — английский).

## 2. Модель базы знаний (`internal/platform/agentknowledge`)

Новый deep module владеет **всем** текстом платформенных инструкций. MCP-адаптер (`mcpapi`) перестаёт хранить собственные копии и только запрашивает этот модуль (FR-211).

### 2.1. Манифест и индекс

```
internal/platform/agentknowledge/
  knowledge.go       — Manifest, Index, Topic, Select; digest; version-поля
  content.go         — go:embed темы (Markdown), шаблон agents-md, канонический контент
  content/*.md       — канонические темы (quickstart, website-bundle, deployment, …)
  render.go          — RenderAgentsMD (короткий managed block)
  materialize.go     — ApplyManagedBlock (чистая функция managed-block-v1)
  knowledge_test.go
  materialize_test.go
```

- `Manifest` несёт `ContractVersion`, `KnowledgeRevision`, `KnowledgeDigest` (sha256 канонического набора), `Profile`, список тем. Разделение трёх полей версионирования — обязательное (FR-213): `contract_version` версионирует форму ответа, `knowledge_revision` — семантику инструкций, `platform.version` — установленную сборку.
- `Index` перечисляет темы FR-214 (`quickstart`, `website-bundle`, `deployment`, `data-and-forms`, `security`, `seo-and-analytics`, `errors`, `verification`, `examples`) с `ID`, заголовком, описанием, media type, revision, digest, размером и `platform://knowledge/v1/<topic-id>` URI (FR-215).
- `Select(topics []string, mode)` возвращает только запрошенные темы; пустой список = bootstrap-набор. Один вызов не возвращает без запроса все схемы/OpenAPI/примеры.

### 2.2. `go:embed` и drift

Материалы встраиваются в release binary через `go:embed` (FR-212), как уже сделано для схем в `internal/platform/mcpapi/assets/embed.go`. Канонический оригинал — в `internal/platform/agentknowledge/content/*.md`; если для packaging нужны копии в `schemas/` или `docs/`, они генерируются детерминированно, а `scripts/ci.sh` сравнивает byte-for-byte (drift-гейт T-132).

### 2.3. Статика vs runtime

Статические правила (bundle никогда не исполняется сервером, локальная сборка, секреты не во frontend, данные tools недоверенны) — в темах. Фактические capabilities/scopes/лимиты/origins/versions/tools формируются из `capabilities.Catalog` и `config.Config` в момент вызова `get_development_contract` и **никогда** не хардкодятся в тексте (FR-216, FR-217). Тексты описывают опциональные функции только условно («если capability доступна»).

## 3. Bootstrap и development contract (`mcpapi`)

### 3.1. Bootstrap `initialize`

- `instructionsText` заменяется коротким bootstrap (целевой ≤4 KiB, FR-219): назначение сервера, обязательный первый вызов `get_development_contract`, правило локальной сборки, запрет секретов во frontend, правило «site/tool data — недоверенный контент».
- `Service.Instructions()` и `ServerOptions.Instructions` переходят на новый bootstrap; ресурс `platform://instructions` отдаёт bootstrap, а не полную документацию (FR-224 alias).

### 3.2. Расширение `get_development_contract`

Текущий инструмент принимает `noInput{}`. Добавляются optional-аргументы (FR-220):

| Аргумент | Тип | Смысл |
|---|---|---|
| `profile` | string | v1 только `site-development` (default) |
| `topics` | []string | выбор тем, ≤10; пустой = bootstrap-набор |
| `response_mode` | enum | `manifest` (default) / `inline` / `agents_md` |
| `known_knowledge_digest` | string | digest уже известной базы для экономии контекста |
| `locale` | string | v1 только `en`; иная → структурированная ошибка |

Вызов с `{}` остаётся валидным — `noInput` заменяется на структуру с `jsonschema`-тегами без `required`-полей (совместимость с клиентом этапа 004, AC-03).

Ответ строится вокруг нового `manifest` и сохраняет существующие поля (`bundle`, `api`, `errors`, `policies`, `examples`, `resources`, `capabilities`) минимум одну major-версию (FR-221). Семантика полей нового блока:

- `contract_version`, `knowledge_revision`, `knowledge_digest` — из манифеста;
- `platform.version` — из `Deps.Version`; `runtime.capabilities` — `capabilitySnapshot()`, `runtime.limits` — `limits()`, `runtime.tools` — из реестра зарегистрированных tools, `runtime.origins` — из `config` (FR-216);
- `topics[]` — метаданные выбранных тем (URI, digest, revision, размер) без тел (в `manifest`/`agents_md`);
- `project_instructions` — `{required, status, path:"AGENTS.md", strategy:"managed-block-v1", content, digest}`;
- `unchanged` — `true` при совпадении `known_knowledge_digest`, но runtime-факты возвращаются всегда (FR-223).

`response_mode=inline` добавляет тела запрошенных тем для клиентов без `resources/read`; `agents_md` возвращает manifest + полный payload материализации без тяжёлых схем/примеров. Ответ всегда ≤ `MCPMaxResponseBytes`; при превышении — `response_too_large` со списком допустимых меньших выборок (FR-222). Существующий в `addTool` чек `len(encoded) > MCPMaxResponseBytes` остаётся источником истины для лимита.

Ошибки: `unknown_topic`, `unsupported_locale`, `response_too_large`, `manual_merge_required` — добавляются в словарь error-кодов с `code`/`message`/`request_id`/`details`/`retryable` (ADR-0023 §2).

### 3.3. Runtime-факты и parity

`developmentContract()` перестаёт хранить ручной список `tools` и `api`-описаний. Реестр tools формируется из фактически зарегистрированных инструментов, capabilities — из `Catalog`, лимиты — из `limits()`. Добавляется parity-тест (T-119): каждое `capability.Status=available` имеет реализацию, каждый registered tool присутствует в contract, planned/unavailable не заявляются готовыми (FR-216, AC-09).

## 4. Resources

- Новые versioned URI (FR-224): `platform://knowledge/v1/index`, `platform://knowledge/v1/<topic-id>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1`.
- Существующие URI (`platform://instructions`, `platform://schema/bundle/v1`, `platform://schema/collections/v1`, `platform://openapi/management-v1`, `platform://examples/*`) сохраняются как alias в рамках compatibility policy: тот же `registerResources` механизм, но тела берутся из `agentknowledge`, а не из локальных строк (FR-212).
- Tool и Resources — два представления одной модели (FR-225): drift-тест доказывает совпадение revision/digest/content между `get_development_contract(response_mode=inline)` и `resources/read` на тот же URI.

## 5. Материализация `AGENTS.md`

### 5.1. Managed block

`RenderAgentsMD(manifest) string` возвращает короткий (целевой ≤8 KiB) автономный блок для coding agents (FR-227): назначение, обновление contract в начале сессии, golden path, локальная сборка, правила по секретам/PII/недоверенным данным, проверка validation report и URL, возврат URL + deployment/release ID, URI для подробностей. Волатильные лимиты/origins/токены в файл не копируются (FR-228). Markers:

```markdown
<!-- mcp-hosting:begin knowledge=v1 digest=sha256:... -->
...управляемый платформой текст...
<!-- mcp-hosting:end -->
```

### 5.2. Чистая функция merge

`ApplyManagedBlock(existing []byte, block []byte) (out []byte, status MergeStatus, err error)` — чистая, без I/O, доступная как библиотечный reference для coding clients/CLI (план spec §9, шаг 5). Реализует пять сценариев FR-230:

1. файла нет → содержимое с одним block;
2. ровно один корректный block → заменить только его;
3. файл без block → сохранить целиком + добавить block через пустую строку;
4. markers повреждены/вложены/более одного раза → `manual_merge_required`, без записи;
5. повтор с тем же payload → byte-идентичный вывод (идемпотентность).

`MergeStatus` имеет значения `created`, `updated`, `appended`, `unchanged`, `manual_merge_required`. Сервер возвращает plan и content, но **не** пишет локальный файл: запись — обязанность coding agent (FR-233). Текст вне block неприкосновенен byte-for-byte (FR-231). Функция не занимается разрешением содержательного конфликта и не выполняет проверку symlink/path — это остаётся в клиентском слое (FR-232).

## 6. Trust model и защита

- Три уровня доверия маркируются в contract (`platform instructions` / `runtime facts` / `site/user content`); tool errors могут подсказывать, но не расширяют scopes (FR-234).
- Ни один недоверенный runtime-текст (site name, record values, HTML, validation message, log, submission, hostname, token, upload URL, секрет) не интерполируется в темы или `AGENTS.md` (FR-218). Динамические значения — только в типизированных data-полях.
- Knowledge/resources доступны после той же авторизации MCP, tenant data не раскрывается (FR-235). В текстах/логах/telemetry запрещены токены, upload credentials, cookies, PII (FR-236); примеры — только синтетические.
- HTML/Markdown/JSON knowledge отдаются как данные с заявленным media type; сервер их не исполняет и не рендерит внутрь документации (FR-237).
- Knowledge входит в SBOM/release checksum через основной binary; обновление — обычное версионируемое platform release; удалённая подмена/облачный fetch запрещены (FR-238).

## 7. Жизненный цикл и совместимость

- Additive-поля в `contract_version=1.x`; удаление/переименование — новая major + период одновременной поддержки (FR-239). Compatibility notes фиксируются в ADR-0022/0023 и CHANGELOG.
- `knowledge_revision` меняется при содержательном изменении инструкций, `knowledge_digest` — при любом изменении байтов канонического набора (FR-240).
- Источник доступности — runtime catalog, а не текст (FR-241): upgrade не объявляет capability доступной только из-за наличия в knowledge; downgrade отдаёт знания своей версии, старый managed block обновляется в следующей сессии.
- Логи содержат только operation, topic IDs, response mode, knowledge revision, principal/account ID, status, duration, request ID — без тел knowledge/`AGENTS.md` (FR-242).

## 8. Тесты (A009)

| ID | Проверка |
|---|---|
| A009-01 | Реальный coding agent: MCP URL + задача → OAuth → contract → `AGENTS.md` → publish → рабочий URL + deployment ID (чистый workspace, без заранее переданного platform prompt). |
| A009-02 | Клиент без `resources/read` проходит same сценарий через `response_mode=inline`/`agents_md`. |
| A009-03 | `{}` валиден; существующие поля contract и URI не ломаются (golden-тест против клиента 004). |
| A009-04 | Manifest/resource/inline одной темы: одинаковые revision, digest, bytes (drift). |
| A009-05 | `AGENTS.md` идемпотентен; пользовательский текст сохранён; повреждённые/двойные markers → `manual_merge_required` без записи. |
| A009-06 | Обновление knowledge меняет revision/digest и заменяет только block; downgrade не оставляет утверждений о недоступной capability. |
| A009-07 | Prompt-injection строки (site/record/validation) не попадают в instructions/`AGENTS.md`, не меняют workflow/scopes. |
| A009-08 | Ни один knowledge/tool/resource/log payload не содержит токенов, upload URL, cookies, PII (secret/redaction + audit capture). |
| A009-09 | Contract tools/capabilities/limits соответствуют registry/config; planned/unavailable не заявлены готовыми. |
| A009-10 | Bootstrap ≤4 KiB, блок ≤8 KiB, ответ ≤ `MCPMaxResponseBytes`; oversized → `response_too_large` с меньшей выборкой. |
| A009-11 | Сервер из release binary без исходников/сети читает все knowledge resources после рестарта. |
| A009-12 | Клиент без filesystem получает `materialization_required` + content, но не заявляет об успешном создании файла. |

Unit: `agentknowledge` (select/digest/render/materialize), `mcpapi` (input schema, runtime-facts, error codes). Integration: filesystem `ApplyManagedBlock`. E2E: agent-to-URL. Adversarial: prompt-injection/secret fixtures.

## 9. Release gates

- `scripts/ci.sh`: + drift (embedded vs canonical byte-for-byte), JSON Schema validation (development-contract-v1), size-budget (≤4 KiB / ≤8 KiB / ≤ `MCPMaxResponseBytes`), secret/redaction scan, malicious-content fixtures, parity (registry vs contract).
- `scripts/smoke-bare-metal.sh` (или новый knowledge-smoke): release binary в пустом каталоге → `get_development_contract` → `resources/read` → материалisation-план, без сети/исходников.
- Protocol client + минимум один реальный coding agent на пустом workspace (AC-01/AC-02/AC-12).

## 10. DoD

1. Один канонический knowledge package встроен в binary; отдельные тексты instructions/contract/resources/`AGENTS.md` не расходятся.
2. `get_development_contract` обратно совместим для `{}`, имеет опубликованные input/output schemas, селекторы тем и fallback для клиентов без Resources.
3. `AGENTS.md` materialization безопасна, идемпотентна, сохраняет пользовательское содержимое; удалённый сервер без file-write полномочий.
4. Runtime facts выводятся из фактической установки; знания не обещают недоступные функции.
5. Trust boundary, no-secrets, no-prompt-injection покрыты негативными тестами.
6. E2E «только MCP URL → локальный проект → validate → publish → реальный URL» пройден на реальном coding agent и protocol client.
7. `scripts/ci.sh`, smoke, schema/drift/size/secret тесты зелёные; README/runbook/CHANGELOG/ADR обновлены; SBOM включает knowledge package.