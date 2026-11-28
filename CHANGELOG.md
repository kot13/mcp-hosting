# Changelog

## 0.1.8 — управление аккаунтами и приглашения в портале

`hosting-server` применяет миграции `0007` и `0008` при запуске. Перед
обновлением обоих бинарников сохраните проверенный снимок установки.
[Порядок обновления](docs/runbooks/upgrade.md).

### Добавлено

- Портал разделён на вкладки «Сайты», «Участники», «Токены», «MCP-клиенты» и
  «Аккаунты». Список и переключение аккаунтов доступны во вкладке «Аккаунты».
- Для создания аккаунта достаточно e-mail владельца. Зарегистрированный
  пользователь сразу получает роль `owner`. Для нового пользователя портал
  выдаёт приглашение с этой ролью. Создатель также остаётся владельцем.
- При добавлении нового участника портал запрашивает подтверждение и выдаёт
  одноразовую ссылку на регистрацию. Ссылка действует 24 часа. Её можно
  повторно скопировать во вкладке «Участники», пока приглашение ожидает принятия.
  Оператор также может выдать ссылку через `hosting invite create --email`.
- Владелец может заблокировать и разблокировать управление аккаунтом.
  Опубликованные сайты продолжают работать.

### Исправлено

- Портал и `hosting sites list` показывают статус сайта по наличию активного
  релиза. В портале для опубликованного сайта доступны адрес и ID релиза.
- Формы портала сохраняют заголовок `Origin` при запросах с того же origin.
  Политика `strict-origin` исключает код приглашения из `Referer`.

## 0.1.7 — только два бинарника, квоты формы, точные where-предикаты

Миграций нет.

### Изменено

- **Поддерживаемый запуск — только два бинарника** (`hosting-server` + `hosting`)
  и каталог данных (ADR-0030). Удалены `Dockerfile`, `.dockerignore`, каталог
  `deploy/` (Compose-профили и конфигурация TLS-прокси), `install.sh`,
  `scripts/smoke.sh`, `tests/smoke/` и одноимённый job в CI; release bundle
  содержит только бинарники и runbooks. Бывший контейнерный smoke заменён
  `scripts/smoke-bare-metal.sh`.
- **Runbooks переписаны под этот профиль.** `docs/runbooks/ubuntu-22.04-nginx.md`
  заменён на `docs/runbooks/publication.md` (публичный домен, `config.json`,
  systemd с `CAP_NET_BIND_SERVICE`, TLS внутри Core); `bare-metal.md` и
  `upgrade.md` больше не описывают миграцию с контейнеров.
- **Документация и входная точка** (README, quickstart, reference, AGENTS.md,
  NOTICE, COMPATIBILITY, SPECIFICATION, планировочные документы и отчёты,
  лендинг) описывают запуск двумя бинарниками и встроенный TLS. Тесты доставки
  проверяют, что контейнерные артефакты не возвращаются.
- **Квота Site DB применяется к формам.** Заявка резервирует место под запись,
  индексы, ключ идемпотентности и событие уведомления до записи, повторно
  проверяет `page_count` перед commit и при нехватке квоты возвращает `503`
  с причиной `site_storage_quota_exceeded` вместо частичной ошибки. При малой
  квоте снижается порог авто-checkpoint WAL.
- **Публичный Data API:** список и чтение одной записи идут одним путём, поэтому
  серверный `where` применяется ко всем публичным чтениям; фильтр по `id`
  поддерживается.
- **`where`-предикаты без потерь точности.** Значения хранятся как raw JSON и
  сравниваются по правилам типа поля; integer/decimal в научной нотации
  нормализуются точно, а не через `float64`.
- **Экспорт и бэкапы:** MCP `prepare_export` больше не принимает `output` —
  архив сохраняется в `DATA_DIR/exports`; путь архива выводится из вида записи
  и имени файла; retention сокращает только снимки установки; запись заявок
  идёт под write-lock сайта, а не только под блокировкой `database/sql`.

### Добавлено

- Рабочий пример «Запросить демо» (`platform://examples/forms`) и JSON Schema
  декларации форм (`platform://schema/forms/v1`), со ссылками из
  `get_development_contract`.
- **Инструкция по локальному запуску** в `README.md` (Go 1.26+, сборка двух
  бинарников, `init` → `bootstrap` → `hosting-server`, публикация сайта,
  локальные origins, MCP, сброс данных) и обновлённый раздел «Локальная
  разработка» в `docs/quickstart.md`.

