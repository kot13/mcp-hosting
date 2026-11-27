# MCP-native Hosting

> Frontend as Code. Backend as Configuration. Deployment as Artifact. Management as MCP.

## О чём проект

Платформа для размещения статических сайтов и декларативных backend-возможностей
(коллекции, формы, медиа, SEO, аналитика) с управлением через MCP и независимым
операторским CLI. Self-hosted, без обязательной регистрации или внешнего облака.

Ключевые свойства:

- **Один Go-процесс** (Core) + CLI, без внешних рантаймов; бинарники статические.
- **Frontend as Code**: готовый статический сайт упаковывается в Website Bundle v1
  и публикуется через pipeline `prepare → upload → validate → publish → rollback`
  с неизменяемыми релизами (CAS) и crash recovery.
- **Backend as Configuration**: коллекции со схемой, публичный Data API, формы,
  медиа — декларативно, без серверного кода.
- **Management as MCP**: 20+ tools + resources + development contract; OAuth 2.1
  (+ PKCE) обязателен для MCP.
- **Self-contained TLS**: HTTPS через Let's Encrypt (certmagic) внутри Core,
  без Caddy/certbot; либо за внешним reverse-proxy (nginx).

Нормативные документы: [CONSTITUTION.md](./CONSTITUTION.md),
[SPECIFICATION.md](./SPECIFICATION.md), этапные спецификации в [specs/](./specs/).
Подробная справка — [docs/reference.md](./docs/reference.md).

## Основные ценности

- **Default deny и tenant isolation**: владелец ресурса определяется сервером из
  токена/сессии/гранта, а не из тела запроса; роли и scopes на каждом endpoint/tool.
- **Безопасность по умолчанию**: секреты только в хэшах/вне логов; bundle никогда
  не исполняется на сервере; fail-closed TLS и on-demand сертификаты.
- **Простота эксплуатации**: запуск двумя бинарниками (`hosting-server` + `hosting`)
  и одним каталогом данных; restore из внешнего бэкапа.
- **Переносимость данных**: экспорт сайта/установки, совместимость в пределах major.
- **Открытость**: AGPL-3.0-only для Core, Apache-2.0 для спецификаций/схем
  ([лицензии](docs/reference.md#лицензирование), [NOTICE](./NOTICE),
  [ADR-0001](docs/adr/0001-license.md)).

Полный список инвариантов — [CONSTITUTION.md](./CONSTITUTION.md); границы и
ограничения — [docs/reference.md](./docs/reference.md#известные-ограничения).

## Этапы и тестовое покрытие

Разработка ведётся этапами, каждый закрыт автоматическими интеграционными
тестами в [tests/](./tests/):

| Этап | Spec | Тесты |
| --- | --- | --- |
| 001 Foundation | [specs/001-foundation](./specs/001-foundation/spec.md) | A001-02…A001-10 |
| 002 Hosting | [specs/002-hosting](./specs/002-hosting/spec.md) | A002-01…A002-07 |
| 003 Data | [specs/003-data](./specs/003-data/spec.md) | A003-01…A003-09 |
| 004 MCP | [specs/004-mcp](./specs/004-mcp/spec.md) | A004-01…A004-11 |
| 005 Forms | [specs/005-forms](./specs/005-forms/spec.md) | A005 |
| 006 Operations | [specs/006-operations](./specs/006-operations/spec.md) | A006 |
| 007 Release | [specs/007-release](./specs/007-release/spec.md) | A007 |
| 008 Self-contained | [specs/008-self-contained](./specs/008-self-contained/spec.md) | A008 |
| 009 Agent knowledge | [specs/009-agent-knowledge](./specs/009-agent-knowledge/spec.md) | A009 |

Локальная проверка перед PR — `go test ./...` (unit + интеграционные) и
`scripts/ci.sh` (gofmt, vet, race, govulncheck, release gates, smoke).

## Как быстро запустить

### Bare-metal (рекомендуется)

Два бинарника без Docker/Compose/Caddy:

```bash
# скачать релиз linux/amd64+arm64 → распаковать → установить бинарники
sudo install -m 0755 <...>/hosting-server /usr/local/bin/hosting-server
sudo install -m 0755 <...>/hosting           /usr/local/bin/hosting

export DATA_DIR=/var/lib/mcp-hosting HTTP_ADDR=127.0.0.1:8080
hosting init --data-dir "$DATA_DIR"
hosting-server &
hosting bootstrap --json          # печатает admin-токен один раз
```

### Публичный HTTPS

```bash
TLS_ENABLE=1 ACME_EMAIL=ops@example.com \
SITE_BASE_DOMAIN=example.com MANAGEMENT_HOSTS=admin.example.com \
PUBLIC_SCHEME=https PUBLIC_PORT=443 \
  hosting-server
```

### Docker Compose (local, deprecated)

```bash
docker compose -f deploy/compose.yaml up -d --build --wait
docker compose -f deploy/compose.yaml exec -T core /hosting bootstrap --json
```

---

Пошагово и подробнее: [docs/quickstart.md](./docs/quickstart.md),
runbook `bare-metal` — [docs/runbooks/bare-metal.md](./docs/runbooks/bare-metal.md),
Ubuntu 22.04 (self-contained TLS или nginx) — [docs/runbooks/ubuntu-22.04-nginx.md](./docs/runbooks/ubuntu-22.04-nginx.md).

## Документация

- Справка (API, Data, конфигурация, лимиты): [docs/reference.md](./docs/reference.md)
- Быстрый старт: [docs/quickstart.md](./docs/quickstart.md)
- Runbooks: [docs/runbooks/](./docs/runbooks/) (bare-metal, restore, upgrade, Ubuntu 22.04)
- Решения (ADR): [docs/adr/](./docs/adr/)
- Совместимость: [docs/COMPATIBILITY.md](./docs/COMPATIBILITY.md)
- Вклад: [CONTRIBUTING.md](./CONTRIBUTING.md)
- Лицензии: [LICENSE](./LICENSE) (Core AGPL-3.0), [LICENSE-APACHE-2.0](./LICENSE-APACHE-2.0) (спеки/схемы)