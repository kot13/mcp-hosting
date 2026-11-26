# ADR-0026 — Домены, проверка владения и on-demand TLS

**Статус:** принято (TLS-механизм частично вытеснен ADR-0030) · **Дата:** 2026-11-25 · **Требования:** FR-101…FR-104, A006-01/02

> ⚠️ **ADR-0030** вытесняет раздел «On-demand TLS fail-closed» (п. 5): Caddy и
> внутренний ask-эндпоинт `/internal/tls/ask` заменены CertMagic внутри Core с
> in-process `DecisionFunc` → `domain.AskAllowed`. Реестр доменов, состояния
> (`verified|provisioning_tls|active`) и fail-closed-семантика не изменились.

## Контекст

Этап 006A добавляет собственные домены и HTTPS. Платформа должна выдавать сертификат только для домена, которым владелец действительно управляет, не раскрывать чужие сайты по произвольному `Host` и не запускать ACME для мусорных SNI. Local-профиль обязан оставаться работоспособным без DNS и TLS.

## Решения

1. **Домен — состояние, а не обещание.** Запись `domains` проходит `pending_verification → verified → provisioning_tls → active` (или `failed`). `Host` сам по себе никогда не авторизует маршрутизацию: и custom-host routing, и TLS-разрешение читают реестр домена.
2. **Проверка владения — DNS TXT.** При добавлении генерируется криптографически случайный challenge (32 байта, hex), уникальный для домена. Ожидаемая запись: `_mch.<host> = mch-verify=<challenge>`. Сравнение — `crypto/subtle`. Повторная проверка перезаписывает статус; ошибка DNS отражается в `status=failed` и `last_error`, а не в мнимом успехе.
3. **IDNA и нормализация.** Hostname приводится к A-label через `golang.org/x/net/idna`, нижний регистр, без порта, пути и пробелов. Отклоняются IP-литералы, односоставные имена, management-хосты, base domain и его поддомены (ими управляет slug-routing), а также `localhost`.
4. **TLS-готовность отдельно от верификации.** После успешного TXT выполняется TCP-probe на 443 (в тестах инъекция). Успех → `active`; иначе `provisioning_tls` с понятной причиной. `verified` не означает рабочий HTTPS.
5. **On-demand TLS fail-closed.** Caddy спрашивает внутренний `/internal/tls/ask?domain=…&token=…`; Core отвечает 200 только если домен в `verified|provisioning_tls|active`, сайт имеет активный релиз, а токен совпадает (constant-time). Любой другой случай — 404. Admin API Caddy отключён. Ask-эндпоинт не публикуется наружу. Клиент Caddy обращается к Core с `Host: <service>:8080` (например, `core:8080`), поэтому такие хосты классифицируются как отдельный **internal origin** (`TLS_ASK_HOSTS`), и ask-маршрут обслуживает и management-, и internal-origin; авторизация — только shared-secret токен, а не Host.
6. **Management-профиль.** Production overlay публикует только 80/443 Caddy, Core остаётся во внутренней сети; управление, OAuth и портал доступны только на management host. Caddy и Core соединяются внутренней `internal` (без egress) сетью и отдельной `egress` сетью: через неё Caddy достучается до ACME CA, а Core — до публичного DNS при TXT-верификации (Core портов не публикует, egress даёт только исходящий доступ). Local-профиль (loopback HTTP) не меняется.
7. **Primary domain.** Только verified/active домен может стать primary; переключение атомарно в одной транзакции. Удаление домена немедленно отзывает routing и TLS-разрешение.

## Последствия

- Wildcard-сертификаты не обещаются: ACME выдаёт отдельный сертификат на домен. Wildcard DNS-01 — задача адаптера, не MVP.
- Платформа не управляет DNS у провайдера: владелец публикует TXT и A/AAAA-записи сам; автоматизация DNS — LATER.
- Probe на 443 — грубая проверка готовности; при медленном ACME домен остаётся `provisioning_tls`, повторный `verify_domain` безопасен и идемпотентен.
- Внешний `Host` без записи в реестре даёт 404 и не раскрывает сайты; перебор SNI не приводит к ACME.

## Проверка

`tests/a006_domains_test.go` (A006-01/02): жизненный цикл, неверный TXT, TLS-probe, fail-closed ask (включая internal origin `core:8080`), удаление, чужой аккаунт, нормализация и уникальность, local-режим. `internal/httpapi/host_test.go` — классификация custom host и защита `X-Forwarded-Host`.