### Исправлено

- **`unknown field "type"` в `backend/forms.json` указывает файл и путь ключа**
  (`backend/forms.json:forms[0].fields.name.type`). Тот же точный путь теперь
  сообщается для `backend/collections.json` и `manifest.json`; двойное имя
  файла в пути отчёта убрано.

### История

- `docs/adr/` (включая ADR-0030) и `specs/` сохраняют исходные описания
  контейнерного профиля; ADR-0030 переименован в `0030-certmagic-in-core.md`,
  так как отказ от внешнего TLS-прокси стал штатным состоянием.

## 0.1.6 — ошибки деклараций указывают точный путь ключа

Миграций нет; контракт бандла и API не меняются.

### Исправлено

- **`unknown field "type"` в `backend/forms.json` теперь указывает файл и путь
  ключа.** `"type": "string"` внутри поля формы — тип задаётся только в
  `backend/collections.json` — раньше давал `unknown field "type"` без пути:
  было непонятно, относится ошибка к полю, форме или действию `core.record.create`.
  Теперь отчёт валидатора говорит `backend/forms.json:forms[0].fields.name.type`;
  годный бандл по-прежнему проходит валидацию и принимает заявки.
- **Тот же путь во всех ошибках конфигурации.** Разбор `manifest.json`,
  `backend/collections.json` и `backend/forms.json` идёт через общий строгий
  декодер `internal/platform/jsonpath`: неизвестный ключ, неверный тип значения
  и синтаксическая ошибка сообщают точный ключ (`collections[0].fields.name.max_lenght`,
  `manifest.json ... at build_command`). Значения из архива в сообщения не
  попадают, коды ошибок не изменились.
- **Убрано двойное имя файла** в пути отчёта (`backend/forms.json: backend/forms.json`).

### Добавлено

- `platform://schema/forms/v1` — JSON Schema декларации форм (`schemas/forms/v1.schema.json`).
- `platform://examples/forms` — рабочий пример «Запросить демо» (коллекция, форма,
  страница, 404), он же раздел «Working example» темы `data-and-forms`; пример
  проверяется в тесте как валидный бандл.
- `get_development_contract` ссылается на схему, пример и `data-and-forms` в
  `resources`/`examples` и добавляет блок `forms` (декларация, endpoint, схема,
  тема, пример, формат путей, допустимые ключи поля и действий).
  `knowledge_revision` — `2026-11-28.1`, обновлён managed-блок в `AGENTS.md`.

## 0.1.5 — хост сайта отвечает всегда, даже без публикации

Миграций нет.

### Изменено

- **Сертификат для `<slug>.<base>` зависит от существования сайта, а не от
  публикации.** Раньше хост сайта без активного релиза не получал сертификат,
  и рукопожатие падало раньше ответа: адрес не отвечал вообще — ни страницей,
   ни 404. Теперь такой хост может отдать страницу 404. Неизвестный slug
  по-прежнему не получает сертификат и не вызывает ACME-запрос: отсутствие
  ответа на выдуманное имя — это единое поведение площадки, а не ошибка.

## 0.1.4 — исправление регрессии 0.1.3

Миграций нет.

### Исправлено

- **Вытесненный slug-хост перестал отвечать по HTTPS.** В 0.1.3 ему
  отказывали в сертификате, но `301` отдаётся только по TLS: рукопожатие
  падало раньше редиректа (`tlsv1 alert internal error`), и адрес не отвечал
  вообще. Теперь сертификат для такого хоста выпускается как раньше, а маршрут
  к сайту остаётся закрытым — второго экземпляра сайта не появляется. Правило
  закреплял тест, проверявший не тот gate; теперь он проверяет in-core TLS-гейт
  (`App.CertAllowed`).

## 0.1.3 — редирект вытесненного slug-хоста

Миграций нет: схема совпадает с 0.1.2. Обновление с 0.1.1 по-прежнему требует
pre-check из [upgrade runbook](docs/runbooks/upgrade.md) (миграция `0006`).

### Изменено

