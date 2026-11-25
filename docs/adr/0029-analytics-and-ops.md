# ADR-0029 — First-party аналитика и эксплуатационная видимость

**Статус:** принято · **Дата:** 2026-11-25 · **Требования:** FR-115…FR-118, A006-08/09

## Контекст

Владельцу нужны посещения, источники и конверсии заявок без внешнего analytics-сервиса, cookies и fingerprinting. Оператору нужен ограниченный обзор состояния установки без раскрытия PII и чужих данных.

## Решения

1. **Отдельная БД `analytics.sqlite`.** Бизнес-БД сайта не получает запись на каждый просмотр. Драйвер SQLite изолирован: analytics — второй (и последний) adapter-пакет с правом импортировать `modernc.org/sqlite` (ADR-0002 уточнён тестом архитектуры).
2. **Только серверные события.** HTML-навигации (GET, статус 200, не preview, не служебные пути) и принятые формы. Ассеты, HEAD, preview, management, healthchecks и 404 не считаются. SPA-скрипт не внедряется: opt-in клиентской аналитики — LATER.
3. **Минимум данных.** Path без query, referrer только домен, никаких IP, user id, cookies, form payload. Нормализация ограничивает длину; неизвестный referrer → `direct`/`other`.
4. **Неблокирующая запись.** Буферизованный канал (2048), батч раз в 2 секунды/200 событий, отдельный worker. Переполнение увеличивает счётчик dropped и видно в отчёте/usage; HTTP никогда не ждёт аналитику.
5. **Opt-out по сайту.** `settings(site_id, enabled)`; выключение немедленно прекращает сбор, агрегаты сохраняются до retention (400 дней). Включение по умолчанию.
6. **Отчёты bounded.** `GET /management/v1/sites/{id}/analytics?days=1..90` и MCP `get_analytics`: pageviews, top paths, referrers, submissions, conversion ratio (документированная методика: accepted submissions / pageviews) и dropped. Tenant isolation по `site_id`.
7. **Эксплуатационная видимость.** `GET /management/v1/usage` + MCP `get_usage`: сайты, storage, открытые Site DB, возраст/состояние последнего backup, external_state, dropped analytics и список degraded-причин. `GET /sites/{id}/logs` + `get_logs`: только action/result/time/request_id из audit, без note и payload. Секреты и PII не выводятся.

## Последствия

- Уникальные пользователи и точная атрибуция не обещаются; кеш/боты/повторы влияют на счётчики.
- Потеря событий при переполнении видна оператору (dropped), но не блокирует сайт.
- Retention 400 дней; при выключении сбор останавливается, старые данные доступны до prune.
- Внешние аналитические сервисы, DuckDB/ClickHouse и отдельные workers не добавляются.

## Проверка

`tests/a006_analytics_test.go` (A006-08: просмотры, источники, заявка, opt-out, preview exclusion, tenant isolation, MCP) и `tests/a006_ops_test.go` (A006-09: usage/degraded, sanitized logs без PII/секретов, MCP tools).
