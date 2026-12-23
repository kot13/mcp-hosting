# Architecture Decision Records

Решения, требующие обоснования, альтернатив и последствий. Формат: контекст → решение → альтернативы → последствия → проверка. ADR не заменяет конституцию; при конфликте приоритет у [CONSTITUTION.md](../../CONSTITUTION.md).

| ID | Решение | Статус |
|---|---|---|
| [0001](./0001-license.md) | Лицензия: AGPL-3.0-only для ядра, Apache-2.0 для спецификаций/схем/SDK | принято |
| [0002](./0002-sqlite-driver-and-pragmas.md) | SQLite-драйвер (pure Go), durability, прагмы, пул | принято |
| [0003](./0003-identity-credentials-scopes.md) | Идентичность, токены, роли, scopes | принято |
| [0004](./0004-origins-and-forwarded-headers.md) | Management/site origins, Host, forwarded headers | принято |
| [0005](./0005-idempotency.md) | Идемпотентность create/update | принято |
| [0006](./0006-capabilities-and-extension-boundary.md) | Каталог capabilities и граница расширений | принято |
| [0007](./0007-cli-boundary.md) | CLI как локальный операторский адаптер | принято |
| [0008](./0008-durable-jobs.md) | Durable jobs: lease, retry, dedup | принято |
| [0009](./0009-configuration-precedence.md) | Конфигурация: precedence, валидация, redaction | принято |
| [0010](./0010-releases-and-atomic-publish.md) | Неизменяемые релизы, атомарная публикация, recovery | принято |
| [0011](./0011-bundle-safety-and-quotas.md) | Безопасность ZIP, квоты и MIME-политика | принято |
| [0012](./0012-manifest-v1-and-capabilities.md) | Manifest v1 и capability-gating | принято |
| [0013](./0013-upload-credentials-and-state-machine.md) | Upload credential и state machine | принято |
| [0014](./0014-preview-authorization.md) | Preview: подписанный URL, срок и изоляция | принято |
| [0015](./0015-cli-deploy-over-api.md) | CLI deploy через management API | принято |
| [0016](./0016-site-db-manager.md) | SQLite per site: Database Manager, LRU, координация записи | принято |
| [0017](./0017-field-types-and-decimal.md) | Типы полей, decimal и представление значений | принято |
| [0018](./0018-schema-migrations-and-revisions.md) | Безопасные миграции схемы и ревизии | принято |
| [0019](./0019-public-data-access.md) | Публичный доступ: allowlist, предикат, непротекающий 404 | принято |
| [0020](./0020-media-storage-and-policy.md) | Медиа: immutable blobs, MIME-политика, публикация | принято |
| [0021](./0021-bundle-versus-effective-schema.md) | Bundle и схема: desired vs effective | принято |
| [0022](./0022-mcp-transport-and-revision.md) | MCP: ревизия протокола, транспорт, матрица клиентов | принято |
| [0023](./0023-mcp-tools-and-confirmations.md) | MCP: tool-схемы, ошибки, идемпотентность, подтверждения | принято |
| [0024](./0024-oauth-and-identity-stack.md) | Multi-tenancy, идентичность и OAuth для MCP | принято |
| [0025](./0025-forms-and-outbox.md) | Формы, транзакционная запись и outbox-уведомления | принято |
| [0026](./0026-domains-and-tls.md) | Домены, проверка владения и on-demand TLS | принято |
| [0027](./0027-backup-restore.md) | Снимки, внешние копии, экспорт и восстановление | принято |
| [0028](./0028-seo-processing.md) | Детерминированная SEO-обработка релиза | принято |
| [0029](./0029-analytics-and-ops.md) | First-party аналитика и эксплуатационная видимость | принято |
| [0030](./0030-certmagic-in-core.md) | CertMagic в Core, отказ от внешнего TLS-прокси как runtime-зависимости | принято |
| [0031](./0031-agent-knowledge-and-contract.md) | Единая база знаний агента и расширение development contract | предлагается |
| [0032](./0032-one-public-domain-per-site.md) | Один сайт — один публичный домен (slug-хост или custom-домен) | принято |
| [0033](./0033-dynamic-pages-declarative-ssr.md) | Динамические страницы: декларативный SSR на коллекциях, go-html-v1, bounded execution | предлагается |
| [0034](./0034-mcp-agent-skills.md) | Доставка платформенного навыка через MCP (SEP‑2640) | предлагается |
| [0035](./0035-collection-sync.md) | Сервисный доступ к записям сайта и пакетная синхронизация по уникальному полю | принято |
| [0036](./0036-commerce.md) | Commerce: системные данные, подтверждение цены и заказ | принято |
| [0037](./0037-events-and-integrations.md) | Events & Integrations: transactional outbox и безопасная внешняя доставка | принято |

План и задачи этапа: [docs/plans](../plans/).
