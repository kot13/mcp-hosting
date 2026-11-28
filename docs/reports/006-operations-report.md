# Отчёт о приёмке этапа 006 — Operations

**Статус:** реализовано полностью (006A–006D) · **Дата:** 2026-11-25

## 006A — Домены и TLS (реализовано)

| Область | Реализация |
|---|---|
| Модель домена | Миграция `0004_domains.sql`: `domains` (site, hostname unique, status, challenge, primary, revision, verified_at). Статусы `pending_verification → verified → provisioning_tls → active | failed`. |
| Нормализация | IDNA A-label (`x/net/idna`), нижний регистр, отказ от IP/порта/пути/односложных имён; management hosts, base domain и его поддомены зарезервированы. |
| Проверка владения | DNS TXT `_mch.<host> = mch-verify=<32-byte challenge>`, сравнение constant-time. Ошибка DNS → `failed` + `last_error`, а не мнимый успех. |
| TLS-готовность | Отдельный probe на 443: успех → `active`, иначе `provisioning_tls`. `verified` не равно «HTTPS работает». |
| Fail-closed ACME | `/internal/tls/ask` только на management origin, token (header или query) constant-time, домен должен быть verified/provisioning/active, сайт — иметь активный релиз. Иначе 404. |
| Routing | Custom Host классифицируется как site origin и маршрутизируется только при `active` домене; неизвестный Host → 404 без раскрытия сайтов. |
| API/MCP | `GET/POST /management/v1/sites/{id}/domains`, `verify`, `DELETE`, `primary`; MCP `add_domain`, `verify_domain`, `list_domains`, `remove_domain`, `set_primary_domain`. |
| Production | *Исторически:* отдельный production-профиль (прокси на 80/443 + on-demand TLS через ask). После ADR-0030 TLS и порты 80/443 принадлежат Core (`TLS_ENABLE`, CertMagic, fail-closed `DecisionFunc`). |
| Capability | `core.domains` → `available 1.0.0`. |

### Приёмка

| ID | Проверка | Тест | Результат |
|---|---|---|---|
| A006-01 | Add → TXT → verification → TLS → active; ask fail-closed; неизвестный host/SNI; management отделён | `TestA006_01_DomainLifecycle` | PASS |
| A006-01 | Tenant isolation, нормализация, уникальность, зарезервированные имена | `TestA006_01_DomainIsolationAndValidation` | PASS |
| A006-02 | Local mode без домена; slug-origin и management health | `TestA006_02_LocalModeStaysUsable` | PASS |

### Ограничения 006A

1. Wildcard TLS не обещается: сертификат выдаётся на каждый домен; wildcard — через DNS-01 адаптер в будущем.
2. DNS у провайдера не автоматизируется: TXT и A/AAAA публикует владелец.
3. Probe 443 — грубая проверка; при медленном ACME домен остаётся `provisioning_tls`, повторный `verify_domain` идемпотентен.
4. Production-профиль протестирован статически (конфигурация/CI); реальный выпуск сертификатов требует внешнего DNS и не входит в unit-тесты.

## 006B — Backup, export и restore (реализовано)

| Область | Реализация |
|---|---|
| Снимок | `VACUUM INTO` platform.sqlite и каждой Site DB под `WriteMu`; медиа и served releases; manifest v1 с SHA-256 по каждому файлу; tar.gz. |
| Шифрование | AES-256-GCM (`MCHBK1 || nonce || ciphertext`), ключ `BACKUP_KEY` вне архива; неверный ключ/порча → fail closed. |
| Внешняя копия | `BACKUP_EXTERNAL_DIR`; после записи файл перечитывается и сверяется по SHA-256 → `external_state=verified`; без ключа — `degraded`. |
| Retention | N последних снимков (7), удаляются только ready/verified и никогда новейший/последний успешный. |
| Расписание | `BACKUP_INTERVAL` (24h) + ручной запуск CLI/MCP; ошибки логируются, HTTP не блокируется. |
| Restore | `hosting backup restore --id … --target-dir …` в пустой каталог, проверка manifest/checksums/путей; запуск Core на восстановленном каталоге. |
| Export | `hosting export --site` / MCP `prepare_export`: Site DB, `records.json`, медиа, релизы, manifest; без platform.sqlite и credentials. |
| API/MCP/CLI | MCP `create_backup`, `get_backup`, `prepare_export`; CLI `backup create|list|verify|restore`, `export`. Runbook: [restore.md](../runbooks/restore.md). |

### Приёмка

| ID | Проверка | Тест | Результат |
|---|---|---|---|
| A006-03 | Снимок под конкурентной записью, verify, checksums | `TestA006_03_ConsistentSnapshot` | PASS |
| A006-04 | Восстановление на чистую установку: сайт и записи на месте (в том же тесте); AES-GCM, внешняя копия `verified`, неверный ключ и порча обнаружены | `TestA006_03_ConsistentSnapshot`, `TestA006_03_EncryptionAndExternalTarget` | PASS |
| A006-03 | Retention и MCP `create_backup`/`get_backup` | `TestA006_03_RetentionAndMCPTools` | PASS |
| A006-05 | Экспорт без platform.sqlite/credentials, данные сохранены | `TestA006_05_ExportHasNoSecrets` | PASS |

