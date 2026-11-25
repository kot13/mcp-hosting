# 002 — Hosting: технический план реализации

**Статус:** реализован (A002-01…A002-07 пройдены) · **Дата:** 2026-11-25 · **Базовые документы:** [CONSTITUTION.md](../../CONSTITUTION.md), [SPECIFICATION.md](../../SPECIFICATION.md) §4, 12, [spec.md](../../specs/002-hosting/spec.md), [план 001](./001-foundation-technical-plan.md)

Этап 002 добавляет к платформе 001 вертикальный сценарий «готовый статический сайт → загруженный ZIP → опубликованный URL → откат». Задачи — в [002-hosting-tasks.md](./002-hosting-tasks.md), решения — в ADR-0010…0015.

## 1. Границы

### Входит

- Website Bundle v1: `manifest.json` + `public/`; JSON Schema, строгая валидация, capability-gating для `backend`.
- Безопасная загрузка архива: одноразовый scoped upload credential, потоковая передача, проверка размера и SHA-256, квоты, отказ при нехватке диска.
- Безопасная распаковка: канонические пути, symlink/hardlink/спецфайлы, `..`, NUL, дубликаты, вложенные архивы, compression ratio, лимиты файлов/байт; staging вне web root.
- Неизменяемые релизы: `bundle.zip` + нормализованный `public/` + checksum manifest; публикация CAS по `expected_active_deployment_id`; сериализация на сайт; crash recovery.
- Статическая раздача по проверенному Host: clean URLs, 404-страница сайта, `ETag`/304/`Last-Modified`, MIME + `nosniff`, cache policy, зарезервированные пути, GET/HEAD.
- Preview: подписанный URL с ограниченным сроком, привязанный к site/deployment; `noindex`, `no-store`, только чтение статики.
- Rollback на прежний целостный релиз; retention, cleanup, запрет удаления активного/предыдущего релиза.
- CLI: `bundle validate`, `deploy`, `deployments list`, `rollback`; три build-фикстуры (plain HTML, Astro static, Vite build).
- Расширение OpenAPI/JSON Schema, аудит и метрики upload/validate/publish/rollback.

### Не входит (003+)

- Backend-конфигурация (collections/forms), Data API, формы, MCP, медиа, TLS/домены, backup, SEO/sitemap/robots, аналитика, SSR, SPA fallback, Range-запросы, превью с записью.
- Любой серверный build: `node/npm`, компиляторы, lifecycle-скрипты, исполнение файлов из архива. `backend/` и его ссылки **явно отклоняются** с `capability_unavailable`.

## 2. Архитектура

```
internal/platform/bundle     manifest v1, MIME policy, ZIP path policy, лимиты, извлечение (без HTTP/БД)
internal/platform/deploy     state machine, prepare/upload/validate/publish/rollback, recovery, cleanup, retention
internal/platform/preview    HMAC-подпись/проверка preview-токена (site+deployment+exp)
internal/httpapi             deployment endpoints, upload endpoint, preview issuance/serving, static serving
internal/storage/sqlite      deployments, platform_settings, расширенный sites
migrations/0002_deployments.sql
```

Доменный слой (`bundle`, `deploy`, `preview`) не импортирует `net/http`; HTTP-адаптер только валидирует запрос, вызывает сервис и рендерит DTO. Файловые операции инкапсулированы в `bundle`/`deploy`; путь сайта/релиза строится только из server-side opaque ID, никогда из slug/URL/имени.

### Диск

```
DATA_DIR/sites/<site-id>/
  uploads/<deployment-id>.zip          # временный приём (staging, не web root)
  deployments/<deployment-id>/
    bundle.zip                         # оригинальный артефакт (immutable)
    public/                            # нормализованные публичные файлы (immutable)
    files.json                         # checksum manifest: path → {sha256,size,mime}
  staging/<deployment-id>/             # распаковка до фиксации релиза
```

Отдаётся только `deployments/<id>/public/` активного (или preview) релиза. Slug, имя сайта и URL не участвуют в путях.

## 3. Модель данных (миграция 0002)

- `sites`: добавляются `active_deployment_id`, `previous_deployment_id`. `status` остаётся legacy-колонкой (`unpublished`); `published` вычисляется API из активного релиза — пересборка таблицы не нужна и не выполняется (ADR-0010).
- `deployments`: `id`, `site_id`, `state` (`pending_upload → uploaded → validating → ready → publishing → active → superseded`, терминальные `failed`, `expired`), `requested_size_bytes`, `requested_sha256`, `uploaded_size_bytes`, `uploaded_sha256`, `manifest_name`, `bundle_path`, `public_path`, `files_checksum`, `file_count`, `total_bytes`, `error_code`, `error_message`, `validation_report`, `created_by`, timestamps, `upload_token_hash`, `upload_token_prefix`, `upload_expires_at`, `upload_max_bytes`, `rollback_of`, `last_step`.
- `platform_settings`: installation-level secret `preview_signing_key` (генерируется при первом старте 002, ADR-0014).

