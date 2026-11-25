# 002 — Hosting: Website Bundle, публикация и релизы

**Статус:** draft · **Зависимости:** 001 · **Результат:** произвольный локально собранный статический сайт доступен по URL без сборки на сервере.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), §4, 12. На этапе работают только статические bundles; backend подключается в 003/005.

## 1. Цель и сценарии

- P1. Владелец создаёт сайт, упаковывает готовый frontend, загружает ZIP, получает результат validation, публикует и открывает сайт.
- P1. Загружает новый релиз, проверяет preview и публикует без промежуточной недоступности. Возвращается на прежний релиз.
- P1. Ошибочный или вредоносный архив не изменяет активный сайт и не читает/пишет за пределами staging.
- P2. HTML, Astro static и Vite build размещаются одним и тем же способом.

## 2. Формат Website Bundle v1

```text
website.zip
  manifest.json
  public/
    index.html
    404.html
    catalog/index.html
    assets/style.css
    assets/app.js
  backend/                 # поддержка после 003/005
    collections.json
    forms.json
```

```json
{
  "schema_version": 1,
  "name": "Example Store",
  "public_dir": "public",
  "routing": {"clean_urls": true, "not_found": "404.html"},
  "site": {"language": "ru", "title": "Example Store"},
  "features": {"analytics": true, "seo": true, "sitemap": true}
}
```

- FR-021. JSON Schema для manifest v1, strict validation, unknown version/unsafe fields отклоняются. Обязательны manifest и `public/index.html`; root paths без traversal. Поля `backend` зарезервированы для 003/005; до реализации ненулевые ссылки возвращают `capability_unavailable`, не игнорируются. `features` декларируют желаемое поведение, поддержка SEO/analytics появится в 006; validation сообщает о недоступности, не утверждает что функция работает.
- FR-022. Формат не содержит `build_command`, runtime, SQL, server_entrypoint, credentials, SQLite-файлов, private keys. Не запускать node/npm, scripts, компиляторы, browser JS или серверные файлы. Принимаются готовые разрешённые browser assets; MIME allowlist и deny policy документируются. Исходники остаются у разработчика.

## 3. Pipeline деплоя

- FR-023. Management endpoints: `POST /management/v1/sites/{site_id}/deployments` (prepare), `GET .../deployments/{id}`, `GET .../deployments`, `POST .../{id}/validate`, `POST .../{id}/publish`, `POST .../{id}/rollback`. Плюс scoped HTTP upload URL на management origin. Все проверки из 001 обязательны.
- FR-024. Prepare принимает размер и SHA-256, возвращает deployment ID, одноцелевой credential/URL со сроком и max bytes; URL не даёт права читать/публиковать. Upload потоковый, credential привязан к site/deployment, проверяет hash и лимит, повтор тех же байтов безопасен; иной hash отклоняется. Не использовать base64 для больших архивов; CLI умеет zip/checksum/upload.
- FR-025. Состояния: pending_upload → uploaded → validating → ready → publishing → active → superseded; failed, expired — терминальные для неудачной попытки. Повтор операции с прежним ключом возвращает результат. Ошибки validation содержат code, path, message, severity; не включать произвольный HTML в текст инструкции агенту.
- FR-026. Безопасная распаковка: проверять canonical relative paths, абсолютные/Windows paths, `..`, symlinks/hardlinks, специальные файлы, NUL, нормализованные дубликаты, nested archives, количество файлов, размер на файл и суммарно, compression ratio. Считать фактически распакованные байты, не доверять central directory. Staging вне web root; очистка истёкших/failed uploads; не удалять active/pinned releases. Стартовые операторские лимиты 100 MiB ZIP, 500 MiB extracted, 20 000 файлов; тестировать граничные случаи.
- FR-027. Релиз неизменяем: original bundle + нормализованные публичные файлы + checksum manifest. Записать на диск и синхронизировать необходимые metadata перед переключением active ID в Platform SQLite. Запрос читает один согласованный snapshot релиза; публикация CAS по `expected_active_deployment_id` (null для первого). Сериализация изменения на site; crash recovery journal; старый релиз доступен при отказе до переключения. Не использовать общую изменяемую директорию public.
- FR-028. Rollback активирует прежний совместимый неизменяемый релиз, сохраняет data/media; пока схемы нет, проверяет наличие и checksums файлов. Публикация и rollback идемпотентны, auditable. Защитить релизы от сборщика мусора во время использования/backup. Retention настраивается оператором; минимум текущий и предыдущий сохраняются.
- FR-029. Preview выдаётся с отдельным непредсказуемым URL, ограниченным сроком и auth; не использовать непредсказуемость вместо авторизации. Определить механизм выдачи preview посетителю без management token, например одноразовый код → host-only session; noindex и no-store, отсутствие production API writes, уведомлений и аналитики. В 002 preview только для статических файлов.

## 4. Serving contract

- FR-030. Маршрутизация по проверенному Host и slug; `/` → `index.html`, точный допустимый файл → файл, затем документированные clean URLs (`/path/` → `path/index.html`; `/path` redirect или соответствующий HTML). Не отдавать directory listing, `manifest.json`, backend files, архивы, staging или файлы иных сайтов. Reserved paths `/_api`, `/_forms`, `/_media`, `/_analytics`, `/_platform` не перехватываются SPA/статикой.
- FR-031. Неизвестный путь возвращает 404 с настроенной HTML-страницей и корректным статусом; SPA fallback только для явно разрешённых путей, с warning о soft 404. GET/HEAD, ETag/304, MIME + nosniff, HTML revalidation; immutable cache только для гарантированно версионированных assets. Не кешировать preview, management или private data. Отклонять невалидные/encoded traversal paths.
- FR-032. Клиентский JS работает на origin сайта, не на management. Security headers без обещания обезопасить код самого владельца; не вносить ломающее CSP изменение. Квоты хранения, concurrency uploads, timeout, disk free preflight; не принимать upload при нехватке диска. Audit upload/validate/publish/rollback; метрики bytes, duration, failures.

## 5. Приёмка

| ID | Критерий |
|---|---|
| A002-01 | Plain HTML, Astro static и Vite fixtures публикуются на одном runtime; сервер не устанавливает зависимости и не исполняет build. |
| A002-02 | Clean URLs, CSS/JS, 404, HEAD и conditional GET работают; reserved paths не отдают пользовательские файлы. |
| A002-03 | Zip slip, bomb, duplicate paths, symlink, hash mismatch, превышение лимита и чужой upload/preview отклонены; active не изменён. |
| A002-04 | Повтор publish идемпотентен; одновременные publish с одинаковой ожидаемой версией дают не более одного победителя; rollback возвращает старый HTML. |
| A002-05 | Crash/kill в точках upload, validate, materialize, до/после switch не оставляет активную ссылку на отсутствующий или неполный релиз. |
| A002-06 | Preview требует разрешения, не индексируется, истекает; не использует production write endpoints. |
| A002-07 | Два сайта с одинаковыми путями изолированы; рестарт сохраняет релизы; cleanup не удаляет используемый релиз. |

## 6. Тесты и DoD

Unit: ZIP path normalization, routing, MIME policy, state machine, cache. Integration: реальный filesystem/SQLite, scoped upload, multiple tenants, CAS, quotas. Fault injection: disk full, crash, checksum, concurrent requests. E2E: CLI create → zip → upload → validate → publish → curl URL → rollback. Поставить JSON Schema, OpenAPI, описание формата и три build fixtures; исходники fixtures можно собирать во внешнем CI только для тестов. Ни одного серверного build step в hosting runtime.
