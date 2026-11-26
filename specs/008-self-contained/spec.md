# 008 — Self-contained запуск: CertMagic в Core, без Caddy

**Статус:** предлагается · **Зависимости:** 001–007 · **Результат:** платформа запускается копированием двух бинарников и запуском одного из них, без Docker, Compose и Caddy.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), [ADR-0030](../../docs/adr/0030-certmagic-in-core-no-caddy.md). Не реализовывать managed cloud, multi-node HA, wildcard TLS без DNS-01 адаптера и cloud ACME-агент.

## 1. Сценарии

- P1. Оператор на Ubuntu VM копирует `hosting-server` и `hosting`, задаёт переменные окружения (домены, data dir), запускает `hosting-server` — платформа поднимает 80/443, выдаёт сертификаты on-demand для подтверждённых доменов и отдаёт сайты по HTTPS. Нет Docker, Compose, Caddy.
- P1. Владелец добавляет/подтверждает домен через MCP `add_domain` → `verify_domain`; после DNS TXT и готовности TLS домен становится `active`, сертификат выдан CertMagic внутри Core.
- P1. Оператор делает резервную копию одним каталогом `DATA_DIR` (включая `certs/`) и восстанавливает установку на чистой VM; сертификаты и ACME state переезжают вместе с данными.
- P2. Пользователь legacy Docker Compose продолжает работать в прежнем режиме (Caddy-профиль deprecated, но не сломан) до миграции.

## 2. Функциональные требования

