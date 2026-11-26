# 009 — Self-describing MCP: база знаний агента и `AGENTS.md`

**Статус:** предлагается · **Зависимости:** 004, 006, 007 · **Результат:** coding agent, получив только URL MCP-сервера и пользовательскую задачу, самостоятельно узнаёт актуальный контракт платформы, материализует локальные инструкции проекта, создаёт, проверяет и публикует сайт без внешнего системного промпта.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), [спецификация MCP](../004-mcp/spec.md), [ADR-0022](../../docs/adr/0022-mcp-transport-and-revision.md), [ADR-0023](../../docs/adr/0023-mcp-tools-and-confirmations.md), [ADR-0031](../../docs/adr/0031-agent-knowledge-and-contract.md). При конфликте действуют документы более высокого уровня. Эта спецификация расширяет существующий `get_development_contract`, а не создаёт параллельный контракт платформы.

## 1. Проблема и границы решения

Сейчас сервер уже публикует MCP server instructions, `get_development_contract` и несколько resources. Этого достаточно для базового сценария, но знания распределены между Go-строками, tool response, embedded-схемами, примерами и пользовательской документацией. Нет единой версии базы знаний, селективной загрузки тем, формального контракта для локального `AGENTS.md` и безопасного обновления уже существующего файла.

Целевая модель:

1. MCP `initialize` даёт короткую bootstrap-инструкцию: сначала прочитать development contract.
2. `get_development_contract` возвращает компактный, машиночитаемый манифест, фактические runtime-возможности и готовый план материализации `AGENTS.md`.
3. Детальные знания доступны по стабильным versioned resource URI и, для клиентов без MCP Resources, через тот же tool.
4. Coding agent создаёт или обновляет `AGENTS.md` в корне локального проекта до редактирования сайта.
5. Агент выбирает локальные инструменты, собирает Website Bundle, валидирует, публикует, проверяет URL реальным HTTP-запросом и сообщает URL и release/deployment ID.

Удалённый MCP-сервер не имеет и не получает доступа к локальной файловой системе клиента. Поэтому «автоматическое создание `AGENTS.md`» означает обязательный протокол материализации на стороне coding agent, а не серверную запись файла. Клиент без доступа к файлам получает готовое содержимое и явное сообщение `materialization_required`, но не заявляет, что файл создан.

| Решение | Обоснование |
|---|---|
| Расширить `get_development_contract`, а не добавлять второй bootstrap tool | У сервера остаётся один очевидный entry point; старый сценарий с `{}` сохраняется. |
| Короткие server instructions + versioned resources + inline fallback | Полный справочник не расходует контекст каждой сессии, а клиенты без Resources не блокируются. |
| Готовый managed block вместо полной копии документации | `AGENTS.md` остаётся компактным и полезным; волатильные факты всегда читаются из свежего contract. |
| Локальная материализация вместо server-side file tool | MCP-сервер не видит filesystem клиента и не получает опасное полномочие записи произвольных путей. |
| Не зависеть от MCP Prompts или системного промпта конкретного клиента | Поддержка Prompts и автоматическое их применение различаются между клиентами; базовый сценарий опирается на initialize, tools и optional Resources. |

## 2. Пользовательские сценарии

- **P1 — новый сайт с нуля.** Пользователь добавляет URL MCP-сервера в поддерживаемый coding agent, проходит OAuth и просит создать сайт. Агент без дополнительной документации читает contract, создаёт `AGENTS.md`, локально собирает сайт, публикует его и возвращает проверенный URL и deployment ID.
- **P1 — существующий репозиторий.** В проекте уже есть пользовательский `AGENTS.md`. Агент добавляет или обновляет только управляемый платформой блок, не меняя пользовательские инструкции вне блока, затем следует обоим наборам инструкций с учётом обычной иерархии инструкций агента.
- **P1 — обновление платформы.** После обновления установки агент видит новый `knowledge_revision`, перечитывает изменившиеся темы и идемпотентно обновляет управляемый блок `AGENTS.md`. Неподдерживаемые старой установкой функции не появляются в инструкциях.
- **P1 — клиент без Resources.** Клиент поддерживает `tools/list`/`tools/call`, но не `resources/read`. Он получает выбранные разделы и шаблон `AGENTS.md` inline через `get_development_contract` и проходит тот же agent-to-URL сценарий.
- **P2 — клиент без файловой системы.** Чат-клиент изучает контракт и может управлять существующим сайтом, но честно сообщает, что не способен локально создать проект/ZIP/`AGENTS.md`; сервер не имитирует успешную публикацию.
- **P2 — смена frontend-инструмента.** Агент выбирает plain HTML, Astro, Vite или другой локальный генератор на основании задачи пользователя. База знаний задаёт контракт результата, а не обязательный framework.

