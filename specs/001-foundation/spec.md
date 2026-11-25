# 001 — Foundation: ядро и self-hosted окружение

**Статус:** draft · **Зависимости:** нет · **Результат:** запускаемая платформа с безопасным управлением сайтами.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), §2–3, 10–13. MUST — обязательное требование этапа, SHOULD — предпочтительное решение. Все команды и контракты ниже — требования к будущей реализации.

## 1. Цель и пользовательские сценарии

- P1. Оператор запускает платформу локально без внешней БД, DNS, S3, SMTP и AI-ключей; проверяет готовность.
- P1. Оператор создаёт первого администратора безопасным bootstrap. Администратор создаёт пользователей и аккаунты; пользователь состоит в личных и корпоративных аккаунтах с ролями и создаёт, просматривает и изменяет только сайты своих аккаунтов.
- P1. После перезапуска сервисов аккаунты, сайты, токены и настройки сохранены.
- P2. Разработчик запускает тесты и Core локально без Kubernetes.

## 2. Область реализации

Go modular monolith, CLI, SQLite платформы, миграции, auth/RBAC, конфигурация, registry сайтов, базовые HTTP API, jobs foundation, аудит, healthchecks, Docker Compose и CI. Не реализовывать здесь hosting, коллекции, полноценный MCP, формы, публичный TLS, аналитику, marketplace, cloud или UI.

## 3. Архитектура и контракт

- FR-001. Структура `cmd/server`, `cmd/cli`, `internal/platform`, `internal/security`, `internal/storage`, `internal/jobs`, `internal/httpapi`, `schemas`, `migrations`, `tests`. Доменный слой не импортирует MCP/HTTP. Использовать `context.Context`, явные зависимости и интерфейсы на границах IO.
- FR-002. SQLite `platform.sqlite`: `users`, `identities`, `accounts`, `memberships`, `credentials` (tokens), `sites`, `domains`, `deployments`, `jobs`, `audit_events` (таблицы вводятся по мере использования; не создавать пустые подсистемы заранее). Site ID — неизменяемый opaque ID, slug — отдельный уникальный DNS label в базовом домене; имя не используется для путей. Каждый сайт принадлежит аккаунту (`account_id`); данные — вне web root. Хранение под `/var/lib/mcp-hosting` с возможностью изменения оператором.
- FR-003. Ревизионные миграции под эксклюзивным lock; транзакционность там, где поддерживается. Ошибка миграции не запускает readiness. ADR по драйверу (native CGO / pure Go), WAL, synchronous, busy timeout, FK и настройкам пула; прагмы применяются к каждому соединению. Выбор основан на тестах, не на числе stars.
- FR-004. Модель: пользователь, аккаунт, членство с ролью (`owner`, `admin`, `member`, `viewer`), installation admin, персональные (PAT) и сервисные credentials. Все management-операции проверяют: принадлежность ресурса аккаунту, роль пользователя в аккаунте, scope credential, `site_id`. Владелец создаваемого сайта определяется сервером из авторизованного контекста; `account_id` из тела запроса не является полномочием. Installation admin не обходит tenant-изоляцию. Отсутствие/отзыв токена — 401; недостаточная роль/scope — 403; чужой объект — непротекающий 404. Секреты не логируются.
- FR-005. Bootstrap CLI создаёт первого администратора (пользователя с identity) и первый credential, показывая секреты один раз; повторный bootstrap не создаёт второго администратора и не сбрасывает пароль. Пароли хранятся только как хэш (проверенная библиотека, не собственная криптография). Хранить хэш токена, prefix, срок, scopes, привязку к пользователю/аккаунту, дату отзыва; CLI поддерживает выдачу и отзыв PAT и сервисных токенов. Не создавать default password. Управление токенами и участниками требует роли не ниже `admin`.
- FR-006. Management HTTP: `GET /management/v1/sites`, `POST /management/v1/sites`, `GET /management/v1/sites/{site_id}`, `PATCH /management/v1/sites/{site_id}`. Site create принимает name и slug, возвращает id, slug, owner, status, timestamps, потенциальный URL; до этапа 002 сайт не опубликован. Запросы создания поддерживают ключ идемпотентности, привязанный к principal и операции; иной payload с тем же ключом — конфликт. Не реализовывать hard delete.
- FR-007. Management origin отдельный от сайтов. Локальный режим: management `http://localhost:<port>`, сайты `http://<slug>.localhost:<port>` (тестировать с явным Host/resolve, где нужно); не публиковать loopback listener наружу. В production эти origins заменяются настроенными DNS и HTTPS. Не доверять клиентским X-Forwarded-*; принимать их только от доверенного proxy; неизвестный host отклонять. Запретить cross-origin management requests от сайтов, не использовать общие domain cookies.
- FR-008. Общие JSON error contract: `error.code`, `error.message`, `error.request_id`, опционально `error.details`. Стабильные коды, без SQL/stack trace/секретов. HTTP 400 validation, 401 auth, 403 forbidden, 404 not_found, 409 conflict, 413 too_large, 429 rate_limit, 503 unavailable. OpenAPI management v1 обновляется с каждым этапом.
- FR-009. Конфигурация из env/file/secrets с documented precedence; валидация при старте, redaction секретов. Задать таймауты HTTP, размер body, ограничение конкурентных операций и graceful shutdown. `/healthz` — liveness, `/readyz` — доступность storage/migrations; `/metrics` только на operator/internal endpoint. Аудит create/update/token operations: actor, site, action, result, request_id, timestamp, без payload PII.
- FR-010. Минимальный durable job foundation: тип, payload без секретов, state, lease_until, attempt, next_run, dedup key; ограниченный worker pool, recovery после истечения lease. В 001 используется тестовый системный job; не строить универсальный event bus или DSL.
- FR-011. Docker Compose для двух постоянных сервисов (Core + Caddy); Caddy локально проксирует HTTP, только он публикует loopback порт. Persistent volumes, non-root Core, no-new-privileges, без docker.sock, без публичного admin endpoint Caddy. `docker compose up -d --wait` поднимает локальную среду из подготовленного набора; production HTTPS в 006, публичный installer в 007.
- FR-012. Namespace для встроенных capabilities `core.*`, простой типизированный каталог версий и feature availability; будущие интерфейсы фиксировать ADR, не загружать внешний код. CI: gofmt, vet, unit/integration, race-тесты ключевых сервисов, dependency scan. README объясняет запуск, CLI bootstrap, тесты. Решение о лицензии задокументировать до публичного релиза; не выдавать AGPL за согласованную лицензию.

