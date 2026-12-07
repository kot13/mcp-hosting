# 010 — Dynamic Websites: декларативный SSR, маршруты и HTML-шаблоны

Статус этапа: закрыт в 0.2.2 · Зависимости: 002, 003, 004, 006, 008, 009 · Результат: владелец создаёт динамический сайт на основе коллекций, изменения записей отражаются в серверном HTML и sitemap без публикации нового frontend-релиза. [Отчёт этапа](../../docs/reports/010-dynamic-pages-report.md) · [Результаты эталонной нагрузки](../../docs/reports/010-reference-ubuntu.json).

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), [002 Hosting](../002-hosting/spec.md), [003 Data](../003-data/spec.md), [004 MCP](../004-mcp/spec.md), [006 Operations](../006-operations/spec.md), [008 Self-contained](../008-self-contained/spec.md), [009 Agent knowledge](../009-agent-knowledge/spec.md). Контракты и текущие ограничения: [Reference](../../docs/reference.md), [Website Bundle v1](../../schemas/website-bundle/README.md), [manifest schema](../../schemas/website-bundle/manifest-v1.schema.json), [collections/v1](../../schemas/collections/v1.schema.json). При конфликте действует Конституция; положения ранних этапов об отсутствии SSR относятся к MVP и заменяются в части, явно описанной в 010. Изменения нормативных документов и новые ADR входят в DoD. Лицензия спецификации — Apache-2.0.

## 1. Цель и сценарии

- P1. Агент создаёт каталог: `/catalog/`, `/products/{slug}/`, `/categories/{slug}/`. Посетитель получает содержательный HTML, включая данные товара, без выполнения JavaScript. Платформа не знает предметных сущностей Product, Category или Article: все они — обычные коллекции.
- P1. Владелец через существующие management API/MCP/CLI добавляет товар, изменяет цену или снимает запись с публикации. Следующий запрос получает актуальные данные; новая карточка появляется, скрытая/удалённая возвращает 404, sitemap обновляется. Деплой не требуется.
- P1. Каталог поддерживает постраничную навигацию, фильтрацию по явно разрешённым полям и страницу категории с зависимым запросом. Произвольные JOIN не нужны.
- P1. Агент публикует новый дизайн и шаблоны, проверяет preview и откатывает релиз. Данные, медиа, актуальная схема и действующая политика доступа сохраняются; несовместимый rollback отклоняется.
- P1. Динамическая страница не раскрывает чужие или приватные данные ни через шаблон, ни через URL, фильтры, связанные записи, sitemap, сообщения об ошибках или preview.
- P2. Тем же механизмом создаются блог, новости, список вакансий, недвижимость, документация и динамическая главная страница `/`. Статические и динамические страницы могут сосуществовать в одном bundle.
- P2. Агент, имеющий только MCP URL и пользовательскую задачу, узнаёт поддержку SSR, формирует bundle, проходит validate → preview → publish, проверяет реальный URL. Для работы опубликованного сайта агент и MCP не требуются.

## 2. Архитектурное решение

- FR-243. Rendering as Configuration. Динамический маршрут связывает URL, именованные декларативные запросы к коллекциям и HTML-шаблон. Frontend остаётся кодом владельца, backend — конфигурацией; сервер не собирает и не запускает пользовательские приложения. SSR является опциональной capability `dynamic_pages`, а не обязательным форматом сайта.
- FR-244. Использовать стандартную библиотеку Go `html/template`; публичный профиль языка — `go-html-v1`. Не предоставлять одновременно Liquid, Jinja, Mustache или произвольный template runtime. Выбор обусловлен контекстным экранированием, доступным AST, отсутствием дополнительного движка/рантайма и простотой сопровождения. Зафиксировать ADR с альтернативами (Liquid/Go-реализация, Mustache, Jinja-подобные движки, compile-time templates). `html/template` не является sandbox для недоверенных авторов: требования §6–7 обязательны независимо от наличия autoescaping.
- FR-245. Компоненты: Dynamic Router, Route Validator/Planner, Public Query Resolver (над существующим Data Engine), Template Registry/Renderer, Dynamic Sitemap. Реализация — модульный монолит; новые обязательные сервисы, базы данных или зависимости не вводятся. Общие ограниченные worker-процессы из того же `hosting-server` binary допустимы только для изоляции ресурсов, если безопасность in-process исполнения не доказана. Не создавать процесс/контейнер на каждый сайт.

Поток запроса:

```text
HTTP GET/HEAD
  → verified site/host + immutable release snapshot
  → reserved/system routes OR static serving OR dynamic route
  → typed route/query parameters
  → bounded read transaction + current public access policy
  → ordered collection queries + public projection + media resolution
  → plain presentation context
  → validated html/template (go-html-v1)
  → bounded complete HTML buffer
  → HTTP status + HTML + existing site security headers
```

Query Resolver не зависит от HTTP/MCP. Шаблонизатор не обращается к Data Engine, сети или файловой системе. Данные читаются при запросе, а не при публикации. Кешируются только проверенные шаблоны и планы маршрутов; HTML-кеш, ISR и фоновая генерация не входят в этот этап.

## 3. Website Bundle v1 extension

- FR-246. Расширить существующий `manifest-v1.schema.json` optional-полем `backend.routes` (relative path), добавить `schemas/routes/v1.schema.json`. При наличии routes разрешить приватный каталог `templates/` вне `public_dir` и `backend/`; его HTML-файлы являются декларативными шаблонами релиза, не публичными файлами. В отсутствие routes существующий формат, validation и serving contract не меняются. Не вводить bundle v2 только ради этого additive extension. Старый сервер MUST отклонять неизвестное поле по strict schema, а не публиковать статический сайт с потерей маршрутов.

```text
website.zip
  manifest.json
  public/
    index.html                  # статическая главная (optional, если / динамический)
    404.html
    about/index.html
    assets/style.css
    assets/app.js
  backend/
    collections.json
    forms.json                  # optional, существующий контракт
    routes.json
  templates/
    pages/catalog.html
    pages/product.html
    pages/category.html
    partials/header.html
    partials/footer.html
    partials/product-card.html
```

Пример `manifest.json` (синтетический):

```json
{
  "schema_version": 1,
  "name": "Example Store",
  "public_dir": "public",
  "routing": {"clean_urls": true, "not_found": "404.html"},
  "site": {"language": "ru", "title": "Example Store"},
  "features": {"analytics": true, "seo": true, "sitemap": true},
  "backend": {
    "collections": "backend/collections.json",
    "routes": "backend/routes.json"
  }
}
```

