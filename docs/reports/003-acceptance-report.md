# Отчёт о приёмке этапа 003 — Data

**Дата:** 2026-11-25 · **Версия кода:** `dev` (рабочее дерево) · **Статус:** A003-01…A003-07 пройдены

## Окружение

| Компонент | Значение |
|---|---|
| Хост | macOS (Darwin 25.6.0, arm64), Docker Desktop 29.6.1, Compose v5.2.0 |
| Контейнеры | Linux `golang:1.26.11-alpine` (сборка), `caddy:2.10-alpine`, runtime `scratch`, UID 65532 |
| Go | 1.26.11 |
| Внешние сервисы | не использовались: SQLite-файлы на диске, без БД-серверов, DNS, S3, SMTP, AI-ключей |

## Команды и результаты

```bash
scripts/ci.sh      # gofmt, vet, build, test, -race, govulncheck
scripts/smoke.sh   # Compose: deploy + data CRUD + публичное чтение через Caddy
```

| Проверка | Результат |
|---|---|
| `gofmt -l` | пусто |
| `go vet ./...` | без замечаний |
| `go build ./...` | успешно |
| `go test ./...` | **13 packages ok, 141 test-функция, 255 PASS (с подтестами), 0 FAIL** |
| `go test -race ./...` | все пакеты `ok`, включая параллельную запись в 8 сайтов и гонку publish |
| `govulncheck ./...` | `No vulnerabilities found.` |
| Compose smoke | **PASS, 39.1 s**: up --wait, bootstrap, deploy/rollback, schema plan+apply, запись, публичное чтение через Caddy, изоляция, рестарт, идемпотентность |

## Критерии приёмки

| ID | Критерий | Результат | Доказательство |
|---|---|---|---|
| A003-01 | Сайты изолированы; одна коллекция/ID в двух сайтах не пересекаются; lazy init | **PASS** | `TestA003_01_SiteIsolation` (management/public/media, отдельные `data.sqlite`), `TestA003_01_LazyDatabaseInitialization` (8 параллельных первых запросов, ревизия не сбрасывается), `TestA003_01_ReservedNamesAreRejected` |
| A003-02 | Публичный API отдаёт каталог; изменения видны без релиза; скрытые записи/поля не утекают | **PASS** | `TestA003_02_PublicDataIsDynamic` (обновление цены без деплоя, hidden by ID → 404, запрещённые фильтры/сортировки → 400), `TestA003_02_PrivateCollectionIsInvisible` |
| A003-03 | Типы, decimal, required, unique, FK, лимиты, atomic batch, невозможность инъекций | **PASS** | `TestA003_03_FieldValidation` (9 негативных кейсов + канонизация decimal + откат batch), `TestA003_03_RelationsAndReferentialIntegrity` (RESTRICT), `TestA003_03_SQLInjectionIsImpossible` |
| A003-04 | Additive-миграции сохраняют данные; destructive и конфликт ревизий отклонены; apply идемпотентен | **PASS** | `TestA003_04_AdditiveMigrations` (backfill default, повтор apply → та же ревизия, stale plan → 409), `TestA003_04_DestructiveChangesRejected` (5 кейсов), `TestA003_04_AccessChangeRequiresExplicitApply` |
| A003-05 | Crash между применением схемы и switch восстанавливается; права не расширяются; rollback не удаляет данные | **PASS** | `TestA003_05_CrashBetweenSchemaAndPublish`, `TestA003_05_AbandonRestoresPublicView`, `TestA003_05_RollbackKeepsDataAndAccess`, `TestA003_05_BundleCarriesSchema`, `TestA003_05_BundleSchemaConflictRejectsPublication`, `TestA003_05_SiteDBOpenFailureKeepsSiteServing`, `TestA003_05_CLIStartupDoesNotTouchSiteData` |
| A003-06 | Media upload/read/delete с правами, квотами, checksums, ссылками; private не публичен; SVG отклонён | **PASS** | `TestA003_06_MediaLifecycle`, `TestA003_06_MediaPolicy` (SVG/HTML/JS → 415, квота → 409, checksum/token), `TestA003_06_MediaReferencesBlockDeletion`, `TestA003_06_MediaIsolationAcrossSites` |
| A003-07 | Ограниченное число handles при многих БД; параллельная запись в разные сайты без глобального lock | **PASS** | `TestA003_07_BoundedHandles` (40 сайтов при лимите 4, eviction/sweep), `TestA003_07_ParallelWritesAcrossSites` (80 записей в 8 сайтов, все успешны), `TestA003_07_QueryTimeoutIsBounded`, `TestA003_07_ManagerUnit` |

