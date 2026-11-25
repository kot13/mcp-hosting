# ADR-0008 — Durable jobs: lease, retry, dedup, worker pool

**Статус:** принято · **Дата:** 2026-11-24 · **Требования:** FR-010; A001-06

## Контекст

Этап 001 обязан дать минимальный durable job foundation: тип, payload без секретов, состояние, lease, attempt, next_run, dedup key, ограниченный worker pool и восстановление после истечения lease. Универсальный event bus/DSL запрещён. Реальные фоновые операции (деплой, backup, уведомления) появятся в 002/005/006, но их таблицы и обработчики создавать заранее нельзя.

## Решение

Таблица `jobs(id, type, payload, state, lease_owner, lease_until, attempt, max_attempts, next_run_at, dedup_key, last_error, created_at, updated_at, finished_at)`.

- **Состояния:** `pending` → `running` → `completed` | `failed`; `failed` — терминальное после `max_attempts` (default 3). Промежуточных «ожидает повтора» состояний нет: повтор — это `pending` с новым `next_run_at` (меньше состояний — проще восстановление).
- **Claim** — один атомарный SQL-оператор (`UPDATE … WHERE id = (SELECT …) RETURNING …`):
  `(state='pending' AND next_run_at<=now) OR (state='running' AND lease_until<=now)`.
  SQLite выполняет оператор атомарно, поэтому несколько воркеров и даже второй процесс не захватят один job дважды. `lease_owner` = `<hostname>:<pid>:<random>`, `lease_until = now + JOBS_LEASE` (default 60s), `attempt = attempt+1`.
- **Истёкший lease** трактуется как «исполнитель умер» → job перехватывается, попытка инкрементируется, `lease_owner` перезаписывается (A001-06).
- **Завершение** условное: `UPDATE … WHERE id=? AND lease_owner=?` — если lease уже перехвачен, старый исполнитель не перезапишет состояние.
- **Retry:** ошибка обработчика → `attempt < max_attempts` ⇒ `state='pending'`, `next_run_at = now + backoff` (10s·2^(attempt-1), максимум 10 мин), `last_error` (обрезается до 512 символов, без payload). Иначе `state='failed'`.
- **Dedup:** `dedup_key` — уникальный nullable индекс; постановка с существующим ключом не создаёт дубль и возвращает существующий job id.
- **Worker pool:** `JOBS_WORKERS` (default 2) горутин; пустой claim → пауза `JOBS_POLL_INTERVAL` (default 1s) с отменой по контексту. Ограничение параллелизма — сама конфигурация числа воркеров; отдельные per-type лимиты появятся, когда появятся реальные типы.
- **Payload:** JSON-объект, валидируется обработчиком; секреты и токены в payload запрещены (в 001 payload тестового job’а содержит только безопасный текст/число).
- **Обработчики в 001:** `core.system.noop` (проверяет payload, помечает completed). Регистрация — в коде, по namespaced ID; неизвестный тип → job переводится в `failed` с `last_error="unknown job type"` и не блокирует других.
- **Не делаем:** отдельный брокер, outbox, cron/periodic scheduler, DAG, приоритеты, multi-node coordination, отложенные уведомления. Всё это — при появлении реальной потребности и отдельного ADR.

## Почему так

- Lease в SQLite, без брокера: конституция §3.4 (no surprise infrastructure) и §3.10 (simplicity first).
- Меньше состояний → проще crash-recovery: при рестарте все `running` с истёкшим lease естественно возвращаются в работу, без отдельного «recovery sweep».
- Условный `UPDATE … AND lease_owner=?` защищает от «зомби»-воркера, который завершил работу после перехвата.

## Ограничения

- Lease-время должно быть больше максимального времени обработчика; документируется для каждого типа (в 001 обработчик мгновенный).
- При нескольких Core-процессах на одной SQLite-базе job’ы будут корректно распределяться, но конституция §3.1 такой режим не поддерживает (один экземпляр на ноду, локальный диск).
- Нет метрик по отдельным типам; общие счётчики (claimed/completed/failed) — в `/metrics` этапа 001.

## Проверка

- `tests/a001_06_migrations_jobs_test.go`: успешный job, retry с backoff, `dedup_key`, перехват job’а с истёкшим lease, терминальный `failed`.
- `-race` прогон воркеров с параллельным claim.