- FR-247. Сохранить все проверки архива из 002: canonical paths, ZIP limits, MIME/extension policy, запрет ссылок, исполняемых файлов и nested archives. Дополнительная allowlist — только UTF-8 `.html` в `templates/pages/` и `templates/partials/`; запрет NUL, traversal, абсолютных и дублирующихся путей. Шаблоны доступны только из immutable release registry. Ни `templates/`, ни `backend/`, ни manifest не выдаются по HTTP, включая preview и encoded paths. Оригинальный bundle, шаблоны и routes включаются в checksum manifest, retention, backup и export.
- FR-248. Главная страница обязательна: либо `public_dir/index.html`, либо один явно объявленный маршрут `/`. Если оба присутствуют, validation error; если ни одного — validation error. Это единственное ослабление требования к `index.html` в 002. Публикация статического bundle без routes после динамического отключает прежние маршруты целиком, но не удаляет коллекции и данные.

## 4. Dynamic Routes v1

### 4.1. Декларация маршрутов

- FR-249. `routes.json` — strict JSON object с `schema_version: 1`, `template_engine: "go-html-v1"`, массивом `routes`. У маршрута обязательны `name`, `path`, `template`; `queries` (object по alias, default `{}`), `query_parameters` (object, default `{}`) и `sitemap` (default `false`) optional. Неизвестные поля, версии, aliases, expressions и capability — ошибка validation. `name` и alias: `[a-z][a-z0-9_]{0,63}`; имена уникальны в своём scope. Alias не может совпадать с зарезервированными `site`, `page`, `route`, `query`. `template` — путь относительно `templates/`, только `pages/*.html` (вложенные подкаталоги допустимы при canonical path validation).

Пример `backend/routes.json`:

```json
{
  "schema_version": 1,
  "template_engine": "go-html-v1",
  "routes": [
    {
      "name": "catalog",
      "path": "/catalog/",
      "template": "pages/catalog.html",
      "query_parameters": {
        "page": {"type": "integer", "min": 1, "default": 1}
      },
      "queries": {
        "products": {
          "collection": "products",
          "mode": "many",
          "fields": ["id", "slug", "title", "price_minor", "image", "available"],
          "sort": "title",
          "pagination": {"type": "page", "page_size": 24, "parameter": "page"}
        },
        "categories": {
          "collection": "categories",
          "mode": "many",
          "fields": ["id", "slug", "title"],
          "sort": "title",
          "limit": 100
        }
      },
      "sitemap": true
    },
    {
      "name": "product",
      "path": "/products/{slug}/",
      "template": "pages/product.html",
      "queries": {
        "product": {
          "collection": "products",
          "mode": "one",
          "fields": ["id", "slug", "title", "description", "price_minor", "image", "available"],
          "filter": {"slug": {"from": "route.slug"}},
          "required": true
        }
      },
      "sitemap": {"query": "product", "params": {"slug": "slug"}}
    },
    {
      "name": "category",
      "path": "/categories/{slug}/",
      "template": "pages/category.html",
      "query_parameters": {
        "page": {"type": "integer", "min": 1, "default": 1}
      },
      "queries": {
        "category": {
          "collection": "categories",
          "mode": "one",
          "fields": ["id", "slug", "title"],
          "filter": {"slug": {"from": "route.slug"}},
          "required": true
        },
        "products": {
          "collection": "products",
          "mode": "many",
          "fields": ["id", "slug", "title", "price_minor", "image", "available"],
          "filter": {"category_id": {"from": "queries.category.id"}},
          "sort": "title",
          "pagination": {"type": "page", "page_size": 24, "parameter": "page"}
        }
      },
      "sitemap": {"query": "category", "params": {"slug": "slug"}}
    }
  ]
}
```

### 4.2. Matching и URL contract

- FR-250. Path — абсолютный canonical site path `/` либо `/segment/{param}/.../` с завершающим `/`; при `clean_urls=false` динамические маршруты всё равно используют этот явно заданный canonical format. Параметр занимает целый сегмент; literal и parameter names валидируются. В v1 literal segments и значения route params ограничены ASCII unreserved slug-форматом `[A-Za-z0-9_-]{1,128}`; dots, encoded separators, empty segments, wildcard, optional segments, regex и catch-all не поддерживаются. Один параметр не повторяется в path. Сопоставлять нормализованный и ровно один раз декодированный путь; reject malformed percent encoding, `.`/`..`, backslash, NUL, encoded separators и неоднозначную нормализацию. Не допускать двойное декодирование. Максимум 8 segments и 4 params на route; общий path limit задаётся existing HTTP limits и dynamic limits.
- FR-251. Приоритет: системный router (включая `/_api`, `/_forms`, `/_media`, `/_analytics`, `/_platform`, SEO endpoints `/sitemap.xml`, `/robots.txt` и прочие зарезервированные paths) → точный статический/clean URL → dynamic routes → существующий 404. SPA fallback, если будет реализован, не должен перехватывать dynamic routes или ошибки SSR. При validation запрещать любые известные пересечения двух dynamic patterns (включая literal vs parameter) и dynamic patterns со статическими canonical URLs/aliases, включая root и зарезервированные пути. Проверять пересечения по сегментам; не вводить неявный порядок из JSON. Для clean URL redirect использовать существующий механизм; для соответствующего dynamic path без завершающего `/` — 301 на canonical path с сохранением query string. Нельзя редиректить на непроверенный Host или внешний URL. Если отсутствует запись после matching, не пробовать другой маршрут или static fallback.
- FR-252. Dynamic HTML обслуживает только GET/HEAD. HEAD имеет те же status/headers, что GET, без тела; другие methods на совпавшем path — 405 с `Allow: GET, HEAD`. Параметры из URL типизируются до query execution. Path parameters, не соответствующие slug-формату, не считаются совпавшим маршрутом (404; некорректное кодирование — 400). `query_parameters` разрешает `string`, `integer`, `boolean` с `default` (optional), `min`/`max` для integer, `max_length` для string; без regex/массива. Boolean: `true`/`false`, integer: десятичный signed integer в пределах int64, без overflow. Незаявленные query keys игнорируются (например UTM), не попадают в контекст; повторяющийся объявленный key, невалидное/слишком длинное значение — 400. Отсутствующий key без default считается missing. Ограничить raw query size и число параметров до parsing.

## 5. Public Query Resolver и минимальные изменения Data Engine

### 5.1. Переиспользование существующего контракта

- FR-253. Не вводить отдельный Data Engine v2 и не менять `collections/v1`, SQLite per site, management CRUD, batch upsert, relation fields, индексы, миграции или публичный API envelope. Извлечь/расширить общий read service так, чтобы public HTTP API, Dynamic Query Resolver и sitemap использовали единый валидатор schema/types, query planner, parameterized SQL, access predicate, projection и public media policy. Не выполнять loopback HTTP к `/_api`; нельзя вызывать privileged management CRUD от имени посетителя.
- FR-254. Внутренний read service получает доверенный site context, snapshot текущей schema revision и public policy, query deadline/budget; никогда не получает site ID, SQL identifiers, table name или права из URL/шаблона. Все queries страницы выполняются последовательно в согласованной read transaction Site DB (закрывается до HTML rendering; долгие запросы отменяются). Объекты в контексте — только сериализуемые публичные примитивы/массивы/map. Применять текущие `public_read.where` до фильтрации, сортировки, limits и pagination; использовать те же правила для связанных записей. Выбранные поля должны быть subset `public_read.fields`, filter keys — одновременно публичными и `filterable`, sort — публичным и `sortable`; системный stable ID tie-breaker не раскрывает непубличные ID. Права действуют по фактической текущей policy, а не по копии из старого релиза. Запрос, начатый после commit отзыва прав, MUST NOT получать отозванные данные; in-flight запрос использует согласованный snapshot, не сохраняемый в HTML cache.

