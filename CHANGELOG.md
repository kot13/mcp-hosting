# Changelog

## 1.0.0 — self-hosted MVP

Первый публичный self-hosted релиз. Все этапы 001–007 реализованы.

### Добавлено

- **001 Foundation**: модульный монолит, SQLite, миграции, аккаунты/токены, аудит, jobs, CLI.
- **002 Hosting**: Website Bundle v1, безопасная распаковка, деплой, публикация, preview, медиа.
- **003 Data**: коллекции со схемой, публичный read-only Data API, CRUD через management.
- **004 MCP**: Streamable HTTP `/mcp`, типизированные tools, resources, development contract, OAuth 2.1 для MCP, Account Portal.
- **005 Forms**: `backend/forms.json`, публичный приём заявок, идемпотентность, durable outbox, опциональные SMTP-уведомления.
- **006 Operations**: custom domains и fail-closed on-demand TLS, бэкапы/экспорт/restore, SEO/sitemap/JSON-LD, first-party аналитика, usage/logs.
- **007 Release**: one-command installer, release bundle с checksums/SBOM, `status`/`doctor`, upgrade/rollback runbooks, security gates, нагрузочный отчёт, restore drill.

### Безопасность

- Multi-tenancy: каждая операция проверяет account ownership, роль и scopes; installation admin не обходит изоляцию.
- OAuth: PKCE S256, одноразовые коды и refresh, audience `mcp`, немедленный отзыв.
- Argon2id для паролей; токены и секреты хранятся только как хэши.
- AES-256-GCM для внешних бэкапов; ключ хранится отдельно.

### Исправления после повторного код-ревью

- Restore напрямую из внешнего архива и `BACKUP_KEY` на чистом сервере (`hosting backup restore --archive ... --key-file ...`), без исходной Platform DB.
- Retention защищает новейшую внешне подтверждённую копию даже при серии ошибок внешнего target.
- Snapshot релизов сериализован с publish/rollback/cleanup (общий lock lifecycle).
- Исправлены пути `sites/<id>/media|deployments` в snapshot и export.
- Restore отключает pending outbox-события, исключая повторную отправку старых уведомлений.
- Public installer: согласованы env-имена overlay и устранён конфликт tmpfs/named volume для Caddy; `docker compose config` проходит.
- Startup recovery завершает schema transition для уже активного релиза после crash.
- Upgrade проверяет pre-upgrade snapshot (`backup verify`) и прерывается при неуспехе.
- Custom domain: проверка target DNS (при `PUBLIC_ADDRESSES`), полноценный TLS/HTTP probe с проверкой сертификата, hostname и заголовка инсталляции; TCP-only listener больше не даёт `active`.

### Известные ограничения

- Нет wildcard TLS и автоматического DNS; сертификаты выдаются на каждый домен.
- Внешний target бэкапов — локальный/смонтированный каталог; S3-адаптер не реализован.
- Restore — офлайн в пустой каталог; онлайн-замена production не реализована.
- Аналитика не считает уникальных пользователей; SPA-события не собираются.
- Платформа не является OS-level sandbox между сайтами.
