# ADR-0024 — Стек идентичности, multi-tenancy и OAuth для MCP

**Статус:** принято · **Дата:** 2026-11-25 · **Требования:** FR-004, FR-005, FR-062a; A001-08/09, A004-08…11

## Контекст

Платформа стала мультитенантной: пользователи, личные и корпоративные аккаунты, членство и роли, персональные и сервисные токены, OAuth-разрешения для MCP-клиентов. Нужно выбрать, как хранить секреты и как реализовать OAuth, не нарушив два принципа конституции: «security by default» и «no surprise infrastructure / минимальные зависимости». Запрещено писать собственную криптографию и требуется изучить существующие open-source Go-компоненты.

## Рассмотренные варианты

| Вариант | Плюсы | Почему отклонён |
|---|---|---|
| **Ory Fosite** | Зрелый OAuth2-сервер, PKCE, refresh, revocation, introspection | Требует собственных storage-адаптеров и приносит `ory/x` → ORM (pop/gobuffalo), logrus, OpenTelemetry, Jaeger/Zipkin-экспортёры. Десятки транзитивных модулей и постоянные фоновые зависимости ради четырёх grant-сценариев. Противоречит §3.4 и §2.1 конституции. |
| **Zitadel OIDC** | Полноценный OIDC provider | Ещё тяжелее: OIDC/JWT/keys, свои модели сессий и клиентов; избыточен, поскольку MCP не требует OIDC и JWT. |
| **go-oauth2/oauth2** | Компактный сервер | API завязан на gin; добавляет ещё один HTTP-фреймворк рядом с net/http и собственной middleware-моделью. |
| **Собственный OAuth «с нуля»** | Нет зависимостей | Прямо запрещено: высокий риск ошибок в протоколе и криптографии. |
| **Тонкий протокольный слой над стандартной криптографией** (выбрано) | Минимум зависимостей, полный контроль над моделью tenant/роль/audience, прозрачный аудит | Нужны собственные тесты на соответствие RFC; объём кода ограничен четырьмя endpoint'ами. |

## Решение

1. **Криптография — только библиотечная.** Argon2id — `golang.org/x/crypto/argon2` (единственная новая зависимость). Случайность — `crypto/rand`. Сравнение секретов — `crypto/subtle`. Хэши токенов — SHA-256 (`crypto/sha256`), как и для всех существующих credentials. Собственных алгоритмов, самодельных KDF, «шифрования» XOR-ом и JWT-самоподписи нет.
2. **OAuth-протокол — узкий, явно очерченный слой** `internal/platform/identity` (стандартная библиотека: `net/url`, `net/http`, `encoding/json`). Реализованы ровно те возможности, которые требует MCP:
   - discovery: `/.well-known/oauth-protected-resource` (RFC 9728), `/.well-known/oauth-authorization-server` (RFC 8414);
   - dynamic client registration (RFC 7591) только для публичных клиентов с `token_endpoint_auth_method=none`;
   - authorization code + PKCE S256 (RFC 7636), одноразовые коды, TTL 10 минут;
   - refresh-токены с ротацией (старый токен инвалидируется при обмене);
   - revocation (RFC 7009) и проверка audience/resource при каждом MCP-запросе.
3. **Модель данных.** `users`, `identities`, `accounts`, `memberships` (роли `owner/admin/member/viewer`), `credentials` (tokens с `user_id`, `account_id`, `kind`, `audience`), `oauth_clients`, `oauth_grants`, `oauth_sessions`, `portal_sessions`. Сайт принадлежит аккаунту; владелец ресурса определяется сервером из credential/grant, а не из тела запроса.
4. **Разделение подсистем.** Management-сессия портала (cookie `HttpOnly`, `SameSite=Lax`, `Secure` в HTTPS) не является bearer-токеном. OAuth access token имеет audience `mcp` и отклоняется management REST API; PAT/сервисные токены — audience `management`. `/mcp` принимает оба типа, но OAuth-токен обязан иметь корректный audience.
5. **Роли и scopes проверяются вместе.** `security.Principal.Can(scope)` требует и scope токена, и достаточную роль в аккаунте (`viewer` → read, `member` → write, `admin` → токены/участники, `owner` → владение). Installation admin scope не обходит tenant-изоляцию.
6. **Bootstrap.** Первый администратор создаётся CLI: bootstrap-токен (автоматизация) + одноразовый пароль портала (`admin@localhost`), который печатается один раз. Пароль хранится только как Argon2id-хэш.
7. **Внешний OIDC.** Не требуется и не реализуется; точка расширения — `identities.kind` (сейчас `password`), отдельный ADR потребуется до подключения OIDC. Keycloak/PostgreSQL не являются зависимостями.

## Уточнение после кодревью

- Код авторизации и refresh-токен погашаются одним условным `UPDATE … WHERE active=1`, поэтому два конкурентных обмена не могут оба выпустить токены.
- Роль не берётся из снимка согласия: `Introspect` и `Refresh` читают текущую membership. Понижение роли сужает scopes выданного токена, удаление membership делает токен недействительным, а PAT отзывается в той же транзакции.

## Последствия

- Реализация OAuth — наш код, поэтому conformance-тесты обязательны: redirect URI, PKCE, CSRF/state, код-реплей, audience, отзыв, ротация refresh. Они входят в A004-08…11 и выполняются на каждом CI.
- Мы не поддерживаем client credentials, implicit, ROPC, private_key_jwt и OIDC id_token. Для MCP этого достаточно; при появлении требования — отдельный ADR.
- Токены непрозрачные (opaque), не JWT: проверка требует обращения к SQLite, зато отзыв мгновенный и нет проблем с ротацией ключей подписи.
- Обновление Argon2id-параметров требует миграции паролей (перехеширование при входе — будущая задача).
- Отказ от Fosite сохраняет лёгкий образ и предсказуемый SBOM; риск — больше собственного кода протокола, компенсируется тестами.

## Проверка

`internal/platform/identity/*_test.go` (хэши паролей, PKCE, привязка кодов), `tests/a001_08_multitenancy_test.go` (два аккаунта, роли, подмена account_id), `tests/a004_08_oauth_test.go` (happy path, discovery, DCR, consent, refresh, отзыв), `tests/a004_09_oauth_test.go` (redirect/PKCE/CSRF/audience/replay/type confusion). Архитектурный тест запрещает `mcpapi` открывать SQLite; доступ к данным остаётся в доменных сервисах.
