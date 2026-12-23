# MCP-native Hosting

> Frontend as Code. Backend as Configuration. Deployment as Artifact. Management as MCP.

## О чём проект

Платформа для размещения статических сайтов и декларативных backend-возможностей
(коллекции, формы, магазин, интеграции событий, медиа, SEO, аналитика) с управлением через MCP и независимым
операторским CLI. Self-hosted, без обязательной регистрации или внешнего облака.

Ключевые свойства:

- **Один Go-процесс** (Core) + CLI, без внешних рантаймов; бинарники статические.
- **Frontend as Code**: готовый статический сайт упаковывается в Website Bundle v1
  и публикуется через pipeline `prepare → upload → validate → publish → rollback`
  с неизменяемыми релизами (CAS) и crash recovery.
- **Backend as Configuration**: коллекции со схемой, публичный Data API, формы,
  Commerce с серверной корзиной и заказами, Events & Integrations, медиа — декларативно, без серверного кода.
- **Management as MCP**: 20+ tools + resources + development contract; OAuth 2.1
  (+ PKCE) обязателен для MCP.
- **Self-contained TLS**: HTTPS через Let's Encrypt (CertMagic) внутри Core —
  сертификаты выпускаются самим сервисом, внешний TLS-терминатор не нужен.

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
| 010 Dynamic pages | [specs/010-dynamic-pages](./specs/010-dynamic-pages/spec.md) | A010 |
| 011 Commerce | [specs/011-commerce](./specs/011-commerce/spec.md) | A011 |
| 012 Events & Integrations | [specs/012-events-integrations](./specs/012-events-integrations/spec.md) | A012 |
| 013 Agent Skills | [specs/013-mcp-agent-skills](./specs/013-mcp-agent-skills/spec.md) | предлагается |

Локальная проверка перед PR — `go test ./...` (unit + интеграционные) и
`scripts/ci.sh` (gofmt, vet, race, govulncheck, release gates).

## Локальный запуск (из исходников)

Нужен только Go 1.26.12+ (CGO не требуется); Node/npm и базы данных нет.

```bash
git clone <repo> && cd mcp-hosting
go build -o bin/hosting-server ./cmd/server
go build -o bin/hosting        ./cmd/cli

export DATA_DIR="$PWD/data"                 # каталог данных (в .gitignore)
./bin/hosting init                          # создаёт каталог данных
./bin/hosting bootstrap --json              # один раз: миграции + admin-токен и пароль портала
./bin/hosting-server &                      # HTTP 127.0.0.1:8080, метрики 127.0.0.1:9090
./bin/hosting healthcheck                   # GET http://127.0.0.1:8080/readyz → ready
```

Дальше — публикация сайта и MCP:

```bash
export HOSTING_API_URL=http://127.0.0.1:8080 HOSTING_API_TOKEN="<admin-токен>"

mkdir -p my-site/public
printf '{"schema_version":1,"name":"Demo","public_dir":"public"}' > my-site/manifest.json
echo '<!doctype html><html><head><title>demo</title></head><body><h1>demo works</h1></body></html>' \
  > my-site/public/index.html

./bin/hosting sites list --json             # пустой список
curl -X POST -H "Host: localhost" -H "Authorization: Bearer $HOSTING_API_TOKEN" \
  -H "Content-Type: application/json" -d '{"name":"Demo","slug":"demo"}' \
  http://127.0.0.1:8080/management/v1/sites # → site_...

./bin/hosting bundle validate my-site
./bin/hosting deploy my-site --site site_...
curl -H "Host: demo.localhost" http://127.0.0.1:8080/
```

- Local origins: management — `http://localhost:8080` (запросы требуют
  `Host: localhost`/`127.0.0.1`), сайты — `http://<slug>.localhost:8080`,
  Account Portal — `http://localhost:8080/portal`.
- MCP: endpoint `http://localhost:8080/mcp` (OAuth обязателен), либо stdio-bridge
  `./bin/hosting mcp serve --api http://127.0.0.1:8080` с OAuth access token в `HOSTING_API_TOKEN`.
- TLS в локальном профиле выключен (`TLS_ENABLE=0`, `PUBLIC_SCHEME=http`);
  остальные переменные — [docs/reference.md](./docs/reference.md#конфигурация).
- Сброс окружения: остановить сервер и удалить `data/`.
- Сквозная проверка двух бинарников на чистом каталоге (build → bootstrap →
  deploy → restart): `scripts/smoke-bare-metal.sh`; тесты — `go test ./...`.
- Перед PR: `scripts/ci.sh` (gofmt, vet, race, govulncheck, release gates).

### Bare-metal (рекомендуется для продакшена)

Два бинарника и каталог данных:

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

---

Пошагово и подробнее: [docs/quickstart.md](./docs/quickstart.md),
runbook `bare-metal` — [docs/runbooks/bare-metal.md](./docs/runbooks/bare-metal.md),
публикация на своём домене с HTTPS — [docs/runbooks/publication.md](./docs/runbooks/publication.md).

## Документация

- Справка (API, Data, конфигурация, лимиты): [docs/reference.md](./docs/reference.md)
- Быстрый старт: [docs/quickstart.md](./docs/quickstart.md)
- Runbooks: [docs/runbooks/](./docs/runbooks/) (bare-metal, publication, restore, upgrade)
- Решения (ADR): [docs/adr/](./docs/adr/)
- Совместимость: [docs/COMPATIBILITY.md](./docs/COMPATIBILITY.md)
- Вклад: [CONTRIBUTING.md](./CONTRIBUTING.md)
- Лицензии: [LICENSE](./LICENSE) (Core AGPL-3.0), [LICENSE-APACHE-2.0](./LICENSE-APACHE-2.0) (спеки/схемы)
