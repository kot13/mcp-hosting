# Отчёт о приёмке этапа 001 — Foundation

**Дата:** 2026-11-25 · **Версия кода:** `dev` (рабочее дерево) · **Статус:** A001-01…A001-07 пройдены, замечания независимого ревью исправлены

## Окружение прогона

| Компонент | Значение |
|---|---|
| Хост | macOS (Darwin 25.6.0, arm64), Docker Desktop 29.6.1, Compose v5.2.0 |
| Контейнеры | Linux `golang:1.26.11-alpine` (сборка), `caddy:2.10-alpine`, runtime `scratch`, UID 65532 |
| Go | 1.26.11 (toolchain, требуемый `go.mod`) |
| Внешние сервисы | не использовались: нет внешней БД, DNS, S3, SMTP, AI-ключей |

A001-01 требует локальной Linux-среды. Прогон выполнен на Docker Desktop, который запускает Linux-контейнеры; тот же сценарий автоматически выполняется в CI на `ubuntu-latest` (job `compose-smoke`).

## Команды и результаты

```bash
scripts/ci.sh        # gofmt + vet + build + test + race + govulncheck
scripts/smoke.sh     # A001-01: реальный docker compose up -d --wait
```

| Проверка | Команда | Результат |
|---|---|---|
| Форматирование | `gofmt -l $(go list -f '{{.Dir}}' ./...)` | пусто (0 файлов) |
| Статический анализ | `go vet ./...` | без замечаний |
| Сборка | `go build ./...` | успешно |
| Unit + integration | `go test ./...` | **9 packages ok, 80 test-функций, 131 PASS (с подтестами), 0 FAIL** |
| Race | `go test -race ./...` | все пакеты `ok` |
| Dependency scan | `govulncheck ./...` (v1.10.0, Go 1.26.11) | `No vulnerabilities found.` |
| Compose smoke (A001-01) | `MCP_HOSTING_SMOKE=1 go test -tags smoke ./tests/smoke` | **PASS, 42.3 s (включая пересборку образа)** |

### Compose smoke: что именно проверено

Один запуск `docker compose -p <random> -f deploy/compose.yaml up -d --build --wait` (порт выбирается свободный, публикуется только `127.0.0.1:<port>`):

1. `GET /healthz` → 200, `GET /readyz` → 200 (через Caddy, `Host: localhost`).
2. `GET /metrics` на публичном listener → 404; внутренний `127.0.0.1:9090` в контейнере не опубликован.
3. Неизвестный `Host` → 404; site origin (`smoke.localhost`) → 404 `not_found`.
4. `docker compose port caddy 8080` → `127.0.0.1:<port>`; у `core` опубликованного порта нет.
5. Bootstrap: первый вызов выдаёт `mch_...`, второй — «already bootstrapped» (exit 1), настройки не сброшены.
6. `POST /management/v1/sites` с `Idempotency-Key` → 201; повтор → 201 и тот же `site_id`; иной payload → 409 `idempotency_key_reused`.
7. Второй аккаунт через CLI → создаёт свой сайт; чтение сайта первого аккаунта → 404.
8. `docker compose restart core caddy` → `/readyz` 200; список содержит оба сайта; повтор create с прежним ключом → тот же `site_id`.
9. Cleanup: `docker compose down -v` (контейнеры и volume удалены).

## Критерии приёмки

