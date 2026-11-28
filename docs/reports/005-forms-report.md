# Отчёт о приёмке этапа 005 — Forms

**Дата:** 2026-11-25 · **Статус:** реализовано, A005-01…A005-07 пройдены

## Что сделано

| Область | Реализация |
|---|---|
| Декларация форм | `backend/forms.json` v1: строгий парсинг, allowlist полей, обязательность required-колонок, ровно один `core.record.create`, опциональный `core.owner.notify`, лимиты защиты и same-origin `success_path`. Неизвестные действия и поля отклоняются. |
| Валидация и публикация | `content.CheckBundleForms` проверяет декларацию против эффективной и новой схемы без записи; формы активируются при publish, восстанавливаются при сбое активации и при rollback; заявки не удаляются. |
| Публичный приём | `POST /_forms/v1/{name}` на origin сайта: JSON и form-urlencoded, тело 64 KiB, same-origin `Origin`, honeypot, per-form/IP rate limit, безопасные коды 400/404/409/413/429/503. |
| Транзакция | Record + idempotency + outbox в одной транзакции Site SQLite. Повтор ключа возвращает тот же `submission_id`, иной payload — `409`. |
| Уведомления | Durable outbox, bounded sweep, backoff, максимум 8 попыток, статусы `pending/sent/failed/disabled`. SMTP через `net/smtp` с STARTTLS и защитой от header injection; без SMTP события помечаются `disabled`, сайт работает. |
| Management/MCP | `GET …/forms`, `GET …/forms/{form}/submissions`, MCP `list_forms`, `list_submissions`; возвращаются только поля формы, пагинация, только владелец аккаунта. |
| Capability | `core.forms` переведён в `available` (1.0.0), события `core.forms.submitted`; development contract перечисляет новые tools и путь `/_forms/v1/<form>`. |

## Тесты

```bash
go test ./tests/ -run 'TestA005_0'
scripts/ci.sh
```

| Критерий | Тест | Результат |
|---|---|---|
| A005-01 | `TestA005_01_SubmissionAndVisibility` — HTML и JSON заявки, чтение агентом, отсутствие публичного чтения leads | PASS |
| A005-02 | `TestA005_02_IdempotentSubmissions` — повтор, конфликт payload, конкурентные повторы | PASS |
| A005-03 | `TestA005_03_RejectedSubmissions` — неизвестное поле, email, required, 413, honeypot, rate limit | PASS |
| A005-04 | `TestA005_04_DurableOutbox` — сбой SMTP и retry, отсутствие дублей, работа без SMTP | PASS |
| A005-05 | `TestA005_05_IsolationAndPreview` — tenant isolation, cross-origin, отсутствие записи из preview | PASS |
| A005-06 | `TestA005_06_ValidationAndRollback` — неизвестный action, непокрытый required, rollback сохраняет заявки | PASS |
| A005-07 | `TestA005_07_DevelopmentContract` — tools и capability честно отражают формы | PASS |

Полный прогон: **186 test-функций, 310 PASS, 0 FAIL**; `go test -race ./...` — чисто; `govulncheck` — No vulnerabilities; Сквозной smoke — PASS.

## Ограничения

1. Уведомления at-least-once: при неопределённом ответе SMTP возможно дублирование письма.
2. Дедупликация ограничена хранением ключей; автоматический retention пока не реализован.
3. Нет файловых вложений, вложенных JSON-структур и CAPTCHA — сознательно вне MVP.
4. Outbox-очередь не имеет операторского UI; состояние видно через БД и метрики/логи.
5. Plain HTML без idempotency-ключа не защищён от дублей (документировано в development contract).
