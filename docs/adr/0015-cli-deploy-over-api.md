# ADR-0015 — CLI deploy через management API

**Статус:** принято · **Дата:** 2026-11-25 · **Требования:** FR-024; DoD 002; частично заменяет ADR-0007

## Контекст

ADR-0007 оставил CLI локальным операторским адаптером: bootstrap и управление токенами идут напрямую к SQLite. Для деплоя это неприемлемо: архив до 100 МиБ, нужны те же проверки, scoped credential, CAS и аудит, что и у HTTP-клиента; писать релизы в обход сервисов нельзя.

## Решение

1. Команды этапа 002 — **HTTP-клиент management API**: `hosting bundle validate` (локальная проверка без сети), `hosting deploy`, `hosting deployments list`, `hosting rollback`.
2. `deploy` выполняет ровно тот же протокол, что агент: `prepare` (size+sha256) → `PUT upload_url` (потоково, с прогрессом в stderr) → `validate` → `publish` с `expected_active_deployment_id` (полученным из `GET site`). Повтор/сбой на любом шаге можно безопасно перезапустить: prepare/publish идемпотентны по ключу, upload — по hash.
3. Подключение: `--api` (default `http://localhost:8080`) и `--token` (или `HOSTING_TOKEN`); Origin/Host — через management host. Токен не печатается; в логах redaction. Локальный режим `--data-dir` для deploy **не** используется.
4. `bundle validate` использует тот же пакет `internal/platform/bundle`, что и сервер: результат идентичен серверному (включая `capability_unavailable` и лимиты), сеть не требуется.
5. Bootstrap/account/token/doctor остаются offline-операциями (ADR-0007); CLI теперь имеет два режима с явным разделением команд.
6. Никакого zip-создания «магически»: CLI упаковывает каталог (`--dir`) или принимает готовый `.zip`; нормализация путей — на сервере (единая политика).

## Почему так

- Один протокол и одна реализация проверок → CLI не может обойти tenant/CAS/квоты (конституция §2.IV).
- Большие бинарные данные не проходят через MCP/JSON (FR-024).
- Offline-режим для deploy потребовал бы дублирования файловых операций и обхода running Core; риск расхождения.

## Последствия

- `hosting deploy` требует запущенный Core и management token; это документируется в README.
- ADR-0007 остаётся в силе для bootstrap/credential/doctor; «удалённый режим CLI» теперь существует только для deploy-команд, без хранения токена на диске (флаг/env).
- Exit codes: 0 успех, 1 ошибка, 2 usage; JSON-вывод доступен через `--json` для агентов.

## Проверка

`cmd/cli/deploy_test.go` (happy path против httptest Core, hash mismatch, rollback), `tests/a002_01_bundles_test.go` E2E через CLI, сквозной smoke на двух бинарниках (`scripts/smoke-bare-metal.sh`).