### 5.2. Query definition

| Поле | Контракт v1 |
| --- | --- |
| `collection` | Имя существующей коллекции этого сайта. |
| `mode` | `one` или `many`. |
| `fields` | Обязательная непустая projection, без `*`, только разрешённые поля. |
| `filter` | Optional object: field → literal scalar либо `{"from":"..."}`. Только equality + AND. |
| `required` | Только для `one`, default `true`; false допускает отсутствующую запись как null. |
| `sort` | Только для `many`; одно поле в формате существующего Data API, с устойчивым ID tie-breaker; default ID. |
| `limit` | Только для `many` без pagination; default 20, max 100 (не выше `DATA_MAX_LIMIT`). |
| `pagination` | Только для `many`, взаимоисключающее с `limit`; `type: "page"`, `page_size`, `parameter`. |

- FR-255. `mode: one` требует equality condition по уникальному полю (в том числе ID, если разрешён политикой). Дополнительные equality filters допустимы. Никаких произвольных «первых записей»; query planner ограничивает чтение, а нарушение uniqueness считается integrity error, не возвращает случайную запись. При отсутствии обязательного результата — общий 404. Для optional `one` результат `null` и явная обработка в шаблоне. `many` возвращает пустой массив с pagination metadata, а не null. Публичные фильтры не ослабляются для lookup по slug/ID.
- FR-256. Binding `{"from":"route.slug"}`, `{"from":"query.page"}`, `{"from":"queries.category.id"}` ссылается на объявленный route/query param или поле ранее разрешённого `one` query, присутствующее в его projection. Типы сверяются при validation, coercion — через существующий Data Engine. Никаких JSONPath, выражений, interpolation, произвольного доступа к nested JSON, массивам или `many` results. Queries образуют DAG; определять порядок topological sort с детерминированным tie-breaker по alias; отсутствующая ссылка, цикл, incompatible types, зависимость от `many` — reject. Все используемые параметры должны быть объявлены. Filter из optional query parameter без default при missing пропускается только если у binding явно `"optional": true`; `optional` допустим только для `query.*` и никогда для unique lookup в `one`. Иные missing/null bindings MUST NOT расширять выборку: если dependency отсутствует, зависимый `many` возвращает пустой массив, required `one` — 404, optional `one` — null; если отсутствует обязательный query param — 400. Не подменять отсутствующее значение пустой строкой или удалять обязательный filter.
- FR-257. Pagination использует существующие limit/offset/stable sort. `page` начинается с 1; `offset = (page-1)*page_size` с checked arithmetic; проверка `DATA_MAX_OFFSET`, `DATA_MAX_LIMIT`, route limits до SQL. `has_next` вычисляется через ограниченный lookahead (+1 internally, не выдавать extra row); для paginated query он true только если следующая страница укладывается в effective offset/page limits. Без COUNT(*) и без total_pages. Возврат `{items, pagination:{page,page_size,has_next,has_previous}}`; для `many` без pagination — `{items,pagination:{page:1,page_size:limit,has_next,has_previous:false}}` (has_next сообщает о truncation, не создаёт доступный URL). Первый пустой список — 200; пустая страница `page>1` — 404; отрицательная/нулевая/превышающая предел page — 400. `has_previous = page>1` только для существующей страницы. Документировать, что offset pagination может сдвигаться при конкурентных изменениях между запросами, стабильна внутри одного snapshot.
- FR-258. Добавить внутренний ограниченный iterator для sitemap (stable ID/keyset, чанки, общий deadline и limit, проверка public policy) без увеличения публичных limit/offset и без произвольного SQL API. Общий budget учитывает queries, rows, bytes, media lookups и промежуточные результаты. Не материализовать всю коллекцию для page render. Проверять необходимое наличие индексов для unique lookup и предупреждать о неиндексированных filter/sort на крупных коллекциях; использовать существующие schema/index operations, не создавать автоматически произвольные новые индексы.

### 5.3. Пример схемы данных

`backend/collections.json` использует текущий формат 003; ниже показаны существенные поля, включая публичные projection/filter/sort, необходимые для примера §4. Relation `category_id` создаётся по существующему контракту `collections/v1` с target `categories`; не вводить новый relation syntax в 010. Системный `id` включается в allowlist только если используется как публичная ссылка.

| Коллекция | Поля (кроме системных) | Public read fields | Public predicate | Filterable / sortable |
| --- | --- | --- | --- | --- |
| `categories` | `title` string required; `slug` string required unique; `published` boolean default false | id, slug, title | published=true | slug / title |
| `products` | `title` string required; `slug` string required unique; `description` text default empty string; `price_minor` integer required min 0; `image` file optional; `available` boolean default false; `category_id` relation indexed; `published` boolean default false | id, slug, title, description, price_minor, image, available, category_id | published=true | slug, category_id / title, price_minor |

Все optional значения имеют явную семантику null/default из 003. `public_write: false`. Для сайта, в котором публикация товара зависит от статуса категории, это должно быть выражено в текущих публичных predicates/данных; relation сам по себе не наследует ACL целевой коллекции. 010 не реализует автоматическое каскадное скрытие или ACL по JOIN.

## 6. Template Engine: go-html-v1

### 6.1. Context и компоненты

- FR-259. Каждый page template исполняется с plain context (map), зарезервированные top-level keys:

| Key | Значение |
| --- | --- |
| `.site` | `title`, `language`, `base_url` — из проверенных настроек сайта, без management identifiers/credentials. |
| `.page` | `route_name`, `canonical_url`, `path`, `preview` (bool); canonical origin из verified site config, не произвольного Host/X-Forwarded-Host. |
| `.route` | Валидированные именованные path params. |
| `.query` | Только declared query params с default; missing optional — null. |
| `.<alias>` (`one`) | Публичная запись с declared projection либо null. |
| `.<alias>.items` (`many`) | Массив публичных записей. |
| `.<alias>.pagination` (`many`) | Metadata по FR-257. |

