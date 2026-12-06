# ADR-0033 — Динамические страницы: декларативный SSR на коллекциях

**Статус:** предлагается · **Дата:** 2026-11-27 · **Требования:** FR-243…FR-282; A010-01…A010-18

## Контекст

Платформа обслуживает статические Website Bundle v1 (ADR-0010, ADR-0011, ADR-0012): владелец собирает фронтенд локально, архив неизменяем, сервер никогда не исполняет код из bundle. Данные живут отдельно — в collections per-site SQLite (ADR-0016, ADR-0017, ADR-0019), с публичным доступом через allowlist + серверный предикат, и публикуются через management API/MCP (003/004/009).

Это закрывает каталог/лендинг, но не покрывает контентные сайты, зависящие от данных: блоги, каталоги с карточками товаров, новостные списки. Сегодня единственный способ «обновить товар» — пересобрать и перепубликовать статический релиз, что противоречит разделению «данные vs представление», уже заложенному в 003.

Цель этапа 010: владелец объявляет коллекции (как раньше) и дополнительно кладёт в bundle **декларативное** описание динамических маршрутов — URL + именованные запросы к коллекциям + HTML-шаблон. Сервер в момент запроса читает актуальные публичные данные и рендерит HTML через `html/template`. Добавление/изменение/удаление записи, изменение публичных прав отражаются в HTML и sitemap **без** пересборки и перепубликации.

Ключевой конфликт, который обязан разрешить ADR: конституционный инвариант «bundle никогда не исполняется на сервере» против необходимости серверного рендеринга. Ответ этапа — **Rendering as Configuration**: то, что сервер «исполняет», это не код владельца, а строго ограниченный декларативный язык (route/query/template) с фиксированной, доказуемо ограниченной семантикой. Это не sandbox для произвольного кода и не второй backend-рантайм.

## Решения

### 1. Rendering as Configuration; SSR — опциональная capability (FR-243)

Динамический маршрут = URL + именованные декларативные запросы к коллекциям + HTML-шаблон. Frontend остаётся кодом владельца (браузерный HTML/JS), backend — конфигурацией. Сервер не собирает и не запускает пользовательские приложения, не имеет произвольного server-side кода, SQL или функций. Поддержка включается capability `dynamic_pages`; статический формат и serving contract без `routes` не меняются ни на байт.

Следствие для trust model: **шаблон — форма объявления, а не программа**. Его «исполнение» — это ограниченная проекция (проверенные записи с allowlist-полями) через конечный набор разрешённых функций. Автор шаблона по-прежнему может публиковать произвольный браузерный JS на собственном origin; задача SSR-security — не дать **данным** стать исполняемым кодом и не дать автору получить привилегии Core или чужого tenant (FR-265). Защита посетителя от **намеренно** вредоносного JS самого владельца не обещается.

### 2. Единый шаблонизатор `go-html-v1` (FR-244)

`html/template` стандартной библиотеки Go. Один публичный профиль языка; не предоставлять Liquid/Jinja/Mustache/произвольный runtime одновременно.

**Альтернативы:**

| Вариант | Почему нет |
|---|---|
| Liquid (Go-реализация) | отдельный движок/рантайм, зависимость, нет нативного AST `html/template`, сложнее доказывать bounded execution |
| Jinja-подобные движки | нет в std lib, раздувают supply chain, API экранирования отличен |
| Mustache | меньше, но уступает `html/template` по context-aware escaping и AST-контролю |
| compile-time templates | доп. входной язык и тулчейн; сервер не собирает фронтенд |
| `text/template` | нет context-aware escaping — отклонён по безопасности |

**Почему `html/template`:** контекстное escaping из коробки (text/attribute/URL/JS/CSS), доступный AST для статического позитивного allowlist-валидатора, отсутствие дополнительного движка, простота сопровождения и golden-фиксация профиля при обновлении Go.

Важно (зафиксировано в spec §6/§7): `html/template` **не является sandbox** для недоверенных авторов. Autoescaping защищает от XSS из данных, но не ограничивает вычислительную стоимость и не изолирует шаблон от данных платформы — это делают §2.3/§2.4 ниже.

### 3. Bounded execution через AST allowlist и статический бюджет (FR-260, FR-261, FR-267)

`html/template.Execute` не прерывается по `context.Context`; timeout HTTP и `select` в goroutine **не** являются защитой. Поэтому до publish:

1. **Позитивный allowlist по AST** (а не denylist строк): разрешены literal/comment/action/pipeline/dot/переменная, `if/else`, `with/else`, `range/else` (только по `.alias.items` запроса `many`, без вложенных range даже транзитивно через partial), `:=`, `define`, literal `template`. Запрещены `call`, dynamic invocation, `=`, произвольные range-generator, integer range, рекурсия/циклы, `block`/override, dynamic template names, `break`/`continue`. Неизвестные AST-узлы после обновления Go — reject до явного решения. Ограничены pipeline length, AST size/depth, invocation graph.
2. **Ациклический call graph и консервативный upper bound work** по AST (повторные вызовы partial, ветки, max rows, длина строк/escape expansion). Превышение — reject на validate.
3. **Бюджет на этапе выполнения**: bounded output writer проверяет deadline, стоимость функций считается до allocation, никаких nested ranges/recursion.
4. **Registry immutable после активации**; per-request helpers только через clone прототипа до первого Execute (запрет `Clone` уже исполненного шаблона).

