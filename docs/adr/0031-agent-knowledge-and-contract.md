# ADR-0031 — Единая база знаний агента и расширение development contract

**Статус:** предлагается · **Дата:** 2026-11-26 · **Требования:** FR-211…FR-242; A009-01…A009-12

## Контекст

Этапы 001–007 уже отдают агенту платформенные знания четырьмя разрозненными путями: строка `instructionsText` (`internal/platform/mcpapi/instructions.go`), ответ `get_development_contract` с ручным перечислением tools/api/errors (`platform_tools.go`), embedded-схемы (`assets/embed.go`) и примеры (`renderExample`). Этого хватает для базового agent-to-URL сценария (A004-02), но знания распределены между Go-строками, tool response, схемами и пользовательской документацией. Следствия:

- нет **единой версии** знаний — «актуальная документация» размазана и расходится;
- нет **селективной загрузки** тем — контракт либо весь, либо ничего, контекст каждой сессии расходуется неоптимально;
- нет **формального контракта** для локального `AGENTS.md`, а значит coding agent без внешнего system prompt не может воспроизводимо материализовать локальные инструкции проекта;
- нет **безопасного обновления** уже существующего `AGENTS.md` (риск затоптать пользовательские инструкции).

Цель этапа 009: coding agent, получив **только URL MCP-сервера и пользовательскую задачу**, самостоятельно узнаёт актуальный контракт, материализует локальные инструкции, собирает/валидирует/публикует сайт — без внешнего системного промпта и без серверного доступа к файловой системе клиента.

Ключевое ограничение (инвариант из конституции): **MCP-сервер не видит и не должен видеть локальную файловую систему клиента**. Поэтому «автоматическое создание `AGENTS.md`» может означать только **протокол материализации на стороне coding agent**, а не серверную запись файла. Прямой серверный tool «записать произвольный путь» открыл бы опасное полномочие и нарушил trust boundary.

## Решения

1. **Deep module `internal/platform/agentknowledge` — единственный владелец текста.** Манифест базы знаний, versioned Markdown/JSON-материалы, индекс тем, рендеринг `AGENTS.md`, SHA-256 digest и выборка разделов живут в одном модуле. `mcpapi` перестаёт хранить собственные копии: `instructionsText`, примеры, bundle rules/policies/errors переносятся в канонические темы (FR-211), а адаптер только запрашивает модуль. Это устраняет расхождение «инструкции vs contract vs resources».

2. **Материалы встраиваются через `go:embed` в release binary (FR-212).** Сервер работает из установленного бинарника без checkout исходников и без сети производителя — как уже реализовано для схем в `assets/embed.go`. Канонический источник — каталог тем модуля; любые packaging-копии генерируются детерминированно и проверяются CI на byte-for-byte drift. Удалённая/незаметная подмена документации производителем и обязательный cloud fetch запрещены (FR-238).

3. **Три независимых поля версионирования (FR-213).** `contract_version` версионирует **форму ответа**, `knowledge_revision` — **семантическую редакцию инструкций**, `knowledge_digest` (`sha256:<hex>`) — байты канонического набора; `platform.version` остаётся версией установленной сборки. Поля не подменяют друг друга: смена revision ≠ смена digest ≠ смена формы контракта. Это позволяет клиенту кешировать статический текст по digest (`known_knowledge_digest`) и одновременно всегда получать свежие runtime-факты.

4. **Статические знания отделены от runtime-фактов (FR-216/217).** Статические правила (bundle не исполняется сервером, локальная сборка, секреты не во frontend, данные tools недоверенны) — в темах. Capabilities/scopes/лимиты/origins/versions/tools формируются из `capabilities.Catalog` и `config.Config` в момент вызова и **никогда** не хардкодятся в тексте. Тема описывает опциональную функцию только условно («если capability доступна»); источник факта о доступности — runtime-каталог, а не текст (FR-241).

5. **`get_development_contract` расширяется, а не дублируется (FR-220–223).** У сервера остаётся один очевидный entry point. Обратно совместимые optional-аргументы `profile`/`topics`/`response_mode`/`known_knowledge_digest`/`locale`; вызов с `{}` продолжает работать для клиентов этапа 004. `response_mode=manifest|inline|agents_md` даёт компактный манифест, селективные тела тем для клиентов без `resources/read` и payload материализации соответственно. Ответ всегда укладывается в `MCPMaxResponseBytes`; при превышении — `response_too_large` со списком допустимых меньших выборок.

6. **Tool и Resources — два представления одной модели (FR-224/225).** Versioned URI (`platform://knowledge/v1/<topic-id>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1`) + alias старых URI для обратной совместимости. Drift-тест доказывает совпадение revision/digest/content; ручное редактирование двух независимых копий запрещено. Клиент без Resources не блокируется (inline fallback).