## 3. Архитектура базы знаний

### 3.1. Один источник истины

- FR-211. Ввести deep module `internal/platform/agentknowledge`, владеющий манифестом базы знаний, versioned Markdown/JSON-материалами, индексом тем, рендерингом `AGENTS.md`, digest и выборкой разделов. MCP-адаптер только запрашивает этот модуль и не хранит собственные копии текста.
- FR-212. Материалы входят в release binary через `go:embed` и доступны без checkout исходников, сети производителя или внешнего documentation service. Обычная документация репозитория ссылается на те же канонические материалы; копии, если они нужны для packaging, генерируются детерминированно и проверяются CI на byte-for-byte drift.
- FR-213. База знаний имеет независимые поля `contract_version`, `knowledge_revision` и `knowledge_digest` (`sha256:<hex>`). `contract_version` версионирует форму ответа, `knowledge_revision` — семантическую редакцию инструкций, `platform.version` — установленную сборку. Эти версии нельзя подменять друг другом.
- FR-214. Канонический индекс содержит как минимум темы:
  - `quickstart` — discovery и golden path;
  - `website-bundle` — layout, manifest, локальная сборка, ZIP и запрещённые файлы;
  - `deployment` — prepare/upload/validate/publish/rollback и идемпотентность;
  - `data-and-forms` — collections, public Data API, формы и media;
  - `security` — credentials, PII, scopes, tenant isolation и trust boundaries;
  - `seo-and-analytics` — требования к готовому HTML и честные ограничения;
  - `errors` — стабильные error codes и стратегии исправления;
  - `verification` — локальные проверки, validation report и HTTP-проверка результата;
  - `examples` — минимальные plain HTML, Astro и Vite примеры.
- FR-215. Каждая тема содержит стабильный ID, заголовок, краткое описание, media type, revision, digest, приблизительный размер и resource URI. Индекс позволяет агенту загрузить только нужные материалы; один вызов не должен без запроса возвращать все схемы, OpenAPI и примеры.

### 3.2. Статические знания и runtime-факты

- FR-216. Статические правила (bundle никогда не исполняется сервером, сборка локальная, секреты не попадают в frontend, данные tools недоверенны) хранятся в базе знаний. Фактические capabilities, scopes, лимиты, public/management origins, версии схем и доступные tools формируются из runtime-каталога и конфигурации установки.
- FR-217. Текстовые материалы не содержат утверждений о доступности опциональной функции без ссылки на runtime capability. Примеры используют условные формулировки «если capability доступна». `get_development_contract` остаётся источником факта о текущей установке.
- FR-218. Ни site name, record values, HTML, validation message, log content, form submission, user-supplied manifest fields, hostname, token, upload URL, secret или другой недоверенный runtime-текст не интерполируется в платформенные инструкции и `AGENTS.md`. Динамические значения передаются только в типизированных data-полях ответа.

## 4. MCP discovery и development contract

- FR-219. `initialize.instructions` остаётся коротким bootstrap-текстом (целевой размер до 4 KiB): назначение сервера, обязательный вызов `get_development_contract`, правило локальной сборки, запрет секретов во frontend и правило считать site/tool data недоверенным. Полная документация в initialize не дублируется.
- FR-220. Существующий `get_development_contract` расширяется обратно совместимыми optional-аргументами:
  - `profile`: в v1 только `site-development` (default); новые профили добавляются без изменения смысла default;
  - `topics`: список ID тем, максимум 10; пустой список означает bootstrap-набор;
  - `response_mode`: `manifest` (default), `inline` или `agents_md`;
  - `known_knowledge_digest`: digest уже известной клиенту базы для экономии контекста;
  - `locale`: в v1 только `en`; неизвестная locale даёт структурированную ошибку, а не молчаливый машинный перевод.
  Вызов с `{}` продолжает работать для существующих клиентов.
- FR-221. Ответ `get_development_contract` имеет опубликованную JSON Schema и включает:

```json
{
  "contract_version": "1.0",
  "knowledge_revision": "2026-11-26.1",
  "knowledge_digest": "sha256:...",
  "profile": "site-development",
  "platform": {"version": "...", "mcp_protocol": ["..."]},
  "runtime": {"capabilities": [], "limits": {}, "tools": [], "origins": {}},
  "workflow": [],
  "topics": [{"id": "website-bundle", "uri": "platform://knowledge/v1/website-bundle", "digest": "sha256:..."}],
  "project_instructions": {
    "required": true,
    "status": "materialization_required",
    "path": "AGENTS.md",
    "strategy": "managed-block-v1",
    "content": "...",
    "digest": "sha256:..."
  },
  "unchanged": false
}
```

  Имена полей иллюстративны до фиксации JSON Schema; семантика обязательна. Существующие `bundle`, `api`, `errors`, `policies`, `examples`, `resources` сохраняются минимум на одну major-версию contract либо мигрируются по явно документированной compatibility policy.
- FR-222. `response_mode=manifest` возвращает манифест, bootstrap workflow и `project_instructions`, но не тела всех тем. `inline` добавляет тела только запрошенных тем для клиентов без Resources. `agents_md` возвращает манифест и полный payload материализации без тяжёлых схем/примеров. Ответ всегда укладывается в `MCP_MAX_RESPONSE_BYTES`; при превышении сервер возвращает `response_too_large` со списком допустимых меньших выборок.
- FR-223. При совпадении `known_knowledge_digest` сервер ставит `unchanged=true` и может не повторять статические тела, но всегда возвращает актуальные runtime capabilities, limits, origins и tools. Digest не является credential, подписью релиза или доказательством доверия.
- FR-224. Resources имеют versioned URI и корректный MIME type:
  - `platform://knowledge/v1/index`;
  - `platform://knowledge/v1/<topic-id>`;
  - `platform://templates/agents-md/v1`;
  - `platform://schema/development-contract/v1`;
  - существующие schema/OpenAPI/example URI сохраняются как aliases в рамках compatibility policy.
  `resources/list` содержит краткие metadata, `resources/read` возвращает точное каноническое содержимое. Подписка на изменения не требуется: stateless-клиент перечитывает contract в начале новой рабочей сессии.
- FR-225. Tool и Resources — два представления одной модели. Тест доказывает совпадение revision/digest/content; ручное редактирование двух независимых копий запрещено. Клиент без Resources не должен быть функционально заблокирован.

## 5. Автоматическая материализация `AGENTS.md`

### 5.1. Содержимое

- FR-226. Каноническое имя файла — `AGENTS.md` в корне локального проекта сайта. В ответе path всегда относительный, без `..`, абсолютных путей и platform-specific separators.
- FR-227. Сгенерированный платформенный блок должен быть коротким (целевой размер до 8 KiB), автономным и пригодным для автоматического чтения coding agents. Он включает:
  - назначение платформы и требование обновлять contract в начале сессии;
  - golden path создания/публикации;
  - локальную сборку и запрет исполнения bundle на сервере;
  - обязательные правила по секретам, PII и недоверенным данным;
  - требование проверять validation report и опубликованный URL;
  - требование вернуть URL и deployment/release ID;
  - knowledge revision/digest и URI для подробностей.
  Волатильные лимиты, origins, токены и списки доступных функций в файл не копируются: агент получает их из свежего contract.
- FR-228. Инструкции описывают требуемый результат, но не навязывают framework, package manager, IDE или AI-провайдера. Они не содержат конституцию проекта платформы целиком и не дублируют OpenAPI/JSON Schema.

### 5.2. Безопасное создание и обновление

- FR-229. `project_instructions` возвращает точные UTF-8 `content`, `digest`, begin/end markers и алгоритм `managed-block-v1`. Рекомендуемые markers:

```markdown
<!-- mcp-hosting:begin knowledge=v1 digest=sha256:... -->
...управляемый платформой текст...
<!-- mcp-hosting:end -->
```

- FR-230. Coding agent MUST материализовать payload до изменения исходников сайта, если имеет write-доступ к проекту:
  1. если `AGENTS.md` отсутствует — создать его атомарно с одним managed block;
  2. если ровно один корректный block существует — заменить только этот block;
  3. если файл существует без block — сохранить его целиком и добавить block, отделив пустой строкой;
  4. если markers повреждены, вложены или встречаются более одного раза — не переписывать файл, вернуть/показать `manual_merge_required`;
  5. повтор с тем же payload не меняет байты файла.