Если in-process реализация не докажет прерывание в пределах wall-time и безопасной памяти — перейти на supervised renderer worker pool из того же бинарника (bounded IPC, hard timeout/kill, OS rlimits, без сети/DB/секретов). Не считать лимиты или `html/template` сами по себе sandbox; capability не объявлять available, пока isolation tests не пройдены (A010-10).

### 4. Общий Public Query Resolver поверх Data Engine (FR-253, FR-254)

Не вводится Data Engine v2 и не меняется `collections/v1`. Извлекается/расширяется общий read service, который public HTTP API (`/_api`), Dynamic Query Resolver и dynamic sitemap используют **вместе**: единый валидатор schema/types, query planner, parameterized SQL, access predicate (`public_read.where`), projection (subset `public_read.fields`), публичная media-политика.

- Resolver получает доверенный site context + effective schema revision + public policy + deadline/budget; **никогда** не получает site ID, SQL идентификаторы, имена таблиц или права из URL/шаблона.
- Все queries страницы исполняются последовательно в согласованной read transaction Site DB, закрываемой до HTML render.
- Filter keys — одновременно публичные и `filterable`; sort — публичный и `sortable`; `mode: one` требует equality по уникальному полю (уникальность — integrity error, не «первая запись»).
- Права действуют по **фактической текущей policy**, не по копии из релиза; запрос после commit отзыва прав не получает отозванные данные (in-flight — согласованный snapshot). Никакого loopback HTTP к `/_api` и никакого вызова privileged CRUD от имени посетителя.

Связывание `{"from":"route.slug"}` / `{"from":"queries.category.id"}` — только по объявленным параметрам и полям ранее разрешённого `one` в его projection; queries образуют DAG, порядок — topological sort с детерминированным tie-breaker. Никаких JSONPath/выражений/JOIN/доступа к `many`.

### 5. Канонический URL, sitemap и downgrade policy (FR-250, FR-275–277, FR-282)

- Path — абсолютный canonical site path с завершающим `/`; параметр занимает целый сегмент; литералы и значения params — ASCII unreserved slug `[A-Za-z0-9_-]{1,128}`. Без wildcard/optional/regex/catch-all, максимум 8 segments / 4 params.
- Приоритет: системный router (`/_api`, `/_forms`, `/_media`, `/_analytics`, `/_platform`, `/sitemap.xml`, `/robots.txt`) → точный статический/clean URL → dynamic routes → 404. Validation запрещает пересечения dynamic patterns (включая literal vs parameter) и динамики со статическими canonical/reserved путями; без неявного порядка из JSON.
- Canonical и base URL формируются только из verified site config, не из Host/X-Forwarded-Host. Dynamic HTML — `Cache-Control: no-store`; sitemap — `/sitemap.xml` как системный endpoint, объединяющий static + dynamic entries активного релиза; sitemap enumeraт через ограниченный keyset-итератор с теми же predicates/projection/policy, что и SSR lookup.
- **Downgrade** на runtime без `dynamic_pages` для active dynamic release невозможен без предварительного совместимого статического rollback/publish и backup; операторский preflight предупреждает/блокирует. Rollback отклоняется, если старые routes/queries/templates несовместимы с текущей схемой/ACL/profile.

## Последствия

- **Плюс:** контентные сайты на данных обновляются без деплоя; один формат bundle, нет второго backend-приложения на сайт; безопасность строится на доказуемо ограниченной конфигурации, а не на произвольном рантайме.
- **Минус:** больше софта в Core (router, resolver, renderer, sitemap), новые поверхности для DoS/утечек через шаблоны и URL — требует строгого bounded execution, изоляции по tenant и adversarial/fuzz-гейтов (A010-06…A010-10).
- **Ограничение:** v1 не даёт range/facets/JOIN/вложенных range/произвольных функций/HTML-cache/ISR; сами по себе лимиты не sandbox. Расширения — отдельными спецификациями после измерений.

## Проверка

- Unit/fuzz на AST-allowlist, call graph, escaping (text/attr/URL/JS/CSS/JSON-LD), helper-функции, pagination, sitemap XML, пределы/кеш.
- Security integration: default deny, tenant isolation, private media policy, ACL revoke, host spoof/encoded paths, JSON-LD parse (при заявленной поддержке).
- Стресс/нагрузка: timeout/overload/большие строки без частичных ответов и unbounded heap/goroutines; при worker — kill/recovery.
- A010-01…A010-18; нагрузочный reference test (10 000 records / 100 категорий) с зафиксированной методикой и результатами до release gate.

### Эталонный профиль A010-17

Для Ubuntu 24.04 VM с 8 vCPU и 8 ГиБ RAM, двух обслуживаемых сайтов с 10 000
товаров и 100 категориями каждый, 16 параллельных читателей и фоновых записей
целевые показатели составляют не менее 100 успешных HTML-ответов в секунду,
p95 успешных HTML-ответов не выше 250 мс и пиковый суммарный RSS Core, тестового
драйвера и воркеров не выше 512 МиБ. Сценарий также проверяет отсутствие 5xx,
точный набор URL sitemap, восстановление после нагрузки и завершение воркеров.
Ответы 429 учитываются отдельно как результат ограничения параллелизма по сайту.
