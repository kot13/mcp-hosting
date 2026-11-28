# 008 — Self-contained: декомпозиция на задачи

**Статус:** предлагается · **План:** [008-self-contained-technical-plan.md](./008-self-contained-technical-plan.md)

## Эпик A. Спайк и доказательство

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-094 | Изолированный prototype: `certmagic.NewDefault()` + `OnDemand.DecisionFunc` + `certmagic.TLS()` против локального ACME-staging; подтвердить SNI-interception и fail-closed | proof-of-concept; FR-201/203 | — |
| T-095 | ADR-0030 в `docs/adr/`, spec 008, технический план — в нормативную иерархию | Документация решения | T-094 |

## Эпик B. Зависимости и конфигурация

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-096 | Добавить `github.com/caddyserver/certmagic` в `go.mod`/`go.sum`; обновить SBOM-инвентаризацию | FR-201 | T-095 |
| T-097 | Новые поля `Config` (`TLS_ENABLE`, `TLS_LISTEN_ADDR`, `HTTP_LISTEN_ADDR`, `ACME_EMAIL`, `ACME_CA`, `ACME_STORAGE_DIR`) в `config.go`; deprecated no-op для `TLS_ASK_*`; `Validate` fail-fast; `Map()`/`applyFile`/`applyEnv` | FR-205 | T-096 |
| T-098 | Юнит-тесты конфигурации: valid/invalid комбинации, deprecated-сообщения, конфликт портов, обязательность email | FR-205; A008-06 | T-097 |

## Эпик C. TLS-сервис

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-099 | `internal/platform/tlsmagic`: certmagic config (storage dir, CA, email), `DecisionFunc` → `domain.AskAllowed`, `TLSConfig()`, `HTTPRedirect()` | FR-201/202/203/204 | T-097 |
| T-100 | Юнит-тесты tlsmagic: DecisionFunc fail-closed по состояниям, storage layout/права 0700, redirect+ACME challenge | A008-01/02/04 | T-099 |

## Эпик D. Серверная интеграция

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-101 | `cmd/server/main.go`: три листenera (HTTPAddr, OperatorAddr, публичные 443/80 при `TLS_ENABLE`); graceful shutdown; отказ = exit 1 | FR-208; A008-03 | T-099 |
| T-102 | Wire-up `Deps`: прокин `domain.Service` в tlsmagic `DecisionFunc`; origin-policy без изменений | FR-206 | T-101 |
| T-103 | Публичный `:443` — `application.Handler()` с `tlsmagic.TLSConfig()`; `:80` — `tlsmagic.HTTPRedirect()` | FR-201/202 | T-101 |

## Эпик E. Удаление ask-интеграции

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-104 | Удалить `tlsAskHandler`, route `/internal/tls/ask`, `managementOrInternalOriginOnly`, OpenAPI-описание, `TLS_ASK_*`-логику (оставив deprecated no-op env) | FR-207 | T-103 |
| T-105 | Обновить `tests/a006_domains_test.go` и `internal/httpapi/host_test.go` (убрать internal-origin/ask-сценарии) | FR-207 | T-104 |

## Эпик F. Тесты

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-106 | Интеграционные A008-01…A008-07 с локальным ACME-staging CA (test-only dependency): выпуск, fail-closed, состояние, restore без перевыпуска | A008 | T-103…T-105 |
| T-107 | Регрессионный прогон существующих A001–A006 + host/origin тестов | DoD | T-106 |

## Эпик G. Smoke, runbook, deprecation

| ID | Задача | Результат / FR | Зависит от |
|---|---|---|---|
| T-108 | `scripts/smoke-bare-metal.sh`: два бинарника, `DATA_DIR`, bootstrap, deploy ZIP, публичное чтение, restart | FR-209 | T-106 |
| T-109 | `docs/runbooks/bare-metal.md`: setcap/systemd socket-activation, env, `docs/runbooks/publication.md`, очистка удалённого контейнерного профиля | FR-209 | T-108 |
| T-110 | Удалить контейнерный профиль и скрипты установки одной командой; обновить ADR-0026 ссылкой на ADR-0030; CHANGELOG | FR-210 | T-109 |
| T-111 | Отчёт приёмки 008, README, финальный `scripts/ci.sh` + SBOM/scan | DoD | T-110 |

## Матрица трассировки

| Требование | Задачи |
|---|---|
| FR-201 CertMagic :443 | T-094, T-096, T-099, T-103 |
| FR-202 :80 redirect/ACME, local без TLS | T-099, T-103, T-101 |
| FR-203 fail-closed SNI | T-094, T-099, T-100 |
| FR-204 DATA_DIR/certs storage | T-099, T-100 |
| FR-205 конфигурация | T-097, T-098 |
| FR-206 origin-политика | T-102 |
| FR-207 удаление /internal/tls/ask | T-104, T-105 |
| FR-208 три листenera / graceful | T-101 |
| FR-209 bare-metal runbook + smoke | T-108, T-109 |
| FR-210 legacy не ломается, deprecated | T-110 |
| A008-01…A008-07 | T-098, T-100, T-106, T-107 |
| DoD | T-107, T-111 |