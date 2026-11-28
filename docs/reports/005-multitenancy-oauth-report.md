# Отчёт о приёмке: multi-tenancy и OAuth для MCP

**Дата:** 2026-11-25 · **Статус:** реализовано, Acceptance-тесты A001-08/09 и A004-08…11 пройдены

## Что изменено в нормативной базе

| Документ | Изменения |
|---|---|
| [CONSTITUTION.md](../../CONSTITUTION.md) | Версия 1.1: миссия с мультитенантностью и браузерной авторизацией; инварианты 3a (ownership аккаунта, роли, проверка на каждой операции) и 3b (делегированная авторизация, отдельные подсистемы владельцев/посетителей, защита OAuth, отсутствие обязательного внешнего IdP); §6 — обязательные cross-tenant тесты; §7 — запрет молчаливого ослабления модели владения. |
| [SPECIFICATION.md](../../SPECIFICATION.md) | Версия 0.2: §3.1 сущности `users/identities/accounts/memberships/sites/credentials/oauth_grants` и инварианты; §3.2 PAT/сервисные токены и обязательный OAuth (discovery, DCR, PKCE, audience, TTL, отзыв); §3.3 Account Portal; §6 — OAuth обязателен, внешний OIDC опционален; §12 — риски OAuth и подмены аккаунта; AC-15…AC-18. |
| [001-foundation](../..//specs/001-foundation/spec.md) | FR-002/004/005: модель пользователей, аккаунтов, ролей и credentials; bootstrap администратора и пароля портала; A001-08/09. |
| [004-mcp](../../specs/004-mcp/spec.md) | FR-062a: обязательный OAuth (discovery/DCR/PKCE/consent/audience/revocation); FR-069a/069b: контекст аккаунта и роли, Portal в этапе 004; A004-08…11. |
| [006-operations](../../specs/006-operations/spec.md) | FR-101: HTTPS для management origin, OAuth и портала, cookie-политика, redirect URI. |
| [007-release](../../specs/007-release/spec.md) | FR-141/141a: OAuth и cross-tenant в threat model, завершение Account Portal, AC-15…AC-17. |
| [Остальные этапы](../../specs/) | 002/003/005 проверены: владение сайтом уже выражено через `account_id`, публичный Data API остаётся анонимным чтением; формы (005) не вводят авторизацию посетителей. |

## Реализация

- Миграция `0003_identity_oauth.sql`: `users`, `identities`, `memberships`, `oauth_clients`, `oauth_grants`, `oauth_sessions`, `portal_sessions`; расширение `tokens` (`user_id`, `account_id`, `kind`, `audience`) и `accounts` (`owner_user_id`, `status`).
- `internal/platform/identity`: Argon2id-пароли (x/crypto), аккаунты и членство, роли, PAT/сервисные токены, сессии портала, OAuth 2.1-сервер (discovery, DCR, code+PKCE S256, refresh-ротация, RFC 7009 revocation, audience-проверка).
- `internal/security`: роль в `Principal`, `Can/Require` учитывают и scope, и роль; OAuth-introspection; legacy account-principal трактуется как `owner`.
- Доменный слой: installation admin больше не обходит tenant-изоляцию; сайт принадлежит только своему аккаунту.
- HTTP: `/.well-known/*`, `/oauth/{register,authorize,token,revoke}`, Account Portal (`/portal/*`) на management origin; публичные OAuth-эндпоинты проходят origin/readiness/rate-limit, но не требуют bearer; OAuth-токены с audience `mcp` не принимаются management REST API.
- CLI bootstrap печатает одноразовый пароль портала (`admin@localhost`) и по-прежнему выдаёт bootstrap-токен.

## Тесты

```bash
go test ./tests/ -run 'TestA001_08|TestA004_08|TestA004_09'
go test ./... && go test -race ./...
```

| Проверка | Результат |
|---|---|
| Пользователь в двух аккаунтах, роли, подмена `account_id`/заголовка, чужие сайты | PASS |
| Последний owner не удаляется/не понижается, дубликат membership отклоняется | PASS |
| OAuth: discovery → DCR → login → consent → code+PKCE → MCP-вызов → refresh-ротация → отзыв | PASS |
| OAuth-негативы: redirect URI, plain PKCE, неверный verifier, CSRF, audience, повтор кода, access-as-refresh, management/`mcp` audience confusion | PASS |
| Полный прогон | 179 test-функций, 304 PASS, 0 FAIL; все пакеты `ok`, включая `-race`; `govulncheck` — No vulnerabilities; Сквозной smoke PASS |

## Исправления по кодревью (P1)

| Проблема | Исправление | Регрессионный тест |
|---|---|---|
| Удалённый участник сохранял PAT и получал роль owner через `COALESCE(...,'owner')` | Credential без живой membership отклоняется; удаление участника в одной транзакции отзывает его токены и OAuth-сессии для аккаунта | `TestReview_RemovedMemberLosesCredentials` |
| Понижение роли не влияло на выданный OAuth-доступ, refresh продлевал права бесконечно | `Introspect` и `Refresh` читают роль из актуальной membership; scopes сужаются до разрешённых ролью, refresh не возвращает отозванные права | `TestReview_RefreshIsSingleUseAndRoleAware` |
| Код и refresh-токен не были атомарно одноразовыми | `UPDATE … SET active=0 WHERE signature=? AND kind=? AND active=1 AND expires_at>?` с проверкой `RowsAffected` до выдачи токенов | `TestReview_OAuthCodeIsSingleUseUnderConcurrency` |
| Два owner могли конкурентно понизить друг друга | Проверка «есть другой owner» и изменение membership — в одной транзакции; при конфликте ровно один запрос succeeds | `TestReview_ConcurrentOwnersCannotOrphanAccount` |
| Admin мог повысить себя/другого до owner | `AddMemberWithRole`/`SetRole` требуют роль owner для любых операций с ownership; портал передаёт роль актора | `TestReview_AdminCannotGrantOwnership` |
| Bundle менял effective schema во время validation | Validation только проверяет декларацию (`CheckBundleSchema`), миграция применяется при publish вместе с активацией; при сбое — `AbandonSchemaTransition`; recovery убирает журналы у ready-деплойментов | `TestReview_BundleValidationDoesNotApplySchema` |
| Идемпотентность record upsert не использовалась | `content.UpsertRecordsIdempotent` хранит результат по (principal, operation, key) в `idempotency_keys`; повтор возвращает сохранённый ответ, другой payload — `409 conflict`; HTTP и MCP используют один механизм | `TestReview_RecordUpsertIsIdempotent`, `TestReview_MCPUpsertIsIdempotent` |

## Ограничения

1. OAuth реализует только `authorization_code` + `refresh_token` для публичных клиентов; client credentials, implicit, OIDC id_token не поддерживаются.
2. Внешний OIDC/Keycloak не подключён; `identities.kind` оставлен точкой расширения.
3. Токены непрозрачные (opaque) и проверяются по БД — это осознанный выбор ради мгновенного отзыва.
4. Портал серверный и минималистичный: без SPA, без загрузки файлов, без управления контентом.
5. Смена пароля и восстановление доступа выполняются оператором (CLI/БД); самостоятельный reset-флоу — следующий шаг.
6. Rate limit общий для OAuth/портала; отдельного brute-force счётчика по e-mail пока нет.