## 4. Приёмка

| ID | Критерий |
|---|---|
| A001-01 | На локальной Linux-среде с Docker Compose и доступными образами `up -d --wait` завершается успешно; `/healthz`, `/readyz` отвечают 200, без внешних сервисов. |
| A001-02 | Bootstrap выдаёт credential один раз; повтор не сбрасывает настройки. Отозванный и просроченный токены недействительны. |
| A001-03 | Два аккаунта создают сайты; ни один не читает и не меняет сайты другого, включая прямой перебор ID. |
| A001-04 | Перезапуск Core и Caddy сохраняет аккаунты, scopes, сайты; повторный create с прежним idempotency key возвращает прежний результат. |
| A001-05 | Неизвестный Host и попытка подменить forwarded host не дают доступ к management или чужому сайту; management не доступен по site origin. |
| A001-06 | Миграции повторяемы; имитация их ошибки делает readiness отрицательной; job с истёкшим lease подхватывается заново. |
| A001-07 | Логи и ошибки не содержат сырых токенов; отсутствуют публичные metrics/admin ports; CI зелёный. |
| A001-08 | Пользователь состоит в двух аккаунтах с разными ролями: видит и изменяет сайты только в рамках аккаунта и роли; подмена `account_id`/`site_id` не расширяет доступ; чужой сайт отвечает 404. |
| A001-09 | Bootstrap создаёт администратора и credential один раз; пароль и токен не логируются; PAT и сервисный токен различимы по привязке и отзываются независимо. |

## 5. Тесты и Definition of Done

Unit: config, scopes, slug/ID validation, tokens, error mapping, idempotency. Integration: реальная SQLite, migrations, tenant isolation, restart, jobs. Smoke: Compose, bootstrap, site CRUD, health. Security: invalid Host/Origin, credential leakage, rate limits, ошибочные scopes. Поставить работающие исходники, тесты, OpenAPI, ADR, compose.yaml, команды запуска. Не переходить к 002 без прохождения A001.