### Ограничения 006B

1. Внешний target — локальный/смонтированный каталог; S3-адаптер подключается через тот же интерфейс отдельной задачей.
2. Restore выполняется офлайн в пустой каталог; онлайн-замена production-сайта с impact plan и pre-restore backup — следующий шаг.
3. Старые outbox-события не отправляются после restore автоматически (сознательно).
4. Шифрование защищает копию, но не заменяет защиту ключа; потеря ключа = потеря внешних копий.

## 006C — SEO и GEO (реализовано)

| Область | Реализация |
|---|---|
| Аудит | `x/net/html` без исполнения JS: title, description, canonical, lang, robots noindex, битые внутренние ссылки, JS-only shell; отчёт по страницам с errors/warnings. |
| Заполнение | Только из manifest/page: title/description, canonical/og:url по маршруту и primary URL; существующие валидные теги сохраняются; generated-теги помечены `data-mch-seo`. |
| JSON-LD | Фиксированный allowlist `business_type` → schema.org type; поля name/url/description; безопасная JSON-сериализация; без данных блок не создаётся. |
| Sitemap/robots | Из реальных indexable-маршрутов; 404/noindex исключены; служебные пути закрыты; пользовательские файлы без маркера не перезаписываются. |
| Изоляция | Результат в `deployments/<id>/seo/` (overlay); оригинальный релиз не меняется, integrity/rollback/preview работают. |
| Домен | `set_primary_domain` → `RegenerateSEO`: canonical/sitemap обновляются на новый primary URL. |
| API/MCP | `GET /management/v1/sites/{id}/seo`, MCP `audit_seo`; preview `X-Robots-Tag: noindex, nofollow`. |

### Приёмка

| ID | Проверка | Тест | Результат |
|---|---|---|---|
| A006-06 | Валидные пользовательские tags сохранены, метаданные/JSON-LD добавлены, sitemap без 404/noindex, отчёт показывает broken link и JS-shell | `TestA006_06_SEOProcessing` | PASS |
| A006-07 | Смена primary domain обновляет canonical/sitemap; preview noindex | `TestA006_07_PrimaryDomainUpdatesCanonical` | PASS |

## 006D — Аналитика и обозримость (реализовано)

| Область | Реализация |
|---|---|
| Хранилище | Отдельная `analytics.sqlite` (WAL, один writer), таблицы navigation/submissions/settings; retention 400 дней. |
| Сбор | Серверные HTML-навигации (GET/200, не preview, не служебные пути) и принятые заявки; path без query, referrer только домен; без IP/cookies/payload. |
| Неблокирующая запись | Буфер 2048 + батч 2 с/200 событий; dropped учитывается и виден в отчёте; HTTP не ждёт аналитику. |
| Opt-out | `PATCH /management/v1/sites/{id}/analytics {enabled}`; выключение сразу прекращает сбор, агрегаты остаются до retention. |
| Отчёты | `GET .../analytics?days=1..90` и MCP `get_analytics`: pageviews, top paths, referrers, submissions, conversion ratio, dropped; tenant isolation. |
| Эксплуатация | `GET /management/v1/usage` (сайты, storage, открытые DB, возраст/состояние backup, external_state, degraded) и `GET /sites/{id}/logs` (action/result/time/request_id из audit, без PII). MCP `get_usage`, `get_logs`. |

### Приёмка

| ID | Проверка | Тест | Результат |
|---|---|---|---|
| A006-08 | Просмотры/источники/заявки в отчёте; opt-out; preview и 404 не считаются; tenant isolation; MCP | `TestA006_08_AnalyticsCollection` | PASS |
| A006-09 | Usage с backup/external/degraded, sanitized logs без email/секретов, MCP tools | `TestA006_09_OperationalVisibility` | PASS |

## Ограничения этапа 006

1. Wildcard TLS и автоматический DNS у провайдера не реализованы (отдельные сертификаты, TXT/A публикует владелец).
2. Внешний target бэкапов — локальный/смонтированный каталог; S3-адаптер — отдельная задача.
3. Restore офлайн в пустой каталог; онлайн-замена production с impact plan — следующий шаг.
4. SEO не обновляет статический HTML при изменении SQLite; для индексируемых изменений нужен новый деплой (warning в отчёте).
5. Аналитика не даёт уникальных пользователей и точной атрибуции; SPA-события не собираются.
6. `get_logs` ограничен audit-событиями; raw access logs и чужие сайты недоступны.

## Проверки

```
go test ./...        → 197 test-функций, 321 PASS, 0 FAIL
go test -race ./...  → все пакеты ok
govulncheck          → No vulnerabilities found
Сквозной smoke       → PASS
```
