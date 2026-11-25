# ADR-0013 — Upload credential и state machine деплоя

**Статус:** принято · **Дата:** 2026-11-25 · **Требования:** FR-023, FR-024, FR-025; A002-03, A002-04

## Контекст

Архивы до 100 МиБ нельзя передавать через MCP JSON/Base64. Нужен отдельный HTTP-канал с ограниченными полномочиями, привязанный к одному site/deployment, с проверкой размера и SHA-256, идемпотентный при повторе и не дающий прав читать/публиковать.

## Решение

1. `POST .../deployments` (prepare) принимает `size_bytes` и `sha256`, проверяет scope `sites:write`, tenant, лимиты, свободное место; создаёт deployment в `pending_upload` и выдаёт **одноразовый upload token** (32 байта `crypto/rand`, в БД только SHA-256 + prefix) и URL `PUT /management/v1/uploads/{token}` со сроком `UPLOAD_TTL` (default 1h) и `max_bytes`.
2. Upload-токен даёт ровно одно право: писать байты в этот deployment. Он не аутентифицирует management API, не позволяет читать, валидировать или публиковать; после `validate`/истечения — бесполезен. Токен не логируется.
3. `PUT` потоковый: лимит через `MaxBytesReader`, фактический размер и SHA-256 считаются при записи в `uploads/<id>.zip`. `Content-Length`, если задан, сверяется с `max_bytes` до чтения. Несовпадение hash/размера → `409 checksum_mismatch` (для hash) / `413 too_large`; частичный файл удаляется, state остаётся `pending_upload`.
4. **Идемпотентность:** повтор тех же байтов после успешной загрузки (`state ∈ {uploaded, ready}` и совпадают hash/size) → `200` с текущим статусом, без перезаписи. Другие байты → `409 checksum_mismatch`. Одновременные загрузки одного deployment ограничены блокировкой state (CAS `pending_upload → uploaded`); проигравший получает `409 invalid_state`.
5. Состояния: `pending_upload → uploaded → validating → ready → publishing → active → superseded`; терминальные `failed`, `expired`. Переходы — только через константы state machine; переход вне допустимого → `409 invalid_state`. `validate` идемпотентен: `ready` → отчёт повторно, `failed` → отчёт, `validating` при параллельном вызове → `409`.
6. Concurrency: глобальный семафор `MAX_CONCURRENT_UPLOADS` (try-acquire → `429 rate_limit`), загрузка ограничена таймаутом записи HTTP; для сайта нет отдельного лока, пока запись сериализуется SQLite.
7. Аудит: `deployment.prepare`, `deployment.upload`, `deployment.validate`, `deployment.publish`, `deployment.rollback`, `deployment.preview` с actor/site/result/request_id; без имён файлов и содержимого.

## Почему так

| Вариант | Почему нет |
|---|---|
| Bearer-токен владельца на upload | даёт полный доступ к management, нарушает least privilege |
| Base64 в JSON/MCP | неприемлемо для 100 МиБ, запрещено спецификацией |
| Подписанный URL с сроком без серверного состояния | нельзя проверить размер/hash по частям и отозвать при failed |
| Отдельный upload-сервис/порт | лишняя инфраструктура; management origin уже изолирован (ADR-0004) |
| S3 presigned upload | внешняя зависимость, противоречит no surprise infrastructure |

## Последствия

- Upload URL показывается один раз; потеря означает новый prepare (новый deployment).
- Провайдер/прокси должен разрешать тела до 100 МиБ; Caddy не ограничивает по умолчанию, лимит применяет Core.
- Истёкшие/незагруженные deployment’ы очищаются recovery/cleanup (ADR-0010), их файлы удаляются.
- `MAX_CONCURRENT_UPLOADS` — операторский лимит ресурсов, а не лицензионный.

## Проверка

`tests/a002_03_bundle_security_test.go` (чужой токен, hash mismatch, лимит, повтор), `tests/a002_04_publish_rollback_test.go` (состояния/идемпотентность), unit-тесты state machine.
