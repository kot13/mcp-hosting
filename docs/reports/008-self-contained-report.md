# Отчёт о приёмке этапа 008 — Self-contained (CertMagic в Core, без Caddy)

**Статус:** реализовано (эпики A–G) · **Дата:** 2026-11-26

Нормативные документы: [ADR-0030](../adr/0030-certmagic-in-core-no-caddy.md), [spec](../../specs/008-self-contained/spec.md), [технический план](../../docs/plans/008-self-contained-technical-plan.md), [задачи](../../docs/plans/008-self-contained-tasks.md).

## Реализация

| Область | Реализация |
|---|---|
| CertMagic в Core | `internal/platform/tlsmagic`: `New(Config)` строит certmagic (`NewDefault()` + собственный `FileStorage` + `ACMEIssuer`), `TLSConfig()`, `HTTPHandler()` (ACME http-01 + redirect). |
| Fail-closed gate | `OnDemand.DecisionFunc` → `domain.AskAllowed` in-process; отказ → ошибка `on-demand TLS not allowed`, рукопожатие оборвано **до** ACME-запроса. |
| Серверная интеграция | `cmd/server/main.go`: до трёх листenerов (внутренний `HTTPAddr`, операторский, публичные `:80`/`:443` при `TLS_ENABLE`); graceful shutdown; отказ листenerа = exit 1. |
| Wire-up | `app.Open`: `App.TLS` строится только при `TLS_ENABLE=true`; `Allowed` делегирует `domainService.AskAllowed`. Local-профиль (`TLS_ENABLE=false`) не строит certmagic и не трогает 80/443. |
| Storage | CertMagic `FileStorage` в `DATA_DIR/certs` (`ACME_STORAGE_DIR` переопределяет); права ключей 0700; единый бекап-каталог. |
| Конфигурация | `TLS_ENABLE`, `TLS_LISTEN_ADDR` (443), `HTTP_LISTEN_ADDR` (80), `ACME_EMAIL`, `ACME_CA`, `ACME_STORAGE_DIR`; валидация fail-fast (уникальность адресов, абсолютный storage, email обязателен для public CA). |
| Удаление ask | `/internal/tls/ask`, `tlsAskHandler`, `managementOrInternalOriginOnly`, `OriginInternal`, `PeerTrusted`, `TLS_ASK_*`-валидация, описание в OpenAPI (обе копии) удалены. `TLS_ASK_TOKEN`/`TLS_ASK_REQUIRE_PROXY`/`TLS_ASK_HOSTS` — deprecated no-op env. |
| Bare-metal | `scripts/smoke-bare-metal.sh` и `docs/runbooks/bare-metal.md` (setcap/systemd, migration). |

## Приёмка

| ID | Проверка | Тест/скрипт | Результат |
|---|---|---|---|
| A008-02 | Fail-closed: denied SNI → zero issuance; allowed SNI → issuer консультирован | `TestIssuanceFailClosedAndGateOpens` | PASS |
| A008-02 | Issuer-seam отключает ACME http-01 (plain redirect) | `TestIssuerSeamReplacesACME` | PASS |
| A008-02 | Production ACME issuer собран через `NewACMEIssuer` (nil-config panic устранён) | `TestDefaultACMEIssuerUsesNewACMEIssuer` | PASS |
| A008-03 | Local-профиль (`TLS_ENABLE=false`) не строит certmagic | `TestA008_03_LocalProfileHasNoTLS` | PASS |
| A008-03 | `TLS_ENABLE=true`: gate композирует management + slug + custom | `TestA008_03_TLSEnabledBuildsInCoreIntegration` | PASS |
| — | Конфигурация: дефолты, env, deprecated no-op, `https` требует `tls_enable`/`allow_external_proxy` | `internal/platform/config` | PASS |
| — | tlsmagic: валидация, deny, redirect+challenge, hostOnly | `internal/platform/tlsmagic` | PASS |
| — | Два бинарника без Docker: init → bootstrap → site → deploy → HTTP read → restart | `scripts/smoke-bare-metal.sh` | PASS |
| — | Регрессия: contract (OpenAPI×routes), A001–A006, host/origin | `go test ./...` | PASS |
| **A008-01** | Реальный выпуск сертификата локальным ACME CA; совпадение SAN; продление | отсутствует (Pebble/local-CA E2E) | **NOT ACCEPTED** |
| **A008-04** | HTTP-01 challenge end-to-end; TLS handshake с выданным сертификатом | отсутствует | **NOT ACCEPTED** |
| **A008-05** | HTTPS для management origin и slug-сайта; origin isolation после TLS | отсутствует (только unit-проверка policy) | **NOT ACCEPTED** |
| **A008-07** | Backup+restore сертификатов без перевыпуска (проверено E2E) | отсутствует (только unit-проверка включения `certs/`) | **NOT ACCEPTED** |

> A008-02/A008-03 приняты (проверены детерминированными тестами). A008-01/04/05/07 **не приняты**:
> их приёмка требует детерминированного integration/E2E-теста с локальным ACME CA
> (Pebble) — см. «Ограничения», п. 1. Этап не считается полностью «реализованным»
> для production до этого теста.