Без `http.Request`, Go structs с методами, function values, DB handles, auth/session/cookies, environment, filesystem paths, internal errors и secrets. JSON поля — только bounded plain data; нельзя выполнять `range` по произвольному nested JSON. Значения record никогда не передаются в `Parse` или функцию eval. Любое отсутствие поля вне явно optional/missing значения — controlled render error (`missingkey=error`); документировать null semantics. Field/alias names, недопустимые для dot syntax, читаются только через ограниченный `index` (literal key, проверенный projection).
- FR-260. Registry релиза строится из объявленных pages и `partials/` после safe archive validation. Root page имеет имя canonical path `pages/...html`; partial file содержит только top-level `{{ define "name" }}...{{ end }}` и whitespace/comments. Имена definition глобально уникальны внутри релиза, не совпадают с page names; запрещать duplicate/override и недостижимый опасный код даже в неиспользуемых templates. Вызов partial — `{{ template "name" . }}` либо с явно переданным record; имя literal, никакой dynamic include. Парсинг и validation всего registry на этапе validate; каждый page entry проходит контекстную проверку `html/template` (escape analysis, включая execution на bounded synthetic context для paths, если требуется); ошибки не откладываются до первого реального запроса. Parsed/validated registry immutable после активации; никаких mutable FuncMap closures с request/site state в общем кеше. Если используются per-request helpers через FuncMap, хранить неисполненный parse prototype: Clone до первого Execute на prototype, установить функции только на request-local clone до его Execute; validation/escape analysis выполнять на отдельной копии. Не пытаться Clone уже исполненного `html/template`. Затраты на clone и escape analysis входят в budget; кешировать execution-ready templates только если helpers не требуют mutable request-specific state.

Пример `templates/pages/product.html`:

```html
<!doctype html>
<html lang="{{ .site.language }}">
<head>
  <meta charset="utf-8">
  <title>{{ .product.title }} — {{ .site.title }}</title>
  <meta name="description" content="{{ .product.description }}">
  <meta property="og:title" content="{{ .product.title }}">
  <link rel="canonical" href="{{ .page.canonical_url }}">
  <link rel="stylesheet" href="{{ assetURL "/assets/style.css" }}">
</head>
<body>
  {{ template "header" . }}
  <main>
    <h1>{{ .product.title }}</h1>
    {{ if .product.image }}
      {{ with mediaURL .product.image }}
        <img src="{{ . }}" alt="{{ $.product.title }}">
      {{ end }}
    {{ end }}
    <p>{{ .product.description }}</p>
    <strong>{{ money .product.price_minor "RUB" }}</strong>
    {{ if .product.available }}
      <button data-product-id="{{ .product.id }}">В корзину</button>
    {{ else }}
      <p>Нет в наличии</p>
    {{ end }}
  </main>
  {{ template "footer" . }}
</body>
</html>
```

Кнопка — пример frontend markup; корзина/заказ не реализуются в 010.

Пример `templates/partials/product-card.html`:

```html
{{ define "product-card" }}
<article class="product-card">
  <a href="{{ url "product" "slug" .slug }}">
    {{ if .image }}
      {{ $title := .title }}
      {{ with mediaURL .image }}<img src="{{ . }}" alt="{{ $title }}">{{ end }}
    {{ end }}
    <h2>{{ .title }}</h2>
    <span>{{ money .price_minor "RUB" }}</span>
  </a>
</article>
{{ end }}
```

Фрагмент `templates/pages/catalog.html` (в составе полного HTML document):

```html
<nav aria-label="Категории">
  {{ range .categories.items }}
    <a href="{{ url "category" "slug" .slug }}">{{ .title }}</a>
  {{ end }}
</nav>
<div class="catalog">
  {{ range .products.items }}
    {{ template "product-card" . }}
  {{ else }}
    <p>Товары не найдены</p>
  {{ end }}
</div>
<nav aria-label="Страницы каталога">
  {{ if .products.pagination.has_previous }}
    <a href="{{ pageURL .products.pagination.page -1 }}">Назад</a>
  {{ end }}
  {{ if .products.pagination.has_next }}
    <a href="{{ pageURL .products.pagination.page 1 }}">Далее</a>
  {{ end }}
</nav>
```

### 6.2. Allowlist языка и функций

- FR-261. Разрешены literal HTML, comments, actions с ограниченными pipelines, dot/variables, `if/else`, `with/else`, `range/else`, variable declaration (`:=`), `define` и literal `template`. Разрешить `range` только по `.alias.items` query mode `many`, без вложенных range даже транзитивно через partial. Допускается итерация по нескольким независимым спискам последовательно. AST validator MUST использовать positive allowlist node types, operators и identifiers; unknown/new AST constructs после обновления Go — reject до явного решения. Запретить `call`, методы, dynamic invocation, assignment (`=`), произвольные range generators, integer range, recursion/cyclic calls, `block`/override, dynamic template names, `break`/`continue` в v1. Ограничить pipeline length, AST size, depth, invocation graph и вычисляемую верхнюю границу работы. Не полагаться только на denylist строк.
- FR-262. Минимальные builtins: `and`, `or`, `not`, `eq`, `ne`, `lt`, `le`, `gt`, `ge`, `len`, `index` (только literal разрешённый key; без dynamic indexing). Не разрешать `printf`/`print`/`println` (произвольные format widths и большие allocation), `html`, `js`, `urlquery`, escape-bypass helpers, Sprig целиком. Builtins, добавленные в будущих версиях Go, не становятся автоматически публичными. Контекстные внутренние escaping-функции `html/template` не являются доступными идентификаторами языка.

| Функция | Контракт |
| --- | --- |
| `money minor currency` | integer minor units, ISO 4217 currency из поддерживаемого набора; точное форматирование без float, по `.site.language`/фиксированному fallback; неизвестная валюта — ошибка. |
| `number value` | integer/каноническая decimal string; без float rounding, фиксированные правила locale. |
| `date value format` | RFC3339 UTC из Data Engine; allowlist форматов (`date`, `datetime`, `iso`), без произвольных timezone/lookups. |
| `upper value`, `lower value` | Unicode case conversion с ограничением результата. |
| `truncate value n` | Обрезка по Unicode code points; n — bounded integer (не более 4096). |
| `default fallback value` | Fallback для null или пустой строки, не заменяет false и 0. |
| `mediaURL id` | Обычная string с проверенным same-site публичным media path либо `""`; только предвычисленная map, без DB/HTTP из функции. |
| `assetURL path` | Обычная string, canonical root-relative path к разрешённому static asset активного/preview release; в preview префикс текущего preview; traversal/external URL — reject. |
| `url route_name key value ...` | Обычная string, path именованного маршрута из registry этого релиза; exact key set, валидация slug, URL encoding; для preview — соответствующий preview prefix. |
| `pageURL current delta` | Обычная string; delta только -1/+1; изменяет объявленный pagination parameter текущего маршрута, сохраняет прочие валидированные declared query params, опускает page=1; external URL и overflow невозможны. Для нескольких пагинируемых queries использовать общий page parameter (см. FR-263). |