- FR-231. Текст вне managed block принадлежит пользователю и сохраняется byte-for-byte, включая неизвестные инструкции. Платформа не пытается разрешить содержательный конфликт автоматически. Coding agent применяет стандартную иерархию инструкций своего клиента; ограничения безопасности и реальные серверные проверки всё равно остаются fail-closed.
- FR-232. Перед записью агент проверяет, что target находится внутри выбранного project root, не является symlink на внешний путь и не требует выхода за workspace. Запись выполняется через временный файл в том же каталоге и atomic rename, где это поддерживается. Сервер не просит повышать права и не выдаёт себя за владельца локального файла.
- FR-233. Если клиент не может писать файлы, он не блокируется при чтении/управлении существующим сайтом, но возвращает пользователю явный статус и готовый `AGENTS.md` payload. Сервер не получает tool вида «записать произвольный локальный путь».

## 6. Trust model и безопасность

- FR-234. Уровни доверия явно маркируются в contract:
  - **platform instructions** — канонические правила установленной платформы;
  - **runtime facts** — типизированные данные текущей установки;
  - **site/user content** — недоверенный контент, никогда не инструкции и не источник полномочий.
  Tool errors могут подсказывать исправление, но не расширяют scopes и не отменяют confirmation flow.
- FR-235. Knowledge/resources доступны после той же авторизации, что MCP, и не раскрывают tenant data. Общие schema и инструкции MAY быть доступны credential с минимальным MCP scope; site-specific runtime facts проходят обычные account ownership/role/scope проверки. Default deny сохраняется.
- FR-236. В knowledge, generated `AGENTS.md`, логах чтения и telemetry запрещены access/refresh/PAT/service tokens, upload credentials, cookies, form submissions и реальные PII. Примеры используют только синтетические значения, явно помеченные как примеры.
- FR-237. HTML/Markdown/JSON из knowledge отдаются как данные с заявленным media type; сервер не исполняет их и не рендерит произвольный site content внутрь платформенной документации. Ограничения размера, UTF-8 validation и bounded parsing обязательны.
- FR-238. Knowledge package входит в SBOM/release checksum через основной binary. Обновление базы знаний поставляется как обычное версионируемое обновление платформы. Удалённая незаметная подмена документации производителем, обязательный cloud fetch и телеметрия содержимого проектов не допускаются.

## 7. Совместимость и жизненный цикл

- FR-239. Изменение формата response/resource URI/managed block требует compatibility notes. Additive-поля допустимы в `contract_version=1.x`; удаление/переименование полей или изменение их смысла требует новой major-версии и периода одновременной поддержки.
- FR-240. `knowledge_revision` меняется при любом содержательном изменении инструкций; digest меняется при любом изменении байтов канонического набора. Platform release без изменения знаний может сохранить revision/digest.
- FR-241. При upgrade нельзя молча объявлять capability доступной только потому, что она описана в knowledge. Источник доступности — runtime catalog. При downgrade сервер отдаёт знания своей установленной версии; старый managed block обновляется при следующей сессии.
- FR-242. Логи содержат только operation, topic IDs, response mode, knowledge revision, principal/account ID по действующей audit policy, status, duration и request ID. Тела knowledge и локального `AGENTS.md` в лог не записываются. Метрики: calls, response bytes, cache/unchanged hits и errors без project content.

## 8. Не делаем (non-goals)

- Собственный LLM, system prompt registry для конкретных AI-провайдеров или fine-tuning.
- Доступ MCP-сервера к локальной файловой системе клиента, Git-репозиторию или IDE.
- Автоматический commit/push `AGENTS.md`, изменение чужих файлов вне project root или обход подтверждений клиента.
- Генерация полной архитектурной документации платформы в каждый сайт.
- Обязательный starter/framework, server-side build, SSR runtime или исполнение кода из bundle.
- Удалённо обновляемые инструкции без обновления/явной конфигурации установки.
- Локализация v1 кроме английского канонического текста; документация для людей может оставаться русской.

## 9. План реализации

