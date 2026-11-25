# AGENTS.md

Краткая точка входа для агентов и контрибьюторов.

- Нормативная база: [CONSTITUTION.md](CONSTITUTION.md) → [SPECIFICATION.md](SPECIFICATION.md) → активная спека в `specs/`.
- Все решения по архитектуре/безопасности — в `docs/adr/`; текущий этап — `specs/007-release/spec.md`.
- Инварианты, которые нельзя ослаблять: tenant isolation (account ownership + роли + scopes), default deny, секреты только в хэшах/вне логов, bundle никогда не исполняется на сервере, OAuth для MCP обязателен.
- Контракты: OpenAPI (`schemas/openapi`), JSON Schemas (`schemas/`), MCP-каталог (`internal/platform/capabilities`), Website Bundle v1 (`schemas/bundle-v1.json`).
- Проверки перед PR: `scripts/ci.sh`; Docker-смоук: `scripts/smoke.sh`; релизная сборка: `scripts/package-release.sh`.
- Документация пользователя — `README.md` и `docs/runbooks/`; не дублировать расходящуюся архитектуру.