Функции не принимают `template.HTML`/`template.JS`/`template.URL` или иной trusted type от пользователя, не возвращают их, не выполняют сеть, I/O, random/time-now, SQL, сторонний код или тяжёлые вычисления. Ограничения аргументов и результатов проверяются до allocation. `money`, `number`, `date` имеют golden tests для поддерживаемых форматов. `mediaURL`, `assetURL`, `url`, `pageURL` получают только bounded request-specific presentation data; реализация MUST NOT менять FuncMap закешированного шаблона. Допустимы явная передача immutable helper context либо безопасная отдельная execution instance, сохраняя показанный публичный синтаксис. Не кешировать request closures, data или preview credentials.
- FR-263. В v1 один pagination parameter на маршрут (несколько `many` могут использовать один и тот же параметр; для независимой пагинации требуются отдельные маршруты). Все paginated queries используют общий declared integer parameter с min=1/default=1; `pageURL` валидирует результирующий offset по их ограничениям. Для canonical URL оставлять только параметры, реально влияющие на выборки, в фиксированном порядке, опуская default; UTM/неизвестные параметры не включать. Навигация в preview не должна неявно перескакивать на production release; ссылки на static paths и динамические routes должны формироваться через preview-aware helpers или документированные безопасные relative URLs.

### 6.3. Экранирование и медиа

- FR-264. Использовать `html/template` context-aware escaping, не `text/template`; проверять HTML text/attribute/URL/JS/CSS contexts, malformed context, dangerous URL schemes и `</script>` payloads. Не отключать escaping и не оборачивать record value в trusted types. В v1 нет raw rich HTML из коллекций: `text`/description рендерятся текстом, даже если содержат разметку. Для JSON-LD агент задаёт структуру Schema.org статическими JSON keys/literals и подставляет разрешённые значения в JSON value positions, например `<script type="application/ld+json">{"@context":"https://schema.org","@type":"Product","name":{{ .product.title }}}</script>`. Использовать context-aware сериализацию Go; не вставлять заранее сериализованную строку как raw JS/HTML, не подставлять значения в имена keys. JSON parse/XSS тесты обязательны. Не добавлять `safeHTML`, raw include или универсальный escape hatch. Не объявлять поддержку JSON-LD до прохождения тестов.
- FR-265. Для `file` fields переиспользовать существующую media visibility policy: до render определить публичные media ID этого сайта пакетно в рамках read budget; private/missing/foreign media не раскрывают URL или metadata и `mediaURL` возвращает пустую строку. В projection приватная media reference не должна раскрывать private ID сверх существующего Public Data API. Preview не расширяет public media policy. Template author уже может публиковать произвольный браузерный HTML/JS на собственном site origin; задача SSR security — не дать данным стать исполняемым кодом и не дать автору получить привилегии Core/чужого tenant. Не обещать защиту посетителей от намеренно вредоносного кода самого владельца.

## 7. Resource bounds, кеши и безопасность runtime

- FR-266. Стартовые операторские defaults; effective limits публикуются в capabilities/development contract. Использовать общий config precedence и validate при старте. Лимиты технические, не лицензионные; значения ниже — проектные defaults, уточняемые по результатам тестов, а не измеренные характеристики.

| Ограничение | Default |
| --- | ---: |
| `DYNAMIC_MAX_ROUTES` | 100 на релиз |
| `DYNAMIC_MAX_TEMPLATES` | 200 на релиз |
| `DYNAMIC_MAX_TEMPLATE_BYTES` | 256 KiB на файл |
| `DYNAMIC_MAX_TEMPLATE_TOTAL_BYTES` | 4 MiB на релиз |
| `DYNAMIC_MAX_QUERIES` | 5 на страницу |
| `DYNAMIC_MAX_ROWS` | 500 суммарно, не более DATA_MAX_LIMIT (default 100) на query |
| `DYNAMIC_MAX_CONTEXT_BYTES` | 2 MiB |
| `DYNAMIC_MAX_HTML_BYTES` | 2 MiB |
| `DYNAMIC_MAX_AST_NODES` | 20 000 на registry |
| `DYNAMIC_MAX_AST_DEPTH` | 32 |
| `DYNAMIC_MAX_TEMPLATE_DEPTH` | 8 вызовов |
| `DYNAMIC_MAX_RENDER_STEPS` | 100 000 оценённых операций на page |
| `DYNAMIC_MAX_QUERY_BYTES` | 8 KiB raw URL query |
| `DYNAMIC_MAX_QUERY_PARAMS` | 32 |
| `DYNAMIC_REQUEST_TIMEOUT` | 2s (включает запросы + render) |
| `DYNAMIC_MAX_CONCURRENT_PER_SITE` | 4 |
| `DYNAMIC_MAX_CONCURRENT_GLOBAL` | 32 |
| `DYNAMIC_TEMPLATE_CACHE_MAX_ENTRIES` | 64 release registries |
| `DYNAMIC_TEMPLATE_CACHE_MAX_BYTES` | 128 MiB (учёт оценочного heap/AST веса) |
| `DYNAMIC_SITEMAP_MAX_URLS` | 10 000 суммарно со статическими, max 50 000 |
| `DYNAMIC_SITEMAP_MAX_BYTES` | 10 MiB uncompressed, max 50 MiB |

Размер output считается до передачи клиенту; limit учитывает escape expansion. Размер context измеряется до передачи в renderer с ограниченным чтением/декодированием; нельзя сначала аллоцировать произвольный результат, а потом проверить длину. Общий query budget учитывает lookahead, media lookup и snapshot. Существующие более строгие лимиты Data/HTTP/ZIP имеют приоритет. Ограничить parsing/validation concurrency и объём temporary memory, включая множество параллельных validate. Кеш/worker memory учитываются в общей эксплуатационной квоте.
- FR-267. `html/template.Execute` не поддерживает прерывание по `context.Context`; timeout HTTP и goroutine с select не являются защитой от бесконечного/слишком дорогого render. До публикации MUST построить acyclic call graph и консервативный upper bound work по AST (включая повторные вызовы partial, branch, max rows, pipelines, объём строк/escape expansion); отклонять превышение. Считать budget при выполнении query/подготовке context и на bounded output writer; writer проверяет deadline. Ограничить входные значения и стоимость каждой функции до allocation, не разрешать nested ranges, recursion и обход validation. Fuzz и adversarial load tests обязаны подтвердить ограниченность CPU/RSS и отсутствие goroutine leaks. Если in-process реализация не может гарантировать прерывание в пределах заданного wall-time и безопасной памяти, использовать общий supervised renderer worker pool из того же бинарника с bounded IPC, hard timeout/kill и OS resource limits, без сети, DB и доступных секретов. Не выпускать capability, если ни один вариант не проходит isolation tests. Не считать лимиты или `html/template` сами по себе sandbox.
- FR-268. Компилированный registry кешируется по `(site_id, release_id, template_engine_version, content_digest)`; route plans — дополнительно по effective schema/access revision, либо повторно проверяются перед query. LRU/weighted bounded cache с singleflight на cold load, reference counting для in-flight release snapshot, без неограниченного числа locks/entries. Не держать постоянно все Site DB handles (переиспользовать 003). Не кешировать записи, context, preview token или готовый HTML. После publish/rollback новые запросы видят новый release registry; старый может обслужить уже начатый запрос, GC не удаляет pinned files. Restart восстанавливает registry из проверенного immutable release, не из изменяемой staging директории.
- FR-269. Ограничивать параллелизм глобально и per site до query/parse/render; bounded admission queue или немедленный отказ при исчерпании, без неограниченных goroutines/DB waits. Переполнение per-site rate/concurrency — 429 (Retry-After по существующему механизму), global overload/deadline/temporary DB failure — 503. Нарушение render contract/целостности активного релиза — 500; не возвращать частичный 200 HTML. При закрытом public access — общий непротекающий 404. Ошибки для посетителя не содержат collection/field names, SQL, template source, record values, stack traces; management validation отчёт имеет структурированные codes, path/line/column (если доступны), severity, ограниченное сообщение, request_id. Не раскрывать приватные значения и не выдавать содержимое шаблонов как agent instructions.

