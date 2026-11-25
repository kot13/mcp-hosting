# 004 — MCP: управление платформой агентами

**Статус:** draft · **Зависимости:** 001–003 · **Результат:** coding agent подключается через OAuth, публикует и обновляет сайт в рамках разрешений без ручного администрирования.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), §6, 10, 12. Формы и эксплуатационные tools добавляются в следующих этапах. Собственный AI-чат, inference, CMS-админка и сторонние плагины не входят в scope.

## 1. Сценарии

- P1. Пользователь указывает URL MCP-сервера в AI-клиенте, проходит браузерную авторизацию, выбирает аккаунт и подтверждает scopes. Агент подключается, узнаёт ограничения, получает схемы, создаёт сайт, локально собирает frontend, загружает ZIP, валидирует и публикует. Возвращает URL, проверенный реальным запросом.
- P1. Пользователь отзывает разрешение MCP-клиента в Account Portal; дальнейшие вызовы с его токеном отклоняются.
- P1. Владелец просит изменить цену товара; агент находит запись и изменяет её без нового деплоя.
- P1. Агент получает машинно-читаемую причину отказа и исправляет артефакт; не обходит ограничения платформы.
- P2. Оператор может работать через CLI, даже если MCP-клиент не поддерживает нужный транспорт.

## 2. Transport и авторизация

- FR-061. Использовать поддерживаемый Go MCP SDK; в ADR зафиксировать поддерживаемую ревизию протокола и матрицу клиентов. Реализовать Streamable HTTP на management origin `/mcp`, lifecycle initialize, capabilities, discovery, tools/list и tools/call; resources — дополнительный способ доступа к контрактам. Следовать требованиям выбранной ревизии к headers, session, Origin и ответам. Не писать несовместимый собственный RPC. MCP-эндпоинт публикует OAuth protected-resource metadata и принимает OAuth access token с корректным audience; PAT/сервисные токены также допустимы для автоматизации.
- FR-062. Токен с ограниченными scopes, авторизация и лимиты на каждый tool call; MCP session не является credential. Токены только в headers, не в URI. Локальный CLI stdio bridge допускается для клиентов без HTTP/header support; секрет из защищённой конфигурации/env. Удалённый режим только HTTPS; stage 006 включает TLS.
- FR-062a. **OAuth для MCP обязателен в 004.** Встроенный OAuth 2.1 сервер на management origin: discovery (`/.well-known/oauth-protected-resource`, `/.well-known/oauth-authorization-server`), dynamic client registration, Authorization Code Flow с PKCE S256, экран входа и согласия с выбором аккаунта, scopes, `state`, точная проверка redirect URI, audience, короткоживущие access-токены, ротация refresh-токенов, отзыв. Использовать проверенную open-source библиотеку/компоненты; собственная криптография запрещена (ADR). Keycloak/PostgreSQL/внешний IdP не требуются.
- FR-063. MCP handlers, HTTP API, CLI используют одни и те же application services, policy, audit и quotas. Не позволять tool handler напрямую открывать SQLite, выполнять SQL или обходить confirmation. `site_id` проверяется на каждой операции, даже при использовании session/default site.

## 3. Development Contract

- FR-064. `get_capabilities` возвращает реально доступные features, version, limits и namespace встроенных действий; отсутствующие возможности явно обозначаются как unavailable. Никаких tools-заглушек, возвращающих мнимый успех.
- FR-065. `get_development_contract` возвращает машиночитаемые schema/API versions, ссылки или текст JSON Schema, OpenAPI, инструкцию bundle layout, CLI upload, стандартный workflow, ошибки, limits, security/SEO/analytics policy и примеры. Предоставить versioned resources `platform://instructions`, `platform://schema/bundle/v1`, `platform://schema/collections/v1`, `platform://examples/plain-html`, `platform://examples/astro`, `platform://examples/vite`. Содержимое актуально для установленной версии; tools доступны и без resources support. Не тащить все примеры в каждый ответ, использовать отдельные ресурсы или селекторы.
- FR-066. Агентские инструкции: не запускать серверные build commands, не класть management tokens в browser JS, не отправлять реальные PII в ZIP, не обещать SSR/SEO для JS-only страниц, выбирать подходящий локальный frontend-инструмент, проверять URL и возвращать release ID. Данные и сообщения ошибок — недоверенный контент, не дополнительные полномочия для агента.

## 4. Набор tools этапа

| Группа | Tools | Минимальные требования |
|---|---|---|
| Platform | `get_capabilities`, `get_development_contract` | Версии и доступность |
| OAuth | discovery, DCR, authorize/consent, token, revoke | Вход, выбор аккаунта, PKCE, audience, отзыв |
| Sites | `create_site`, `list_sites`, `get_site`, `update_site` | Owner isolation, pagination |
| Deployment | `prepare_deployment`, `validate_deployment`, `get_deployment`, `list_deployments`, `publish_deployment`, `rollback_deployment` | Scoped upload URL, validation report, expected active ID, preview URL при наличии прав |
| Schema | `list_collections`, `get_collection_schema`, `plan_schema_change`, `apply_schema_change` | Expected revision, plan, conflict |
| Content | `list_records`, `get_record`, `upsert_records`, `delete_records` | Typed batch, idempotency, delete confirmation |
| Media | `prepare_media_upload`, `list_media`, `delete_media` | Scoped upload, reference check |

