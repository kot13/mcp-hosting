# ADR-0004 — Разделение management/site origin, Host и forwarded headers

**Статус:** принято · **Дата:** 2026-11-24 · **Требования:** FR-007; A001-05

## Контекст

Management API не должен быть доступен с origin сайта, а сайты не должны читать/менять чужие данные или management. Локальный режим использует `http://localhost:<port>` и `http://<slug>.localhost:<port>`, без DNS и TLS. Нужно определить, как Core узнаёт origin, как обрабатывать `Host`, `X-Forwarded-Host`/`X-Forwarded-For` и браузерные cross-origin запросы.

## Решение

1. **Origin определяется сервером по `Host` запроса**, после нормализации: lowercase, удаление порта и завершающей точки, запрет пустого/невалидного значения.
2. Management origin: host ∈ `MANAGEMENT_HOSTS` (default `localhost,127.0.0.1`). Порт **не** сравнивается (публичный и внутренний порты различаются).
3. Site origin: host = `<dns-label>.<SITE_BASE_DOMAIN>` (default `localhost`), `<dns-label>` = slug сайта. Это единственная форма site host’а.
4. Любой другой host → 404 `not_found` (без утечки информации о существующих сайтах и без маршрутизации).
5. Management-маршруты (`/management/v1/...`) обслуживаются **только** на management origin; на site origin они дают 404. Site-маршруты на management origin дают 404 (кроме health/metrics).
6. **Forwarded headers по умолчанию игнорируются.** `X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Forwarded-For` учитываются только если непосредственный peer (`RemoteAddr`) входит в `TRUSTED_PROXY_CIDRS`; в этом случае `X-Forwarded-Host` заменяет `Host` (используется первый элемент списка), `X-Forwarded-For` — только для логирования/rate limit. Недоверенный клиент не может подменить origin этими заголовками.
7. **Cross-origin management запросы запрещены:** если присутствует `Origin` и его host не равен management host → 403 `forbidden`; `Sec-Fetch-Site: cross-site` (или `same-site` от site origin) на management-маршруте → 403. Cookies не используются вовсе — только `Authorization: Bearer`, поэтому CSRF-поверхность минимальна, но правило остаётся для браузерных сценариев будущего UI.
8. Ответы management: `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`.
9. *Дополнено ADR-0030:* публичные листенеры `:80`/`:443` принадлежат самому Core, поэтому `Host` — это заголовок, полученный напрямую от клиента; внешний `X-Forwarded-Host` учитывается только из `TRUSTED_PROXY_CIDRS` (п. 6). Management не имеет отдельного порта — разделение обеспечивается Host-политикой.

## Почему так

- `Host` — единственный признак, который клиент не может подделать отдельно от соединения (в HTTP/1.1, TLS SNI и HTTP/2 `:authority`); `X-Forwarded-Host` по умолчанию не доверяется.
- Список `MANAGEMENT_HOSTS` вместо «любой host без точки» — явный allowlist: новый домен не становится management автоматически.
- Отказ от cookies исключает целый класс атак и не мешает будущему UI (он будет на management origin с Bearer или host-only сессией — отдельный ADR).

## Последствия и ограничения

- В production (`sites.example.org`, HTTPS) `MANAGEMENT_HOSTS`, `SITE_BASE_DOMAIN` и `PUBLIC_SCHEME/PORT` конфигурируются оператором; порт в сравнении host игнорируется, поэтому схема/порт не влияют на маршрутизацию. TLS — этап 006.
- Пользователь, у которого есть локальный доступ к процессу/сети loopback, может обращаться к management напрямую — это эквивалент операторского доступа; снаружи management доступен лишь по management host.
- Локальный браузерный сценарий `*.localhost` поддерживается современными браузерами (RFC 6761); для нестандартных резолверов документация предлагает явный `Host`/`--resolve` (как в тестах).
- `TRUSTED_PROXY_CIDRS` — доверенная конфигурация оператора; ошибка в ней эквивалентна доверию подделке, поэтому значение валидируется при старте и документируется.

## Проверка

- `internal/httpapi/host_test.go`: нормализация, классификация, spoofed `X-Forwarded-Host` без доверия, trusted CIDR.
- `tests/a001_05_host_policy_test.go`: неизвестный Host, management на site origin, cross-origin `Origin`, подмена forwarded host, ответы 404/403 без утечек.