## 8. Deployment, Preview, Publish, Rollback

- FR-270. Расширить существующий `validate_deployment`: strict schema + manifest/paths + route conflicts + query typing/ACL + dependency DAG + template AST/escape analysis + resource budget + sitemap bindings. Проверять против effective schema, включая совместимые additive changes, которые bundle предлагает применить, без изменения production DB/policy в validate. Не разрешать bundle неявно расширить public access: соответствующая 003 операция выполняется отдельно, с существующими правами/confirmation. Validation errors должны указывать место и код исправления, например `invalid_dynamic_route`, `route_conflict`, `invalid_query_binding`, `query_not_public`, `invalid_template`, `template_budget_exceeded`, `invalid_sitemap_binding`; оформить как существующий validation report под `validation_failed`, не вводить новый error envelope. Capability unavailable — существующий код `capability_unavailable`.
- FR-271. Preview выбирает registry конкретного ready deployment по действующему scoped signed preview/auth mechanism, а не active release. Читает только текущие публичные данные/политику; не выполняет schema changes. Если новый bundle требует ещё не применённого additive schema, preview соответствующего dynamic route возвращает непротекающую ошибку/503, а management report содержит `preview_schema_not_applied` с инструкцией применить совместимое изменение через существующий schema plan/apply. Не подменять missing fields фиктивными данными и не читать privileged records. Должны работать pages, static assets и navigation того же preview release. Preview всегда `Cache-Control: no-store`, `X-Robots-Tag: noindex, nofollow`, `Referrer-Policy: no-referrer`, без production analytics, sitemap, form writes и management credentials. Использовать существующие TTL/auth и ограничения preview; не ослаблять их и не помещать credential в canonical URL, JSON-LD, telemetry или внешние ссылки. Проверить поведение внешних скриптов/ресурсов и не обещать сокрытие preview token от намеренно вредоносного site JS.
- FR-272. Publish под существующим per-site lock перепроверяет schema/access revision, plan, route/template checksums и effective resource limits. Immutable release materialization включает templates/routes. Existing CAS `expected_active_deployment_id`, idempotency, journal и crash recovery применяются без отдельного «активного шаблона» или иной точки переключения. Публикация меняет весь registry атомарно с public files, сохраняет 003 data/media invariants. Неудачный publish/validation не меняет active release.
- FR-273. Rollback перепроверяет старые routes/queries/templates против текущей схемы, ACL и поддерживаемого template profile; несовместимый rollback отклоняется как `conflict` с диагностикой management. Не восстанавливать прежние public rights автоматически. Изменение прав через существующий API разрешено даже если активный route становится несовместимым: runtime немедленно fail-closed (404 для denial, 503 для несовместимого плана); доступ не восстанавливается из cache. Старый дизайн может читать текущую цену, но не старые данные/политику. Existing backup/export/restore должны сохранять templates/routes вместе с served release и Site DB, проверять integrity/compatibility при восстановлении; не расширять scope 010 до S3 backend или online restore.

## 9. HTTP, SEO и sitemap

- FR-274. Dynamic response: `Content-Type: text/html; charset=utf-8`, existing security headers, `Cache-Control: no-store` для HTML v1, ошибок и dynamic sitemap (включая preview); не применять static immutable cache, release-only ETag, Last-Modified или 304 к меняющимся данным. Static assets продолжают использовать 002 cache contract. HTML полностью сформирован в bounded buffer до headers/body; status 404 для отсутствующей/скрытой обязательной записи, общая существующая HTML 404 page, 400 для неверного declared query, 405 для method, 429/503/500 по FR-269. Не менять behavior existing static routes.
- FR-275. SEO работает без JS: title, meta description, Open Graph, canonical и допустимый JSON-LD формируются в шаблоне. Платформа предоставляет canonical URL и language/title из существующей site config, не выдумывает бизнес-сведения. Canonical для paginated страниц учитывает page>1, для page=1 опускает parameter; preview canonical указывает на production URL, никогда не включает preview token. Существующая SEO post-processing из 006 применяется только в совместимой форме, не уничтожает template-defined meta, не дублирует canonical и не модифицирует templates на месте. `robots.txt` сохраняет existing policy. Не обещать индексацию поисковиками, не добавлять автоматические redirect history при изменении slug.
- FR-276. Сохранить `/sitemap.xml` как системный endpoint, объединяющий существующие static entries с dynamic entries активного релиза. Явное включение маршрута в карту действует при отсутствующем или включённом `features.sitemap`. Значение `features.sitemap: false` отключает динамическое слияние. `sitemap: false` — не перечислять route; `true` допускается только для literal route без required `one` queries и без required query inputs (кроме defaults); такие маршруты существуют независимо от записей коллекций. Для parameterized route нужен явный object `{"query":"product","params":{"slug":"slug"}}` (см. §4): source alias — required `one`, параметры взаимно однозначно связаны с его projected public fields, все route params покрыты. В v1 перечисляемый `one` использует equality binding по route params и optional literal equality filters, без query inputs или dependent queries; других required `one` на этом route нет. Validate rejects неподдерживаемую схему sitemap. Multi-param binding допустим при наличии unique lookup и всех условий. Другие queries, например список товаров категории, могут быть `many` и не влияют на существование route. Не строить sitemap по raw record IDs или непроверенной конфигурации.
- FR-277. Iterator перечисляет разрешённые записи с теми же predicates, literal filters, field projection и public policy, что и SSR lookup. Генерировать только валидные canonical paths с корректными slug values; invalid slug не добавлять, отражать агрегированный warning без record payload. `lastmod` — только достоверное публичное время обновления, если доступно; иначе omit. Deduplicate normalized URL, stable ordering, XML escaping и verified base URL. Не перечислять query pagination/filter variants, 404, private/preview records или preview URLs; не выполнять полный SSR каждой записи. После записи/изменения slug/отзыва ACL новый GET sitemap видит текущий snapshot. Не хранить stale sitemap; запрещено отдавать частичный XML с HTTP 200. Ограничить количество просматриваемых rows, bytes, query time и concurrency (общие quotas с SSR; отдельный bounded sitemap budget допустим). При превышении site limit — 503 и диагностируемый `sitemap_limit_exceeded`, не молчаливое усечение. Sitemap index/sharding свыше установленных лимитов — следующий этап. Для обычного каталога 10 000 товаров операторский limit должен учитывать дополнительные категории/static URLs (увеличение в пределах max либо fixture меньшего sitemap; приёмка §13 использует лимит 20 000).

