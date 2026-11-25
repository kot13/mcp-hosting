# 003 — Data: SQLite per site, коллекции и Public Data API

**Статус:** draft · **Зависимости:** 001, 002 · **Результат:** контент и каталог обновляются без пересборки frontend.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), §3–5, 12. Не реализовывать SSR, публичный произвольный write API, пользовательскую авторизацию посетителей, платежи и произвольный SQL.

## 1. Сценарии

- P1. Владелец публикует bundle с коллекцией товаров, создаёт и редактирует записи через management API/CLI; браузер читает разрешённые записи через same-origin API.
- P1. Добавление поля не уничтожает существующие данные; несовместимая схема и опасный rollback отклоняются.
- P1. Скрытые товары, приватные поля и чужие записи не раскрываются через фильтры, сортировку, ID или медиа.
- P2. Владелец загружает фото товара и подключает его к записи. Релизы сайта не влияют на накопленный контент.

## 2. Физическое хранение

- FR-041. `/sites/<site_id>/data.sqlite`, создаётся при инициализации нового сайта, не внутри релиза. Для ранее созданных сайтов — безопасная lazy init с per-site lock. Platform SQLite отдельно. Site DB содержит schema revision, служебные таблицы и типизированные таблицы коллекций; имена SQL identifiers генерируются из валидированных имён, системные имена зарезервированы.
- FR-042. Database Manager открывает соединения по требованию, bounded LRU с reference counting, лимит DB handles/idle conns, закрытие только при нуле активных операций. Отдельный per-site write coordination; WAL, FK, busy timeout, synchronous policy для подтверждённых заявок/заказов. Отслеживать WAL/checkpoint, disk quota, busy, FD, RSS. Стартовая квота БД 1 GiB — операторская; учитывать WAL/временный объём и запас для транзакций, не считать `page_count` единственной защитой. Не открывать 10 000 БД постоянно.

## 3. Schema contract

```json
{
  "schema_version": 1,
  "collections": [{
    "name": "products",
    "fields": {
      "title": {"type":"string","required":true,"max_length":200},
      "slug": {"type":"string","required":true,"unique":true},
      "price_minor": {"type":"integer","min":0},
      "published": {"type":"boolean","default":false}
    },
    "access": {"public_read": {
      "fields":["id","title","slug","price_minor"],
      "where":{"published":true}, "filterable":["slug"],
      "sortable":["title","price_minor"]},"public_write":false}
  }]
}
```

- FR-043. JSON Schema `collections/v1`: string, text, integer, decimal (fixed scale, canonical decimal string на API, не float для денег), boolean, datetime (UTC RFC3339), json (bounded depth/size), file (media ID), relation (ID коллекции этого сайта). System id, created_at, updated_at; поддержка required/default, max_length, min/max, unique/index. Валидация при изменении схемы и записи. FK для связей, удаление referenced record по RESTRICT; без произвольных JOIN и каскадов в MVP. Инварианты null/missing, default и sort описать в OpenAPI.
- FR-044. Доступ закрыт по умолчанию. Public read — явная allowlist полей и server predicate. Public write всегда false. Фильтры/сортировка разрешены только по заявленным публичным полям; нельзя утечь через counts, relations, errors или expansion. Отсутствующая/непубличная коллекция и скрытая запись возвращают непротекающий 404. No arbitrary SQL, выражения/фильтры — ограниченный whitelist, значения parameterized.
- FR-045. Разрешены новые коллекции, безопасное добавление nullable/defaulted fields, индексов (включая unique после проверки), совместимые изменения ограничений при доказанной безопасности. Удаление таблицы/поля, смена типа и destructive transforms — reject. Plan содержит before/after revision, impact, schema diff, required confirmations. Apply проверяет expected revision и план, повтор идемпотентен. Отдельная транзакция Site DB.
- FR-046. Bundle с `backend.collections` задаёт желаемую схему. Management schema edits увеличивают revision и возвращают актуальную декларацию для синхронизации агента. Следующий bundle валидируется против текущей revision; неявное удаление отсутствующего поля/коллекции запрещено, конфликт требует merge/re-export. Если новый bundle без backend — данные сохраняются, существующая конфигурация схемы не удаляется; публичные права не расширяются. Явно документировать effective configuration и её revision. Изменение public policy выполняется явным авторизованным изменением, не скрытой миграцией.
- FR-047. Publish блокирует конкурентные schema mutations, перепроверяет plan и expected revision. Durable journal между Site и Platform DB содержит release, target revision и шаги. Additive schema может быть применена раньше переключения frontend; старые публичные права не расширять до активации, если процесс упал. Recovery завершает переход или оставляет старый совместимый сайт. Rollback frontend проверяет schema compatibility и сохраняет текущие данные и текущую политику доступа; восстановление старых прав — отдельное явное изменение. Проверить crash points, не считать две БД одной транзакцией.