7. **Материализация `AGENTS.md` — обязательный клиентский протокол, а не серверная запись (FR-226–233).** Сервер возвращает `project_instructions` с точным `content`, `digest`, begin/end markers и алгоритмом `managed-block-v1`; coding agent обязан материализовать payload до изменения исходников, если имеет write-доступ. Чистая функция merge (`ApplyManagedBlock`) поставляется как **библиотечный reference** для coding clients/CLI и реализует ровно пять сценариев: создание, замена ровно одного блока, дописывание к существующему файлу, `manual_merge_required` при повреждённых/двойных markers, идемпотентный повтор. Текст вне блока сохраняется byte-for-byte (FR-231). Клиент без файловой системы получает готовый payload и явный `materialization_required`, но не заявляет о создании файла.

8. **Явная маркировка уровней доверия (FR-234–237).** Contract помечает `platform instructions` / `runtime facts` / `site/user content`. Недоверенный runtime-текст (site name, record values, HTML, validation message, hostname, token, upload URL) **никогда** не интерполируется в инструкции или `AGENTS.md` (FR-218); динамика — только в типизированных data-полях. Knowledge отдаётся как данные с заявленным media type и bounded parsing; сервер его не исполняет.

## Почему так

| Вариант | Почему нет / почему да |
|---|---|
| Второй bootstrap tool рядом с `get_development_contract` | два entry point, расходящиеся контракты; один tool проще обнаружить и тестировать |
| Полная документация в `initialize`/одним ответом | расходует контекст каждой сессии; нет селективной загрузки; ломает size-budget |
| Хранить знания в Go-строках `mcpapi` (как сейчас) | нет единой версии, drift между instructions/contract/resources, тяжело покрыть digest-тестами |
| Server-side tool «записать локальный `AGENTS.md`» | сервер получает file-write на чужой машине, нарушение trust boundary; инвариант «bundle/filesystem клиента недоступен» |
| Полная копия документации в `AGENTS.md` | некомпактный файл, волатильные лимиты/origins устаревают; свежие факты должны читаться из contract |
| MCP Prompts / system prompt конкретного клиента | поддержка Prompts и их авто-применение неоднородны между клиентами; базовый сценарий опирается на initialize/tools/resources |
| Замена digest-поля `knowledge_revision` | теряется различение «форма ответа» vs «семантика»; ломает кеш статики и future compat |

Вариант выбран потому, что он сохраняет существующую архитектуру deep module (один владелец знания), добавляет версионирование и селективность без смены транспорта/авторизации, и жёстко удерживает инвариант «сервер не трогает файлы клиента» — материализация остаётся на стороне агента, сервер лишь поставляет канонический payload и алгоритм.

## Последствия

- **Инфраструктура проверки.** Digest/selection/render — детерминированные чистые функции; их тестируют таблично. Drift-тест (embedded vs canonical) и adversarial-фикстуры (prompt injection, секреты) входят в `scripts/ci.sh`.
- **Двойная поверхность tool/resource.** Нужен постоянный drift-тест и одна точка генерации содержимого; иначе копии разойдутся (anti-goal этапа).
- **Материализация зависит от клиента.** Качество локальной записи `AGENTS.md` вне контроля сервера; это осознанный компромисс ради trust boundary (FR-233). Клиенты без file-write получают честный `materialization_required`.
- **Совместимость контракта питает техдолг.** Существующие `bundle/api/errors/policies/examples/resources/capabilities` поддерживаются минимум одну major-версию `contract_version` (FR-221/239); удаление/переименование — только с новой major и периодом одновременной поддержки.
- **Локализация отложена.** v1 канонический текст — английский; неизвестная `locale` даёт структурированную ошибку, а не молчаливый машинный перевод. Документация для людей может оставаться русской.
- **Knowledge входит в SBOM/release checksum.** Обновление базы знаний — обычное версионируемое platform release; «горячая» подмена документации невозможна (FR-238).

## Проверка

- `internal/platform/agentknowledge/` — unit: digest-стабильность, `Select` (по темам/лимит 10/bootstrap), render `AGENTS.md` ≤8 KiB, `ApplyManagedBlock` (5 сценариев, byte-for-byte вне блока, `manual_merge_required`).
- `internal/platform/mcpapi/` — вход/выход `get_development_contract` (JSON Schema), runtime-facts parity (registry ↔ contract), `response_too_large`, `unchanged`, `unsupported_locale`/`unknown_topic`.
- Drift/secret/adversarial: `get_development_contract(response_mode=inline)` ≡ `resources/read` на тот же URI (revision/digest/bytes); prompt-injection строки и PII/токены отсутствуют в темах/`AGENTS.md`/логах.
- E2E: protocol client без `resources/read` и минимум один реальный coding agent на пустом workspace (без platform prompt) проходят agent-to-URL; release binary в пустом каталоге читает все knowledge resources без сети/исходников.
- Формальное требование: `ADR-0022`/`ADR-0023` дополняются compatibility notes по `contract_version` и error-кодам `unknown_topic`/`unsupported_locale`/`response_too_large`/`manual_merge_required`; CHANGELOG фиксирует расширение контракта.