Индексы: `(site_id, created_at)`, уникальный `upload_token_hash`, частичный уникальный `active` не требуется (источник истины — `sites.active_deployment_id`).

## 4. Контракты HTTP (v1, расширение)

| Метод | Путь | Scope | Назначение |
|---|---|---|---|
| POST | `/management/v1/sites/{site_id}/deployments` | `sites:write` | prepare: size + SHA-256 → deployment ID, upload URL, лимит, срок |
| PUT | `/management/v1/uploads/{token}` | upload credential | потоковая загрузка архива, проверка hash/размера |
| GET | `/management/v1/sites/{site_id}/deployments` | `sites:read` | история (limit/offset) |
| GET | `/management/v1/sites/{site_id}/deployments/{deployment_id}` | `sites:read` | статус + validation report |
| POST | `.../{deployment_id}/validate` | `sites:write` | распаковка/валидация → `ready` или `failed` с отчётом |
| POST | `.../{deployment_id}/publish` | `sites:write` | CAS-публикация (`expected_active_deployment_id`) |
| POST | `.../{deployment_id}/rollback` | `sites:write` | активировать прежний целостный релиз |
| GET | `.../{deployment_id}/preview` | `sites:read` | выдать подписанный preview URL |
| GET | `/_platform/preview/{token}/...` | preview token | отдача статики preview (noindex/no-store) |

Идемпотентность: `Idempotency-Key` на prepare/validate/publish/rollback (общий механизм 001, `resource_id = deployment_id`). Повтор publish уже активного релиза → 200; иной target при том же ключе → 409.

Ошибки: конверт 001, новые коды — `capability_unavailable`, `checksum_mismatch`, `invalid_state`, `stale_active_deployment`, `preview_invalid`, `insufficient_storage`. Отчёт валидации: `{valid, errors:[{code,path,message,severity}], warnings:[...]}`; HTML из архива в сообщения не попадает.

Site DTO расширяется `active_deployment_id` (nullable) и `status` (`unpublished|published`), вычисляемым по активному релизу.

## 5. State machine и публикация

- prepare: проверка scope/tenant, свободного диска, лимитов; строка `pending_upload` + scoped token (TTL, max bytes), audit.
- upload: только по токену; поток в `uploads/<id>.zip`, счётчик байт и SHA-256; иной hash → `checksum_mismatch`; повтор тех же байтов идемпотентен; по успеху `uploaded`.
- validate: `uploaded → validating` (CAS на state), безопасная распаковка в `staging/`, проверка manifest/MIME/путей/квот; при успехе — материализация `deployments/<id>/{bundle.zip,public/,files.json}` с `fsync`, затем `ready`. Любая ошибка → `failed` + отчёт, staging удаляется.
- publish: `BEGIN IMMEDIATE`; проверка `expected_active_deployment_id == sites.active_deployment_id` (null для первого), state `ready`; проверка целостности файлов; атомарная смена `sites.active_deployment_id/previous_deployment_id` + `deployment.state=active` + старый `superseded`; commit. Ошибка на любом шаге до commit оставляет активным прежний релиз.
- rollback: цель — полностью материализованный релиз этого сайта; проверка checksums; CAS по текущему active; target становится active, текущий — superseded, `rollback_of` фиксируется; данные/media не трогаются (в 002 их нет).
- recovery при старте: `pending_upload/uploaded/validating/publishing` старше TTL → `failed`; удаление staging; проверка активного релиза (наличие `public/`, index, checksums): при повреждении — откат на `previous_deployment_id`, иначе сайт остаётся `unpublished`; метрика/лог.
- cleanup: expired uploads, failed старше retention, superseded сверх retention (минимум текущий+предыдущий), никогда active/publishing; вызывается при старте (job `core.deployment.cleanup`) и после публикации.

## 6. Serving

