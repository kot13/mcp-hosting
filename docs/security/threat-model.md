# Threat model (FR-141)

## Активы

- Сайты, записи, медиа, формы/заявки и бэкапы арендаторов.
- Учётные данные владельцев/участников, PAT/сервисные токены, OAuth-клиенты и grant'ы.
- Ключи: bootstrap-токен, `BACKUP_KEY`, signing keys, SMTP credentials.
- Доступность HTTP/MCP и целостность данных.

## Границы доверия

- **Bundle** — недоверенный ввод: ZIP, HTML, JSON, manifest. Не исполняется на сервере; проверяются пути, размеры, MIME, reserved paths.
- **Браузер посетителя/владельца** — недоверенный: Origin/CSRF/cookies, XSS через метаданные/контент.
- **MCP-клиент/агент** — недоверенный: действует только в рамках scopes/роли/аккаунта.
- **Оператор/хост** — доверенная граница; платформа не является OS-sandbox между сайтами.
- **Внешние сервисы** — SMTP/S3/DNS: недоступность не должна ломать сайт.

## Угрозы и меры

| Угроза | Меры | Проверка |
|---|---|---|
| Доступ к чужому сайту/записи | account ownership, membership role, scopes на каждом endpoint/tool; непротекающий 404 | A001-08, A004-04, A006-05, cross-tenant матрица |
| Подмена аккаунта в запросе | account_id только из credential/grant/сессии | `TestReview_*`, A001-03 |
| Захват OAuth flow | PKCE S256, state, CSRF consent, точный redirect URI, audience, одноразовые коды, ротация refresh | A004-08/09, A006-01 |
| Удалённый участник сохраняет доступ | membership-проверка на каждом запросе, отзыв токенов и сессий при удалении | `TestReview_RemovedMemberLosesCredentials` |
| ZIP/пути/симлинки/бомбы | allowlist, лимиты, reserved paths, отказ от symlink/hardlink | A002-03, fuzz |
| SQL-инъекции | только параметризованные запросы; имена коллекций валидируются | A003, fuzz parser |
| XSS/инъекция метаданных | экранирование, CSP-friendly вывод, JSON-LD escaping | A006-06 |
| Host spoofing/SNI | HostPolicy, management отделён, fail-closed ask | A006-01/02 |
| Spam/DoS форм | honeypot, rate limit, размер тела, same-origin | A005-03 |
| Утечка секретов в логи | redaction, токены только в хэшах, баннеры | `scripts/gates.sh` secret scan, A006-09 |
| SSRF/egress | нет произвольных URL из bundle; SMTP/S3 — конфигурация оператора | ADR-0025/0027 |
| Supply chain | pinned deps, SBOM, govulncheck, license/secret scan | `scripts/ci.sh`, release bundle |
| Потеря данных | снапшоты, checksums, шифрование, restore drill | A006-03/04/05, runbook |
| Неверный upgrade | preflight, pre-upgrade backup, policy | docs/runbooks/upgrade.md |

## Вне scope

- OS-level изоляция сайтов, произвольный серверный код, HA/multi-node, защита от
  скомпрометированного хоста/оператора.
- Бизнес-логика приложений пользователей и их собственные XSS/уязвимости.
