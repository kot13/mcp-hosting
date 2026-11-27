# ADR-0030 — CertMagic в Core, отказ от Caddy как runtime-зависимости

**Статус:** предлагается · **Дата:** 2026-11-25 · **Требования:** FR-101…FR-104 (переопределяет TLS-часть), FR-131/132 (упрощение дистрибутива)

## Контекст

Этапы 001–007 строят запуск вокруг Docker Compose с двумя постоянными сервисами: **Core** (`hosting-server`) и **Caddy** (`caddy:2.10-alpine`). Caddy выполняет три обязанности: (1) TLS/ACME on-demand для custom-доменов, (2) HTTP→HTTPS redirect и (3) reverse-proxy в `core:8080` с сохранением `Host`. В итоге минимальный запуск требует, помимо двух бинарников Core (`hosting-server`, `hosting`), ещё и: Docker Engine, Compose v2, образ `caddy:2.10-alpine`, два Caddyfile и volumes под Caddy.

Цель сформулирована как «на VM с Ubuntu скопировать 2 бинарника и запустить» — то есть минимизировать внешние зависимости до пары самодостаточных бинарников, без Docker, без Caddy и без внешнего ACME-агента.

CertMagic (`github.com/caddyserver/certmagic`) — это чистая Go-библиотека, из которой Caddy сам собирает свой TLS-слой. Она уже предоставляет: автоматический выпуск и продление сертификатов ACME (Let's Encrypt/ZeroSSL), on-demand вызов `DecisionFunc` (аналог Caddy `ask`), `certmagic.TLS()` как замену `crypto/tls` config, файловый storage для сертификатов/ключей/ACME-механизма, bounded retry/rate limit и журналирование. Встроить её в Core означает, что аккуратно протестированная логика TLS остаётся той же, что и в Caddy, но без отдельного процесса, образа и конфигурационных файлов.

## Решения

1. **CertMagic встраивается в Core как библиотека.** `hosting-server` получает отдельный публичный HTTPS-листener (`:443`) и, опционально, HTTP-редирект/ACME-http-challenge листener (`:80`). Это повторяет сетевую топологию Caddy, но внутри одного процесса. Порт 80 публикуется только для `http-01` ACME challenge и `HTTP→HTTPS` redirect; сам сайт по HTTP не отдаётся в production-профиле (`PUBLIC_SCHEME=https`).
2. **Ask-эндпоинт удаляется, `DecisionFunc` вызывается in-process.** Caddy-интеграция `/internal/tls/ask` (HTTP + `TLS_ASK_TOKEN` shared secret + `TLS_ASK_HOSTS` internal origin) заменяется прямым вызовом `domain.Service.AskAllowed(ctx, hostname)` из `CertMagic.OnDemand.DecisionFunc`. Это устраняет целый класс синхронизации (токен, internal origin, shared secret, сетевой вызов) и делает решение fail-closed тривиально — наружу ничего не публикуется. Конфигурация `TLS_ASK_TOKEN`/`TLS_ASK_REQUIRE_PROXY`/`TLS_ASK_HOSTS` становится deprecated (совместимо игнорируется; см. последствия).
3. **On-demand остаётся `on_demand`, fail-closed, с тем же реестром доменов.** Сертификат выпускается только для домена в состоянии `verified|provisioning_tls|active`, для хоста управления и для **любого существующего** сайта `<slug>.<base>` — опубликованного или нет (его хост отдаёт релиз, редирект или 404-страницу; без сертификата он не отвечал бы вовсе, см. ADR-0032). Неизвестный SNI → рукопожатие отклоняется без ACME-запроса (CertMagic `DecisionFunc` возвращает false). Неограниченный выпуск сертификатов по произвольному SNI остаётся невозможным.
4. **TLS-probe (готовность) остаётся на месте.** `internal/platform/domain` уже знает, когда домен `active`; пробу на 443 `HTTPSTLSProbe` менять не нужно — она проверяет реальный HTTPS наружу. Проверка готовности и факт выпуска сертификата теперь происходят в одном процессе.
5. **Storage сертификатов — в `DataDir`.** CertMagic `FileStorage` пишет в `<DATA_DIR>/certs` (подкаталог платформенного volume), а не в отдельный `caddy_data`/`caddy_config` volume. Это упрощает бекап (один каталог данных) и восстановление (FR-110).
6. **Local-профиль не меняется.** В local-режиме (`PUBLIC_SCHEME=http`, без DNS) публичный HTTPS-листener не поднимается, CertMagic не инициализируется. Это сохраняет требование 001/002 «local работает без TLS и DNS».
7. **`cmd/server` приобретает продакшен-топологию портов.** Продолжают работать `HTTPAddr` (внутренний для управления/сайтов, как сейчас через Caddy) и `OperatorAddr`. Добавляется публичный листener `:443` (CertMagic) и `:80` (redirect/ACME). В контейнерном legacy-режиме Core может продолжать слушать `0.0.0.0:8080` без публикации наружу; новый «2 бинарника» режим публикует 80/443 напрямую. Оба режима сохраняются на время миграции (см. последствия 5).

## Почему так

- **Одна проверенная реализация ACME.** CertMagic — тот движок, которым пользуется Caddy; мы не пишем заново ACME/JOSE/renewal/rate-limit, а берём готовое и покрываем тестами через staging/local CA (требование FR-103 уже это предписывает).
- **Меньше поверхности и синхронизации.** Исчезают shared secret, internal origin, HTTP-вызов ask и возможность рассинхронизации «Core разрешил, а Caddy ещё не получил». Fail-closed становится локальной проверкой.
- **Меньше операционных артефактов.** Никакого Caddyfile, никакого образа Caddy, никаких `caddy_data`/`caddy_config`. Бекап/восстановление — один каталог.
- **Сохраняются инварианты.** Tenant isolation, default deny, Оно не исполняет bundle на сервере — эти свойства не зависят от того, кто терминирует TLS. Origin-политика по `Host` сохраняется: Core по-прежнему сам классифицирует запрос по `Host`, и после терминирования TLS трафик идёт в тот же handler, который сейчас обслуживает Caddy-proxy.

## Последствия

- **Wildcard-сертификаты** по-прежнему не обещаются: ACME HTTP-01/DNS-01 выдаёт отдельные сертификаты; wildcard как MVP не заявляется (как в ADR-0026).
- **Port 80 обязателен для custom-доменов в production** (HTTP-01 challenge + redirect). Это уже требуется текущим Caddyfile; теперь это требование оператора к firewall/DNS, а не к Caddy. Если порт 80 недоступен (TLS-ALPN-01 предпочтителен для части провайдеров) — документировать лимит; MVP полагается на 80/443.
- **CertMagic добавляет зависимости** (`github.com/caddyserver/certmagic` и транзитивно `golang.org/x/crypto/acme`, `zstd`, возможно `libdns`-провайдеры). Это расширяет SBOM, но не добавляет внешних процессов. SBOM/scan в FR-142 это покроет.
- **`TLS_ASK_TOKEN`/`TLS_ASK_REQUIRE_PROXY`/`TLS_ASK_HOSTS`** становятся no-op/совместимыми. Стратегию удаления: признать deprecated, оставить валидацию «пустой лист/пустой токен допустимы», не ломать существующие `.env`, и удалить в следующем major-релизе после миграции (ADR по migration policy). `/internal/tls/ask` route удаляется сразу вместе с его тестами, так как наружу он не публиковался.
- **Legacy Compose остаётся опциональным.** `deploy/compose*.yaml` и Caddy-файлы сохраняются для пользователей, которые предпочитают контейнерный профиль, но перестают быть «базовым» способом запуска; документируется, что они больше не развиваются (deprecated), а не расходятся по поведению.
- **Порты и привилегии в bare-metal режиме.** Слушатель 80/443 обычно требует capability `CAP_NET_BIND_SERVICE` или системного решения (setcap/systemd socket activation). Это документируется в runbook установки, а не молча обходится.

## Проверка

- `tests/` — новый пакет `certmagic_*` с локальным ACME-staging (test-only dependency), `DecisionFunc` fail-closed на неизвестный SNI, выпуск/продление для verified-домена, отказ для `pending_verification`.
- Существующий `tests/a006_domains_test.go` и `internal/httpapi/host_test.go` — зелёные (origin-логика без изменений).
- `scripts/smoke.sh` — локальный запуск «2 бинарника» без Docker: два файла + `DATA_DIR`, healthcheck, deploy ZIP, публичное чтение.