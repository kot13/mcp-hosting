# MCP-native Hosting

> Frontend as Code. Backend as Configuration. Deployment as Artifact. Management as MCP.

Платформа для размещения статических сайтов и декларативных backend-возможностей через MCP, с независимым операторским CLI. Нормативные документы: [CONSTITUTION.md](./CONSTITUTION.md), [SPECIFICATION.md](./SPECIFICATION.md), этапные спецификации в [specs/](./specs/).

## Статус

| Этап | Спецификация | Состояние |
|---|---|---|
| 001 Foundation | [specs/001-foundation/spec.md](./specs/001-foundation/spec.md) | реализован, A001-01…A001-07 покрыты тестами |
| 002 Hosting | [specs/002-hosting/spec.md](./specs/002-hosting/spec.md) | реализован, A002-01…A002-07 покрыты тестами |
| 003 Data | [specs/003-data/spec.md](./specs/003-data/spec.md) | **реализован**, A003-01…A003-07 покрыты тестами |
| 004 MCP | [specs/004-mcp/spec.md](./specs/004-mcp/spec.md) | **реализован**, A004-01…A004-11 и multi-tenancy покрыты тестами |
| 005 Forms | [specs/005-forms/spec.md](./specs/005-forms/spec.md) | **реализован**, A005-01…A005-07 покрыты тестами |
| 006 Operations | [specs/006-operations/spec.md](./specs/006-operations/spec.md) | **реализован**, A006-01…A006-09 покрыты тестами |
| 007 Release | [specs/007-release/spec.md](./specs/007-release/spec.md) | **release candidate**: installer, bundle, SBOM, gates, нагрузка, restore drill; ограничения — в [отчёте](docs/reports/007-release-readiness.md) |
| 008 Self-contained | [specs/008-self-contained/spec.md](./specs/008-self-contained/spec.md) | **частично реализован**: CertMagic в Core, TLS без Caddy, bare-metal «два бинарника»; A008-01/04/05/07 (реальный выпуск CA, HTTP-01, HTTPS для management/slug, restore сертификатов) не приняты — см. [отчёт](docs/reports/008-self-contained-report.md) |
| 009 Agent knowledge | [specs/009-agent-knowledge/spec.md](./specs/009-agent-knowledge/spec.md) | **реализован**: self-describing MCP, versioned knowledge, локальная материализация `AGENTS.md`, protocol/packaged/real-agent acceptance — см. [отчёт](docs/reports/009-agent-knowledge-report.md) |