| ID | Критерий | Результат | Доказательство |
|---|---|---|---|
| A001-01 | `up -d --wait` успешен; `/healthz`, `/readyz` 200 без внешних сервисов | **PASS** | `tests/smoke/compose_test.go`, лог выше |
| A001-02 | Bootstrap однократен; отозванный и просроченный токены недействительны | **PASS** | `TestA001_02_BootstrapAndCredentialLifecycle` (включая CLI `TestBootstrapIsOneTimeAndCredentialsWork`) |
| A001-03 | Два аккаунта изолированы, включая перебор ID | **PASS** | `TestA001_03_TenantIsolation` (list/get/patch чужого → 404, site-scoped токен, аудит отказа с request_id), `TestScopedAdminCredentialIsNotSuperuser` |
| A001-04 | Рестарт сохраняет аккаунты/scopes/сайты; idempotency replay | **PASS** | `TestA001_04_RestartAndIdempotency`, `TestConcurrentIdempotentCreate`, `TestConcurrentPatchKeepsBothFields`, Compose-рестарт |
| A001-05 | Неизвестный Host и подмена forwarded host не дают доступ; management не на site origin | **PASS** | `TestA001_05_HostAndOriginPolicy`, `TestA001_05_UnknownHostNeverLeaksSiteData`, `TestForwardedHost*` |
| A001-06 | Миграции повторяемы; ошибка миграции → readiness 503; job с истёкшим lease перехвачен | **PASS** | `TestA001_06_*` (3 теста), `TestPragmasApplyToEveryConnection` |
| A001-07 | Логи/ошибки без сырых токенов; нет публичных metrics/admin; CI зелёный | **PASS** | `TestA001_07_NoCredentialLeaks`, `TestA001_07_RateLimitIsEnforced`, `TestDeliveryArtifactsEnforceHardening`, прогон `scripts/ci.sh` |

### Ключевые негативные проверки

- Отозванный, просроченный, отсутствующий, неверной схемы и неизвестный токен → 401 без деталей; ответ не содержит токена.
- Владелец не может выдать себе scope `admin` (403 в сервисе, а не только в CLI).
- Прямой перебор `site_id` другого tenant’а → 404 (не 403), без подтверждения существования.
- Site-scoped credential не может создавать сайты и читать чужой сайт.
- Подмена `X-Forwarded-Host` недоверенным peer’ом игнорируется; при `TRUSTED_PROXY_CIDRS=127.0.0.0/8` — принимается (механизм проверен).
- Cross-origin `Origin` и `Sec-Fetch-Site: cross-site/same-site` на management → 403.
- Управляемый сбой миграции: процесс жив (`/healthz` 200), `/readyz` 503 (`unavailable`, `reason=migrations_failed`), management 503.
- Job с `lease_until` в прошлом перехватывается (`attempt` 1 → 2, `completed`); retry планируется в будущее; неизвестный тип → `failed`.
- Rate limit: 3-й запрос при лимите 2/мин → 429 `rate_limit`.
- Утечки: логи не содержат ни одного выданного токена, заголовка `Authorization` или `Bearer`; тела 500 не содержат SQL/stack.

## Исправления по результатам независимого ревью

Ревью нашло два существенных дефекта и несколько замечаний; все исправлены и покрыты регрессионными тестами:

1. **Scope-escalation (major).** Принадлежность к admin-аккаунту давала cross-tenant доступ независимо от scopes токена. Теперь cross-tenant доступ требует именно scope `admin` (`site.authorize`/`List`), добавлен `TestScopedAdminCredentialIsNotSuperuser`: credential admin-аккаунта с `sites:read,sites:write` видит только сайты своего аккаунта, чужой PATCH → 404. ADR-0003 дополнен.
2. **Lost update при PATCH (major).** PATCH читал сайт вне транзакции и записывал оба поля, поэтому параллельные изменения name и slug теряли одно из них. Теперь `UPDATE sites SET name = COALESCE(?, name), slug = COALESCE(?, slug)` внутри одной транзакции и чтение результата в ней же; `TestConcurrentPatchKeepsBothFields` (20 параллельных пар) подтверждает сохранение обоих полей.
3. **Caddy hardening (minor).** Caddy переведён на non-root UID 1000, read-only rootfs, `no-new-privileges`, tmpfs с mode=1777 и без публикации admin endpoint. `cap_drop: ALL` для Caddy невозможен: образ выставляет file capabilities на `/usr/bin/caddy`, и exec падает — `no-new-privileges` нейтрализует их (комментарий в `deploy/compose.yaml`, проверено smoke-тестом).
4. **Shutdown (minor).** Сначала дренируется HTTP, затем останавливается job pool с ожиданием (5 s), и только после этого закрывается SQLite.
5. **Аудит отказа (minor).** Denied-read теперь получает `request_id` из запроса; `TestA001_03` проверяет корреляцию.
6. **Readiness-метрика (minor).** `mcp_hosting_ready` выставляется сразу после миграций, не дожидаясь первого запроса.
7. **Покрытие (minor).** Добавлены `internal/httpapi/idempotency_test.go` (missing/invalid key, компоненты hash) и `tests/concurrency_test.go` (конкурентный create, lost update, scope-escalation); OpenAPI дополнен 503 для GET site; ADR-0002/0007 приведены в соответствие с кодом.
8. **Порты вместо конкретного store (minor).** `site.Service` и `account.Service` теперь принимают интерфейсы `Store`, объявленные потребителем; SQLite-адаптер реализует их, домен не импортирует адаптер (FR-001).