- **Вытесненный slug-хост отвечает `301`** на единственный публичный домен сайта
  с сохранением пути и query (ADR-0032). Раньше `talumi.demostage.ru` отдавал
  файл JSON-ошибки, что читалось посетителем как сломанная площадка и не
  передавало ссылочный вес новому адресу. Редиректятся только `GET`/`HEAD`:
  `301` на `POST` браузер повторил бы как `GET` без тела, поэтому прочие методы
  получают `404` с указанием нового адреса.

### Исправлено

- **Хост без сайта отдаёт страницу, а не JSON.** Запрос из браузера
  (`Accept: text/html`) к custom-хосту, за которым нет активного релиза, и к
  неизвестному хосту получает встроенную HTML-404 вместо конверта
  `{"error":...}`; API-клиенты получают JSON, как раньше.

## 0.1.2 — один домен на сайт

> **Перед обновлением** проверьте установку на несколько активных доменов у
> одного сайта — миграция `0006` создаёт уникальный индекс:
>
> ```sql
> SELECT site_id, COUNT(*) FROM domains WHERE status = 'active' GROUP BY site_id HAVING COUNT(*) > 1;
> ```
>
> Если строки нашлись, оставьте по одному `active` домену на сайт (остальные
> перевести в `failed`/удалить), иначе startup остановится на миграции. Запрос
> только для чтения; штатный путь — снять копию (`hosting backup create`).

### Исправлено

- **Домен застревал в `provisioning_tls`**: TLS-проба требовала HTTP 200 на `/`,
  а маршрут custom-домена включается только в статусе `active` — домен не мог
  перейти в `active` никогда, даже с действительным сертификатом Let's Encrypt.
  Проба теперь проверяет рукопожатие с SNI и сертификат (цепочка, имя, срок),
  HTTP-ответ не читается; доступность лендинга проверяется после активации
  (ADR-0032, уточнение ADR-0026).
- `last_error` домена теперь называет причину отказа вместо общего
  `certificate is not ready yet`: недоступный адрес, ошибка рукопожатия,
  сертификат не для этого имени, недоверенная цепочка, истёкший сертификат.
- `promote` больше не возвращает статус, который не сохранился: отказ
  compare-and-swap — ошибка, а не тихий no-op.
- **MCP `potential_url`**: строится из конфигурации (`site_base_domain`,
  `public_scheme`, `public_port`), а не из захардкоженного `localhost`; на
  custom-домене указывает на него.
- **Хост без сайта отдаёт страницу, а не JSON**: запрос из браузера
  (`Accept: text/html`) к custom-хосту, за которым нет активного релиза, получает
  HTML-404 вместо конверта `{"error":...}`; API-клиенты получают JSON как раньше.

### Изменено (breaking)

- **Один сайт — один публичный домен** (ADR-0032). Активация custom-домена
  вытесняет slug-хост `<slug>.<site-base-domain>`: он отвечает
  `301` → `<custom-domain>` с сохранением пути и query (для `POST`/прочих
  методов — `404` с новым адресом) и больше не получает сертификат; удаление
  домена возвращает сайт на slug-хост. Сайт, переехавший на `talumi.ru`,
  доступен только на `talumi.ru`; `talumi.demostage.ru` редиректит туда.
  Кому нужны две площадки — два сайта.
- Не более одного `active` custom-домена на сайт: второй остаётся
  `provisioning_tls` с `last_error`, называющим активный домен. Смена домена —
  удалить активный, затем повторно верифицировать резервный.
- `potential_url` сайта, `url` в `publish_deployment`/`rollback_deployment`,
  ссылки preview, sitemap, `robots.txt`, `rel=canonical` следуют единственному
  адресу сайта.
- `set_primary_domain` перестал переключать публичный адрес: он задаёт
  предпочтение в реестре, а адрес выводится из состояния доменов.

### Миграции

- `0006_single_site_domain.sql`: частичный уникальный индекс `domains_one_active`
  (один `active` домен на сайт) и таблица `site_domain_routes` — хост, на котором
  сайт обслуживается. Применяется автоматически при старте.

## 0.1.9 — dynamic pages (не выпущено, заблокировано)

> ⛔ **MERGE-HOLD.** Слияние `spec-010-dynamic-pages` в `main` заблокировано.
> Замечания трёх кругов ревью закрыты, включая совместимость обновления и
> откат бинарника (статические релизы сохраняют формат `FilesChecksum` v0.1.8).
> Открыт один блокер выпуска платформы — гонка изменений схемы при незавершённой
> публикации — и приёмка A010-10 (пул дочерних процессов для прерывания рендера).
> Capability `core.dynamic_pages` — `planned`; агенты получают
> `capability_unavailable` на bundle с `backend.routes`. Снимать hold только
> после повторного ревью.

