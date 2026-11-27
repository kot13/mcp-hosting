# Быстрый старт

Подробные сценарии запуска. Краткая версия — в [README](../README.md);
runbooks по эксплуатации — в [runbooks/](runbooks/).

- [Bare-metal (два бинарника, без Docker)](#bare-metal-два-бинарника-без-docker)
- [Ubuntu 22.04 + self-contained TLS / nginx](#ubuntu-2204--self-contained-tls--nginx)
- [Docker Compose (deprecated)](#docker-compose-deprecated)
- [Локальная разработка (из исходников)](#локальная-разработка)
- [Установка одной командой (007)](#установка-одной-командой-007)

---

## Bare-metal (два бинарника, без Docker)

Рекомендуемый способ запуска (ADR-0030). Два бинарника `hosting-server` и `hosting`
плюс каталог данных, без Docker/Compose/Caddy.

```bash
# Скачать релиз (пример v0.1.5, amd64)
VERSION=0.1.5; ARCH=amd64
curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
  "https://github.com/<owner>/<repo>/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz"
sha256sum -c "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"

sudo install -m 0755 <extracted>/bin/hosting-server /usr/local/bin/hosting-server
sudo install -m 0755 <extracted>/bin/hosting           /usr/local/bin/hosting

export DATA_DIR=/var/lib/mcp-hosting HTTP_ADDR=127.0.0.1:8080
hosting init --data-dir "$DATA_DIR"
hosting-server &
hosting bootstrap --json          # печатает admin-токен один раз
```

Полный путь (systemd, каталоги, права) — [runbook bare-metal](runbooks/bare-metal.md).
Публичный HTTPS добавляется флагами `TLS_ENABLE=1`, `ACME_EMAIL`, `ACME_CA` и
портами 80/443. Smokes без Docker: `scripts/smoke-bare-metal.sh`.

---

## Ubuntu 22.04 + self-contained TLS / nginx

Готовые пошаговые инструкции для конкретной машины на домене `demostage.ru`:

- **Self-contained TLS** (nginx отключён, без certbot): см.
  [runbooks/ubuntu-22.04-nginx.md](runbooks/ubuntu-22.04-nginx.md), основной вариант.
- **Через nginx** (внешний reverse-proxy): там же, раздел «Альтернатива».

---

## Docker Compose (deprecated)

> Compose/Caddy-профиль сохранён рабочим, но больше не развивается и будет удалён
> в следующем major; рекомендуемый путь — bare-metal выше.

Нужны Docker Engine и Compose v2 (local-профиль, loopback-HTTP через Caddy). Для
публичного HTTPS используйте bare-metal.

```bash
docker compose -f deploy/compose.yaml up -d --build --wait
curl -fsS -H 'Host: localhost' http://localhost:8080/healthz
curl -fsS -H 'Host: localhost' http://localhost:8080/readyz

# Один раз: installation admin и его токен (сохраните токен)
docker compose -f deploy/compose.yaml exec -T core /hosting bootstrap --json
```

Остановка: `docker compose -f deploy/compose.yaml down` (данные в volume
`platform_data`; `-v` удаляет их).

---

## Локальная разработка

```bash
go build -o bin/hosting-server ./cmd/server
go build -o bin/hosting ./cmd/cli

export DATA_DIR="$PWD/data"
./bin/hosting init
./bin/hosting bootstrap --json          # один раз; сохраните token
./bin/hosting-server                    # 127.0.0.1:8080, метрики 127.0.0.1:9090
```

```bash
export DATA_DIR="$PWD/data"
./bin/hosting account create --name "Bike Store" --json
./bin/hosting token create --account acc_... --scope sites:read,sites:write --expires 720h --json
./bin/hosting bundle validate ./my-site
./bin/hosting deploy ./my-site --site site_... --api http://localhost:8080 --token "$TOKEN"
```

Локальные origins: management `http://localhost:8080`, сайты
`http://<slug>.localhost:8080`.

---

## Установка одной командой (007)

```bash
# Из проверенного release bundle (после sha256sum -c SHA256SUMS)
./install.sh                    # local: http://localhost:8080, без DNS/S3/SMTP/LLM
sudo ./install.sh --domain example.org --management admin.example.org   # public: 80/443
docker compose --project-name mcp-hosting exec -T core /hosting bootstrap --json
```

`install.sh` не меняет firewall/DNS/системные пакеты; при отсутствии Docker
объясняет установку. CLI: `status`, `doctor`, `version`; upgrade — `./install.sh --upgrade`.
> Примечание (ADR-0030): Compose/`install.sh`-профиль помечен deprecated в пользу
> bare-metal «два бинарника»; сохранён рабочим до следующего major.