## Лицензирование

Решение владельца от 2026-11-25 зафиксировано в [ADR-0001](../adr/0001-license.md):

| Компонент | Лицензия | Артефакт |
|---|---|---|
| Ядро (runtime, API, CLI, storage, миграции, deploy/CI, тесты) | `AGPL-3.0-only` | `LICENSE` |
| `SPECIFICATION.md`, `specs/`, `schemas/` | `Apache-2.0` | `LICENSE-APACHE-2.0`, `specs/LICENSE`, `schemas/LICENSE` |
| Клиентские SDK и примеры (когда появятся) | `Apache-2.0` | каталоги `sdk/`, `examples/` при публикации |

`NOTICE` фиксирует разделение, copyright и лицензии зависимостей (BSD-3-Clause/MIT, совместимы с обеими лицензиями). Образ Core получает OCI-label `org.opencontainers.image.licenses=AGPL-3.0-only` и включает тексты лицензий в `/licenses/`. Проверка: `TestLicenseArtifacts` в `tests/delivery_test.go` (наличие файлов, канонического текста, совпадение копий, README, label).

Следующее открытое решение по правам: политика участия внешних контрибьюторов (CLA/DCO) до первого публичного релиза; она не блокирует разработку владельцем.

## Известные ограничения и риски

1. **A001-01 окружение.** Прогон на macOS/Docker Desktop (Linux-контейнеры). Для строгой формулировки «локальная Linux-среда» добавлен CI-job на `ubuntu-latest`, который выполняет тот же тест; отдельный прогон на bare-metal Linux не выполнялся.
2. **Caddy без cap_drop.** Ограничение образа Caddy (file capabilities), компенсировано non-root UID, read-only rootfs и no-new-privileges; Core работает с `cap_drop: ALL`.
3. **Лимиты за прокси.** Без `TRUSTED_PROXY_CIDRS` клиентский IP в логах — адрес Caddy; rate limit по principal работает, по IP — агрегированно. Настройка описана в README.
4. **Durability.** `SQLITE_SYNCHRONOUS=NORMAL` в WAL: возможна потеря последних транзакций только при отключении питания/ядра ОС; `FULL` доступен конфигурацией (ADR-0002).
5. **Этапы 002+ не реализованы** (bundle, публикация, Data API, MCP, формы, TLS/бекапы/SEO/аналитика, installer/бенчмарки). Site origin отвечает 404; каталог возможностей сообщает `planned`/`unavailable`.
6. **Идемпотентность** хранит `resource_id` + статус, повтор возвращает актуальное представление того же объекта; TTL/GC записей появится с операторскими job’ами в 006.
7. **Один экземпляр Core на SQLite-базу.** Multi-node/HA и сетевые ФС не поддерживаются (конституция §3.1, SPEC §11.4); multi-node потребует отдельного ADR.

## Воспроизведение

```bash
# 1. Все проверки, кроме Docker
scripts/ci.sh

# 2. A001-01 (нужен работающий Docker daemon)
scripts/smoke.sh

# 3. Ручной сценарий
docker compose -f deploy/compose.yaml up -d --build --wait
docker compose -f deploy/compose.yaml exec -T core /hosting bootstrap
curl -fsS -H 'Host: localhost' http://localhost:8080/readyz
docker compose -f deploy/compose.yaml down -v
```
