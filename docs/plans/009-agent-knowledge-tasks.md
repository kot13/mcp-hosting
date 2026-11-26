# 009 — База знаний агента: декомпозиция на задачи

**Статус:** предлагается · **План:** [009-agent-knowledge-technical-plan.md](./009-agent-knowledge-technical-plan.md)

## Эпик A. Контракт и проектирование

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-112 | ADR-0031 в `docs/adr/`: обоснование deep module `agentknowledge`, расширения `get_development_contract`, trust model; зафиксировать compatibility policy и error codes (`unknown_topic`, `unsupported_locale`, `response_too_large`, `manual_merge_required`) | Документация решения; FR-220/221/239 | — |
| T-113 | JSON Schema `development-contract-v1` (output) + input schema `get_development_contract` (profile/topics/response_mode/known_knowledge_digest/locale) в `schemas/` + embedded-копия в `internal/platform/mcpapi/assets/` | FR-220/221 | T-112 |

## Эпик B. Модуль знаний

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-114 | `internal/platform/agentknowledge`: `Manifest`/`Index`/`Topic`/`Select`, `go:embed` канонических тем FR-214, SHA-256 digest, поля `contract_version`/`knowledge_revision`/`knowledge_digest` | FR-211/212/213/214/215 | T-112 |
| T-115 | Перенести `instructionsText` (`instructions.go`), примеры `plain/astro/vite` (`renderExample`), bundle rules/policies/errors из `developmentContract()` в канонические темы; старые URI сохранить как alias | FR-212/214/224/225 | T-114 |
| T-116 | Юнит-тесты `agentknowledge`: `Select` (по темам, bootstrap-набор, лимит 10), digest-стабильность, index-метаданные, alias-совпадение URI | FR-213/215/225 | T-114 |

## Эпик C. MCP bootstrap и development contract

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-117 | Заменить `instructionsText` коротким bootstrap (≤4 KiB): `Service.Instructions()`, `ServerOptions.Instructions`, ресурс `platform://instructions` | FR-219/224 | T-115 |
| T-118 | Расширить input `get_development_contract` (optional-поля, `{}` совместим) и output (manifest + `project_instructions` + `unchanged`); сохранить поля `bundle/api/errors/policies/examples/resources/capabilities` | FR-220/221 | T-115, T-113 |
| T-119 | Формировать `runtime.capabilities`/`limits`/`tools`/`origins` из `capabilities.Catalog` + `config` (убрать ручной список tools/api); parity-тест registry vs contract | FR-216/217/236; AC-09 | T-118 |
| T-120 | `response_mode=inline`/`agents_md`, `known_knowledge_digest`→`unchanged`, `locale`→`unsupported_locale`, size budget→`response_too_large` | FR-222/223/220 | T-118 |

## Эпик D. Resources

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-121 | Versioned resources `platform://knowledge/v1/index`, `platform://knowledge/v1/<topic-id>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1` + alias старых URI; корректные MIME | FR-224 | T-114, T-115 |
| T-122 | Drift-тест: `get_development_contract(response_mode=inline)` и `resources/read` на тот же URI дают одинаковые revision/digest/bytes | FR-225; AC-04 | T-121, T-118 |

## Эпик E. Материализатор `AGENTS.md`

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-123 | `RenderAgentsMD`: короткий managed block (≤8 KiB) с markers begin/end + digest | FR-227/228/229 | T-114 |
| T-124 | Чистая функция `ApplyManagedBlock` (managed-block-v1): 5 сценариев merge, `MergeStatus`, `manual_merge_required`; без I/O | FR-230/231/232 | T-123 |
| T-125 | Юнит + filesystem integration: идемпотентность (тот же payload → те же байты), byte-for-byte сохранение текста вне block, повреждённые/двойные/вложенные markers без записи | FR-230/231; AC-05 | T-124 |