Работает: Core (Go, один процесс), auth/RBAC и scoped credentials, реестр сайтов, Website Bundle v1 с безопасной валидацией ZIP, pipeline `prepare → upload → validate → publish → rollback`, неизменяемые релизы с CAS и crash recovery, статическая раздача с clean URLs/ETag/304/404-страницей, preview с подписанным URL, **SQLite на сайт с Database Manager (LRU), типизированные коллекции, безопасные additive-миграции схемы, management CRUD, публичный Data API, медиа**, **MCP-сервер (23 tool'а, resources, development contract, stdio bridge)**, CLI, **self-contained TLS (CertMagic в Core, без Caddy)** и deprecated Compose-профиль, аудит, метрики, CI.

Не реализовано: SPA fallback, SSR, произвольный SQL/JOIN, полнотекстовый поиск, wildcard TLS и автоматический DNS, S3-адаптер бэкапов, онлайн-замена production при restore.

Документы: [план 001](docs/plans/001-foundation-technical-plan.md), [план 002](docs/plans/002-hosting-technical-plan.md), [задачи 002](docs/plans/002-hosting-tasks.md), [план 003](docs/plans/003-data-technical-plan.md), [задачи 003](docs/plans/003-data-tasks.md), [план 004](docs/plans/004-mcp-technical-plan.md), [задачи 004](docs/plans/004-mcp-tasks.md), [ADR](docs/adr/README.md), отчёты [001](docs/reports/001-acceptance-report.md), [002](docs/reports/002-acceptance-report.md), [003](docs/reports/003-acceptance-report.md), [004](docs/reports/004-acceptance-report.md).

## Быстрый старт: bare-metal (рекомендуется)

Два бинарника (`hosting-server` + `hosting`) без Docker/Compose/Caddy. См.
[runbook bare-metal](docs/runbooks/bare-metal.md):

```bash
export DATA_DIR=/var/lib/mcp-hosting HTTP_ADDR=127.0.0.1:8080
hosting init --data-dir "$DATA_DIR"
hosting-server &
hosting bootstrap --json          # печатает admin-токен один раз
```

Публичный HTTPS добавляется флагами `TLS_ENABLE=1`, `ACME_EMAIL`, `ACME_CA` и
портами 80/443 (см. runbook, раздел «Порты и привилегии»). Smokes без Docker:
`scripts/smoke-bare-metal.sh`.

## Быстрый старт: Docker Compose (deprecated)

> Compose/Caddy-профиль сохранён рабочим, но больше не развивается и будет удалён
> в следующем major; рекомендуемый путь — bare-metal выше.

Нужны Docker Engine и Compose v2. Это local-профиль (loopback-HTTP через Caddy, только для разработки); для публичного HTTPS используйте bare-metal выше — production-профиль теперь тоже терминирует TLS внутри Core (без Caddy).

```bash
docker compose -f deploy/compose.yaml up -d --build --wait
curl -fsS -H 'Host: localhost' http://localhost:8080/healthz
curl -fsS -H 'Host: localhost' http://localhost:8080/readyz

# Один раз: installation admin и его токен (сохраните токен)
docker compose -f deploy/compose.yaml exec -T core /hosting bootstrap --json
```

Создать сайт и опубликовать готовый статический сайт:

```bash
export ADMIN_TOKEN='mch_...'
curl -fsS -X POST http://localhost:8080/management/v1/sites \
  -H 'Host: localhost' -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Bike Store","slug":"bikes"}'
# → site id site_...

# Каталог с manifest.json + public/ (или готовый .zip)
docker compose -f deploy/compose.yaml cp ./my-site/. core:/tmp/my-site
docker compose -f deploy/compose.yaml exec -T core /hosting deploy /tmp/my-site \
  --site site_... --api http://localhost:8080 --token "$ADMIN_TOKEN" --json

# Открыть сайт (Host = slug.localhost)
curl -fsS -H 'Host: bikes.localhost' http://localhost:8080/
```

Остановка: `docker compose -f deploy/compose.yaml down` (данные в volume `platform_data`; `-v` удаляет их).

## Быстрый старт: локально

```bash
go build -o bin/hosting-server ./cmd/server
go build -o bin/hosting ./cmd/cli

export DATA_DIR="$PWD/data"
./bin/hosting init
./bin/hosting bootstrap --json          # один раз; сохраните token
./bin/hosting-server                    # 127.0.0.1:8080, метрики 127.0.0.1:9090
```

```bash
export DATA_DIR="$PWD/data"
./bin/hosting account create --name "Bike Store" --json
./bin/hosting token create --account acc_... --scope sites:read,sites:write --expires 720h --json
./bin/hosting bundle validate ./my-site          # локальная проверка Bundle
./bin/hosting deploy ./my-site --site site_... --api http://localhost:8080 --token "$TOKEN"
./bin/hosting deployments list --site site_... --token "$TOKEN"
./bin/hosting rollback --site site_... --deployment dep_... --token "$TOKEN"
```

Локальные origins: management `http://localhost:8080`, сайты `http://<slug>.localhost:8080` (браузеры резолвят `*.localhost`; для иных резолверов используйте явный `Host`/`--resolve`).

## Website Bundle v1

Формат и правила: [schemas/website-bundle/README.md](schemas/website-bundle/README.md), JSON Schema: [manifest-v1.schema.json](schemas/website-bundle/manifest-v1.schema.json).

```text
website.zip
  manifest.json          # обязателен, strict schema
  public/                # готовые браузерные файлы; index.html обязателен
    index.html
    404.html
    assets/style.css
  backend/               # 003/005: в 002 отклоняется
```

- Сборка выполняется **только** локально/в CI. Сервер не запускает npm/node/компиляторы и никогда не исполняет файлы из архива.
- Лимиты по умолчанию: 100 MiB ZIP, 500 MiB распаковано, 20 000 файлов, 100 MiB файл, compression ratio 100.
- Отклоняются: zip slip/абсолютные/Windows-пути, symlink/hardlink/спецфайлы, дубликаты путей, вложенные архивы, исполняемые файлы, скрытые файлы, `.map`, неизвестные расширения, reserved-пути `_api/_forms/_media/_analytics/_platform`.
- `backend.collections` и `backend.forms` поддерживаются; `features` (`seo/analytics/sitemap`) обрабатываются этапом 006 (SEO/sitemap) и принимаются с предупреждением о planned-возможностях, если они ещё не включены.

Три build-фикстуры (plain HTML, Astro static, Vite build) — [tests/fixtures](tests/fixtures/README.md); это уже собранный вывод, сервер его не собирает.

## Management API v1

| Метод | Путь | Scope | Назначение |
|---|---|---|---|
| GET | `/healthz`, `/readyz` | — | liveness/readiness |
| GET | `/management/v1/capabilities` | токен | каталог возможностей |
| GET/POST | `/management/v1/sites` | `sites:read` / `sites:write` | список/создание |
| GET/PATCH | `/management/v1/sites/{site_id}` | `sites:read` / `sites:write` | чтение/изменение |
| POST | `/management/v1/sites/{site_id}/deployments` | `sites:write` | prepare: size+SHA-256 → upload credential |
| PUT | `/management/v1/uploads/{token}` | upload credential | потоковая загрузка архива |
| GET | `.../deployments`, `.../deployments/{id}` | `sites:read` | история/статус |
| POST | `.../{id}/validate` | `sites:write` | безопасная распаковка и материализация релиза |
| POST | `.../{id}/publish` | `sites:write` | CAS-активация (`expected_active_deployment_id`) |
| POST | `.../{id}/rollback` | `sites:write` | активация прежнего целого релиза |
| GET | `.../{id}/preview` | `sites:read` | подписанный preview URL |

Контракт: [OpenAPI 3.1](schemas/openapi/management-v1.json), JSON Schema в [schemas/](schemas/). Ошибки: `{"error":{"code","message","request_id","details?"}}`; коды: `validation_failed`, `unauthorized`, `forbidden`, `not_found`, `conflict`, `invalid_state`, `checksum_mismatch`, `stale_active_deployment`, `integrity_failed`, `too_large`, `rate_limit`, `unavailable`.

- Аутентификация: `Authorization: Bearer mch_...`, в БД только SHA-256; токен показывается один раз. Scopes: `admin`, `sites:read`, `sites:write`, `tokens:write`, `accounts:write`.
- Идемпотентность: `Idempotency-Key` на prepare/publish/rollback; повтор с тем же payload возвращает тот же результат, иной payload → `409`.
- Upload credential привязан к site/deployment, живёт `UPLOAD_TTL`, проверяет размер и SHA-256; повтор тех же байтов безопасен.
- Чужой сайт/деплой неотличим от отсутствующего (`404`); site-scoped токен ограничен одним сайтом.
- Превью: `/_platform/preview/<signed-token>/...` на origin сайта, только GET/HEAD, `X-Robots-Tag: noindex`, `Cache-Control: no-store`, срок `PREVIEW_TTL`.

Раздача: `/` → `index.html`; `/path/` → `path/index.html`; `/path` → 301 `/path/`; 404 — настроенная HTML-страница; `ETag`/`If-None-Match`, `Last-Modified`, MIME allowlist + `nosniff`, HTML `no-cache`, hashed assets `immutable`. `bundle.zip`, `files.json`, staging и чужие сайты не отдаются.

## Коллекции и Data API

Схема коллекций: [schemas/collections/v1.schema.json](schemas/collections/v1.schema.json), формат и правила — в [плане 003](docs/plans/003-data-technical-plan.md).

```bash
# 1. Объявить схему (локальный файл, можно версионировать в репозитории фронтенда)
cat > collections.json <<'JSON'
{
  "schema_version": 1,
  "collections": [{
    "name": "products",
    "fields": {
      "title": {"type": "string", "required": true, "max_length": 200},
      "slug": {"type": "string", "required": true, "unique": true},
      "price_minor": {"type": "integer", "min": 0},
      "published": {"type": "boolean", "default": false}
    },
    "access": {"public_read": {
      "fields": ["title", "slug", "price_minor"],
      "where": {"published": true},
      "filterable": ["slug"],
      "sortable": ["title", "price_minor"]
    }, "public_write": false}
  }]
}
JSON

./bin/hosting schema plan  --site site_... --file collections.json --expected-revision 1
./bin/hosting schema apply --site site_... --plan-id plan_...
./bin/hosting collections list --site site_...
```

```bash
# 2. Записи (batch ≤100, атомарно)
./bin/hosting records upsert --site site_... --collection products --file records.json
./bin/hosting records list   --site site_... --collection products --limit 20
./bin/hosting records delete --site site_... --collection products --ids rec_... --confirm

# 3. Медиа
./bin/hosting media upload  --site site_... --file ./photo.png --mime image/png
./bin/hosting media publish --site site_... --id med_...
./bin/hosting media list    --site site_... --delete ...
```

```bash
# 4. Публичное чтение на origin сайта
curl -sS -H 'Host: bikes.localhost' 'http://localhost:8080/_api/v1/collections/products?sort=title'
curl -sS -H 'Host: bikes.localhost' 'http://localhost:8080/_api/v1/collections/products?slug=city-bike'
curl -sS -H 'Host: bikes.localhost' 'http://localhost:8080/_api/v1/collections/products/rec_...'
curl -sSI -H 'Host: bikes.localhost' 'http://localhost:8080/_media/med_...'
```

Правила, которые обеспечивает платформа:

- Доступ закрыт по умолчанию: публична только коллекция с `public_read` и непустым `fields`.
- Проекция, фильтры и сортировка — только из allowlist; серверный `where` добавляется всегда.
- Скрытая запись/коллекция и отсутствующая неотличимы (`404`); значения не логируются.
- Изменения схемы только additive: новые коллекции, nullable/default-поля, индексы, ослабление ограничений. Удаление, смена типа и ужесточение отклоняются (`unsupported_change`).
- Публичная политика меняется отдельным вызовом с `confirm: true`, а не миграцией (`access_change_requires_explicit_apply`).
- Медиа: immutable blobs, MIME-allowlist (SVG/HTML/JS отклоняются), приватно по умолчанию, квота на сайт, удаление запрещено при ссылках.
- Decimal передаётся канонической строкой (без float), datetime — RFC3339 UTC.

## Установка одной командой (007)

```bash
# Из проверенного release bundle (после sha256sum -c SHA256SUMS)
./install.sh                    # local: http://localhost:8080, без DNS/S3/SMTP/LLM
sudo ./install.sh --domain example.org --management admin.example.org   # public: 80/443

docker compose --project-name mcp-hosting exec -T core /hosting bootstrap --json
```

- `install.sh` не меняет firewall/DNS/системные пакеты, сохраняет существующий `.env` и не ротирует секреты; при отсутствии Docker объясняет установку.
- CLI: `hosting status [--url …]`, `hosting doctor`, `hosting version`; upgrade — `./install.sh --upgrade` с pre-upgrade snapshot; uninstall сохраняет volumes, `--purge` требует явного подтверждения.
- Release bundle (`scripts/package-release.sh`): linux/amd64+arm64 бинарники, compose/Caddy, runbooks, `.env.example`, `sbom.json`, `SHA256SUMS`, инструкция проверки подписи.
- Лицензия: AGPL-3.0-only для Core, Apache-2.0 для спецификаций/схем/примеров ([решение](docs/LICENSE-DECISION.md)).
- Отчёт готовности и ограничения: [007-release-readiness.md](docs/reports/007-release-readiness.md), производительность: [007-performance.md](docs/reports/007-performance.md).

## Домены и HTTPS (006A / 008)

```bash
# Local-профиль работает без DNS/TLS: http://<slug>.localhost:8080
# Production: TLS терминируется внутри hosting-server (CertMagic, ADR-0030),
# публичные листенеры 80/443; Caddy не нужен. Запуск — копированием двух
# бинарников, см. docs/runbooks/bare-metal.md.
TLS_ENABLE=1 ACME_EMAIL=ops@example.com \
SITE_BASE_DOMAIN=example.com MANAGEMENT_HOSTS=admin.example.com \
PUBLIC_SCHEME=https PUBLIC_PORT=443 \
OAUTH_ISSUER=https://admin.example.com OAUTH_RESOURCE=https://admin.example.com/mcp \
  ./hosting-server
```

Добавление домена:

```bash
curl -X POST https://admin.example.com/management/v1/sites/$SITE/domains \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"hostname":"shop.example.com"}'
# → dns.txt_name=_mch.shop.example.com, dns.txt_value=mch-verify=...
# владелец публикует TXT и A/AAAA, затем:
curl -X POST https://admin.example.com/management/v1/sites/$SITE/domains/shop.example.com/verify \
  -H "Authorization: Bearer $TOKEN"
```

Статусы: `pending_verification → verified → provisioning_tls → active` (или `failed`). Сертификат (CertMagic) выпускается только после `verified`; fail-closed gate встроен в Core и не публикуется наружу. `Host` без записи в реестре не раскрывает сайт. MCP tools: `add_domain`, `verify_domain`, `list_domains`, `remove_domain`, `set_primary_domain`.

## SEO, аналитика и эксплуатация (006C–006D)

- **SEO**: при publish релиз обрабатывается детерминированно — аудит title/description/canonical/lang/ссылок, консервативное заполнение из manifest, JSON-LD только для allowlist `business_type`, sitemap/robots из реальных indexable-страниц. Результат пишется в overlay (`deployments/<id>/seo/`), оригинальный bundle не меняется. `GET /management/v1/sites/{id}/seo`, MCP `audit_seo`; preview — `X-Robots-Tag: noindex, nofollow`.
- **Аналитика**: отдельная `analytics.sqlite`, серверные просмотры HTML и принятые заявки, только path/referrer-домен, без IP/cookies/payload. Батчи, opt-out по сайту, retention 400 дней. `GET/PATCH /management/v1/sites/{id}/analytics`, MCP `get_analytics`, `set_analytics`.
- **Эксплуатация**: `GET /management/v1/usage`, `GET /sites/{id}/logs`, MCP `get_usage`, `get_logs`. Usage показывает возраст/состояние backup, external verification, storage и degraded-причины; logs — только action/result/time/request_id, без PII и секретов.

## Бэкапы, экспорт и восстановление (006B)

```bash
hosting backup create --json          # консистентный снимок установки
hosting backup list                   # состояние, размер, external_state
hosting backup verify --id bak_...    # перечитать manifest и checksums

# Disaster recovery на чистом сервере: только внешний архив + ключ
hosting backup restore --archive bak_....tar.gz.enc \
  --key-file /run/secrets/backup.key --target-dir /srv/restored

# Либо по id, если исходная Platform DB доступна:
hosting backup restore --id bak_... --target-dir /srv/restored
MCP_HOSTING_DATA_DIR=/srv/restored hosting serve
```

- Снимок включает platform.sqlite, все Site DB (`VACUUM INTO`), медиа и served releases, manifest v1 с SHA-256.
- `BACKUP_KEY` включает AES-256-GCM; внешняя копия получает `verified` только после перечитывания и сверки checksum. Без ключа — `degraded`.
- Ежедневное расписание по умолчанию (`BACKUP_INTERVAL=24h`), retention 7; новейшая внешне подтверждённая копия и текущий снимок не удаляются.
- `hosting export --site <id>` — переносимый архив сайта: DB, `records.json`, медиа, релизы (`sites/<id>/...`); без credentials и platform.sqlite. Restore отключает старые pending-уведомления.
- Runbook: [docs/runbooks/restore.md](docs/runbooks/restore.md). MCP tools: `create_backup`, `get_backup`, `prepare_export`.

## Формы и заявки

Форма описывается декларативно в `backend/forms.json` и становится активной только после publish:

```json
{
  "schema_version": 1,
  "forms": [{
    "name": "contact",
    "collection": "leads",
    "fields": {
      "name": {"required": true, "max_length": 100},
      "email": {"required": true, "format": "email"},
      "message": {"required": true, "max_length": 2000}
    },
    "protection": {"rate_limit_per_minute": 5, "honeypot": "website"},
    "actions": [{"type": "core.record.create"}, {"type": "core.owner.notify"}]
  }]
}
```

Посетитель отправляет `POST /_forms/v1/contact` на origin сайта (JSON или form-urlencoded). Платформа проверяет поля, пишет запись, idempotency-ключ и outbox-событие одной транзакцией. Агент читает заявки через MCP `list_submissions` или `GET /management/v1/sites/{id}/forms/contact/submissions`; публичное чтение коллекции заявок остаётся закрытым.

- Повтор с тем же `Idempotency-Key` и payload возвращает тот же `submission_id`; другой payload — `409`.
- Honeypot отвечает успехом, но не пишет; rate limit — на форму и IP.
- SMTP опционален: без него заявки сохраняются, уведомления помечаются `disabled` и capability честно сообщает статус.
- Preview не пишет заявки; rollback сохраняет уже собранные данные.

## Пользователи, аккаунты и OAuth

Платформа мультитенантна: пользователи входят в личные и корпоративные аккаунты с ролями `owner`/`admin`/`member`/`viewer`; сайты принадлежат аккаунтам. Владелец ресурса определяется сервером из токена/сессии/гранта, а не из тела запроса.

```bash
# Bootstrap создаёт администратора установки: токен для автоматизации
# и одноразовый пароль для Account Portal.
./bin/hosting bootstrap --json
# → {"token":"mch_...","portal_email":"admin@localhost","portal_password":"...", ...}

# Account Portal (серверный HTML, без frontend build pipeline)
open http://localhost:8080/portal
```

Возможности портала: вход и регистрация по политике `ACCOUNT_REGISTRATION=open|invite|closed`, список аккаунтов и сайтов, персональные и сервисные токены, участники и роли, подключённые MCP-клиенты и отзыв разрешений. Контент по-прежнему управляется через MCP — портал не является CMS.

### OAuth для MCP (обязателен)

```text
AI-клиент → /.well-known/oauth-protected-resource
          → /.well-known/oauth-authorization-server
          → POST /oauth/register           (DCR, публичный клиент)
          → GET  /oauth/authorize?...       (редирект на /portal/login при необходимости)
          → экран согласия: выбор аккаунта и scopes
          → POST /oauth/authorize           (CSRF, code + PKCE S256)
          → POST /oauth/token               (authorization_code → access + refresh)
          → POST /mcp с Authorization: Bearer <access token>
```

- Ревизия MCP-транспорта: Streamable HTTP, `2025-06-18` / `2025-11-25` / `2026-07-28`.
- Redirect URI проверяется точно (https; http только для loopback); PKCE S256 обязателен; коды одноразовые (10 минут); refresh ротируется.
- Access token живёт 1 час и имеет audience `/mcp`; management REST API его не принимает. PAT/сервисные токены продолжают работать для CLI/CI.
- Отзыв разрешения в портале немедленно блокирует access и refresh токены.
- Внешний OIDC/Keycloak не требуется; решение и альтернативы — [ADR-0024](docs/adr/0024-oauth-and-identity-stack.md).

## MCP (управление агентом)

Endpoint: `POST /mcp` на management origin, Streamable HTTP (stateless), ревизии `2025-06-18` / `2025-11-25` / `2026-07-28`. Каждый запрос аутентифицируется bearer-токеном; MCP-сессия не является credential. Для coding clients сервер публикует OAuth 2.1 discovery и использует authorization code + PKCE S256, как описано выше.

```bash
# Пример: discovery и вызов tool через curl (JSON-RPC)
curl -sS -X POST http://localhost:8080/mcp \
  -H 'Host: localhost' -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'

# Development contract (bundle layout, лимиты, workflow, ошибки)
curl -sS -X POST http://localhost:8080/mcp ... \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_development_contract","arguments":{}}}'
```

Подключение поддерживаемых клиентов (Claude Code, Cursor, Codex CLI и любые token-capable Streamable HTTP клиенты):

```json
{
  "mcpServers": {
    "mcp-hosting": {
      "type": "http",
      "url": "http://localhost:8080/mcp",
      "headers": { "Authorization": "Bearer mch_..." }
    }
  }
}
```

Клиенты без поддержки HTTP-заголовков используют stdio bridge (токен берётся из env, а не из argv):

```bash
export HOSTING_API_TOKEN='mch_...'
./bin/hosting mcp serve --api http://localhost:8080
```

Tools (23): `get_capabilities`, `get_development_contract`; `create_site`, `list_sites`, `get_site`, `update_site`; `prepare_deployment`, `validate_deployment`, `get_deployment`, `list_deployments`, `publish_deployment`, `rollback_deployment`; `list_collections`, `get_collection_schema`, `plan_schema_change`, `apply_schema_change`; `list_records`, `get_record`, `upsert_records`, `delete_records`; `prepare_media_upload`, `list_media`, `delete_media`.

Resources: `platform://instructions`, `platform://schema/bundle/v1`, `platform://schema/collections/v1`, `platform://openapi/management-v1`, `platform://examples/{plain-html,astro,vite}`; база знаний агента: `platform://knowledge/v1/index`, `platform://knowledge/v1/<topic>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1`.

База знаний (ADR-0031) — единый источник инструкций для coding agents. `get_development_contract` принимает необязательные `profile`, `topics` (≤10), `response_mode` (`manifest`/`inline`/`agents_md`), `known_knowledge_digest` и `locale` (v1 — `en`); вызов с `{}` остаётся рабочим. Ответ дополнительно возвращает `contract_version`/`knowledge_revision`/`knowledge_digest`, `runtime` (capabilities/limits/tools/origins из фактической установки) и `project_instructions` — готовый managed block для локальной материализации `AGENTS.md` (алгоритм `managed-block-v1`; сервер не пишет в файловую систему клиента).

Рабочий сценарий coding agent:

1. Подключить MCP URL и пройти OAuth.
2. В начале сессии вызвать `get_development_contract`; при наличии Resources загрузить только нужные темы.
3. До изменения исходников создать или обновить локальный `AGENTS.md` из `project_instructions`, сохраняя пользовательский текст вне managed block.
4. Локально собрать Website Bundle, затем выполнить `prepare → upload → validate → publish`.
5. Проверить опубликованный URL реальным HTTP-запросом и вернуть пользователю URL и deployment ID.

Клиент без MCP Resources запрашивает темы inline через `response_mode=inline|agents_md`. Клиент без доступа к файловой системе получает `status=materialization_required` и готовый payload, но не должен сообщать, что `AGENTS.md` создан. Сервер никогда не записывает файлы в workspace клиента. Автоматизированная приёмка реальным coding agent запускается командой `scripts/acceptance-agent.sh`; результат последнего прогона зафиксирован в [отчёте этапа 009](docs/reports/009-agent-knowledge-report.md).

- Ошибки tools структурированы: `code`, `message`, `request_id`, `details`, `retryable`; текст ответа — тот же JSON.
- Мутации принимают `idempotency_key`; `delete_records` требует dry-run и подписанный `confirm_token` (TTL 5 минут, привязка к principal/site/collection/ids/revision).
- Upload URL и токены не пишутся в логи: путь `/management/v1/uploads/<token>` редактируется, SDK-логгер ограничен уровнем Info.
- Scope-матрица: чтение — `sites:read`, мутации — `sites:write`; tenant-изоляция проверяется в доменном слое.

## Конфигурация

Precedence: **defaults < `CONFIG_FILE` (JSON) < env**. Валидация при старте, секреты маскируются. Полный список — в [ADR-0009](docs/adr/0009-configuration-precedence.md) и [плане 002](docs/plans/002-hosting-technical-plan.md).

| Переменная | Default | Смысл |
|---|---|---|
| `DATA_DIR` | `/var/lib/mcp-hosting` | SQLite + сайты |
| `HTTP_ADDR` / `OPERATOR_ADDR` | `127.0.0.1:8080` / `127.0.0.1:9090` | публичный / внутренний (metrics) listener |
| `MANAGEMENT_HOSTS` / `SITE_BASE_DOMAIN` | `localhost,127.0.0.1` / `localhost` | origins |
| `TRUSTED_PROXY_CIDRS` | пусто | доверенные proxy для `X-Forwarded-*` |
| `TLS_ENABLE` / `TLS_LISTEN_ADDR` / `HTTP_LISTEN_ADDR` | false / `0.0.0.0:443` / `0.0.0.0:80` | встроенный TLS (CertMagic) и публичные листенеры 443/80 |
| `ACME_EMAIL` / `ACME_CA` / `ACME_STORAGE_DIR` | пусто / Let's Encrypt / `<DATA_DIR>/certs` | ACME-аккаунт, CA, хранилище сертификатов |
| `ALLOW_EXTERNAL_PROXY` | false | opt-in на терминирование TLS внешним proxy при `PUBLIC_SCHEME=https` |
| `BUNDLE_MAX_BYTES` / `BUNDLE_MAX_EXTRACTED_BYTES` | 100 MiB / 500 MiB | квоты архива |
| `BUNDLE_MAX_FILES` / `BUNDLE_MAX_FILE_BYTES` | 20000 / 100 MiB | квоты файлов |
| `BUNDLE_MAX_COMPRESSION_RATIO` | 100 | защита от zip bomb |
| `UPLOAD_TTL` / `PREVIEW_TTL` | 1h / 30m | сроки credential/preview |
| `DEPLOYMENT_RETENTION` / `DEPLOYMENT_CLEANUP_GRACE` | 10 / 0 | хранимые релизы и защита от GC |
| `MAX_CONCURRENT_UPLOADS` | 4 | одновременные загрузки |
| `DISK_FREE_RESERVE_BYTES` | 1 GiB | preflight свободного диска |
| `SITEDB_MAX_OPEN` | 16 | одновременно открытых БД сайтов (LRU) |
| `SITEDB_IDLE_TIMEOUT` / `SITEDB_BUSY_TIMEOUT` | 5m / 5s | закрытие простаивающих БД / busy timeout |
| `SITEDB_QUOTA_BYTES` | 1 GiB | квота данных сайта (файл + WAL) |
| `MEDIA_QUOTA_BYTES` / `MEDIA_MAX_BYTES` | 1 GiB / 25 MiB | квота медиа на сайт / размер объекта |
| `MEDIA_UPLOAD_TTL` | 1h | срок upload credential медиа |
| `DATA_QUERY_TIMEOUT` / `DATA_MAX_LIMIT` / `DATA_MAX_OFFSET` | 2s / 100 / 10000 | лимиты публичных запросов |
| `MCP_ENABLED` | true | включить `/mcp` |
| `MCP_MAX_REQUEST_BYTES` / `MCP_MAX_RESPONSE_BYTES` | 1 MiB / 256 KiB | лимиты MCP-сообщений |
| `MCP_TOOL_TIMEOUT` / `MCP_PAGE_SIZE` | 30s / 50 | таймаут tool call / страница списков |
| `MCP_CONFIRM_TTL` | 5m | срок confirmation-токена |
| `OAUTH_ISSUER` / `OAUTH_RESOURCE` | `http://localhost:8080` / `…/mcp` | issuer и audience OAuth |
| `ACCOUNT_REGISTRATION` | `invite` | политика регистрации: `open`, `invite`, `closed` |
| `FORMS_MAX_BODY` | `65536` | максимальный размер тела заявки, байт |
| `SMTP_ADDR` / `SMTP_FROM` | — | включают уведомления владельцу; без них события помечаются `disabled` |
| `SMTP_USERNAME` / `SMTP_PASSWORD` / `SMTP_INSECURE` | — | SMTP AUTH и режим без TLS (только loopback) |
| `BACKUP_KEY` | — | base64-ключ 32 байта для AES-GCM внешних копий |
| `BACKUP_EXTERNAL_DIR` | — | внешний target (локальный/смонтированный); без ключа копия degraded |
| `BACKUP_RETENTION` / `BACKUP_INTERVAL` | `7` / `24h` | сколько снимков хранить и как часто создавать |
| `SQLITE_SYNCHRONOUS` / `SQLITE_BUSY_TIMEOUT` | NORMAL / 5s | durability/конкуренция |
| `ALLOW_NON_LOOPBACK_BIND` | false | явное разрешение не-loopback bind |

Preview signing key хранится в `platform_settings`, генерируется при первом старте 002 и переживает рестарт.

## Тесты и приёмка

```bash
scripts/ci.sh            # gofmt, vet, build, test, -race, govulncheck
scripts/smoke.sh         # Docker Compose: health, deploy, serving, restart, rollback
go test ./...            # unit + integration
```

| Критерий | Где проверяется |
|---|---|
| A001-01…07 | `tests/a001_*`, `tests/smoke/compose_test.go` |
| A002-01 | `tests/a002_01_bundles_test.go` (plain/Astro/Vite, без сборки на сервере) |
| A002-02 | `tests/a002_02_serving_test.go` |
| A002-03 | `tests/a002_03_bundle_security_test.go` (zip slip/bomb/dup/symlink/hash/квоты/чужой доступ/диск) |
| A002-04 | `tests/a002_04_publish_rollback_test.go` (CAS, идемпотентность, rollback) |
| A002-05 | `tests/a002_05_recovery_test.go` (crash-состояния, повреждение active, fallback) |
| A002-06 | `tests/a002_06_preview_test.go` |
| A002-07 | `tests/a002_07_isolation_cleanup_test.go` |
| A003-01 | `tests/a003_01_isolation_test.go` (разные БД, lazy init, reserved names) |
| A003-02 | `tests/a003_02_public_api_test.go` (динамика без релиза, скрытые записи/поля) |
| A003-03 | `tests/a003_03_validation_test.go` (типы, decimal, unique, FK, batch, инъекции) |
| A003-04 | `tests/a003_04_schema_test.go` (additive, конфликты, идемпотентность, access) |
| A003-05 | `tests/a003_05_recovery_test.go` (journal, abandon, rollback, bundle schema) |
| A003-06 | `tests/a003_06_media_test.go` (MIME, квоты, checksums, ссылки, изоляция) |
| A003-07 | `tests/a003_07_lru_test.go` (LRU-лимит, параллельная запись, таймаут) |
| A004-01 | `tests/a004_01_protocol_test.go` (initialize, discovery, негативы транспорта) |
| A004-02 | `tests/a004_02_workflow_test.go` (contract → ZIP → publish → GET URL) |
| A004-03 | `tests/a004_03_sync_test.go` (MCP ↔ public API ↔ management HTTP) |
| A004-04 | `tests/a004_04_scopes_test.go` (scopes, два владельца, чужие ID) |
| A004-05 | `tests/a004_05_errors_test.go` (исправимые ошибки, идемпотентность, stale revision) |
| A004-06 | `tests/a004_06_confirmation_test.go` (dry-run, привязка токена, секреты в логах) |
| A004-07 | `tests/a004_07_contract_test.go` (contract = реализованные capabilities) |

Контрактные тесты сверяют OpenAPI с маршрутами, JSON Schema с DTO и manifest; архитектурный тест запрещает transport-импорты в домене и изоляцию SQLite-драйвера.

## Лицензирование

| Компонент | Лицензия |
|---|---|
| Ядро (runtime, API, CLI, storage, миграции, deploy/CI, тесты) | [`AGPL-3.0-only`](LICENSE) |
| [`SPECIFICATION.md`](SPECIFICATION.md), [`specs/`](specs/), [`schemas/`](schemas/) | [`Apache-2.0`](LICENSE-APACHE-2.0) ([specs/LICENSE](specs/LICENSE), [schemas/LICENSE](schemas/LICENSE)) |
| Клиентские SDK и примеры (когда появятся) | `Apache-2.0` |
| [`README.md`](README.md), [`CONSTITUTION.md`](CONSTITUTION.md), [`docs/`](docs/) | `AGPL-3.0-only`, кроме каталогов со своим `LICENSE` |

Разделение и лицензии зависимостей — [NOTICE](NOTICE); решение — [ADR-0001](docs/adr/0001-license.md). Образ Core содержит тексты лицензий в `/licenses/` и OCI-label `org.opencontainers.image.licenses=AGPL-3.0-only`.

## Известные ограничения

Текущий список, публикуемый в release notes, — [отчёт о готовности 007](docs/reports/007-release-readiness.md) (раздел «Известные ограничения»). Ниже — сводка по подсистемам.

### MCP (004)

- `POST /mcp` stateless: server→client notifications не доставляются, клиент перечитывает `tools/list`.
- Legacy HTTP+SSE transport не поддерживается.
- MCP не загружает файлы: ZIP и медиа загружаются по выданному upload URL через терминал/CLI.
- Проверенная совместимость: официальный Go SDK-клиент и protocol test client; сторонние token-capable HTTP-клиенты поддерживаются по дизайну, но не проверялись в этой среде (см. отчёт 007).
- `delete_records` ограничен 100 явными ID; удаление по фильтру/тексту не поддерживается.

OAuth для MCP (discovery, DCR, Authorization Code + PKCE, consent, отзыв) реализован в этом же этапе и обязателен для `/mcp`; PAT/сервисные токены допустимы для автоматизации.

### Data (003)

- Нет публичной записи коллекций: `public_write` отклоняется; посетительские записи приходят формами (005), не прямым `public_write`.
- Нет удаления коллекций/полей и смены типов — только additive-миграции и ослабление ограничений.
- Нет JOIN/агрегаций/полнотекстового поиска; фильтры только равенство по allowlist.
- Публичный Data API не кэшируется (`Cache-Control: no-cache`); статические ресурсы отдают ETag/304 и `immutable` только для хэшированных ассетов.
- `relation` — только FK на коллекцию этого сайта, без каскадов; удаление ссылающейся записи запрещено.
- Медиа не конвертируются и не ресайзятся; SVG и активный контент запрещены политикой.
- Один Core на базу; квоты технические, настраиваемые оператором.

### Hosting (002)

- SPA fallback и soft-404-проверки не реализованы; неизвестный путь всегда 404.
- Preview-ссылка — capability в пределах `PREVIEW_TTL`; отзыва до истечения нет (смена ключа инвалидирует все ссылки).
- GC релизов запускается при старте и после операций; минимум active+previous сохраняется всегда.
- Один экземпляр Core на SQLite-базу; multi-node/HA и сетевые ФС не поддерживаются.
- Лимиты — технические, настраиваемые оператором, не лицензионные.

HTTPS и пользовательские домены (on-demand TLS через Caddy, fail-closed ask) реализованы этапом 006; см. [Caddyfile.production](deploy/Caddyfile.production) и [ADR-0026](docs/adr/0026-domains-and-tls.md).
