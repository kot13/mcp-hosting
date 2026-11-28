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
# Скачать релиз (пример v0.1.7, amd64)
VERSION=0.1.7; ARCH=amd64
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
портами 80/443. Сквозная проверка двух бинарников — `scripts/smoke-bare-metal.sh`.

---

## Публикация на своём домене с HTTPS

Пошаговый runbook для конкретной машины на домене `demostage.ru`:
[runbooks/publication.md](runbooks/publication.md) — `config.json`, systemd unit
с `CAP_NET_BIND_SERVICE`, bootstrap, диагностика. TLS терминирует сам
`hosting-server` (CertMagic, Let's Encrypt on-demand).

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
