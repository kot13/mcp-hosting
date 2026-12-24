# Reference

Подробная справочная документация по платформе. Отправная точка — [README](../README.md);
нормативные документы — [CONSTITUTION](../CONSTITUTION.md) и [SPECIFICATION](../SPECIFICATION.md).

## Содержание

- [Статус этапов](#статус-этапов)
- [Management API v1](#management-api-v1)
- [Website Bundle v1](#website-bundle-v1)
- [Коллекции и Data API](#коллекции-и-data-api)
- [Формы и заявки](#формы-и-заявки)
- [Commerce](#commerce-011)
- [Events & Integrations](#events--integrations-012)
- [Пользователи, аккаунты и OAuth](#пользователи-аккаунты-и-oauth)
- [MCP (управление агентом)](#mcp-управление-агентом)
- [Бэкапы, экспорт и восстановление](#бэкапы-экспорт-и-восстановление)
- [SEO, аналитика и эксплуатация](#seo-аналитика-и-эксплуатация)
- [Конфигурация](#конфигурация)
- [Тесты и приёмка](#тесты-и-приёмка)
- [Лицензирование](#лицензирование)
- [Известные ограничения](#известные-ограничения)

---

## Статус этапов

| Этап | Спецификация | Состояние |
|---|---|---|
| 001 Foundation | [specs/001-foundation/spec.md](../specs/001-foundation/spec.md) | реализован, A001-01…A001-07 покрыты тестами |
| 002 Hosting | [specs/002-hosting/spec.md](../specs/002-hosting/spec.md) | реализован, A002-01…A002-07 покрыты тестами |
| 003 Data | [specs/003-data/spec.md](../specs/003-data/spec.md) | реализован, A003-01…A003-07 покрыты тестами |
| 004 MCP | [specs/004-mcp/spec.md](../specs/004-mcp/spec.md) | реализован, A004-01…A004-11 и multi-tenancy покрыты тестами |
| 005 Forms | [specs/005-forms/spec.md](../specs/005-forms/spec.md) | реализован, A005-01…A005-07 покрыты тестами |
| 006 Operations | [specs/006-operations/spec.md](../specs/006-operations/spec.md) | реализован, A006-01…A006-09 покрыты тестами |
| 007 Release | [specs/007-release/spec.md](../specs/007-release/spec.md) | release candidate; ограничения — в [отчёте](reports/007-release-readiness.md) |
| 008 Self-contained | [specs/008-self-contained/spec.md](../specs/008-self-contained/spec.md) | частично реализован; см. [отчёт](reports/008-self-contained-report.md) |
| 009 Agent knowledge | [specs/009-agent-knowledge/spec.md](../specs/009-agent-knowledge/spec.md) | реализован; см. [отчёт](reports/009-agent-knowledge-report.md) |
| 010 Dynamic pages | [specs/010-dynamic-pages/spec.md](../specs/010-dynamic-pages/spec.md) | реализован в 0.2.2; см. [отчёт](reports/010-dynamic-pages-report.md) |
| 011 Commerce | [specs/011-commerce/spec.md](../specs/011-commerce/spec.md) | реализован, A011 покрывается тестами |
| 012 Events & Integrations | [specs/012-events-integrations/spec.md](../specs/012-events-integrations/spec.md) | реализован, A012 покрывается тестами |
| 013 Agent Skills | [specs/013-mcp-agent-skills/spec.md](../specs/013-mcp-agent-skills/spec.md) | предлагается |

Работает: Core (Go, один процесс), auth/RBAC и scoped credentials, реестр сайтов,
Website Bundle v1 с безопасной валидацией ZIP, pipeline
`prepare → upload → validate → publish → rollback`, неизменяемые релизы с CAS и
crash recovery, статическая раздача, preview, SQLite на сайт (LRU), типизированные
коллекции, public Data API, медиа, MCP-сервер (46 MCP-инструментов), CLI, self-contained TLS
(CertMagic в Core), аудит, метрики, CI.

Не реализовано: SPA fallback, произвольный SQL/JOIN, полнотекстовый поиск,
wildcard TLS и автоматический DNS, S3-адаптер бэкапов, онлайн-замена production при restore.

---

## Management API v1

| Метод | Путь | Scope | Назначение |
|---|---|---|---|
| GET | `/healthz`, `/readyz` | — | liveness/readiness |
| GET | `/management/v1/capabilities` | токен | каталог возможностей |
| GET/POST | `/management/v1/sites` | `sites:read` / `sites:write` | список/создание |
| GET/PATCH | `/management/v1/sites/{site_id}` | `sites:read` / `sites:write` | чтение/изменение |
| POST | `/management/v1/sites/{site_id}/deployments` | `sites:write` | prepare: size+SHA-256 → upload credential |
| PUT | `/management/v1/uploads/{token}` | upload credential | потоковая загрузка архива |
| GET | `.../deployments`, `.../deployments/{id}` | `sites:read` | история/статус |
| POST | `.../{id}/validate` | `sites:write` | безопасная распаковка и материализация релиза |
| POST | `.../{id}/publish` | `sites:write` | CAS-активация (`expected_active_deployment_id`) |
| POST | `.../{id}/rollback` | `sites:write` | активация прежнего целого релиза |
| GET | `.../{id}/preview` | `sites:read` | подписанный preview URL |

Контракт: [OpenAPI 3.1](../schemas/openapi/management-v1.json), JSON Schema в
[schemas/](../schemas/). Ошибки: `{"error":{"code","message","request_id","details?"}}`;
коды: `validation_failed`, `unauthorized`, `forbidden`, `not_found`, `conflict`,
`invalid_state`, `checksum_mismatch`, `stale_active_deployment`, `integrity_failed`,
`too_large`, `rate_limit`, `unavailable`.

- Аутентификация: `Authorization: Bearer mch_...`, в БД только SHA-256; токен
  показывается один раз. Scopes: `admin`, `sites:read`, `sites:write`,
  `tokens:write`, `accounts:write`.
- Идемпотентность: `Idempotency-Key` на prepare/publish/rollback.
- Upload credential привязан к site/deployment, живёт `UPLOAD_TTL`, проверяет размер и SHA-256.
- Чужой сайт/деплой неотличим от отсутствующего (`404`); site-scoped токен ограничен одним сайтом.
- Превью: `/_platform/preview/<signed-token>/...` на origin сайта, только GET/HEAD.
  Скрипты выполняются в изолированном контексте. Модули и таблицы стилей
  из bundle загружаются по подписанному пути. Для чтения публичных коллекций
  из JavaScript используется тот же префикс перед `/_api/v1/collections/...`.

Раздача: `/` → `index.html`; `/path/` → `path/index.html`; `/path` → 301 `/path/`;
404 — настроенная HTML-страница; `ETag`/`If-None-Match`, `Last-Modified`, MIME
allowlist + `nosniff`, HTML `no-cache`, hashed assets `immutable`.

---

## Website Bundle v1

Формат и правила: [schemas/website-bundle/README.md](../schemas/website-bundle/README.md),
JSON Schema: [manifest-v1.schema.json](../schemas/website-bundle/manifest-v1.schema.json).

```text
website.zip
  manifest.json          # обязателен, strict schema
  public/                # готовые браузерные файлы; index.html обязателен
    index.html
    404.html
    assets/style.css
  backend/               # 003/005
```

- Сборка выполняется **только** локально/в CI. Сервер не запускает npm/node/компиляторы
  и никогда не исполняет файлы из архива.
- Лимиты по умолчанию: 100 MiB ZIP, 500 MiB распаковано, 20 000 файлов, 100 MiB файл,
  compression ratio 100.
- Отклоняются: zip slip/абсолютные/Windows-пути, symlink/hardlink/спецфайлы,
  дубликаты путей, вложенные архивы, исполняемые файлы, скрытые файлы, `.map`,
  неизвестные расширения, reserved-пути `_api/_forms/_media/_analytics/_platform`.

Три build-фикстуры (plain HTML, Astro static, Vite) — [tests/fixtures](../tests/fixtures/README.md).

---

## Коллекции и Data API

Схема коллекций: [schemas/collections/v1.schema.json](../schemas/collections/v1.schema.json),
формат и правила — в [плане 003](plans/003-data-technical-plan.md).

```bash
# 1. Объявить схему
cat > collections.json <<'JSON'
{
  "schema_version": 1,
  "collections": [{
    "name": "products",
    "fields": {
      "title": {"type": "string", "required": true, "max_length": 200},
      "slug": {"type": "string", "required": true, "unique": true},
      "price_minor": {"type": "integer", "min": 0},
      "published": {"type": "boolean", "default": false}
    },
    "access": {"public_read": {
      "fields": ["title", "slug", "price_minor"],
      "where": {"published": true},
      "filterable": ["slug"],
      "sortable": ["title", "price_minor"]
    }, "public_write": false}
  }]
}
JSON

./bin/hosting schema plan  --site site_... --file collections.json --expected-revision 1
./bin/hosting schema apply --site site_... --plan-id plan_...
./bin/hosting collections list --site site_...
```

```bash
# 2. Записи (batch ≤100, атомарно)
./bin/hosting records upsert --site site_... --collection products --file records.json
./bin/hosting records list   --site site_... --collection products --limit 20
./bin/hosting records delete --site site_... --collection products --ids rec_... --confirm

# 3. Медиа
./bin/hosting media upload  --site site_... --file ./photo.png --mime image/png
./bin/hosting media publish --site site_... --id med_...
./bin/hosting media list    --site site_... --delete ...

# 4. Публичное чтение на origin сайта
curl -sS -H 'Host: bikes.localhost' 'http://localhost:8080/_api/v1/collections/products?limit=20&offset=0&sort=title&fields=slug,title'
curl -sS -H 'Host: bikes.localhost' 'http://localhost:8080/_api/v1/collections/products?limit=20&offset=20&sort=-title&fields=slug,title'
curl -sS -H 'Host: bikes.localhost' 'http://localhost:8080/_api/v1/collections/products?slug=city-bike'
```

Публичный список принимает `limit` (по умолчанию 20, максимум 100),
`offset` (по умолчанию 0, максимум 10 000), `sort` (имя из
`public_read.sortable`, с префиксом `-` для убывания) и `fields`
(список имён через запятую из `public_read.fields`). Без `fields` ответ
содержит все публичные поля. Максимумы задаются конфигурацией сервера.
Остальные параметры — фильтры на равенство из `public_read.filterable`.
К каждому запросу применяется предикат `public_read.where`. Ошибка
`400 validation_failed` указывает параметр в `error.details.field`.

Для схемы каталога «Осетрович» подходит запрос
`GET /_api/v1/collections/products?limit=100&offset=0&sort=sort_order&fields=url_key,title`.
Следующую страницу запрашивают с `offset=100`.

### Сервисная синхронизация коллекций

Администратор аккаунта создаёт токен в разделе «Токены» портала, выбрав
сайт в форме синхронизации коллекций. Планировщик передаёт токен в
`Authorization: Bearer …` на management origin. `collections:read` разрешает
`GET /management/v1/sites/{site_id}/collections/{collection}/records` и чтение
одной записи. `collections:write` разрешает `POST` на тот же путь с суффиксом
`:upsert`. Отзыв конкретного токена в портале сразу прекращает доступ.
Оператор может выдать такой токен командой
`hosting token create --account <account-id> --site <site-id> --scope collections:read,collections:write`
и отозвать его через `hosting token revoke --id <token-id>`.

В REST-запросе на `records:upsert` и в аргументах MCP-инструмента
`upsert_records` можно задать `match_field`. MCP также требует `site_id`,
`collection` и OAuth с правами на управление сайтом.

```json
{
  "match_field": "source_id",
  "partial": true,
  "records": [
    {"source_id": "trout-42", "active": false}
  ]
}
```

Поле сопоставления должно иметь `unique: true` в схеме. Каждая запись
передаёт ненулевое значение этого поля и опускает `id`. Уже существующая
запись сохраняет свой `id`, новая проходит обычную проверку обязательных полей.
Значения ключа внутри пакета должны быть различны. С `partial: true`
пропущенные поля существующей записи сохраняются. При полном обновлении
по ключу пропущенные поля получают значение по умолчанию или `null`.
Весь пакет до 100 записей применяется атомарно. Чтобы выключить товар из
публичных выдач, предикат коллекции должен включать `"active": true`.

Правила, которые обеспечивает платформа: доступ закрыт по умолчанию; проекция/
фильтры/сортировка только из allowlist; скрытая запись и отсутствующая неотличимы
(`404`); изменения схемы только additive; публичная политика меняется отдельным
вызовом с `confirm: true`; медиа — immutable blobs с MIME-allowlist; Decimal — каноническая
строка, datetime — RFC3339 UTC.

---

## Формы и заявки

Форма описывается в `backend/forms.json` и активна только после publish.
Посетитель отправляет `POST /_forms/v1/contact`. Повтор с тем же `Idempotency-Key`
возвращает тот же `submission_id`. Если квоты SQLite не хватает для новой заявки,
API возвращает `503` с причиной `site_storage_quota_exceeded`. Honeypot возвращает
успех без записи, SMTP опционален.
Агент читает заявки через MCP `list_submissions`. Подробнее — [ADR-0025](adr/0025-forms-and-outbox.md).

JSON Schema декларации: [schemas/forms/v1.schema.json](../schemas/forms/v1.schema.json);
рабочий пример — `platform://examples/forms` и раздел «Working example» темы
`platform://knowledge/v1/data-and-forms` (тот же бандл лежит в [examples/contact-form](../examples/contact-form/manifest.json)
в расширенном виде). Декларация строгая: поле формы (`forms[i].fields.<name>`)
сужает ввод и допускает только `required`, `max_length`, `format`; **тип поля
задаётся один раз в `backend/collections.json`** — `"type"` внутри поля формы
отклоняется как unknown field.

Ошибки деклараций сообщают файл и точный путь ключа (одинаковый для manifest,
collections и forms — `file:key.path[index]`):

```text
backend/forms.json:forms[0].fields.name.type            unknown field
backend/collections.json:collections[0].fields.name.max_lenght  unknown field
manifest.json  ... unsupported fields at build_command: unknown field
```

Путь, оканчивающийся на поле формы — ошибка поля, на `actions[i]` — ошибка действия.
Те же правила проверяет локальный `hosting bundle validate <zip|dir> [--json]`
до загрузки ZIP (`platform://schema/forms/v1` доступен и как MCP-ресурс).

---

## Commerce (011)

Commerce — необязательная capability `core.commerce`. Она включается только
действующим релизом и описывается файлом `backend/commerce.json`, который
подключается полем `backend.commerce` manifest. Это не отдельный сервис и не
исполняемый код: платформа использует существующие per-site SQLite, Data Engine
и проверки доступа.

Конфигурация задаёт валюту, одну коллекцию с отображением полей `title`,
`price_minor`, `available` и необязательных `image`/`external_id`, TTL корзины,
точность количества `quantity_scale` (0–6) и поля checkout. Все отображаемые поля
должны входить в текущий `public_read`; скрытые записи не продаются. Цены
хранятся целыми в минимальных единицах, количество — целыми единицами с
фиксированной шкалой. Деньги и итоги считает только сервер; публичный товар
имеет системный `id`, а `external_id` служит лишь отображением.

Публичное API на origin сайта: `/_api/commerce/v1/cart`, `cart/items`,
`cart/items/{id}`, `checkout`. Мутации — JSON, требуют session cookie, проверки
same-origin и заголовка `X-Commerce-CSRF`; SDK получает его через `GET cart`.
Cookie анонимной сессии HttpOnly и хранится на сервере только как хеш. Корзина
создаётся при первом добавлении товара и очищается после checkout; заказы и
записи идемпотентности не удаляются вместе с ней. `GET cart` возвращает `quote`
и `quote_token`, когда корзина непуста и все строки доступны. `POST checkout`
принимает `customer`, `quote_token` и обязательный `Idempotency-Key`. Если цена,
доступность, состав или количество изменились, возвращается
`409 confirmation_required` со свежей корзиной и новый заказ не создаётся.
Заказ, строки-снимки, запись идемпотентности и очистка корзины
фиксируются одной транзакцией; повтор с тем же ключом возвращает тот же заказ.

Headless SDK без зависимостей и UI отдаётся по `/_platform/commerce/v1.js`:
`commerce.cart.get/add/update/remove/clear`, `commerce.checkout(customer)`,
`commerce.on/off`. События `cart.changed` и `order.created` — локальные
уведомления, не очередь. SDK не повторяет `confirmation_required`
автоматически. REST использует snake_case, SDK — camelCase. Декларация
проверяется строго: JSON Schema — `platform://schema/commerce/v1`.

Системные таблицы сайта: `_commerce_carts`, `_commerce_cart_items`,
`_commerce_orders`, `_commerce_order_items`, `_commerce_checkout_requests`.
Они принадлежат платформе, не входят в пользовательскую схему и переживают
rollback и миграции коллекций. Очистка по TTL удаляет только корзины. Заказы
в v1 автоматически не истекают; полный экспорт сайта с `customer_data` требует
`commerce:pii:read`.

Scope’ы управления: `commerce:orders:read`, `commerce:orders:write`,
`commerce:pii:read`, `commerce:pii:erase`. `commerce_get_config`, `orders_list`,
`orders_get` и `orders_update_status` доступны через MCP; изменение статуса
использует confirmation-flow. Список заказов PII не содержит, а `orders_get`
показывает её только при `commerce:pii:read`. В Account Portal есть вкладка
«Заказы»: она показывает заказы сайтов аккаунта, карточку с позициями и
изменяет статус по той же матрице переходов. Портал использует те же доменные
методы и отдельные проверки доступа к заказам; PII в нём намеренно не
отображается — для этого нужен management API с `commerce:pii:read`.
`orders_get` и управление статусом остаются доступны после отключения Commerce
в новом релизе. Management API требует положительный `expected_version` для
изменения статуса и тело `{"confirm":true}` для стирания PII. Стирание обнуляет
`customer_data`, сохраняя сумму, снимки и идемпотентность; уже выданные экспорты
и резервные копии оно не отзывает.

Не входят в этап: платежи, доставка, налоги, скидки, резервирование склада,
варианты товара и публичный просмотр истории заказов. Нормативная спецификация —
[011 Commerce](../specs/011-commerce/spec.md), решения —
[ADR-0036](adr/0036-commerce.md).

---

## Events & Integrations (012)

Необязательный `backend/integrations.json` (manifest `backend.integrations`)
описывает доставку событий сайта во внешние системы. Файл — strict JSON со
`schema_version: 1`, входит в релиз, проверяется при validate/publish и
активируется атомарно с ним. Без файла новые доставки не создаются. Доступны
три типа адаптеров: `email` (SMTP установки, поле `to`), `telegram` (числовой
`chat_id`, `bot_token` как `secret:<name>`) и `webhook` (`https` URL без
userinfo/query/fragment и обязательный `secret` как `secret:<name>`).
Поддерживаемые события — `order.created` и `form.submitted`. Схемы:
`platform://schema/integrations/v1` и
`platform://schema/integrations/events/v1`.

Значения Telegram и Webhook привязаны к сайту. Владелец или администратор с OAuth
scope `integrations:secrets:write` может делегировать агенту подготовку заявки.
`integrations_secret_prepare` принимает `site_id`, `name` и `kind`
(`telegram` или `webhook`). Агент передаёт пользователю `setup_url`. Тот входит
в портал под своим аккаунтом и вводит значение. `integrations_secret_status`
принимает `site_id` и `request_id` и возвращает только `status` и `secret_ref`.
Заявка действует 10 минут. После истечения или рестарта Core подготовьте новую.
Для добавления scope клиенту OAuth требуется зарегистрировать его с этим
разрешением и получить согласие пользователя.

Оператор может задать значения в `<data-dir>/integration-secrets.json` с
правами `0600`. Его записи имеют приоритет для соответствующего имени и сайта.

```json
{
  "schema_version": 1,
  "secrets": [
    {"site_id": "site_...", "name": "telegram_token", "value": "..."}
  ]
}
```

Ссылка `secret:<name>` разрешается для конкретного `site_id` перед каждой
попыткой; ротация применяется без публикации, а сайт не может прочитать секрет
другого сайта. Значения не возвращаются API/MCP, не попадают в payload, журнал,
`last_error`, метрики и audit.

Значения, введённые в портале, зашифрованы в `platform.sqlite`. Для восстановления
из полного снимка отдельно сохраните `<data-dir>/integration-secrets.key` и
верните его с правами `0600` до запуска Core. При отсутствии исходного ключа
введите значения заново.

Успешный checkout (или принятая форма) в той же транзакции Site SQLite создаёт
заказ/заявку и строки `_integration_deliveries` — по одной на каждую подходящую
интеграцию. Строка содержит стабильный `event_id`, общий для всех целей и
повторов, `event_type`, `integration_id`, снимок несекретной конфигурации с
SHA-256 отпечатком, неизменяемый JSON payload, статус, `attempts`,
`total_attempts`, `next_attempt_at`, `last_error` и аренду. Внешние вызовы в
HTTP-запросе посетителя не выполняются.

Встроенный ограниченный dispatcher захватывает due-строки атомарно с арендой,
восстанавливает истёкшие аренды после рестарта и ограничивает параллельность
глобально, на сайт и на интеграцию. Временные ошибки повторяются с
экспоненциальным backoff (по умолчанию 10 с, удвоение до 10 минут, не более 8
попыток), постоянные сразу становятся `failed`. Действуют таймаут на попытку,
ограниченное чтение ответа, graceful shutdown и at-least-once без гарантии
порядка. При изменении конфигурации старые доставки не перенаправляются молча:
автоматическая попытка прекращается с `configuration_changed`, а явный
confirmation-retry привязывает событие к текущей цели.

Webhook не преследует редиректы, проверяет DNS-ответ и закрепляет разрешённый
публичный IP для соединения. Loopback, частные, link-local, metadata, CGNAT и
IPv6 ULA/link-local адреса запрещены; операторский allowlist — единственное
исключение. Подпись `X-MCP-Hosting-Signature: v1=<hex>` — HMAC-SHA256 по
`timestamp + "." + raw_body`, рядом передаются `X-MCP-Hosting-Event-Id`,
`X-MCP-Hosting-Event-Type` и `X-MCP-Hosting-Delivery-Timestamp`. После
успешной доставки payload очищается; для `failed` он хранится до ручного
повтора или срока retention. Секреты не попадают в ошибки. `commerce:pii:erase`
дополнительно стирает `customer_data` в ещё не доставленных order-событиях.

MCP tools: `integrations_list`, `integrations_test` (валидация без egress,
подтверждённая синтетическая проба), `integration_deliveries_list` (метаданные
без payload) и `integration_delivery_retry` (только `failed`, с confirmation).
Предварительный вызов повтора показывает текущего адресата. Токен подтверждает эту цель и конкретную неуспешную серию попыток. При смене цели или серии нужен новый предварительный вызов. В management HTTP API отправьте `{}` в endpoint retry для просмотра цели, затем передайте полученный токен в поле `confirm_token`.

Для управления интеграциями используются scope `integrations:read` и
`integrations:write`; management HTTP API использует те же сервисы:
`GET .../integrations`,
`POST .../integrations/{id}/test`,
`GET .../integration-deliveries`,
`POST .../integration-deliveries/{id}/retry`. Настройка значений через портал
требует отдельного OAuth scope `integrations:secrets:write`; PAT и сервисные
токены его не получают. Встроенные `core.owner.notify`
и `_outbox` этапа 005 остаются отдельными и продолжают работать как раньше.

Не входят в этап: произвольные события, пользовательские адаптеры, шаблоны,
вложения, входящие webhooks, exactly-once и гарантированный порядок. Нормативная
спецификация — [012 Events & Integrations](../specs/012-events-integrations/spec.md),
решения — [ADR-0037](adr/0037-events-and-integrations.md).

---

## Пользователи, аккаунты и OAuth

Мультитенантность: пользователи в аккаунтах с ролями `owner`/`admin`/`member`/`viewer`;
сайты принадлежат аккаунтам. `bootstrap` создаёт администратора установки (токен +
одноразовый пароль Portal).

### Регистрация в портале

В режиме `open` пользователь может самостоятельно зарегистрироваться в `/portal/register`.
Режим `closed` отключает регистрацию. В режиме `invite` (по умолчанию) оператор
выпускает ссылку с конфигурацией и каталогом данных запущенного сервера.

```sh
hosting invite create --email person@example.com
```

CLI показывает одноразовую ссылку на форму регистрации. Получатель открывает
ссылку и указывает приглашённый e-mail. Приглашение действует 24 часа, а повторный
выпуск заменяет старую ссылку. После регистрации пользователь получает личный аккаунт.

Чтобы пригласить в команду, владелец или администратор вводит e-mail и роль во вкладке
«Участники». Зарегистрированный пользователь добавляется сразу. Для нового пользователя
портал запрашивает подтверждение, затем показывает ссылку. Действующую ссылку можно
повторно скопировать из списка ожидающих приглашений во вкладке «Участники». Она
погашается после принятия.

### Управление аккаунтами

Для создания аккаунта укажите e-mail владельца во вкладке «Аккаунты». Портал
использует адрес как название аккаунта и сохраняет роль `owner` у создателя.
Зарегистрированный пользователь с указанным e-mail сразу получает роль `owner`.
Новому пользователю портал выдаёт приглашение с той же ролью. В режиме `closed`
создавать аккаунты можно для уже зарегистрированных пользователей.

Во вкладке «Аккаунты» можно переключить рабочий аккаунт. Владелец также может
заблокировать и разблокировать его. Блокировка приостанавливает управление через
портал, API, MCP и выданные ссылки на предпросмотр и загрузку. Опубликованные сайты
продолжают работать. Срок действия токенов и приглашений продолжает идти.

### OAuth для MCP

OAuth для MCP обязателен: discovery, DCR, Authorization Code + PKCE S256, экран
согласия, отзыв. Access token живёт 1 час с audience `/mcp`; PAT/сервисные токены —
для CLI/CI. Подробнее — [ADR-0024](adr/0024-oauth-and-identity-stack.md).

---

## MCP (управление агентом)

Endpoint `POST /mcp`, Streamable HTTP. OAuth 2.1 + PKCE. Подключение:

```json
{
  "mcpServers": {
    "mcp-hosting": {
      "type": "http",
      "url": "http://localhost:8080/mcp",
      "headers": { "Authorization": "Bearer mch_..." }
    }
  }
}
```

Для клиентов, которые сами выполняют OAuth (Codex, Claude и т.п.), порядок
подключения не угадывается, а обнаруживается:

1. `POST /mcp` без токена возвращает `401` с заголовком
   `WWW-Authenticate: Bearer resource_metadata="<issuer>/.well-known/oauth-protected-resource"` (RFC 9728).
2. Прочитать `/.well-known/oauth-protected-resource` (указывает на authorization server)
   и `/.well-known/oauth-authorization-server` (RFC 8414: `authorization_endpoint`,
   `token_endpoint`, `registration_endpoint`).
3. Динамическая регистрация клиента: `POST /oauth/register` (RFC 7591), публичный
   клиент с `token_endpoint_auth_method: "none"`, `grant_types:
   ["authorization_code","refresh_token"]`, `response_types: ["code"]`.
4. `authorization_code` + PKCE S256 (`code_challenge_method: "S256"`) через
   `/oauth/authorize`, затем обмен кода на `/oauth/token`.
5. Полученный `access_token` отправлять как `Authorization: Bearer <token>` на `/mcp`.

Access token живёт 1 час с audience `/mcp`; PAT/сервисные токены — для CLI/CI.

stdio bridge: `hosting mcp serve --api http://localhost:8080` (OAuth access token в `HOSTING_API_TOKEN`).

Tools (48): `get_capabilities`, `get_development_contract`, `create_site`,
`list_sites`, `get_site`, `update_site`, `prepare_deployment`, `validate_deployment`,
`get_deployment`, `list_deployments`, `publish_deployment`, `rollback_deployment`,
`list_collections`, `get_collection_schema`, `plan_schema_change`, `apply_schema_change`,
`list_records`, `get_record`, `upsert_records`, `delete_records`, `prepare_media_upload`,
`list_media`, `delete_media`, а также инструменты Forms, Commerce, домены, backup,
SEO, аналитики, операций и `integrations_list`, `integrations_test`,
`integration_deliveries_list`, `integration_delivery_retry`, `integrations_secret_prepare`
и `integrations_secret_status`.

База знаний агента (ADR-0031): `get_development_contract` принимает
`profile`, `topics`, `response_mode`, `known_knowledge_digest`, `locale` и возвращает
`contract_version`/`knowledge_revision`/`knowledge_digest`, `runtime` и
`project_instructions` для локальной материализации `AGENTS.md`. Подробнее —
[ADR-0031](adr/0031-agent-knowledge-and-contract.md) и
[отчёт 009](reports/009-agent-knowledge-report.md).

---

## Бэкапы, экспорт и восстановление

```bash
hosting backup create --json
hosting backup list
hosting backup verify --id bak_...

hosting backup restore --archive bak_....tar.gz.enc \
  --key-file /run/secrets/backup.key --target-dir /srv/restored
hosting backup restore --id bak_... --target-dir /srv/restored
```

`BACKUP_KEY` включает AES-256-GCM; снимок включает platform.sqlite, все Site DB
(`VACUUM INTO`), медиа и served releases. `hosting export --site <id>` — переносимый
архив сайта. MCP `prepare_export` принимает `site_id` и сохраняет архив в
`DATA_DIR/exports`. Для архива с данными покупателей или payload заявок из очереди интеграций нужен scope `commerce:pii:read`. В полном снимке сохраняется очередь, поэтому восстановленная установка может повторить уже выполненную внешнюю доставку. [ADR-0027](adr/0027-backup-restore.md)

---

## SEO, аналитика и эксплуатация

- **SEO**: детерминированная post-processing при publish, sitemap/robots, JSON-LD
  по allowlist; см. [ADR-0028](adr/0028-seo-processing.md).
- **Аналитика**: отдельная `analytics.sqlite`, только path/referrer-домен, без
  IP/cookies/payload; opt-out по сайту; см. [ADR-0029](adr/0029-analytics-and-ops.md).
- **Эксплуатация**: `GET /management/v1/usage`, `GET /sites/{id}/logs`, MCP
  `get_usage`, `get_logs`.

## Динамические страницы (010)

Опциональная capability `core.dynamic_pages`: серверный рендеринг HTML из коллекций
по декларативному описанию маршрутов. Пользовательский код не исполняется; см.
[ADR-0033](adr/0033-dynamic-pages-declarative-ssr.md).

- **Изоляция**. На Linux amd64/arm64 `hosting-server` запускает отдельный
  экземпляр самого себя с OS-лимитами и фильтром системных вызовов. SSR доступен
  после успешной startup-проверки. [Пример каталога](../examples/dynamic-catalog/).
- **Bundle**: `manifest.json` → `"backend": {"routes": "backend/routes.json"}`;
  приватные шаблоны в `templates/pages/*.html` и `templates/partials/*.html`.
  `templates/` и `backend/` не отдаются по HTTP.
- **Маршруты**: `schemas/routes/v1.schema.json`, `template_engine: "go-html-v1"`.
  Путь — канонический `/segment/{param}/.../`; slug `[A-Za-z0-9_-]{1,128}`;
  ≤8 сегментов и ≤4 параметров; пересечения маршрутов и reserved-путей запрещены.
- **Запросы**: `one`/`many`, проекция из `public_read.fields`, фильтры только
  публичные и `filterable`, сортировка — `sortable`, `one` требует уникальный
  поиск. Bindings `route.*`/`query.*`/`queries.<alias>.<field>` образуют DAG.
- **Шаблоны**: позитивный AST-allowlist; запрещены `call`, `printf`, `html`, `js`,
  `urlquery`, присваивание, `break/continue`, вложенные `range`, рекурсия,
  динамические имена шаблонов. Экранирование контекстное, raw-HTML из данных нет.
- **Функции**: `money`, `number`, `date`, `upper`, `lower`, `truncate`, `default`,
  `mediaURL`, `assetURL`, `url`, `pageURL` + безопасные builtins.
- **Home page**: либо `public/index.html`, либо один маршрут `/` — ровно одно.
- **HTTP**: только GET/HEAD (`405` иначе), `301` на канонический путь, `400` для
  неверных query-параметров, `no-store`, непротекающий 404.
- **Sitemap**: `/sitemap.xml` объединяет static и dynamic записи из живых данных;
  переполнение — `503`.
- **SEO-аудит**. `GET /management/v1/sites/{site_id}/seo?path=/products/example/`
  проверяет HTML публичного динамического маршрута, canonical и JSON-LD.
  Без `path` проверяется динамическая главная страница, если она объявлена.
- **Публикация**: маршруты перепроверяются против действующей схемы и публичной
  политики; несовместимость → `dynamic_incompatible`, несовместимый rollback
  отклоняется.

---

## Конфигурация

Precedence: **defaults < `CONFIG_FILE` (JSON) < env**. Валидация при старте, секреты
маскируются. Полный список — в [ADR-0009](adr/0009-configuration-precedence.md).

| Переменная | Default | Смысл |
|---|---|---|
| `DATA_DIR` | `/var/lib/mcp-hosting` | SQLite + сайты |
| `HTTP_ADDR` / `OPERATOR_ADDR` | `127.0.0.1:8080` / `127.0.0.1:9090` | публичный / внутренний (metrics) listener |
| `MANAGEMENT_HOSTS` / `SITE_BASE_DOMAIN` | `localhost,127.0.0.1` / `localhost` | origins |
| `TRUSTED_PROXY_CIDRS` | пусто | доверенные proxy для `X-Forwarded-*` |
| `TLS_ENABLE` / `TLS_LISTEN_ADDR` / `HTTP_LISTEN_ADDR` | false / `0.0.0.0:443` / `0.0.0.0:80` | встроенный TLS (CertMagic) и публичные листенеры 443/80 |
| `ACME_EMAIL` / `ACME_CA` / `ACME_STORAGE_DIR` | пусто / Let's Encrypt / `<DATA_DIR>/certs` | ACME-аккаунт, CA, хранилище сертификатов |
| `ALLOW_EXTERNAL_PROXY` | false | opt-in на терминирование TLS внешним proxy при `PUBLIC_SCHEME=https` |
| `BUNDLE_MAX_BYTES` / `BUNDLE_MAX_EXTRACTED_BYTES` | 100 MiB / 500 MiB | квоты архива |
| `BUNDLE_MAX_FILES` / `BUNDLE_MAX_FILE_BYTES` | 20000 / 100 MiB | квоты файлов |
| `BUNDLE_MAX_COMPRESSION_RATIO` | 100 | защита от zip bomb |
| `UPLOAD_TTL` / `PREVIEW_TTL` | 1h / 30m | сроки credential/preview |
| `DEPLOYMENT_RETENTION` / `DEPLOYMENT_CLEANUP_GRACE` | 10 / 0 | хранимые релизы и защита от GC |
| `MAX_CONCURRENT_UPLOADS` | 4 | одновременные загрузки |
| `DISK_FREE_RESERVE_BYTES` | 1 GiB | preflight свободного диска |
| `SITEDB_MAX_OPEN` | 16 | открытых БД сайтов в рабочем LRU-кеше. Фоновая сверка может открыть одно отдельное соединение для чтения |
| `SITEDB_QUOTA_BYTES` | 1 GiB | квота данных сайта (файл + WAL) |
| `MEDIA_QUOTA_BYTES` / `MEDIA_MAX_BYTES` | 1 GiB / 25 MiB | квота медиа на сайт / размер объекта |
| `DATA_QUERY_TIMEOUT` / `DATA_MAX_LIMIT` / `DATA_MAX_OFFSET` | 2s / 100 / 10000 | лимиты публичных запросов |
| `DYNAMIC_SITEMAP_MAX_URLS` | 10000 | предел URL в объединённом sitemap (до 50000) |
| `RENDER_WORKER_PATH` | — | путь к `render-worker`: рендер в управляемом дочернем процессе с жёстким kill по дедлайну; без значения рендер идёт в процессе |
| `RENDER_WORKERS` | 2 | одновременных процессов рендера |
| `MCP_ENABLED` | true | включить `/mcp` |
| `MCP_MAX_REQUEST_BYTES` / `MCP_MAX_RESPONSE_BYTES` | 1 MiB / 256 KiB | лимиты MCP-сообщений |
| `MCP_TOOL_TIMEOUT` / `MCP_PAGE_SIZE` | 30s / 50 | таймаут tool call / страница списков |
| `OAUTH_ISSUER` / `OAUTH_RESOURCE` | `http://localhost:8080` / `…/mcp` | issuer и audience OAuth |
| `ACCOUNT_REGISTRATION` | `invite` | политика регистрации: `open`, `invite`, `closed` |
| `FORMS_MAX_BODY` | `65536` | максимальный размер тела заявки, байт |
| `SMTP_ADDR` / `SMTP_FROM` | — | включают уведомления владельцу |
| `INTEGRATION_ALLOW_PRIVATE_CIDRS` | пусто | явный operator allowlist для Webhook egress (бандлом не задаётся) |
| `INTEGRATION_WORKERS` / `INTEGRATION_PER_SITE` / `INTEGRATION_PER_INTEGRATION` | `4` / `2` / `1` | общие лимиты для доставок и подтверждённых проб |
| `INTEGRATION_BATCH` / `INTEGRATION_POLL_INTERVAL` | `100` / `1s` | максимум захватов за проход и интервал сверки очереди |
| `INTEGRATION_MAX_ATTEMPTS` / `INTEGRATION_RETRY_BASE` / `INTEGRATION_RETRY_MAX` | `8` / `10s` / `10m` | размер серии и границы экспоненциальных повторов |
| `INTEGRATION_ATTEMPT_TIMEOUT` | `15s` | общий дедлайн доставки или пробы, включая все SMTP-адреса |
| `INTEGRATION_RETENTION_DELIVERED` / `INTEGRATION_RETENTION_FAILED` | `720h` / `2160h` | сроки хранения успешных и окончательно неуспешных записей |
| `BACKUP_KEY` | — | base64-ключ 32 байта для AES-GCM внешних копий |
| `BACKUP_EXTERNAL_DIR` | — | внешний target |
| `BACKUP_RETENTION` / `BACKUP_INTERVAL` | `7` / `24h` | сколько снимков хранить и как часто создавать |
| `SQLITE_SYNCHRONOUS` / `SQLITE_BUSY_TIMEOUT` | NORMAL / 5s | durability/конкуренция |
| `ALLOW_NON_LOOPBACK_BIND` | false | явное разрешение не-loopback bind |

Эквиваленты в `CONFIG_FILE` используют имена в нижнем регистре и суффикс `_ms` для длительностей. `HTTP_SHUTDOWN_TIMEOUT` задаёт период ожидания начатых доставок при остановке. Фактические лимиты публикует `get_development_contract`, а `get_capabilities` показывает доступность адаптеров и необходимость секрета для конкретного сайта.

За проход диспетчер проверяет до 32 сайтов и продолжает со следующего ID. Меньший `INTEGRATION_BATCH` уменьшает размер страницы. Файл секретов должен быть обычным файлом с доступом только для владельца. Истёкшая аренда после последней разрешённой попытки переводит доставку в `failed` с кодом `attempts_exhausted`.

На операторском `/metrics` метрики `mcp_hosting_integration_*` показывают состояния очереди, занятость пула, повторы, возраст старейшей ожидающей записи, время до следующей попытки и категории ошибок. `mcp_hosting_integration_queue_scrape_complete=0` отмечает частичную выборку. Метрики не содержат ID сайтов, адресов назначения, payload или секретов.

---

## Тесты и приёмка

```bash
scripts/ci.sh              # gofmt, vet, build, test, -race, govulncheck
scripts/smoke-bare-metal.sh # два бинарника: health, deploy, serving, restart, rollback
go test ./...              # unit + integration
```

Критерии приёмки (A001–A012) проверяются в `tests/a0NN_*`; контрактные тесты
сверяют OpenAPI с маршрутами, JSON Schema с DTO и manifest.

---

## Лицензирование

| Компонент | Лицензия |
|---|---|
| Ядро (runtime, API, CLI, storage, миграции, deploy/CI, тесты) | `AGPL-3.0-only` |
| Спецификации, `schemas/`, примеры | `Apache-2.0` |
| Клиентские SDK и примеры | `Apache-2.0` |

Разделение и лицензии зависимостей — [NOTICE](../NOTICE); решение — [ADR-0001](adr/0001-license.md).

---

## Известные ограничения

Полный публикуемый список — [отчёт о готовности 007](reports/007-release-readiness.md).

**MCP (004):** stateless (нет server→client notifications); legacy HTTP+SSE не
поддерживается; MCP не загружает файлы (upload URL через CLI); `delete_records`
ограничен 100 явными ID.

**Data (003):** нет публичной записи (`public_write` отклоняется); только
additive-миграции; нет JOIN/агрегаций/полнотекстового поиска; публичный Data API
не кэшируется; медиа не конвертируются.

**Hosting (002):** SPA fallback не реализован; preview-ссылка не отзывается досрочно;
один экземпляр Core на SQLite-базу; multi-node/HA не поддерживаются; лимиты
технические, не лицензионные.

**Commerce (011):** нет платежей, доставки, налогов, скидок, вариантов и складского
учёта; заказы и PII автоматически не удаляются; TTL применяется к корзинам, а не
к заказам. Автоматическая retention-политика заказов — будущий этап.
