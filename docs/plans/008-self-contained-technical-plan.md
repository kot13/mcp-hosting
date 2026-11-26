# 008 — Self-contained: технический план реализации

**Статус:** предлагается · **Дата:** 2026-11-25 · **Документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md) §7–9, 12, [spec.md](../../specs/008-self-contained/spec.md), [ADR-0030](../adr/0030-certmagic-in-core-no-caddy.md)

Этап делает запуск платформы самодостаточным: CertMagic встроен в `hosting-server`, Caddy удалён из горячего пути, а bare-metal «2 бинарника» становится рекомендуемым способом установки. Задачи — [008-self-contained-tasks.md](./008-self-contained-tasks.md), решение — ADR-0030.

## 1. Границы

**Входит:** `certmagic.TLS()` публичный листener `:443`, on-demand `DecisionFunc` → `domain.AskAllowed` in-process, порт `:80` (http-01 ACME + HTTP→HTTPS redirect), storage сертификатов в `DATA_DIR/certs`, конфиг `TLS_ENABLE`/`ACME_*`, удаление `/internal/tls/ask`, до трёх листenerов в `cmd/server`, runbook bare-metal, smoke без Docker, пометка Compose/Caddy deprecated.

**Не входит:** Docker-образ как равноправный путь (остаётся deprecated), wildcard-сертификаты/DNS-01 адаптер, автоматизация DNS, managed cloud, removal Capability Docker/Compose/`install.sh` в этом этапе, systemd unit как продукт (только документация).

## 2. TLS-сервис (`internal/platform/tlsmagic`)

Новый deep module оборачивает CertMagic одной обязанностью: **собрать продуценный TLS поверх реестра доменов и отдать `tls.Config`/обработчики**.

- `tlsmagic.New(cfg Config) (*Magic, error)` строит `certmagic.Config`:
  - `Storage: &certmagic.FileStorage{Path: cfg.StorageDir}` (default `<DATA_DIR>/certs`; права 0700 на каталог ключей);
  - `Email`, `CA` (`ACME_CA`), `Agreed: true`;
  - `OnDemand: &certmagic.OnDemandConfig{DecisionFunc: cfg.Allowed}`.
- `DecisionFunc(ctx, name) error` — единственная точка fail-closed: вызывает `domain.AskAllowed(ctx, name)`; `nil` = разрешено, `error` = отказ **до** ACME-запроса. No network, no secret, no token.
- `Magic.TLSConfig()` возвращает `*tls.Config` для `http.Server.TLSConfig` (аргумент `TLSConfig` совместим по интерфейсу с certmagic).
- `Magic.HTTPRedirect()` — handler `:80`: если запрос — ACME http-01 (`/.well-known/acme-challenge/`), обслужить из storage/certmagic; иначе permanent redirect на `https://{host}{uri}`.
- Интерфейсы для тестирования: `Allowed func(context.Context, string) bool` (обёрнут в DecisionFunc), `CA`/`StorageDir`/`ListenAddr` инъекционные; в тестах поставляется локальный ACME-staging CA или in-memory store — публичные CA не запрашиваются.

Связь с доменным слоем: `tlsmagic` не знает SQLite и `domain.Store`; решение принимает домен через закрытую `AskAllowed` (как в ADR-0026), `tlsmagic` лишь адаптирует его к контракту CertMagic.

### Результаты спайка (T-094, 2026-11-26)

Фактическая поверхность certmagic `v0.25.6` подтверждена и уточнена против сигнатур в ADR-0030:

- **DecisionFunc** — `OnDemandConfig.DecisionFunc func(ctx context.Context, name string) error`; `nil` = разрешить, `error` = отказ **до** ACME. Подтверждено эмпирически: отказанный SNI даёт ошибку `certificate is not allowed for server name <name>: decision func: …`, рукопожатие оборвано, без сети и без токена.
- **TLSConfig** — `Config.TLSConfig() *tls.Config` возвращает `GetCertificate: cfg.GetCertificate` + `NextProtos: [acme-tls/1]`; on-demand подключается через этот `GetCertificate`. Пакетная функция `TLS(names) (*tls.Config, error)` — convenience поверх `Default`; **не** используем (нам нужен собственный `Storage`/`OnDemand`), берём `NewDefault().TLSConfig()`.
- **Issuer-поля** — `Email`, `CA`, `Agreed`, `DisableHTTPChallenge`, `DisableTLSALPNChallenge` живут на `ACMEIssuer`, **не** на `Config`. `NewDefault()` кладёт `DefaultACME` первым issuer'ом; для custom CA/email создаётся `ACMEIssuer{CA, Email, Agreed: true}` и кладётся в `Config.Issuers`.
- **HTTP-01** — `ACMEIssuer.HTTPChallengeHandler(h http.Handler)` оборачивает `/.well-known/acme-challenge/`; в reference-коде `HTTPS()` это выглядит как `am.HTTPChallengeHandler(http.HandlerFunc(httpRedirectHandler))`. Берём тот же паттерн; иначе certmagic сам попробует bind пакетного `HTTPChallengePort` (80).
- **Storage** — `FileStorage{Path}` (методы `Store/Load/Delete/List/Lock/Unlock`), `Config.Storage`; `NewDefault()` даёт дефолт, переопределяем `cfg.Storage` на `<DATA_DIR>/certs`.
- **Logger** — `Config.Logger *zap.Logger` (не slog); оставляем дефолт логгера certmagic на время MVP, позже можно адаптировать через `OnEvent`/`Logger`.
- **Зависимости** прибавляются: `zerossl`, `klauspost/cpuid/v2`, `libdns`, `mholt/acmez/v3`, `miekg/dns`, `zeebo/blake3`, `go.uber.org/zap(+exp,+multierr)`, `golang.org/x/crypto v0.57.0`, `golang.org/x/net v0.59.0`, `golang.org/x/sys v0.48.0` (x/crypto и x/net уже удовлетворены более новыми версиями репозитория). Внешних процессов нет — только расширение SBOM.

**Вывод:** design из ADR-0030 валиден; сигнатуру `tlsmagic` строим вокруг `NewDefault().TLSConfig()` + `OnDemand.DecisionFunc` + `ACMEIssuer.HTTPChallengeHandler`. Отдельного `TLS()` не нужно.

## 3. Серверная интеграция (`cmd/server/main.go`)

- Три листener, каждый со своим `http.Server`:
  1. внутренний `HTTPAddr` — текущий handler (`application.Handler()`), всегда;
  2. `OperatorAddr` — метрики, всегда;
  3. публичный `TLS_LISTEN_ADDR` + `HTTP_LISTEN_ADDR` — **только** при `TLS_ENABLE=true`.
- `TLS_ENABLE=true` путь: `application.Handler()` идёт на внутренний листener; публичный `:443` использует `tlsmagic.TLSConfig()` с тем же handler (arrival на site/management origin терминируется здесь), `:80` — `tlsmagic.HTTPRedirect()`.
- `TLS_ENABLE=false` (local-профиль): публичных листenerов нет, certmagic не инициализируется, поведение 001/002 побайтово как сегодня.
- Отказ листenera — `listener_failed` → exit 1; graceful shutdown всех трёх.

Origin-политика (ADR-0004) не меняется: Core по-прежнему классифицирует по `Host` в `withHost`, независимо от того, какой листener принял соединение. `TRUSTED_PROXY_CIDRS` остаются для прокси, стоящих перед Core, но для Caddy-пути больше не обязательны.

## 4. Удаление ask-интеграции

- Удалить `tlsAskHandler`, route `GET /internal/tls/ask`, `managementOrInternalOriginOnly` (если больше нет потребителей), описание в OpenAPI и в `schema/openapi`.
- Удалить из конфигурации смысл `TLS_ASK_TOKEN`/`TLS_ASK_REQUIRE_PROXY`/`TLS_ASK_HOSTS`: поля остаются в `Config`/`fileConfig`/`applyEnv` как **deprecated no-op** (принимаются, валидация не ругается, в лог пишется один warning), чтобы не ломать существующие `.env`. Удаляются в следующем major (политика миграции в runbook).
- Обновить `tests/a006_domains_test.go` (убрать internal-origin/ask-сценарии) и, при необходимости, `internal/httpapi/host_test.go`.

