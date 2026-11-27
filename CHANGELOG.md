# Changelog

## 0.1.2 — dynamic pages

### Добавлено

- **010 Dynamic pages**: декларативный collection-driven SSR. В `manifest.json` опционально объявляется `backend.routes`; приватный каталог `templates/` (`pages/*.html`, `partials/*.html`) содержит HTML-шаблоны. Платформа не исполняет пользовательский код: сервер рендерит HTML из шаблонов ограниченного профиля `go-html-v1` по декларативным запросам к коллекциям (ADR-0032).
  - Схема `schemas/routes/v1.schema.json` (+ resource `platform://schema/routes/v1`), строгий DTO, валидация путей/пересечений/циклов/`one`-уникальности.
  - Общий Public Query Resolver над существующим Data Engine: `one`/`many`, литералы и bindings `route.*`/`query.*`/`queries.<alias>.<field>` с DAG, пагинация без `COUNT`, keyset-итератор для sitemap. Публичная ACL/проекция/media-политика те же, что у `/_api`.
  - Рендерер: позитивный AST-allowlist, запрет `call`/`printf`/`html`/вложенных `range`/рекурсии/динамических шаблонов, пер-запросные хелперы (`money`/`number`/`date`/`mediaURL`/`assetURL`/`url`/`pageURL`), ограниченный контекст и выход.
  - Serving: динамические маршруты после static/clean-URL, GET/HEAD, `405`, `301` canonical, типизация query-параметров (`400`), `Cache-Control: no-store`, непротекающие ошибки; preview учитывает префикс.
  - `/sitemap.xml` объединяет static и dynamic записи, вычисляемые из живых данных; переполнение → `503`.
  - При publish/rollback динамические маршруты перепроверяются против действующей схемы и публичной политики (`dynamic_incompatible`).
  - Capability `core.dynamic_pages`; темы базы знаний `dynamic-pages`, `template-syntax`, `route-configuration`, `query-bindings`, `template-functions`, `pagination`, `dynamic-seo`.
  - Bundle без `backend.routes` не меняется. Home page: либо `public/index.html`, либо один маршрут `/` (не оба).

## 0.1.1 — production fixes

### Добавлено

- **009 База знаний агента**: единый версионируемый источник инструкций для coding agents — deep module `internal/platform/agentknowledge` (embedded-темы, `contract_version`/`knowledge_revision`/`knowledge_digest`, индекс тем, рендеринг `AGENTS.md`). `get_development_contract` расширен необязательными `profile`/`topics`/`response_mode`/`known_knowledge_digest`/`locale` (вызов с `{}` обратно совместим) и дополнительно возвращает `runtime` (фактические capabilities/limits/tools/origins), `topics` и `project_instructions` (managed block для локальной материализации `AGENTS.md`, алгоритм `managed-block-v1`). Сервер не получает file-write полномочий (ADR-0031).
- Новые versioned resources: `platform://knowledge/v1/index`, `platform://knowledge/v1/<topic>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1`; старые URI сохранены как aliases. Bootstrap `initialize` сокращён до ≤4 KiB.
- **008 Self-contained**: CertMagic встроен в Core — публичный TLS (80/443) терминируется внутри `hosting-server`, on-demand выпуск через in-process `DecisionFunc` → `domain.AskAllowed` (fail-closed), без Caddy/Docker/Compose. Рекомендуемый запуск — копирование двух бинарников; см. `docs/runbooks/bare-metal.md` (ADR-0030).
- Новые конфигурационные ключи `TLS_ENABLE`, `TLS_LISTEN_ADDR`, `HTTP_LISTEN_ADDR`, `ACME_EMAIL`, `ACME_CA`, `ACME_STORAGE_DIR`; сертификаты хранятся в `DATA_DIR/certs` (единый бекап-каталог).

### Изменено (deprecated)

- Compose/Caddy-профиль (`deploy/compose*.yaml`, `deploy/Caddyfile*`, `install.sh`) помечен deprecated и будет удалён в следующем major; local-профиль и контейнерный smoke остаются зелёными.
- `/internal/tls/ask`, `TLS_ASK_TOKEN`/`TLS_ASK_REQUIRE_PROXY`/`TLS_ASK_HOSTS` заменены in-core gate; env-переменные принимаются как no-op для совместимости `.env`.

### Исправлено

- **OAuth DCR (RFC 7591)**: `/oauth/register` принимает `grant_types`, `response_types`, `token_endpoint_auth_method`, `scope`, игнорирует неизвестные опциональные metadata-поля (отдельный декодер без `DisallowUnknownFields`, не ослабляющий strict-декодер management API), разрешает только публичные клиенты (`token_endpoint_auth_method=none`), сохраняет строгую проверку redirect URI и PKCE.
- **Sitemap**: сгенерированный `sitemap.xml` больше не начинается с комментария перед XML-декларацией (устраняет `XML or text declaration not at start of entity`); корректный `Content-Type: application/xml`.
- **Serving**: явный `/index.html` редиректит `301 → /`; релиз без рабочей `not_found`-страницы отдаёт встроенную HTML-404, а `not_found`, указывающий на `index.html`, игнорируется (не возвращает главную со статусом 404).
- **MCP discovery**: `/mcp` при 401 отдаёт `WWW-Authenticate` с `resource_metadata` (RFC 9728), чтобы клиенты обнаруживали OAuth/DCR без угадывания.
- **Документация для агента**: правило бандла «каждый сайт содержит `404.html` + `routing.not_found`»; порядок OAuth-подключения MCP-клиента задокументирован.

## 0.1.0 — self-hosted MVP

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
