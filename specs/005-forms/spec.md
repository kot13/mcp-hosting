# 005 — Forms: формы, заявки и встроенные backend actions

**Статус:** реализован · **Зависимости:** 001–004 · **Результат:** сайт принимает реальные заявки с гарантированной записью и необязательными уведомлениями.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), §5.3, 6, 10, 12. Не реализовывать произвольный workflow, webhooks к пользовательским URL, payments, CRM, внешний plugin engine или CAPTCHA-сервис в MVP.

## 1. Сценарии

- P1. Агент добавляет контактную форму к сайту, описывает целевую коллекцию и допустимые поля, публикует bundle.
- P1. Посетитель отправляет заявку, получает подтверждение; владелец находит её через MCP. Повтор запроса не создаёт дубль, если используется прежний idempotency key.
- P1. При недоступной SMTP заявка сохранена, доставка повторяется; при отсутствии SMTP уведомления отключены явно.
- P2. Оператор ограничивает spam/DoS, просматривает состояние очереди без раскрытия PII.

## 2. Declarative form contract

```json
{
  "schema_version": 1,
  "forms": [{
    "name":"contact", "collection":"leads",
    "fields": {
      "name":{"required":true,"max_length":100},
      "email":{"required":true,"format":"email"},
      "message":{"required":true,"max_length":2000}
    },
    "protection":{"rate_limit_per_minute":5,"honeypot":true},
    "actions":[{"type":"core.record.create"},{"type":"core.owner.notify"}]
  }]
}
```

- FR-081. `backend/forms.json` подключается через manifest. JSON Schema v1: уникальный name, существующая коллекция, allowlist полей и совместимые типы/constraints. Нельзя записывать system fields, менять owner/site, указывать произвольные SQL, headers, SMTP credentials, URL и scripts. Если обязательные поля коллекции не покрыты формой/default, validation fails. Неизвестное действие отклоняется. `core.record.create` обязателен ровно один раз; `core.owner.notify` опционален.
- FR-082. Форма является частью effective deployment config. Validation и publish проверяют коллекцию/политику и schema revision. Изменения/удаление формы не удаляют заявки. При rollback форма должна быть совместима с текущей схемой и текущими security restrictions; не откатывать запреты/квоты автоматически. Preview не записывает production data и не отправляет уведомления.

## 3. Public submission API

- FR-083. `POST /_forms/v1/{name}` на публичном origin, разрешение строго по Host/site и активной форме. Принимает JSON и application/x-www-form-urlencoded; body max 64 KiB по умолчанию, неизвестные/дублированные поля отклоняются, сервер проверяет обязательность, формат, тип, длину и constraints коллекции. Нет file uploads в формах MVP. Нормализация значений не превращает HTML/пользовательский текст в код. Не отдавать приватные поля/записи посетителю.
- FR-084. Для JSON успех — 201 с минимальным `submission_id`, без содержимого заявки; повтор с прежним idempotency key возвращает тот же ID. Для обычной HTML-формы — 303 на разрешённый same-origin success path, если он явно настроен в schema, иначе безопасная стандартная страница подтверждения. Ошибки 400/422, 404, 409, 413, 429, 503 с безопасным сообщением. Не редиректить на произвольный URL. Ошибка SMTP не влияет на успешное подтверждение сохранения.
- FR-085. Idempotency key принимается в header или выделенном form field, не сохраняется как пользовательское поле; ограничен длиной, scope site/form и canonical payload digest. Повтор с иным payload — 409. Record + idempotency row + outbox event сохраняются в одной транзакции Site DB. Retention ключей документируется (начальная рекомендация 24 часа), после срока прежний ключ не обещает дедупликацию. Для plain HTML без ключа платформа не гарантирует отсутствие дублей; пример frontend генерирует ключ при начале попытки и сохраняет до подтверждения.
- FR-086. Rate limits per IP/site/form и глобальные, ограничение concurrency и body/timeouts, honeypot. Клиентский IP только от доверенного proxy, не от произвольного header; ephemeral rate-limit state без PII в логах. Проверять Origin для браузерных запросов; cross-origin по умолчанию запрещён; отсутствие Origin не заменяет antispam. Не выдавать honeypot за полноценную защиту от ботов.