## 10. Management as MCP, CLI и база знаний

- FR-278. Не создавать CRUD endpoints/tools для routes/templates, отдельную CMS-админку или второй deployment protocol. Existing `prepare_deployment`, upload, `validate_deployment`, `publish_deployment`, `rollback_deployment`, preview и collections tools полностью покрывают управление. CLI использует те же сервисы и capabilities, без отдельного SSR режима. При validation агент получает diagnostic report; при опубликованном URL проверяет HTTP status/body, не сообщает об успешной публикации/SSR без проверки.
- FR-279. Добавить capability `dynamic_pages` в фактический runtime catalog. `get_capabilities`/`get_development_contract` выводят поддержку, `template_engine`, routes schema resource/version, limits и feature flags из registry/config, а не hardcoded promises. JSON ниже — целевой фрагмент capability payload (в существующем envelope 009, не новый формат ответа):

```json
{
  "dynamic_pages": {
    "supported": true,
    "template_engine": "go-html-v1",
    "routes_schema_version": 1,
    "route_parameters": true,
    "query_dependencies": true,
    "pagination": true,
    "dynamic_sitemap": true,
    "server_side_code": false
  }
}
```

- FR-280. Обновить embedded knowledge 009 (английский канонический текст, русская документация для людей), topic index, schemas/resources, managed `AGENTS.md` и compatibility/digest tests. Добавить темы `dynamic-pages`, `template-syntax`, `route-configuration`, `query-bindings`, `template-functions`, `pagination`, `dynamic-seo` в формате существующего topic registry. Документация показывает route/template/collection contract, public policy, preview limitations, resource bounds, пример полного каталога и типичные validation errors. Схемы, capability, примеры и реальное поведение MUST совпадать. Клиент без Resources получает знания через существующий inline/agents_md fallback. Не вводить обязательный frontend framework, server-side build, внешнюю сеть, LLM provider или второй knowledge package. Site data не включаются в platform instructions.

## 11. Эксплуатация и совместимость

- FR-281. Метрики: dynamic requests/status/duration, query/render duration и failures, budget rejects, rows/bytes aggregates, cache hits/misses/weight/evictions, concurrency/queue saturation, sitemap duration/failure/URL count. Использовать bounded label cardinality (никаких raw URL, slug, record IDs, template path или account labels в глобальных метриках). Existing site logs/diagnostics содержат только разрешённые metadata: site/release, route name, stable error code, duration, request_id; не логировать raw query values, data, HTML, preview credentials и PII. Audit management publish/rollback/schema/policy изменений по действующей политике, не аудитировать каждый public page read. Existing analytics opt-out сохраняется; только нормальный successful production page view, без preview/sitemap/HEAD и без query values; SSR не должен удваивать существующий page-view tracking.
- FR-282. Backward compatibility: static bundles и public/management API v1 без изменений; schema extensions additive, profile `go-html-v1` стабилен и тестируется golden fixtures при обновлении Go. Обновить `docs/COMPATIBILITY.md`: downgrade на runtime без dynamic capability нельзя выполнять для active dynamic release без предварительного совместимого статического rollback/publish и backup; операторский preflight предупреждает/блокирует неподдерживаемый active release, не игнорирует routes. Проверить upgrade старых data dirs без migration loss и restore dynamic bundle. TLS/self-contained/proxy modes 008 не меняются; установка по-прежнему два бинарника и каталог данных, без обязательной внешней инфраструктуры.

## 12. Не делаем (non-goals)

- Произвольный серверный код, PHP/Node/Python runtime, Next.js/Astro SSR adapters, WASM/Lua, server-side build, пользовательские SQL/JOIN/functions, плагины в Core, альтернативные template engines.
- Full Data Engine v2: FTS5, range filters, facets/aggregations/count API, arbitrary relation expansion, many-to-many, новый механизм импорта, external data sources, public write, visitor auth, record versioning, draft/scheduled publishing. Использовать уже имеющиеся CRUD, batch upsert, relations и policy.
- Интеграции, Event Engine, Secrets, HTTP Actions, e-commerce backend/checkout/платежи, CRM, WYSIWYG CMS, собственный AI runtime.
- HTML/page cache, ISR, CDN invalidation, sitemap sharding, автоматические редиректы изменённых slug, preview отдельной staging БД, multi-node HA. Добавлять только отдельной спецификацией после измерений/спроса.

## 13. Приёмка

