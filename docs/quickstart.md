# Быстрый старт

Подробные сценарии запуска. Краткая версия — в [README](../README.md);
runbooks по эксплуатации — в [runbooks/](runbooks/).

- [Bare-metal (два бинарника)](#bare-metal-два-бинарника)
- [Публикация на своём домене с HTTPS](#публикация-на-своём-домене-с-https)
- [Локальная разработка (из исходников)](#локальная-разработка)

---

## Bare-metal (два бинарника)

Единственный поддерживаемый способ запуска (ADR-0030): два бинарника
`hosting-server` и `hosting` плюс каталог данных.

```bash
VERSION=0.4.1
ARCH=amd64  # или arm64
BUNDLE="mcp-hosting-${VERSION}-linux-${ARCH}"
DOWNLOAD="https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}"
curl -fLO "$DOWNLOAD/$BUNDLE.tar.gz"
curl -fLO "$DOWNLOAD/$BUNDLE.tar.gz.sha256"
sha256sum -c "$BUNDLE.tar.gz.sha256"
tar -xzf "$BUNDLE.tar.gz"

sudo install -m 0755 "$BUNDLE/bin/hosting-server" /usr/local/bin/hosting-server
sudo install -m 0755 "$BUNDLE/bin/hosting" /usr/local/bin/hosting

export DATA_DIR=/var/lib/mcp-hosting HTTP_ADDR=127.0.0.1:8080
hosting init --data-dir "$DATA_DIR"
hosting-server &
hosting bootstrap --json          # печатает admin-токен один раз
```

Полный путь (systemd, каталоги, права) — [runbook bare-metal](runbooks/bare-metal.md).
Публичный HTTPS добавляется флагами `TLS_ENABLE=1`, `ACME_EMAIL`, `ACME_CA` и
портами 80/443. Сквозная проверка двух бинарников — `scripts/smoke-bare-metal.sh`.

---

## Публикация на своём домене с HTTPS

Пошаговый runbook для конкретной машины на домене `demostage.ru`:
[runbooks/publication.md](runbooks/publication.md) — `config.json`, systemd unit
с `CAP_NET_BIND_SERVICE`, bootstrap, диагностика. TLS терминирует сам
`hosting-server` (CertMagic, Let's Encrypt on-demand).

---

## Локальная разработка

Требуется только Go 1.26.12+ (CGO не нужен). Краткая версия — в
[README](../README.md#локальный-запуск-из-исходников).

### Сборка и первый запуск

```bash
go build -o bin/hosting-server ./cmd/server
go build -o bin/hosting ./cmd/cli

export DATA_DIR="$PWD/data"             # локальный каталог, в .gitignore
./bin/hosting init
./bin/hosting bootstrap --json          # один раз; сохраните token и пароль портала
./bin/hosting-server                    # HTTP 127.0.0.1:8080, operator/metrics 127.0.0.1:9090
./bin/hosting healthcheck               # GET /readyz → ready
```

`init` создаёт каталог данных и проверяет права на запись; миграции применяет
`bootstrap`, он же создаёт installation admin и печатает admin-токен
(`token_visible_once: true`) и credentials портала. Повторный `bootstrap`
завершается с кодом 1, ничего не меняя.

### Проверка, токен и сайт

```bash
export HOSTING_API_URL=http://127.0.0.1:8080
export HOSTING_API_TOKEN="<admin-токен из bootstrap>"

./bin/hosting sites list --json                  # → []
./bin/hosting account create --name "Bike Store" --json
./bin/hosting token create --account acc_... --scope sites:read,sites:write --expires 720h --json

# сайт создаётся через Management API (Host: localhost — management origin)
curl -X POST -H "Host: localhost" -H "Authorization: Bearer $HOSTING_API_TOKEN" \
  -H "Content-Type: application/json" -d '{"name":"Demo","slug":"demo"}' \
  http://127.0.0.1:8080/management/v1/sites     # → site_...

./bin/hosting bundle validate ./my-site
./bin/hosting deploy ./my-site --site site_...
curl -H "Host: demo.localhost" http://127.0.0.1:8080/
```

- Management origin — `http://localhost:8080` / `127.0.0.1:8080` (другой `Host`
  отклоняется, это default deny); сайты — `http://<slug>.localhost:8080`
  (в URLs релиза порт — из `PUBLIC_PORT`); портал — `http://localhost:8080/portal`.
- MCP: `http://localhost:8080/mcp` (OAuth 2.1 обязателен) или stdio-bridge
  `./bin/hosting mcp serve --api http://127.0.0.1:8080` с OAuth access token в `HOSTING_API_TOKEN`.
- Локальный профиль: `TLS_ENABLE=0`, `PUBLIC_SCHEME=http`; остальные
  переменные — [reference: конфигурация](reference.md#конфигурация).
- Сброс: остановить `hosting-server` и удалить `data/`.
- Сквозная проверка на чистом каталоге: `scripts/smoke-bare-metal.sh`
  (собирает бинарники, поднимает сервер, публикует сайт, перезапускает);
  unit/integration — `go test ./...`; перед PR — `scripts/ci.sh`.

## Проверить доставку события формы

1. Для Telegram или Webhook попросите агента вызвать `integrations_secret_prepare` с ID сайта, именем секрета и типом `telegram` или `webhook`. Откройте полученную ссылку и введите значение в портале хостинга. После ответа `configured` используйте выданную ссылку `secret:<name>` в настройках интеграции. Для Email оператор настраивает SMTP. [Справка по интеграциям](reference.md#events--integrations-012)
2. В рабочую форму добавьте подписку `form.submitted` в `backend/integrations.json` и укажите этот путь в `manifest.backend.integrations`. Опубликуйте релиз обычным сценарием из `get_development_contract`.
3. В MCP с доступом к сайту вызовите `integrations_list` с `site_id` и проверьте доступность цели. Вызовите `integrations_test` с `site_id` и `integration_id`, затем подтвердите синтетическую пробу повторным вызовом с полученным `confirm_token`.
4. Отправьте форму с тестовыми данными. В `integration_deliveries_list` проверьте появление записи `form.submitted` и её состояние. Для `failed` вызовите `integration_delivery_retry` с `site_id` и `delivery_id`, проверьте адресата в `impact.target` и подтвердите повтор через `confirm_token`. После смены адресата получите новое подтверждение.