## 4. Actions и уведомления

- FR-087. Встроенные actions регистрируются статически по namespaced ID/version, с типизированной schema, permission и description. `core.record.create` исполняется синхронно в транзакции; `core.owner.notify` создаёт `form.submitted` outbox event. Event envelope: event_id, event_type, version, site_id, form_id/name, record_id, occurred_at; payload минимальный, приватный. Это задел для модулей, не публичная plugin API.
- FR-088. Durable transactional outbox в Site DB, bounded dispatcher/worker; discover pending events без постоянного открытия всех DB (служебный индекс/сигнал и периодическая сверка после restart, ограниченный sweep). Lease, backoff, max attempts, failed status, ручной retry operator. Crash между commit и enqueue не теряет событие. Внешняя доставка at-least-once: SMTP может продублировать письмо после неопределённого результата, не обещать exactly-once. Dedup key/message ID снижает риск.
- FR-089. SMTP опционален, конфигурация и секреты вне bundle, recipient — подтверждённый владелец/адрес, установленный управлением платформы, не посетителем. TLS policy, bounded retries и timeouts, защита от header injection. Уведомление по умолчанию содержит минимум данных и ссылку/ID для авторизованного просмотра, не отправляет PII без явной настройки. Без SMTP site остаётся работоспособным, capability и deployment warning сообщают о недоступности уведомлений. Не делать произвольный egress.

## 5. Management и наблюдаемость

- FR-090. Management endpoints и MCP `list_forms`, `list_submissions` с явным site_id и scope; submissions читаются из коллекции с привязкой form metadata, пагинацией, фильтром времени и минимально необходимыми полями. CRUD записей использует 003. Операции чтения заявок доступны только авторизованному владельцу/credential; публичное чтение leads по умолчанию выключено. Включение public_read для целевой коллекции формы требует явной проверки/предупреждения об утечке и по умолчанию отклоняется, пока форма активна.
- FR-091. Метрики accepted/rejected/rate_limited, outbox lag, retries/failures, SMTP status; без имён, email, сообщений и сырых IP в labels/logs. Аудит конфигурации, чтения/экспорта и ручных retry без содержания заявок. Аналитика конверсий подключается в 006 на основании принятого события, не попытки HTTP.

## 6. Приёмка

| ID | Критерий |
|---|---|
| A005-01 | Реальный HTML form и JSON клиент создают валидные записи; агент видит заявки через MCP, посетитель — только подтверждение. |
| A005-02 | Повтор idempotency key после ответа/timeout возвращает один ID, изменённый payload — конфликт; concurrent retry создаёт одну запись. |
| A005-03 | Неизвестные поля, schema mismatch, неверный формат, too-large, honeypot и превышение rate limits не создают записи. |
| A005-04 | Недоступная SMTP не теряет заявку; crash между DB commit и отправкой восстанавливает outbox; состояние retry/failure видно оператору. |
| A005-05 | Нет записи в чужой site/collection, нет public read leads, preview не пишет и не уведомляет, токены/PII не логируются. |
| A005-06 | Новый bundle и rollback сохраняют заявки; несовместимая форма не активируется; неизвестный action отклоняется. |
| A005-07 | Без SMTP работает весь базовый сценарий; development contract сообщает о возможностях и ограничениях. |

## 7. Тесты и DoD

Unit: form schema, validation, field allowlist, payload digest, rate limiter, action registry. Integration: real site SQLite, concurrent submit, outbox, fake SMTP, retry/restart, tenant isolation. Fault injection: disk full before commit, crash after commit, SMTP timeout. E2E: coding agent deploy contact site → browser submit → MCP list submissions. Документировать idempotency window, plain HTML fallback, SMTP semantics и anti-spam limits; обновить schemas/OpenAPI/MCP catalog.