### Добавлено

- **010 Dynamic pages**: декларативный collection-driven SSR. В `manifest.json` опционально объявляется `backend.routes`; приватный каталог `templates/` (`pages/*.html`, `partials/*.html`) содержит HTML-шаблоны. Платформа не исполняет пользовательский код: сервер рендерит HTML из шаблонов ограниченного профиля `go-html-v1` по декларативным запросам к коллекциям (ADR-0033).
  - Схема `schemas/routes/v1.schema.json` (+ resource `platform://schema/routes/v1`), строгий DTO, валидация путей/пересечений/циклов/`one`-уникальности.
  - Общий Public Query Resolver над существующим Data Engine: `one`/`many`, литералы и bindings `route.*`/`query.*`/`queries.<alias>.<field>` с DAG, пагинация без `COUNT`, keyset-итератор для sitemap. Публичная ACL/проекция/media-политика те же, что у `/_api`.
  - Рендерер: позитивный AST-allowlist, запрет `call`/`printf`/`html`/вложенных `range`/рекурсии/динамических шаблонов, пер-запросные хелперы (`money`/`number`/`date`/`mediaURL`/`assetURL`/`url`/`pageURL`), ограниченный контекст и выход.
  - Serving: динамические маршруты после static/clean-URL, GET/HEAD, `405`, `301` canonical, типизация query-параметров (`400`), `Cache-Control: no-store`, непротекающие ошибки; preview учитывает префикс.
  - `/sitemap.xml` объединяет static и dynamic записи, вычисляемые из живых данных; переполнение → `503`.
  - При publish/rollback динамические маршруты перепроверяются против действующей схемы и публичной политики (`dynamic_incompatible`).
  - Capability `core.dynamic_pages`; темы базы знаний `dynamic-pages`, `template-syntax`, `route-configuration`, `query-bindings`, `template-functions`, `pagination`, `dynamic-seo`.
  - Bundle без `backend.routes` не меняется. Home page: либо `public/index.html`, либо один маршрут `/` (не оба).


## 0.1.1 — production fixes

### Добавлено

- **009 База знаний агента**: единый версионируемый источник инструкций для coding agents — deep module `internal/platform/agentknowledge` (embedded-темы, `contract_version`/`knowledge_revision`/`knowledge_digest`, индекс тем, рендеринг `AGENTS.md`). `get_development_contract` расширен необязательными `profile`/`topics`/`response_mode`/`known_knowledge_digest`/`locale` (вызов с `{}` обратно совместим) и дополнительно возвращает `runtime` (фактические capabilities/limits/tools/origins), `topics` и `project_instructions` (managed block для локальной материализации `AGENTS.md`, алгоритм `managed-block-v1`). Сервер не получает file-write полномочий (ADR-0031).
- Новые versioned resources: `platform://knowledge/v1/index`, `platform://knowledge/v1/<topic>`, `platform://templates/agents-md/v1`, `platform://schema/development-contract/v1`; старые URI сохранены как aliases. Bootstrap `initialize` сокращён до ≤4 KiB.
- **008 Self-contained**: CertMagic встроен в Core — публичный TLS (80/443) терминируется внутри `hosting-server`, on-demand выпуск через in-process `DecisionFunc` → `domain.AskAllowed` (fail-closed), без внешнего TLS-прокси. Рекомендуемый запуск — копирование двух бинарников; см. `docs/runbooks/bare-metal.md` (ADR-0030).
- Новые конфигурационные ключи `TLS_ENABLE`, `TLS_LISTEN_ADDR`, `HTTP_LISTEN_ADDR`, `ACME_EMAIL`, `ACME_CA`, `ACME_STORAGE_DIR`; сертификаты хранятся в `DATA_DIR/certs` (единый бекап-каталог).

### Изменено (deprecated)

- Контейнерный профиль установки помечен deprecated и впоследствии удалён (0.1.6 → cleanup); сквозной smoke на двух бинарниках остаётся зелёным.
- `/internal/tls/ask`, `TLS_ASK_TOKEN`/`TLS_ASK_REQUIRE_PROXY`/`TLS_ASK_HOSTS` заменены in-core gate; env-переменные принимаются как no-op для совместимости `.env`.