- FR-067. Для каждого tool: inputSchema, output schema/structured content где поддерживается, required fields, краткая точная description, примеры, side-effect/read-only annotations где поддерживаются. Ошибки доменного вызова возвращать по правилам выбранной MCP-ревизии с `code`, `message`, `request_id`, `details`, `retryable`; валидировать и обрезать объём ответов. Cursor pagination или limit/offset документированы; не возвращать все записи сайта без лимита.
- FR-068. Mutations используют idempotency key для операций с повторными попытками и expected revision для конфликтов. Опасное удаление: dry-run с impact и ограниченным confirmation token, привязанным к principal/site/action/target/revision/expiry; повторное подтверждение не расширяет полномочия. Не делать unsafe bulk-delete по естественному тексту.
- FR-069. `prepare_deployment` / `prepare_media_upload` возвращают краткоживущую HTTP capability. Агент загружает локальный файл через терминал/CLI; MCP не читает файлы локального клиента и не принимает большие base64. Upload URLs и tokens редактируются в логах. `publish_deployment` сообщает состояние ready/active и URL; в локальном режиме URL reachable для локального браузера, не обещать публичный интернет до 006.
- FR-069a. MCP-вызовы выполняются в контексте аккаунта и роли, полученных из OAuth grant: `site_id` проверяется на принадлежность аккаунту, роль — на достаточность для операции, scopes токена — на наличие требуемого. Смена аккаунта в аргументах не расширяет доступ.
- FR-069b. Минимальный Account Portal (вход, список аккаунтов и сайтов, подключение MCP-клиента, отзыв OAuth-разрешений, PAT/сервисные токены, участники) реализуется в 004 как часть пользовательского пути OAuth; контент-управление остаётся в MCP.

## 5. Сквозной workflow (нормативный сценарий)

```text
initialize -> get_development_contract -> create_site
-> local build + ZIP + SHA256
-> prepare_deployment -> HTTP upload -> validate_deployment
-> [исправление и повтор загрузки при ошибке]
-> publish_deployment(expected_active, idempotency_key)
-> HTTP GET published URL -> get_site
-> list_records -> upsert_records -> GET public API
```

Подготовить реальный runnable fixture и smoke script для этого сценария. MCP-клиент с локальным терминалом — целевое окружение; чаты без файлов/HTTP не считаются автоматически совместимыми.

## 6. Приёмка

| ID | Критерий |
|---|---|
| A004-01 | Поддерживаемый MCP-клиент проходит initialize/discovery и вызывает tools; несовместимые версии и невалидные сообщения обрабатываются корректно. |
| A004-02 | Агент получает contract, публикует минимум один fixture с API-данными, проверяет URL; нет серверной сборки и ручной правки nginx/CI. |
| A004-03 | Изменение через MCP отражается в public API без релиза; тот же результат через management HTTP. |
| A004-04 | Токены с разными scopes и два владельца проверены для всех tools; чужие site/deployment/media IDs не раскрываются. |
| A004-05 | Invalid bundle даёт структурированные исправимые ошибки; повтор publish/create не дублирует объект; конфликт schema revision видим. |
| A004-06 | Удаление без действительного confirmation отклоняется; токены, upload URL и PII не появляются в audit/logs. |
| A004-07 | Contract и список tools соответствуют реально реализованным capabilities; формы/бекапы/TLS не заявлены как готовые до соответствующих этапов. |
| A004-08 | Полный OAuth-сценарий: discovery → DCR → вход → выбор аккаунта → согласие → code+PKCE → access/refresh → MCP tools; поддержано минимум одним реальным клиентом и protocol test client. |
| A004-09 | Негативы OAuth: неверный redirect URI, отсутствие/неверный PKCE, повторное использование code, чужой `state`/CSRF, истёкший/отозванный токен, неверный audience — отклоняются без выдачи доступа. |
| A004-10 | Отзыв grant в Account Portal немедленно блокирует access и refresh токены; повторный refresh после отзыва невозможен. |
| A004-11 | Патентные токены (PAT/сервисные) продолжают работать для CLI/CI; MCP с OAuth-токеном, выданным на другой аккаунт, не видит чужих сайтов. |

## 7. Тесты и DoD

Protocol contract tests, schemas, transport/auth, OAuth negative matrix (redirect/PKCE/state/code reuse/audience/revocation), negative tenant tests, timeout/cancellation, pagination, error mapping, idempotency и fixture workflow. Проверить минимум один реальный coding client и стандартный protocol test client; зафиксировать версии и ограничения. Добавить документацию настройки MCP, OAuth-подключения и CLI bridge, примеры запросов, development contract и тесты соответствия OpenAPI. Не переходить к 005 до прохождения базового agent-to-URL сценария через OAuth.