## 4. HTTP и management contract

- FR-048. Management API под `/management/v1/sites/{site_id}`: `GET /collections`, `GET /collections/{name}/schema`, `POST /schema/plan`, `POST /schema/apply`, `GET /collections/{name}/records`, `GET /collections/{name}/records/{id}`, `POST /collections/{name}/records:upsert`, `POST /collections/{name}/records:delete`. Batch max 100, atomic per batch, explicit ID для updates, create при отсутствии ID, optional idempotency key обязателен для безопасного повтора создания. Не логировать содержимое записей. Delete — impact + scoped confirmation, проверка FK. Пагинация и stable sorting по ID.
- FR-049. Public GET `/_api/v1/collections/{name}` и `/_api/v1/collections/{name}/{id}`. Allowlisted equality filters (`?slug=city-bike`), sort, limit/offset (стабильный tie-breaker ID), максимум 100 записей; ограничить offset/объём и время запроса. Envelope `{"items":[],"pagination":{"limit":20,"offset":0,"has_more":false}}`; get возвращает `{"item":{...}}`. Same-origin default, CORS только явно разрешённым origins, без management credentials и публичной записи. Private responses no-store; до корректной cache invalidation API revalidation/no-cache. Public APIs не принимают site_id как средство маршрутизации.
- FR-050. Media: `prepare_media_upload`, scoped streaming upload/checksum, list/delete через management. Локальное immutable blob storage, ID, MIME, size, checksum, quota (старт 1 GiB). По умолчанию private; для публичного `GET /_media/{id}` требуется явная публикация объекта владельцем. Проверять host/site и public flag; API не должен выдавать ссылки на private blobs. SVG/active content из uploads отклонять либо обслуживать отдельной строгой политикой (в MVP по умолчанию reject); разрешить безопасные images/documents по MIME, nosniff, attachment для опасных форматов. Удаление referenced/pinned blob запрещено; квоты и cleanup.

## 5. Приёмка

| ID | Критерий |
|---|---|
| A003-01 | Два сайта имеют разные data.sqlite; одинаковые имена коллекций и ID не приводят к утечке; попытки открыть чужой объект через management/public/media отклонены. |
| A003-02 | Каталог HTML/JS читает данные API; обновление цены и добавление товара видно без нового релиза. Скрытые записи и private fields не выдаются ни по ID, ни по фильтрам. |
| A003-03 | Валидация типов, decimal, required, unique, FK, limits и batch atomicity протестирована; SQL injection и неизвестные фильтры не работают. |
| A003-04 | Additive schema сохраняет записи; конфликтующая ревизия и destructive migration отклонены; повтор apply безопасен. |
| A003-05 | Crash между применением схемы и switch релиза восстанавливается; старые права не расширяются; rollback не удаляет записи и не ослабляет access policy. |
| A003-06 | Media upload/read/delete учитывают права, квоты, checksums и ссылки; private media не доступен публично. |
| A003-07 | При открытии большого числа разных БД число handles ограничено; параллельная запись в разные сайты не требует глобального write lock. |

## 6. Тесты и DoD

Unit: schema, field coercion/validation, query planner, policy, revision diff. Integration: SQLite WAL, concurrent read/write, LRU eviction, migrations, media lifecycle, public API contract, isolation. Fault injection: crash, disk full, busy timeout. E2E: fixture каталога, загрузка bundle, CRUD, публичный просмотр, обновление без деплоя. Поставить JSON Schema, OpenAPI, ADR DB driver и schema compatibility. Это этап, где сайт впервые становится динамическим; серверные HTML-страницы каталога по-прежнему не генерируются.