### Ключевые проверенные негативные сценарии

- Публичный API: непубличная коллекция, скрытая запись по ID, неразрешённые фильтр/сортировка, повтор параметра, `offset`/`limit` вне границ — всё отклоняется или отдаёт непротекающий 404.
- Записи: неизвестное поле, недостающее required, неверный тип, превышение `max_length`, `min`/`max`, шкала decimal, глубина JSON, дубликат unique, «висячая» связь, удаление referenced записи — ошибка без частичной записи.
- Схема: удаление поля/коллекции, смена типа, ужесточение ограничений, новый required без default, изменение `public_read` через миграцию — `422` с перечнем отклонённых изменений; ревизия не меняется.
- Журнал: незавершённый переход (`schema_applied`) скрывает новую коллекцию от публичного API даже после рестарта; данные сохраняются; откат ревизии возвращает предыдущую политику.
- Медиа: SVG/HTML/JS, превышение размера и квоты, подделанный checksum, подделанный/просроченный токен, удаление referenced объекта, чужой origin — всё отклонено.
- Изоляция: чужой `site_id` в management-пути, чужой slug в Host, чужой media ID — `404` без раскрытия существования.

## Что реализовано

- `sites/<site-id>/data.sqlite` с lazy init и per-site lock; служебные таблицы `_schema`, `_revision_log`, `_journal`, `_media`.
- Database Manager: bounded LRU c reference counting, ожидание при занятых слотах, idle sweep, метрики, квоты по фактическому размеру файла + WAL.
- Schema contract v1 (9 типов, canonical decimal, JSON depth/size, relation FK), strict-декодер и JSON Schema без дрейфа.
- Plan/apply с `expected_revision`, TTL плана, diff/impact/confirmations и идемпотентным повтором; additive-only DDL в одной транзакции.
- Management API: коллекции, схема, plan/apply, access, записи (list/get/upsert/delete, batch ≤100), медиа (prepare/upload/list/publish/delete).
- Public Data API: allowlist-проекция, серверный предикат, равенство-фильтры, сортировка с tie-breaker, bounded pagination, таймаут, same-origin + опциональный CORS.
- Медиа: immutable blobs, MIME-allowlist, checksum, квоты, публикация, `/_media/{id}` с `nosniff`/immutable, запрет удаления при ссылках, сверка orphan-файлов.
- Bundle: `backend/collections.json` как desired-схема, конфликт отклоняется на validate, публичная политика меняется только явно.
- CLI: `collections`, `schema show|plan|apply`, `records list|get|upsert|delete`, `media upload|list|publish|delete`.
- Контракты: OpenAPI 3.1 (29 путей), JSON Schema `collections/v1`, `record`, `media`, обновлённый `error`.

## Ограничения и риски

1. **Публичная запись отсутствует** — `public_write` отклоняется до этапа 005 (формы). Визитёр не может создать запись.
2. **Только additive-миграции.** Удаление коллекции/поля, смена типа, переименование и ужесточение ограничений отклоняются; полноценный destructive workflow (экспорт → подтверждение) — вне 003.
3. **Нет JOIN/агрегаций/поиска.** Фильтры — только равенство по allowlist; `relation` не раскрывает связанные объекты (protection от утечки через expansion).
4. **Кэширование публичного API отсутствует** (`no-cache`, без ETag): корректная инвалидация — этап 006.
5. **Планы схемы в памяти** процесса с TTL 10 минут; после рестарта план пересчитывается (данные не меняются, повторный plan идемпотентен).
6. **Decimal без арифметики на сервере**: значение — каноническая строка; агрегации/вычисления не выполняются.
7. **Медиа без конвертации**: ресайз/thumbnail/EXIF-strip не выполняются; SVG запрещён политикой.
8. **Один Core на базу**, квоты технические; multi-node/HA и сетевые ФС не поддерживаются (конституция §3.1).
9. **Публичный API разделяет квоты/таймауты с management**: при исчерпании слотов БД публичный запрос получает `503`, management — тоже; приоритизации нет.
10. **A003-07** проверен функционально (40 сайтов, лимит 4, 80 параллельных записей), но не нагрузочным бенчмарком — это этап 007.

## Воспроизведение

```bash
scripts/ci.sh
scripts/smoke.sh
docker compose -f deploy/compose.yaml up -d --build --wait
docker compose -f deploy/compose.yaml exec -T core /hosting bootstrap --json
# schema plan/apply → records upsert → публичное чтение по Host: <slug>.localhost
docker compose -f deploy/compose.yaml down -v
```