- FR-201. **CertMagic встроен в `hosting-server`.** Публичный HTTPS-листener `:443` использует `certmagic.TLS()`, on-demand `DecisionFunc` вызывает `domain.Service.AskAllowed` in-process. ACME через HTTPS-запросы к CA (по умолчанию Let's Encrypt, CA указывается конфигурацией для staging в тестах). Стандартные свойства — авто-выпуск, авто-продление, bounded retry, rate-limit, журнал ошибок.
- FR-202. **Порт 80 — redirect + ACME.** Публичный листener `:80` отдаёт `HTTP→HTTPS` permanent redirect и обслуживает `http-01` ACME challenge. Сам сайт по HTTP в production не раздаётся (`PUBLIC_SCHEME=https`). В local-профиле HTTPS-листener не поднимается, CertMagic не инициализируется, поведение 001/002 не меняется.
- FR-203. **Fail-closed SNI.** `DecisionFunc` допускает выпуск только для доменов в `verified|provisioning_tls|active` с активным релизом. Неизвестный/чухой SNI отклоняется до любого ACME-запроса. Поведение идентично прежнему `ask`-контракту ADR-0026, но без сетевого вызова и shared secret.
- FR-204. **Storage сертификатов в `DATA_DIR`.** CertMagic `FileStorage` пишет в `<DATA_DIR>/certs`; публичный/internal ключи, ACME account и metadata входят в один бекап-каталог (FR-110). Права доступа к ключам — только процесс Core (0700).
- FR-205. **Конфигурация.** Новые ключи: `TLS_ENABLE` (bool, `true` в production), `TLS_LISTEN_ADDR` (default `0.0.0.0:443`), `HTTP_LISTEN_ADDR` (default `0.0.0.0:80`), `ACME_EMAIL`, `ACME_CA` (default Let's Encrypt production; staging в тестах), `ACME_STORAGE_DIR` (default `<DATA_DIR>/certs`). Ключи `TLS_ASK_TOKEN`, `TLS_ASK_REQUIRE_PROXY`, `TLS_ASK_HOSTS` объявлены deprecated и совместимо игнорируются; env не ломается. Валидация: production требует `TLS_ENABLE=true` и непустой `ACME_EMAIL` (или явный opt-out), порты уникальны.
- FR-206. **Origin-политика без изменений.** Core терминирует TLS и по-прежнему классифицирует origin по `Host` (ADR-0004). `TRUSTED_PROXY_CIDRS` больше не нужны для Caddy-трафика, но остаются поддерживаемыми для обратных прокси перед Core. Управление/OAuth/портал доступны только на management host, сайты — только на своих hostnames.
- FR-207. **Маршрут `/internal/tls/ask` удалён.** Endpoint, его shared-secret логика и тесты удаляются; наружу он не публиковался. OpenAPI удаляет описание route. Это часть контракта и не требует обратной совместимости, кроме совместимого игнорирования deprecated env.
- FR-208. **`cmd/server` поднимает до трёх листenerов:** внутренний `HTTPAddr` (управление/сайты, как сейчас за Caddy) + операторский `OperatorAddr` (метрики) + публичные 80/443 (когда `TLS_ENABLE`). Отказ любого обязательного листener = exit 1 и честный лог. Graceful shutdown всех листenerов.
- FR-209. **Запуск «2 бинарника» документирован и проверен.** Новый runbook: `scp hosting-server hosting` + переменные окружения + `hosting bootstrap` + `hosting-server`. Никаких Docker/Compose/Caddy в hot path. Bare-metal — **рекомендуемый** способ установки; Docker-образ Core остаётся рабочим, но **deprecated**. Порт 80/443 в bare-metal требует `CAP_NET_BIND_SERVICE`: runbook описывает `setcap cap_net_bind_service=+ep` на бинарнике либо systemd socket-activation; привилегии не обходятся молча и не повышаются без причины.
- FR-210. **Legacy Compose не ломается.** `deploy/compose*.yaml`, `deploy/Caddyfile*`, `install.sh` остаются рабочими, но помечаются deprecated; поведение Caddy-профиля не расходится с новым заявленным результатом. Миграция: «2 бинарника» — рекомендуемый путь, Compose удаляется в следующем major после явного объявления.

## 3. Не делаем (non-goals)

- Wildcard-сертификаты/DNS-01 адаптер по умолчанию (остаётся отдельным сертификатом на домен, как ADR-0026).
- Автоматизация DNS у провайдера, managed cloud, HA, multi-node.
- Горячее удаление `install.sh`/Compose в этом этапе.
- Управление nginx/haproxy/systemd со стороны продукта (только документация портов/привилегий).

## 4. План

1. **Спайк/доказательство.** Изолированный prototype: `certmagic.NewDefault()` + `OnDemand.DecisionFunc` + `certmagic.TLS()` против локального ACME staging; подтвердить `GetCertificate` по SNI и fail-closed. (См. skill `prototype` при реализации.)
2. **Зависимости и конфигурация.** Добавить `github.com/caddyserver/certmagic`; новые поля `Config` (FR-205) + `applyFile`/`applyEnv`/`Validate`/`Map` + тесты конфигурации.
3. **TLS-сервис.** Новый `internal/platform/tlsmagic` (deep module): построение certmagic config, `DecisionFunc` → `domain.AskAllowed`, storage dir, отдельный CA для тестов. Юнит-тесты: fail-closed на неизвестный SNI, позволено/запрещено по состоянию, storage layout.
4. **Серверная интеграция.** `cmd/server/main.go` — три листенера, graceful shutdown, `TLS_ENABLE` gate; публичные 80/443. Wire-up `Deps` (Domains уже есть).
5. **Удаление ask-интеграции.** Удалить `tlsAskHandler`, route, `TLS_ASK_*` логику (оставив совместимые no-op env), OpenAPI-описание; обновить `tests/a006_domains_test.go` (internal-origin/ask-случаи) и `internal/httpapi/host_test.go` при необходимости.
6. **Тесты.** Новый пакет интеграционных тестов с локальным ACME-staging test-only CA: выпуск сертификата для verified-домена, отказ для `pending_verification`, продление, storage-only keys. Существующие E2E (домены, origins) зелёные.
7. **Smoke «2 бинарника».** Обновить/добавить `scripts/smoke.sh` без Docker: два бинарника, `DATA_DIR`, `hosting bootstrap`, deploy ZIP через API, публичное HTTPS-чтение (или HTTP в local-профиле), рестарт.
8. **Документация и пометка legacy.** Новый runbook `docs/runbooks/bare-metal.md`; пометить `compose.yaml`/`Caddyfile*`/`install.sh` deprecated; обновить ADR-0026 ссылкой на ADR-0030; CHANGELOG.

## 5. Definition of Done

- `hosting-server` + `hosting`, скопированные на чистую Ubuntu VM, без Docker/Compose/Caddy: bootstrap → add/verify domain → HTTPS-выдача сертификата CertMagic → публичное чтение сайта по HTTPS.
- Fail-closed: неизвестный SNI и `pending_verification` не инициируют ACME (проверено тестом + логом DecisionFunc).
- `TLS_ENABLE=false` (local-профиль) — поведение идентично этапу 001/002, без попытки listen 443.
- Сертификаты/ключи/ACME state в `DATA_DIR`; права ключей 0700; бекап+restore каталога восстанавливают HTTPS без перевыпуска.
- Все существующие A001–A006 и host/origin тесты зелёные; `scripts/ci.sh` и новый smoke проходят.
- `go.mod`/SBOM отражают certmagic и транзитивные зависимости; scan (FR-142) чист в пределах принятых documented mitigations.
- Deprecated-состояние `TLS_ASK_*` и legacy Compose задокументировано в CHANGELOG и runbook миграции.

## 6. Критерии приёмки

| AC | Критерий | Проверка |
|---|---|---|
| AC-01 | На Ubuntu VM: `scp hosting-server hosting` + env (`DATA_DIR`, `SITE_BASE_DOMAIN`, `MANAGEMENT_HOSTS`, `TLS_ENABLE=1`, `ACME_EMAIL`, `ACME_CA=staging`) → запуск `hosting-server` поднимает `:80`/`:443`. | Bare-metal runbook; smoke без Docker. |
| AC-02 | `hosting bootstrap` создаёт оператора; sites CLIdemo-деплой ZIP; сайт отвечает HTTP (local) / HTTPS (production). | Smoke-скрипт с проверкой статуса и тела ответа. |
| AC-03 | MCP `add_domain` + DNS TXT + `verify_domain` → домен `active`; сертификат на домен реально выдан CertMagic (SAN совпадает). | Интеграционный тест с локальным ACME staging; openssl/x509 проверка SAN. |
| AC-04 | Неизвестный SNI → рукопожатие отклонено, **ноль** ACME-запросов (DecisionFunc false до запроса). | Тест + счётчик вызовов; лог `tls_decision_denied`. |
| AC-05 | `pending_verification`/`failed` домен → отказ и отсутствие ACME. | Тест по состояниям. |
| AC-06 | `TLS_ENABLE=false` — нет листенера 443, поведение как 001/002; старт успешен без ACME/email. | Тест запуска при `TLS_ENABLE=false`. |
| AC-07 | `DATA_DIR/certs` содержит ключи+сертификаты; права 0700; `hosting backup`/restore каталога → HTTPS работает без перевыпуска. | Проверка прав и restore на чистой VM. |
| AC-08 | Legacy `docker compose up -d --wait` (Caddy-профиль) по-прежнему зелёный, но помечен deprecated; bare-metal «2 бинарника» — рекомендуемый путь. | Существующий `scripts/smoke.sh` (контейнерный) остаётся зелёным; runbook bare-metal фиксирует приоритет. |
| AC-11 | Bare-metal 80/443: setcap/systemd socket-activation описаны в runbook и воспроизводимы; без повышения привилегий услуга не запускается на 80/443, а не падает молча. | Runbook + smoke с проверкой bind под CAP_NET_BIND_SERVICE. |
| AC-09 | Config: невалидные комбинации (production без `TLS_ENABLE`, конфликт портов, пустой `ACME_EMAIL` при обязательности) отклоняются на старте. | Юнит-тесты `config`; fail-fast с понятным сообщением. |
| AC-10 | `go vet`/`gofmt`/`ci.sh`/SBOM/scan проходят; certmagic и транзитивные зависимости перечислены. | CI + `scripts/ci.sh` + SBOM JSON. |