### Исправлено

- **OAuth DCR (RFC 7591)**: `/oauth/register` принимает `grant_types`, `response_types`, `token_endpoint_auth_method`, `scope`, игнорирует неизвестные опциональные metadata-поля (отдельный декодер без `DisallowUnknownFields`, не ослабляющий strict-декодер management API), разрешает только публичные клиенты (`token_endpoint_auth_method=none`), сохраняет строгую проверку redirect URI и PKCE.
- **Sitemap**: сгенерированный `sitemap.xml` больше не начинается с комментария перед XML-декларацией (устраняет `XML or text declaration not at start of entity`); корректный `Content-Type: application/xml`.
- **Serving**: явный `/index.html` редиректит `301 → /`; релиз без рабочей `not_found`-страницы отдаёт встроенную HTML-404, а `not_found`, указывающий на `index.html`, игнорируется (не возвращает главную со статусом 404).
- **MCP discovery**: `/mcp` при 401 отдаёт `WWW-Authenticate` с `resource_metadata` (RFC 9728), чтобы клиенты обнаруживали OAuth/DCR без угадывания.
- **Документация для агента**: правило бандла «каждый сайт содержит `404.html` + `routing.not_found`»; порядок OAuth-подключения MCP-клиента задокументирован.

## 0.1.0 — self-hosted MVP

Первый публичный self-hosted релиз. Все этапы 001–007 реализованы.

### Добавлено

- **001 Foundation**: модульный монолит, SQLite, миграции, аккаунты/токены, аудит, jobs, CLI.
- **002 Hosting**: Website Bundle v1, безопасная распаковка, деплой, публикация, preview, медиа.
- **003 Data**: коллекции со схемой, публичный read-only Data API, CRUD через management.
- **004 MCP**: Streamable HTTP `/mcp`, типизированные tools, resources, development contract, OAuth 2.1 для MCP, Account Portal.
- **005 Forms**: `backend/forms.json`, публичный приём заявок, идемпотентность, durable outbox, опциональные SMTP-уведомления.
- **006 Operations**: custom domains и fail-closed on-demand TLS, бэкапы/экспорт/restore, SEO/sitemap/JSON-LD, first-party аналитика, usage/logs.
- **007 Release**: one-command installer, release bundle с checksums/SBOM, `status`/`doctor`, upgrade/rollback runbooks, security gates, нагрузочный отчёт, restore drill.

### Безопасность

- Multi-tenancy: каждая операция проверяет account ownership, роль и scopes; installation admin не обходит изоляцию.
- OAuth: PKCE S256, одноразовые коды и refresh, audience `mcp`, немедленный отзыв.
- Argon2id для паролей; токены и секреты хранятся только как хэши.
- AES-256-GCM для внешних бэкапов; ключ хранится отдельно.

### Исправления после повторного код-ревью

- Restore напрямую из внешнего архива и `BACKUP_KEY` на чистом сервере (`hosting backup restore --archive ... --key-file ...`), без исходной Platform DB.
- Retention защищает новейшую внешне подтверждённую копию даже при серии ошибок внешнего target.
- Snapshot релизов сериализован с publish/rollback/cleanup (общий lock lifecycle).
- Исправлены пути `sites/<id>/media|deployments` в snapshot и export.
- Restore отключает pending outbox-события, исключая повторную отправку старых уведомлений.
- Public installer: согласованы env-имена профиля и устранён конфликт tmpfs/named volumes для TLS-прокси; конфигурация профиля валидна.
- Startup recovery завершает schema transition для уже активного релиза после crash.
- Upgrade проверяет pre-upgrade snapshot (`backup verify`) и прерывается при неуспехе.
- Custom domain: проверка target DNS (при `PUBLIC_ADDRESSES`), полноценный TLS/HTTP probe с проверкой сертификата, hostname и заголовка инсталляции; TCP-only listener больше не даёт `active`.

### Известные ограничения

- Нет wildcard TLS и автоматического DNS; сертификаты выдаются на каждый домен.
- Внешний target бэкапов — локальный/смонтированный каталог; S3-адаптер не реализован.
- Restore — офлайн в пустой каталог; онлайн-замена production не реализована.
- Аналитика не считает уникальных пользователей; SPA-события не собираются.
- Платформа не является OS-level sandbox между сайтами.