1. Host → slug (политика 001) → сайт по slug (серверный реестр).
2. Нет активного релиза → 404 (JSON-конверт `not_found`).
3. Разрешённые методы GET/HEAD; иное → 404/405 (не отдаём файлы).
4. Нормализация пути: декодированный `r.URL.Path`, запрет `\`, NUL, `..`, пустых/слишком длинных сегментов; файл резолвится только внутри `public/` (двойная проверка `filepath.Rel`).
5. Reserved root segments `_api`, `_forms`, `_media`, `_analytics`, `_platform` → 404 (платформа); такие пути запрещены и при валидации архива.
6. `/` → `index.html`; точный файл; clean URL: `/path` при наличии `path/index.html` → 301 на `/path/`; `/path/` → `path/index.html`; иначе 404-страница из `routing.not_found` или встроенная.
7. Заголовки: `Content-Type` из MIME allowlist, `X-Content-Type-Options: nosniff`, сильный `ETag` (`"sha256-…"` из files.json), `Last-Modified`, HTML — `Cache-Control: no-cache`, прочие — `public, max-age=3600`, immutable — только для файлов с hash-суффиксом; 304 по `If-None-Match`/`If-Modified-Since`; HEAD без тела. Никакого directory listing, `bundle.zip`/`files.json`/staging не отдаются.
8. Preview: `/_platform/preview/<token>/<path>`; токен HMAC-SHA256(site, deployment, exp), проверка constant-time, срока и соответствия site; отдаётся из конкретного релиза (ready/active/superseded), `X-Robots-Tag: noindex, nofollow`, `Cache-Control: no-store`; production write endpoints отсутствуют.

## 7. Конфигурация (дополнение ADR-0009)

| Переменная | Default | Смысл |
|---|---|---|
| `BUNDLE_MAX_BYTES` | 104857600 | лимит ZIP |
| `BUNDLE_MAX_EXTRACTED_BYTES` | 524288000 | лимит распакованного объёма |
| `BUNDLE_MAX_FILES` | 20000 | лимит файлов |
| `BUNDLE_MAX_FILE_BYTES` | 104857600 | лимит файла |
| `BUNDLE_MAX_COMPRESSION_RATIO` | 100 | суммарный ratio (и per-file с минимумом) |
| `UPLOAD_TTL` | 1h | срок upload credential |
| `PREVIEW_TTL` | 30m | срок preview URL |
| `DEPLOYMENT_RETENTION` | 10 | сколько релизов хранить (мин. 2) |
| `MAX_CONCURRENT_UPLOADS` | 4 | одновременные загрузки |
| `DISK_FREE_RESERVE_BYTES` | 1073741824 | резерв диска при preflight |

`preview_signing_key` хранится в `platform_settings`, генерируется при первом старте (ADR-0014); в логах/API не выводится.

## 8. Тесты (маппинг A002)

| Критерий | Проверка |
|---|---|
| A002-01 | публикация трёх фикстур (plain/astro/vite) через HTTP, отдача HTML/assets, сервер не запускает build (нет node/npm-вызовов; проверка кода и runtime) |
| A002-02 | clean URLs, CSS/JS MIME, 404-страница сайта, HEAD, ETag/304; reserved paths и попытка положить `_platform/...` в архив |
| A002-03 | zip slip/absolute/windows, duplicate, symlink, bomb, hash mismatch, превышение лимитов, чужой upload/preview; active не меняется |
| A002-04 | повтор publish, конкурентный publish с одинаковым expected (один победитель), rollback возвращает старый HTML |
| A002-05 | recovery после «crash» в точках upload/validate/materialize/switch: active не ссылается на отсутствующий/неполный релиз; повреждение active → fallback/repair |
| A002-06 | preview только по management-токену, истекает, noindex/no-store, неактивный релиз виден, write endpoints отсутствуют |
| A002-07 | два сайта с одинаковыми путями изолированы; рестарт сохраняет релизы; cleanup не трогает active/previous |

Unit: manifest/schema drift, path normalization, MIME policy, ratio, cache headers, routing, state machine, preview token. Integration: реальная SQLite + файловая система, scoped upload, tenants, CAS, quotas. Fault injection: недостаток диска (инъекция `diskFree`), ошибка записи (конфликт пути), битый checksum, «crash»-состояния. E2E: CLI create → zip → upload → validate → publish → curl → rollback.

## 9. DoD

1. A002-01…A002-07 покрыты автотестами; `go test ./...`, `-race`, `gofmt`, `vet`, `govulncheck` зелёные.
2. OpenAPI/JSON Schema соответствуют маршрутам и Go-структурам (контрактные тесты), три фикстуры в репозитории.
3. Работает `docker compose` сценарий: создать сайт → `hosting deploy` → открыть URL → rollback.
4. Не реализована функциональность 003+; backend-ссылки отклоняются `capability_unavailable`; сервер не исполняет код из архива.
5. README/ADR/отчёт обновлены; лимиты и предупреждения (`features`, soft 404) документированы.