| ID | Критерий | Проверка |
| --- | --- | --- |
| A010-01 | Старые static bundles публикуются без изменения формата/serving; static+dynamic coexist; `/` может быть dynamic без index.html. | E2E existing fixtures + mixed/root fixture; 002 regression. |
| A010-02 | Catalog/product/category возвращают готовый HTML, title/description/canonical без JS. | HTTP GET и HEAD; DOM/HTML assertions, без browser JS. |
| A010-03 | Create/update/delete и изменение public predicate меняют карточку, листинг и sitemap без деплоя. | CRUD через existing API/MCP, повторный GET; цена/slug/new/hidden/delete. |
| A010-04 | Dependent queries, public projection, equality filters, stable pagination и navigation работают; absent optional binding не расширяет запрос. | Query DAG tests, empty lists, page>1 empty, invalid/overflow parameters, missing dependency, no COUNT. |
| A010-05 | Route/template validation отклоняет overlapping/static/reserved paths, неизвестные поля, несовместимые types, cycles, missing references, invalid sitemap mapping; активный релиз не меняется. | Table-driven negative validation + existing deploy state machine. |
| A010-06 | SSR не читает private records/fields/media даже через filter/sort/dependencies, одинаковую непротекающую форму ответов об отсутствующих/закрытых данных, URL и sitemap; текущий ACL применяется после revoke. | Security integration tests, same public ACL for HTTP and SSR; tests after policy commit. |
| A010-07 | Два сайта с одинаковыми routes, aliases, record/media IDs и template names изолированы; чужие preview и templates недоступны. | Cross-tenant/host spoof/encoded paths/cache isolation tests. |
| A010-08 | Escaping защищает данные в text, attributes, URL, JS/CSS и JSON-LD; template-like strings в record не интерпретируются. | XSS adversarial fixtures; JSON-LD parse test при заявленной поддержке. |
| A010-09 | Recursion, nested ranges (включая partial), `call`, format-width attacks, unsafe types/functions, превышение AST/depth/budget отклоняются. | AST allowlist unit/fuzz tests, Go upgrade regression; bounded parse and render tests. |
| A010-10 | Timeout, overload, большие строки/JSON, параллельные cold loads/validation не приводят к частичным ответам, unbounded heap/goroutines или отказу других сайтов. | Stress/adversarial tests, pprof/RSS/FD/goroutine snapshots; при worker — kill/recovery tests. |
| A010-11 | Preview использует нужный ready release, актуальные публичные данные, preview-aware links/assets и не индексируется; нет production writes/analytics. | E2E preview, expired/wrong-site grant, pending schema, headers, no token leaks in platform output/logs. |
| A010-12 | Publish/rollback атомарны, crash recovery сохраняет рабочий релиз и текущие данные/права; несовместимый rollback отклоняется. | CAS race + fault injection at materialize/schema/switch; price changed after release; ACL revoke. |
| A010-13 | Dynamic sitemap объединяет static/public routes, не перечисляет hidden/preview/invalid-slug URLs, реагирует на update и rename; overflow не даёт partial 200. | XML parse, ordering, escaping, keyset iteration, limit/deadline tests. |
| A010-14 | Кеш template registries и DB handles ограничен, не хранит request context/data/preview tokens, GC не удаляет in-flight release. | LRU/weighted cache, high cardinality sites, parallel publish/serve/evict, restart. |
| A010-15 | Backup, export и restore сохраняют routes/templates/data/media; downgrade не игнорирует неподдерживаемый релиз. | Restore на чистом DATA_DIR, HTTP smoke, compatibility/upgrade fixture. |
| A010-16 | Агент узнаёт SSR contract и создаёт рабочий dynamic site без заранее переданного platform prompt; старый клиент продолжает работать. | Official protocol client + минимум один реальный coding agent, clean workspace, capability/schema/knowledge drift checks. |
| A010-17 | Reference catalog: 10 000 товаров и 100 категорий, `page_size=24`, default public limits, sitemap limit=20 000; новые данные видны без publish. | Fixture seed existing upsert, E2E sample pages, sitemap full enumeration, load test с опубликованной методикой и результатами. |
| A010-18 | Dynamic/preview errors и metrics диагностируемы без записи HTML, приватных данных, query values и токенов; static/management/MCP остаются доступными под нагрузкой. | Secret/redaction/label cardinality tests, mixed load and smoke. |

## 14. План реализации

1. ADR и контракт. Зафиксировать `go-html-v1`, trust model, bounded execution, root/static conflict semantics, canonical URL/sitemap и downgrade policy; обновить нормативные документы в части декларативного SSR. Проверить фактические DTO/schemas и существующие FR/ADR identifiers перед merge.
2. Bundle и validation. Расширить `schemas/website-bundle/manifest-v1.schema.json`; добавить `schemas/routes/v1.schema.json`, strict DTO, safe templates materialization и route planner. Валидация overlap/paths/versions; старые bundles не меняются.
3. Data. Выделить общий Public Query Resolver, добавить projection, one/required lookup, DAG bindings, page metadata и ограниченный sitemap iterator. Existing schema/CRUD/relations/API tests остаются зелёными.
4. Renderer. Реализовать registry, AST allowlist/cost checks, contextual escaping, helper functions, bounded context/output, cache/admission controls; доказать isolation до включения capability. При необходимости shared worker из того же binary.
5. Serving. Подключить dynamic router в существующую host/release resolution, HTTP statuses/HEAD/canonical redirects; preview-aware helpers; pinning и current ACL. Расширить publish/rollback/restore validation.
6. SEO. Dynamic sitemap, canonical/meta contract, no-store, интеграция с существующими SEO/analytics механизмами; тесты XML, ACL и freshness.
7. Agent knowledge. Runtime capability и limits, schemas/resources/topics, managed instructions, complete reference example; README/reference/compatibility/runbooks/CHANGELOG.
8. Release gates. Unit, integration, fuzz, race, fault injection, real agent E2E, bare-metal smoke и нагрузочные испытания; зафиксировать результаты в отчёте этапа 010. Не объявлять capability available до выполнения обязательных критериев.

## 15. Тесты и Definition of Done

- [x] `go test ./...`, `scripts/ci.sh`, существующие 001–009 regression tests и `scripts/smoke-bare-metal.sh` проходят; tests для A010 находятся в существующей структуре `tests/`.
- [x] Один versioned template profile, routes JSON Schema, manifest extension, stable validation codes и ADR; schemas/DTO/runtime catalog/knowledge синхронизированы. Не добавлено обязательных сторонних runtime/dependencies.
- [ ] Пройден сквозной сценарий: создать site → объявить коллекции → upsert synthetic data → сформировать ZIP локально → validate → preview → publish → GET catalog/product/category → обновить цену/создать/скрыть запись → GET без деплоя → sitemap → rollback → backup/restore.
- [ ] Unit: route matching/conflicts, parameter coercion, DAG, projection/policy, AST allowlist, call graph, escaping, helper functions, pagination, XML, limits/cache. Integration: SQLite read snapshot, ACL revocation, host isolation, preview, concurrent reads/writes/publish, GC и recovery. Fault injection: DB busy, disk full, cancellation, crash, worker termination (если worker используется).
- [ ] Negative tests подтверждают default deny, tenant isolation, private media policy, отсутствие raw execution, SSR/preview secret leaks, resource exhaustion и fail-closed при несовместимых схемах/политиках. Нет незакрытых security release gates.
- [x] Нагрузочный reference test на задокументированной Ubuntu VM (указать CPU/RAM/disk/Go version и config): 10 000 records/100 categories, mixed GET/HEAD + writes, warm/cold cache, хотя бы два tenant и атакующий tenant с тяжёлыми/невалидными запросами. Зафиксированы p50/p95/p99 latency, RPS, error rate, CPU/RSS, FD/DB handles, cache size, behavior при перегрузке и восстановлении. Целевые throughput/latency и допустимый RSS утверждаются в ADR до release gate; не заявлять плотность сайтов без измерений. Лимиты §7 проверены и при необходимости скорректированы с документацией.
- [x] Minimum один реальный coding agent и стандартный MCP protocol client создают dynamic site на чистом workspace, используя только опубликованный development contract; проверен fallback клиента без Resources. Сайт обслуживается при недоступном MCP/AI.
- [ ] [Reference](../../docs/reference.md), [Compatibility](../../docs/COMPATIBILITY.md), README, `AGENTS.md` (active spec), CHANGELOG, schemas и пример в `examples/` обновлены; отчёт этапа содержит выполненные/невыполненные критерии. Если какие-либо P2-сценарии не прошли, явно отметить ограничения, не объявлять их доступными. P1/security/compatibility gates обязательны.

Итог этапа: collection-driven SSR — стандартная, ограниченная и опциональная возможность общей платформы; никакого отдельного backend-приложения на сайт. Дальнейшие Integration Framework, External Data Sources, Content Lifecycle и Commerce проектируются независимо от 010.
