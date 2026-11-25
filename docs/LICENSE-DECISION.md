# Решение о лицензии (FR-135)

**Статус:** принято владельцем проекта.

- **Core** (`cmd/`, `internal/`, `migrations/`, `deploy/`, `install.sh`): **AGPL-3.0-only**
  (`LICENSE`). Self-hosted использование без регистрации и лицензионного сервера;
  сетевые модификации должны раскрываться.
- **Спецификации, схемы, примеры, документация** (`specs/`, `schemas/`,
  `examples/`, `docs/`, `*.md`): **Apache-2.0** (`LICENSE-APACHE-2.0`).
- **NOTICE** фиксирует атрибуцию и границы лицензий.
- Зависимости: проверяются `scripts/gates.sh`; запрещены GPL/AGPL-only зависимости,
  несовместимые с AGPL-3.0 Core. SBOM входит в release bundle.
- Managed cloud, billing и marketplace не входят в MVP; бесплатный self-hosted
  не имеет искусственных ограничений сайтов/запросов. Operator quotas — только
  техническая защита.