## 5. Конфигурация

| Переменная | Default | Смысл |
|---|---|---|
| `TLS_ENABLE` | false | включить публичные 443/80 и certmagic |
| `TLS_LISTEN_ADDR` | `0.0.0.0:443` | публичный HTTPS listener |
| `HTTP_LISTEN_ADDR` | `0.0.0.0:80` | публичный redirect/ACME listener |
| `ACME_EMAIL` | "" | ACME account email (обязателен при `TLS_ENABLE`, если CA это требует) |
| `ACME_CA` | `https://acme-v02.api.letsencrypt.org/directory` | CA directory; staging в тестах |
| `ACME_STORAGE_DIR` | `<DATA_DIR>/certs` | FileStorage сертификатов/ключа/ACME |
| `TLS_ASK_TOKEN` | "" | deprecated, no-op |
| `TLS_ASK_REQUIRE_PROXY` | false | deprecated, no-op |
| `TLS_ASK_HOSTS` | `core` | deprecated, no-op |

Валидация (`Validate`): `TLS_ENABLE=true` требует непустой `ACME_EMAIL` (если CA не staging/local) и уникальных `TLS_LISTEN_ADDR`/`HTTP_LISTEN_ADDR`/`HTTPAddr`/`OperatorAddr`; `ACME_STORAGE_DIR` абсолютный; deprecated-ключи не вызывают ошибки.

## 6. Тесты (A008)

| ID | Проверка |
|---|---|
| A008-01 | Локальный ACME-staging CA: verified-домен получает сертификат; SAN совпадает; ключ/сертификат в `DATA_DIR/certs` с правами 0700 |
| A008-02 | Fail-closed: неизвестный SNI и `pending_verification`/`failed` → отказ ре handshake, ноль ACME-запросов (DecisionFunc false) |
| A008-03 | `TLS_ENABLE=false` → нет :443, поведение как 001/002, старт без ACME/email |
| A008-04 | `:80` — http-01 challenge обслуживается, остальное → 301 на https; сайт по HTTP не отдаётся |
| A008-05 | Origin-политика после терминирования TLS: management только на management host, site только на своём hostname |
| A008-06 | Конфигурация: bad combinations fail-fast (production без `TLS_ENABLE`, конфликт портов, пустой email при обязательности) |
| A008-07 | Restore: бекап `DATA_DIR` (включая `certs/`) на чистую VM восстанавливает HTTPS без перевыпуска |

Unit: конфиг (`config`), tlsmagic DecisionFunc/storage/redirect, обёртка TLSConfig. Integration: `httptest`-server + certmagic + локальный staging CA (test-only dependency), fail-closed счётчик. E2E: домен → публикация → HTTPS-чтение → restore.

## 7. Smoke и runbook

- Новый `scripts/smoke-bare-metal.sh`: собирает `hosting-server`+`hosting` для linux, копирует в temp `DATA_DIR`, `TLS_ENABLE=false` local-профиль (или `TLS_ENABLE=true` + локальный CA для HTTPS-части), `hosting bootstrap`, deploy ZIP через CLI/API, `curl` сайта, restart, восстановление. Без Docker.
- `docs/runbooks/bare-metal.md`: setcap `cap_net_bind_service=+ep` либо systemd socket-activation; env-пример; bootstrap; миграция с Compose/Caddy; deprecated-политика.

## 8. DoD

1. A008-01…A008-07 зелёные; `gofmt`, `vet`, `test`, `-race`, `govulncheck` зелёные; pre-existing A001–A006 не регрессируют.
2. На чистой Ubuntu VM из двух бинарников: bootstrap → add/verify domain → HTTPS-сертификат → публичное чтение, без Docker/Compose/Caddy.
3. Fail-closed доказан тестом и логом `tls_decision_denied`; unknown SNI не инициирует ACME.
4. `TLS_ENABLE=false` локально идентичен 001/002.
5. `install.sh`/Compose/Caddy помечены deprecated, не сломаны; контейнерный smoke остаётся зелёным.
6. SBOM/scan отражают certmagic и транзитивные зависимости; README/ADR-0026/ADR-0030/CHANGELOG/runbook обновлены.