## Эпик F. Trust model и защита

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-126 | Маркировка уровней доверия в contract; запрет интерполяции недоверенного текста (site/record/validation/hostname/token) в темы и `AGENTS.md`; динамика только в data-полях | FR-234/218 | T-118, T-115 |
| T-127 | Adversarial fixtures (prompt-injection) + secret/redaction тесты: токены, upload URL, cookies, PII отсутствуют в knowledge/tool/resource/log payload | FR-218/236; AC-07/08 | T-126 |

## Эпик G. Совместимость и lifecycle

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-128 | Compatibility policy: additive-поля v1.x, major при удалении/переименовании; `knowledge_revision`/`digest` при upgrade/downgrade; доступность только из runtime catalog | FR-239/240/241; AC-06 | T-112, T-119 |
| T-129 | Audit-логирование contract/resource вызовов: operation, topic IDs, response mode, knowledge revision, principal/account ID, status, duration, request ID — без тел knowledge | FR-242 | T-118, T-121 |

## Эпик H. Документация, тесты клиентов, release gates

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-130 | README/runbook подключения MCP: agent-to-URL сценарий, клиенты с/без Resources и filesystem, материализация `AGENTS.md` | план spec §9, шаг 6 | T-124, T-118 |
| T-131 | Тесты клиентов: protocol test client (с/без `resources/read`), минимум один реальный coding agent на пустом workspace без platform prompt | AC-01/02/12 | T-120, T-121 |
| T-132 | Release gates: drift/schema/size/secret/malicious parity в `scripts/ci.sh` + knowledge-smoke; отчёт приёмки 009, README/CHANGELOG/ADR-0022/0023, SBOM | DoD | T-122…T-131 |

## Матрица трассировки

| Требование | Задачи |
|---|---|
| FR-211 deep module agentknowledge | T-114 |
| FR-212 go:embed, без исходников/сети | T-114, T-115, T-121 |
| FR-213 contract_version/knowledge_revision/knowledge_digest | T-114, T-116 |
| FR-214 канонические темы | T-114, T-115 |
| FR-215 индекс/селективность | T-114, T-116 |
| FR-216 статика vs runtime | T-119 |
| FR-217 условные формулировки capabilities | T-115, T-119 |
| FR-218 запрет интерполяции недоверенного текста | T-126, T-127 |
| FR-219 bootstrap ≤4 KiB | T-117 |
| FR-220 optional-аргументы contract | T-112, T-113, T-118, T-120 |
| FR-221 contract JSON Schema + поля | T-112, T-113, T-118 |
| FR-222 response_mode / лимит → response_too_large | T-120 |
| FR-223 known_knowledge_digest → unchanged | T-120 |
| FR-224 versioned resources + alias | T-115, T-117, T-121 |
| FR-225 tool/resource одна модель | T-115, T-116, T-122 |
| FR-226 канонический path `AGENTS.md` | T-123 |
| FR-227 содержимое managed block | T-123 |
| FR-228 не навязывать framework/schema | T-123, T-115 |
| FR-229 markers + digest | T-123 |
| FR-230 пять сценариев merge | T-124, T-125 |
| FR-231 byte-for-byte вне block | T-124, T-125 |
| FR-232 path/symlink безопасность (клиент) | T-124 |
| FR-233 сервер без file-write, materialization_required | T-124, T-131 |
| FR-234 уровни доверия | T-126 |
| FR-235 авторизация knowledge | T-118 |
| FR-236 no-secrets в knowledge/логах/telemetry | T-119, T-126, T-127 |
| FR-237 знания как данные, bounded parsing | T-114, T-121 |
| FR-238 SBOM/release checksum, нет удалённой подмены | T-132 |
| FR-239 compatibility policy | T-112, T-128 |
| FR-240 revision/digest при изменении | T-128 |
| FR-241 runtime catalog — источник доступности | T-128, T-119 |
| FR-242 лог без тел knowledge | T-129 |
| AC-01…AC-12 | T-113…T-132 (см. колонку «Результат / FR») |
| DoD | T-131, T-132 |