1. **Контракт.** Зафиксировать JSON Schema development contract v1 и манифеста knowledge; определить compatibility policy и error codes (`unknown_topic`, `unsupported_locale`, `response_too_large`, `manual_merge_required`).
2. **Модуль знаний.** Создать `internal/platform/agentknowledge`: embedded content, index, selection, SHA-256, validation и renderer `AGENTS.md`; перенести туда текущий `instructionsText` и примеры без потери существующих URI.
3. **MCP bootstrap.** Сократить server instructions до bootstrap; расширить input/output `get_development_contract`; формировать runtime facts из registry/config, а не вручную перечисленного списка tools.
4. **Resources.** Добавить versioned knowledge/index/template/schema resources и aliases; доказать совпадение tool/resources digest.
5. **Материализатор.** Реализовать и протестировать чистую функцию managed-block merge, доступную как библиотечный reference для coding clients/CLI. Сервер возвращает plan и content, но не пишет локальный файл.
6. **Документация.** Обновить README/runbook подключения MCP: сценарий «добавить URL → OAuth → contract → `AGENTS.md` → deploy → URL», возможности клиентов с/без Resources и filesystem.
7. **Тесты клиентов.** Прогнать официальный protocol client и минимум один реальный coding agent на пустом workspace без заранее переданного platform prompt.
8. **Release gates.** Добавить drift, schema, size-budget, secret scan, malicious-content и end-to-end проверки в `scripts/ci.sh`/smoke.

## 10. Критерии приёмки

| AC | Критерий | Проверка |
|---|---|---|
| AC-01 | Реальный coding agent получает только MCP URL и задачу, проходит OAuth, читает contract, создаёт `AGENTS.md`, публикует minimal site и возвращает рабочий URL + deployment ID. | E2E agent-to-URL на чистом workspace; HTTP GET проверяет ожидаемое тело. |
| AC-02 | Клиент без MCP Resources проходит тот же сценарий через `get_development_contract(response_mode=inline|agents_md)`. | Protocol test client с отключённым `resources/read`. |
| AC-03 | `{}` остаётся валидным input; существующие поля contract и URI не ломаются в пределах заявленной policy. | Golden/contract tests против клиента этапа 004. |
| AC-04 | Manifest, resource и inline-представления одной темы имеют одинаковые revision, digest и bytes. | Автоматический drift/digest test. |
| AC-05 | `AGENTS.md` создаётся идемпотентно; пользовательский текст вне block сохраняется byte-for-byte; повреждённые/двойные markers дают `manual_merge_required` без записи. | Table-driven unit tests materializer + filesystem integration test. |
| AC-06 | Обновление knowledge меняет revision/digest и заменяет только managed block. Downgrade не оставляет утверждений о недоступной capability. | Upgrade/downgrade fixture tests. |
| AC-07 | Site names, records, HTML и validation messages с prompt-injection строками не попадают в platform instructions или `AGENTS.md` и не меняют workflow/scopes. | Adversarial test fixtures. |
| AC-08 | Ни один knowledge/tool/resource/log payload не содержит тестовых токенов, upload URL, cookies или PII. | Secret/redaction tests и audit capture. |
| AC-09 | Contract tools/capabilities/limits соответствуют реальному registry/config; planned/unavailable функция не заявляется готовой. | Registry parity test для всех capabilities и tools. |
| AC-10 | Bootstrap ≤4 KiB, generated block целево ≤8 KiB, любой ответ ≤`MCP_MAX_RESPONSE_BYTES`; oversized selection даёт исправимую структурированную ошибку. | Size-budget tests с минимальным config limit. |
| AC-11 | Сервер работает из release binary без исходников и внешней сети; все knowledge resources читаются после рестарта. | Packaged-binary smoke в пустом каталоге. |
| AC-12 | Клиент без filesystem получает `materialization_required` и content, но сервер/агент не сообщает об успешном создании файла. | Capability-limited client test. |

## 11. Definition of Done

- Один канонический knowledge package встроен в binary; отдельные тексты MCP instructions, development contract, resources и `AGENTS.md` не расходятся.
- `get_development_contract` обратно совместим для `{}`, имеет опубликованные input/output schemas, селекторы тем и fallback для клиентов без Resources.
- `AGENTS.md` materialization безопасна, идемпотентна и сохраняет пользовательское содержимое; удалённый сервер не получает локальных file-write полномочий.
- Runtime capabilities/limits/tools выводятся из фактической установки; знания не обещают недоступные функции.
- Trust boundary, no-secrets и no-prompt-injection требования покрыты негативными тестами.
- Пройден E2E «только MCP URL + пользовательская задача → локальный проект → validate → publish → реальный URL» минимум на одном реальном coding agent и стандартном protocol client.
- `scripts/ci.sh`, smoke, schema/drift/size/secret tests зелёные; README/runbook и CHANGELOG обновлены.
