# Отчёт о приёмке этапа 002 — Hosting

**Дата:** 2026-11-25 · **Версия кода:** `dev` (рабочее дерево) · **Статус:** A002-01…A002-07 пройдены

## Окружение

| Компонент | Значение |
|---|---|
| Хост | macOS (Darwin 25.6.0, arm64); изолированный контейнерный рантайм для Linux-сборки |
| Сборка | Linux-окружение изолировано контейнерным рантаймом; на хосте — Go 1.26 и бинарники |
| Go | 1.26.11 |
| Внешние сервисы | не использовались (нет БД/DNS/S3/SMTP/AI-ключей); сборка фикстур выполнялась до тестов |

## Команды и результаты

```bash
scripts/ci.sh      # gofmt, vet, build, test, -race, govulncheck
scripts/smoke-bare-metal.sh   # deploy/serve/rollback
```

| Проверка | Результат |
|---|---|
| `gofmt -l` | пусто |
| `go vet ./...` | без замечаний |
| `go build ./...` | успешно |
| `go test ./...` | **11 packages ok, 106 test-функций, 194 PASS (с подтестами), 0 FAIL** |
| `go test -race ./...` | все пакеты `ok` (включая конкурентный publish и 20 параллельных PATCH-пар) |
| `govulncheck ./...` | `No vulnerabilities found.` |
| Сквозной smoke | **PASS, 29.9 s**: health/ready, bootstrap, две площадки, deploy ZIP, serve HTML, второй релиз, rollback, restart, idempotency |

## Критерии приёмки

| ID | Критерий | Результат | Доказательство |
|---|---|---|---|
| A002-01 | plain HTML, Astro static и Vite fixtures публикуются одним runtime без build на сервере | **PASS** | `TestA002_01_ThreeBuildFixturesOnOneRuntime`: три релиза, HTML/assets, история, активный ровно один; фикстуры — готовый вывод, сервер не запускает node/npm/компиляторы |
| A002-02 | clean URLs, CSS/JS, 404, HEAD, conditional GET, reserved paths | **PASS** | `TestA002_02_ServingContract`, `TestA002_02_HashedAssetsAreImmutable` |
| A002-03 | zip slip/bomb/duplicate/symlink/hash/лимиты/чужой доступ отклонены, active не изменён | **PASS** | `TestA002_03_BundleSecurity` (16 сценариев), `..._UploadExpiryAndLimits`, `..._InsufficientStorage`, `..._WriteFailureKeepsActiveRelease` |
| A002-04 | publish идемпотентен; конкурентный CAS — один победитель; rollback возвращает старый HTML | **PASS** | `TestA002_04_PublishRollbackAndCAS` |
| A002-05 | crash/kill в upload/validate/materialize/switch не оставляет active на отсутствующем/неполном релизе | **PASS** | `TestA002_05_RecoveryAfterCrash` (7 сценариев, включая повреждение active и fallback) |
| A002-06 | preview требует разрешения, не индексируется, истекает, без production write | **PASS** | `TestA002_06_Preview` |
| A002-07 | два сайта с одинаковыми путями изолированы; рестарт сохраняет релизы; cleanup не удаляет используемый релиз | **PASS** | `TestA002_07_IsolationRestartCleanup` |

### Ключевые проверенные негативные сценарии

- `public/../..`, абсолютные и Windows-пути, symlink/hardlink/спецфайлы, зашифрованные записи, executable-биты, скрытые файлы, дубликаты (включая case-fold), вложенные архивы, `.map`, неизвестные расширения, reserved `_platform/...` — отклонены до публикации; active не изменён.
- Zip bomb: строгий compression ratio + счёт **фактически распакованных** байт; превышение файлов/размера/файла — `quota_exceeded`.
- Manifest: неизвестная версия (`unsupported_schema_version`), неизвестные поля включая `build_command` (`unsupported_field`), `backend/` и `backend.*` (`capability_unavailable`), отсутствие `index.html`/404-страницы.
- Upload: hash mismatch → `409 checksum_mismatch`; превышение размера → `413`; истёкший credential → `401`; повтор тех же байтов идемпотентен; чужой tenant не видит и не может валидировать/публиковать deployment (`404`).
- Disk preflight: при нехватке места prepare → `503 insufficient_storage` (инъекция `DiskFree`).
- Ошибка записи при материализации: deployment `failed`, active и HTML не изменились.
- Publish: повтор активного релиза идемпотентен, конкурентный CAS — ровно один победитель/один `409 stale_active_deployment`; rollback на прежний релиз, повторный rollback идемпотентен.
- Recovery: `pending_upload/uploaded/validating/publishing` восстанавливаются, staging удаляется; active с повреждённым checksum откатывается на previous или сайт становится `unpublished`; «publishing + указатель» подтверждается.
- Preview: выдача только по management-токену и только для материализованного релиза; чужой сайт/подделка/истечение → `403`; `noindex`, `no-store`; запись через preview невозможна и сайт не публикуется.
- Cleanup: active/previous защищены даже вне retention; failed/expired/superseded старше grace удаляются вместе с файлами; сайт после cleanup продолжает отдавать HTML.

## Ограничения и риски

1. **A002-01 окружение.** Прогон на macOS в изолированном Linux-окружении; CI выполняет тот же сквозной сценарий на `ubuntu-latest`. Отдельный bare-metal Linux не запускался.
2. **Serving.** Нет SPA fallback, Range-запросов и сжатия предварительно сжатых файлов; soft-404 валидатор — этап 006. MIME задаётся allowlist-ом, неизвестные типы не публикуются.
3. **Preview.** Capability живёт `PREVIEW_TTL` и не отзывается точечно; смена `preview_signing_key` инвалидирует все ссылки. Preview использует site origin и reserved-префикс.
4. **Retention.** GC удаляет failed/expired/superseded вне retention при старте/после операций; active и previous сохраняются всегда. Минимум два релиза.
5. **SQLite.** Один процесс Core на базу; multi-node/HA и сетевые ФС не поддерживаются (конституция §3.1, SPEC §11.4).
6. **Backend/данные.** `backend` и Data API отсутствуют (003/005); rollback не затрагивает пользовательские данные (в 002 их нет).
7. **Лимиты.** Технические, настраиваемые оператором; значения подтверждены функциональными тестами, нагрузочный benchmark — этап 007.
8. **TLS/домены.** Только loopback HTTP; HTTPS и DNS — этап 006.

## Воспроизведение

```bash
scripts/ci.sh
scripts/smoke-bare-metal.sh
# два бинарника: hosting init --data-dir <dir>; hosting-server (DATA_DIR=<dir>)
# hosting bootstrap --json --json
# затем hosting deploy <bundle> / publish / rollback через management API
# остановить hosting-server; временный DATA_DIR удалить
```
