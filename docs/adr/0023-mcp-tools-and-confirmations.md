# ADR-0023 — MCP: tool-схемы, ошибки, идемпотентность и confirmation-токены

**Статус:** принято · **Дата:** 2026-11-25 · **Требования:** FR-066–FR-069; A004-04, A004-05, A004-06

## Контекст

Агент — недоверенный клиент с широкими, но ограниченными полномочиями. Ему нужны машинно-читаемые схемы, предсказуемые ошибки для самокоррекции, безопасные повторы (сеть/таймауты) и защита от необратимого удаления. При этом tool-хендлеры не должны дублировать бизнес-логику и обходить policy, audit и quotas.

## Решение

1. **Один доменный слой.** Каждый tool вызывает `site.Service`, `deploy.Service`, `content.Service`, `media.Service` — те же, что HTTP API и CLI. Tool-хендлеры не открывают SQLite и не строят SQL (проверяется архитектурным тестом). Аудит, квоты, идемпотентность и проверка владельца выполняются доменным слоем.
2. **Схемы.** Вход — типизированная Go-структура, из которой SDK выводит JSON Schema 2020-12 (`required`, типы, `additionalProperties:false`, описания из `jsonschema`-тегов). Выход — `structuredContent` по выведенной схеме; текстовая копия JSON для клиентов без structured output. `site_id` присутствует во всех tools, кроме `get_capabilities`, `get_development_contract`, `list_sites`, `create_site`.
3. **Аннотации.** `readOnlyHint` для чтения, `destructiveHint` для `delete_records`/`delete_media`/`rollback_deployment`, `idempotentHint` для `publish`/`rollback`/`upsert` при переданном ключе. Клиент может строить подтверждения, не угадывая.
4. **Ошибки.** Ошибка домена возвращается как `CallToolResult{IsError:true}` с JSON `{"error":{"code","message","request_id","details","retryable"}}`; протокол остаётся валидным (LLM видит ошибку и исправляется). `retryable=true` только для `rate_limit`, `unavailable`, `conflict`. `request_id` — из контекста запроса, связывает MCP-вызов с логами и аудитом. Значения полей и токены в сообщения не попадают.
5. **Идемпотентность.** Мутации принимают `idempotency_key` (≤128 символов). Сервер канонизирует аргументы (stable JSON) и передаёт `Idempotency{PrincipalID, Key, Operation, RequestHash}` в доменный слой: повтор с тем же ключом и хэшем возвращает прежний результат, иной payload → `conflict` (`idempotency_key_reused`).
6. **Confirmation-токены.** `delete_records` — двухшаговый:
   - вызов без `confirm_token` → dry-run: `{"confirmation_required":true,"impact":{...},"confirmation_token":"…","expires_at":"…"}`;
   - токен = `base64url(payload).HMAC-SHA256(payload)` с `v1|principal|site|collection|idsHash|revision|expiry`;
   - вызов с токеном: сервер пересчитывает impact и сверяет привязку; несовпадение/истечение → `confirmation_invalid` без выполнения.
   Токен подписывается ключом установки (`mcp_confirm_signing_key` в `platform_settings`, генерируется при первом старте). Повторное подтверждение не расширяет полномочия: токен нельзя переиспользовать для другого набора ids, другой ревизии, другого сайта или principal.
7. **Опасные bulk-операции по естественному тексту запрещены.** `delete_records` принимает только явные `ids` (≤100), никогда фильтр/запрос.
8. **Ограничение объёма.** `list_*` требуют `limit` ≤100 (default 50), списки обрезаются, `details` ошибок ≤ 32 записей. Полные данные доступны страницами.
9. **Редактирование секретов.** Upload tokens/URLs не логируются; tool-ответ `prepare_*` помечает capability как `short_lived` и содержит `expires_at`. Логи содержат только `tool`, `principal_id`, `site_id`, `request_id`, `status`, длительность.

## Почему так

| Вариант | Почему нет |
|---|---|
| Отдельная бизнес-логика в tool-хендлерах | расхождение с HTTP/CLI, обход policy/audit |
| Ошибка как protocol error | агент не видит причину и не может исправиться |
| Удаление по фильтру | необратимо и непредсказуемо |
| Confirmation как булев флаг | клиент может отправить `true` случайно/автоматически |
| Идемпотентность только на HTTP-слое | MCP-вызовы идут мимо HTTP API |

## Последствия

- Каждый мутирующий tool обязан документировать ключ идемпотентности; клиенты без него получают обычную семантику «как есть».
- Dry-run `delete_records` — обязательный шаг; агент, игнорирующий impact, всё равно не сможет удалить без токена.
- Токен живёт 5 минут и привязан к ревизии: между чтением и удалением нужно перечитать состояние.
- Structured output требует от клиента поддержки `structuredContent`; текстовая копия оставлена для совместимости.

## Проверка

`internal/platform/mcpapi/confirm_test.go` (подпись, привязка, истечение), `tests/a004_05_errors_test.go` (исправимые ошибки, идемпотентность, stale revision), `tests/a004_06_confirmation_test.go` (dry-run, недействительный токен, отсутствие секретов в логах/аудите), `tests/architecture_test.go` (mcpapi не импортирует драйвер).

## Совместимость с этапом 009

ADR-0031 дополняет словарь error-кодов: `unknown_topic`, `unsupported_locale`, `unsupported_profile`, `response_too_large`, `manual_merge_required`. Они подчиняются тому же контракту `{"code","message","request_id","details","retryable"}` (§2/§4) и не расширяют scopes и не отменяют confirmation flow.