## Ограничения

1. **Полная отдача сертификата** (реальный TLS-handshake с CA-подписанным сертификатом) не покрыта автоматическим тестом. A008-01/04/05/07 остаются **не принятыми**: нужен детерминированный E2E с локальным ACME CA (Pebble), проверяющий SNI→HTTPS, SAN, HTTP-01, HTTPS для management/slug, и restore сертификатов без перевыпуска. Это отдельный существенный фрагмент (Pebble + `miekg/dns` как test-зависимости, реальные порты, trust chain) — трекается как явный follow-up до признания этапа production-ready.
2. **systemd socket-activation** описан в runbook, но `SYSTEMD_FDS`-путь запуска ещё не реализован; рабочий способ bare-metal — `setcap cap_net_bind_service=+ep`.
3. Wildcard-сертификаты и автоматизация DNS у провайдера — вне этапа (как в ADR-0026).
4. Compose/Caddy/`install.sh` остаются рабочими (deprecated) до следующего major.

## Исправления после код-ревью (P1)

По результатам повторного код-ревью устранены 5 проблем уровня P1:

1. **Production ACME issuer.** `tlsmagic.New` строил `ACMEIssuer` через struct-literal (nil `config` → panic «missing config pointer (must use NewACMEIssuer)» на первом Issue). Исправлено: `certmagic.NewACMEIssuer(cfg, template)` + выделенный `Cache` с `GetConfigForCert`, возвращающим тот же config (корректное продление на том же storage/issuer). Регрессия: `TestDefaultACMEIssuerUsesNewACMEIssuer`.
2. **Legacy production Compose.** `Caddyfile.production` продолжал вызывать удалённый `/internal/tls/ask`. Исправлено: `compose.production.yaml` (и `deploy/release/`) переведены на in-core TLS — Core публикует 80/443, Caddy и ask удалены; `docker compose config` валиден.
3. **Backup CertMagic state.** `snapshotPlatform` не включал `DATA_DIR/certs`. Исправлено: каталог `certs/` копируется (через `copyTree`, checksum-манифест, безопасные пути) и восстанавливается из архива без перевыпуска.
4. **Сертификаты для management/slug-источников.** `AskAllowed` (реестр custom-доменов) был единственным gate и запрещал management/base/slug. Исправлено: `certAllowed` в `app.go` композирует три источника — management host, slug-сайт с активным деплоем (`deploy.ResolveActive`), custom-домен. Регрессия: `TestA008_03_TLSEnabledBuildsInCoreIntegration`.
5. **`PUBLIC_SCHEME=https` без TLS.** Конфигурация `https` + `TLS_ENABLE=false` проходила валидацию, генерируя мёртвые HTTPS-URL. Исправлено: валидация требует `tls_enable=true` либо явный `allow_external_proxy=true`. Регрессия: `TestHTTPSRequiresTLSEnableOrExternalProxy`.

### Исправления после повторного ревью (раунд 2, P1)

1. **Public installer не запускается.** `install.sh` в public mode писал пустой `ACME_EMAIL` (Core отклонял при `TLS_ENABLE`) и healthcheck использовал `Host: localhost` (404 на management origin). Исправлено: preflight требует `ACME_EMAIL` при `--domain`; `.env` пишет `HEALTHCHECK_HOST=<management-host>`, healthcheck compose использует `${HEALTHCHECK_HOST:-localhost}`, `wait_ready` использует management host.
2. **ACME_STORAGE_DIR не попадает в backup.** Backup копировал только `<DATA_DIR>/certs`. Исправлено: `backup.Config.CertDir` = фактический `cfg.ACMEStoragePath()`, `snapshotPlatform` копирует его.
3. **Production runbook оставлял localhost.** Секция HTTPS не заменяла `PUBLIC_SCHEME/PORT/MANAGEMENT_HOSTS/SITE_BASE_DOMAIN` и не задавала OAuth. Исправлено: runbook содержит полный production-блок (`PUBLIC_SCHEME=https`, `PUBLIC_PORT=443`, `MANAGEMENT_HOSTS`, `SITE_BASE_DOMAIN`, `OAUTH_ISSUER`, `OAUTH_RESOURCE`).
4. **Обязательная production-TLS приёмка отсутствует.** A008-01/04/05/07 не приняты (см. таблицу приёмки и Ограничения п.1); статус понижен до честного «частично реализовано» до детерминированного Pebble-E2E.

## Вывод

Запуск копированием двух бинарников и in-core TLS через CertMagic реализованы и проверены юнит/интеграционными тестами (fail-closed gate, wiring, управление origin, backup-включение `certs/`, конфиг-валидация) и bare-metal smoke. Однако **этап не считается production-ready**: A008-01/04/05/07 (реальный выпуск/отдача сертификата, HTTP-01, HTTPS для management/slug, restore сертификатов) не приняты в отсутствие детерминированного теста с локальным ACME CA. Инварианты (tenant isolation, default deny, fail-closed) сохранены; Caddy исключён из горячего пути (Compose/Caddy — deprecated).