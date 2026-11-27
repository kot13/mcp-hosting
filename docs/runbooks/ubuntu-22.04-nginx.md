# Runbook: запуск на Ubuntu 22.04 без Docker

Цель: запустить платформу на Ubuntu 22.04 **без Docker** на домене `demostage.ru`.

**Основной вариант (рекомендуемый)** — self-contained TLS: HTTPS терминирует сам
сервис через Let's Encrypt (certmagic), **nginx отключён**, **certbot не нужен**.

**Альтернативный вариант** — если nginx оставить (внешний reverse-proxy); описан в
конце.

Архитектура (ADR-0030): два Go-бинарника — `hosting-server` (ядро) и `hosting`
(CLI оператора) — и каталог данных.

- Панель управления (Account Portal + MCP): `https://demostage.ru`
- Сайты пользователей: `https://<slug>.demostage.ru`

---

## 0. Предварительные условия

- Ubuntu 22.04, архитектура amd64 (или arm64).
- **Основной вариант**: порты `80` и `443` свободны (nginx остановлен/отключён),
  DNS A/AAAA `demostage.ru` и `*.demostage.ru` указывают на IP сервера.
- **Альтернативный вариант**: работает nginx с HTTPS-сертификатом для
  `demostage.ru` и wildcard `*.demostage.ru`; свободный loopback-порт `8080`.

> `HTTP-01`-challenge Let's Encrypt не выдаёт wildcard `*.demostage.ru`. Это не
> мешает: сервис выпускает сертификат **on-demand для каждого** `<slug>.demostage.ru`
> при первом обращении к опубликованному сайту, без wildcard.

---

## 1. Скачать бинарники

С последнего релиза `https://github.com/kot13/mcp-hosting/releases/latest`
скачайте архив под вашу архитектуру (amd64):

```bash
VERSION=0.1.5
ARCH=amd64
curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
  "https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz"
curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256" \
  "https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"
sha256sum -c "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"
```

Распаковать в системный каталог:

```bash
sudo mkdir -p /opt/mcp-hosting
sudo tar -xzf "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
  -C /opt/mcp-hosting --strip-components=1
sudo install -m 0755 /opt/mcp-hosting/bin/hosting-server /usr/local/bin/hosting-server
sudo install -m 0755 /opt/mcp-hosting/bin/hosting           /usr/local/bin/hosting
```

Проверка:

```bash
hosting version
```

---

## 2. Каталог данных и конфигурация

```bash
sudo mkdir -p /var/lib/mcp-hosting
sudo chown -R www-user:www-user /var/lib/mcp-hosting
```

Пишем файл конфигурации `/var/lib/mcp-hosting/config.json` (предпочтительный
способ — JSON, не разбросанные env-переменные в systemd):

```bash
sudo tee /var/lib/mcp-hosting/config.json >/dev/null <<'JSON'
{
  "data_dir": "/var/lib/mcp-hosting",
  "http_addr": "127.0.0.1:8080",
  "operator_addr": "127.0.0.1:9090",
  "management_hosts": ["demostage.ru"],
  "site_base_domain": "demostage.ru",
  "public_scheme": "https",
  "public_port": 443,
  "tls_enable": true,
  "tls_listen_addr": "0.0.0.0:443",
  "http_listen_addr": "0.0.0.0:80",
  "acme_email": "ops@demostage.ru",
  "acme_ca": "https://acme-v02.api.letsencrypt.org/directory",
  "oauth_issuer": "https://demostage.ru",
  "oauth_resource": "https://demostage.ru/mcp",
  "account_registration": "invite",
  "log_level": "info"
}
JSON
```

Пояснения ключевых полей:

| Ключ | Значение | Смысл |
|---|---|---|
| `management_hosts` | `["demostage.ru"]` | только этот Host считается панелью управления |
| `site_base_domain` | `demostage.ru` | сайты = `<slug>.demostage.ru` |
| `public_scheme` / `public_port` | `https` / `443` | формирует публичные URL сайтов |
| `tls_enable` | `true` | встроенный TLS через Let's Encrypt (certmagic), без certbot |
| `tls_listen_addr` / `http_listen_addr` | `0.0.0.0:443` / `0.0.0.0:80` | публичные HTTPS- и HTTP(ACME+редирект)-листенеры |
| `acme_email` | `ops@demostage.ru` | обязателен для production Let's Encrypt (контакт для expiry/abuse) |
| `acme_ca` | production URL | ACME directory; можно временно staging для теста |
| `oauth_issuer` / `oauth_resource` | `https://demostage.ru[/mcp]` | публичные origin для OAuth MCP |

> При `tls_enable=true` сертификаты и ключи хранятся в `$DATA_DIR/certs`
> (права `0700`) и перевыпускаются автоматически. Выпуск **on-demand, fail-closed**
> — только для `demostage.ru` и slug-сайтов/custom-доменов с активным релизом.

> `http_addr` остаётся `127.0.0.1:8080` (внутренний listener ядра — для
> healthcheck/локальных операций); публичный трафик идёт на :80/:443.

---

## 3. Запуск через systemd

Создаём unit `/etc/systemd/system/mcp-hosting.service`:

```bash
sudo tee /etc/systemd/system/mcp-hosting.service >/dev/null <<'UNIT'
[Unit]
Description=MCP-native Hosting Core
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=www-user
Group=www-user
# Конфигурация читается из /var/lib/mcp-hosting/config.json (путь по умолчанию).
Environment=CONFIG_FILE=/var/lib/mcp-hosting/config.json
ExecStart=/usr/local/bin/hosting-server
Restart=on-failure
RestartSec=3
# Данные + сертификаты должны быть доступны процессу.
WorkingDirectory=/var/lib/mcp-hosting
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/mcp-hosting

# Запись в $DATA_DIR/certs и приём TLS-подключений.
AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=multi-user.target
UNIT
```

> Сервис слушает привилегированные порты 80/443 не от root. Права на bind
> даются capability `CAP_NET_BIND_SERVICE`. Способа два, выберите один:
>
> - **systemd** (`AmbientCapabilities=CAP_NET_BIND_SERVICE`, выше) — сбрасывается
>   при пересборке не нужно, переживает обновления бинарника. **Рекомендуется.**
> - либо `sudo setcap 'cap_net_bind_service=+ep' /usr/local/bin/hosting-server`
>   (слетает при пересборке/переустановке бинарника — повторить после обновления).

Запуск:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now mcp-hosting
sudo systemctl status mcp-hosting --no-pager
```

Проверка готовности:

```bash
hosting healthcheck --url http://127.0.0.1:8080/readyz --host demostage.ru
# ready: status=200 ...
```

---

## 4. Первичная инициализация и bootstrap

```bash
sudo -u www-user hosting init --data-dir /var/lib/mcp-hosting
sudo -u www-user hosting bootstrap --json
```

`bootstrap` **один раз** выведет административный токен (`token`) и (при наличии)
пароль Portal-администратора. Сохраните токен сразу — он больше не показывается.

Дальше — создать владельца и рабочие токены (как и в runbook `bare-metal.md`).
Все операторские команды выполняются от того же пользователя, от которого
работает сервис, иначе CLI не откроет `platform.sqlite` (ошибка
`sqlite: ping: unable to open database file (14)`):

```bash
sudo -u www-user hosting account create --name <org>
sudo -u www-user hosting token create --account <account_id> --scope sites:read,sites:write
```

После этого откройте `https://demostage.ru/portal`, войдите администратором
Portal и подключайте MCP-клиентов через OAuth на `https://demostage.ru/mcp`.

---

## 5. Проверка и эксплуатация

```bash
sudo -u www-user hosting doctor --json                       # конфиг, БД, миграции, диск, backup
sudo -u www-user hosting status --url http://127.0.0.1:8080  # живой запрос статуса
sudo systemctl status mcp-hosting                            # логи: journalctl -u mcp-hosting -f
```

Создание и публикация сайта (coding agent): после выдачи owner-токена публикуйте
сайт — он станет доступен на `https://<slug>.demostage.ru`, а сертификат
выпустится автоматически при первом обращении.

```bash
export HOSTING_API_URL=https://demostage.ru
export HOSTING_API_TOKEN=<owner_token>
sudo -u www-user hosting deploy ./site --site <site_id>
```

Бекап: один каталог `$DATA_DIR` (СУБД + сертификаты). Рекомендуется настроить
`BACKUP_EXTERNAL_DIR`/`BACKUP_KEY` и выносить копию вовне — см.
[restore.md](restore.md).

Обновление до новой версии — замена двух бинарников и `systemctl restart`
(миграции применяются автоматически): полная процедура и откат в
[upgrade.md](upgrade.md).

---

## 6. Диагностика (self-contained TLS)

| Симптом | Причина / решение |
|---|---|
| Панель не открывается по `https://demostage.ru` | `management_hosts` не содержит `demostage.ru`; либо порты 80/443 заняты (nginx не отключён) |
| `doctor` показывает `bootstrapped=false` | не выполнен `hosting bootstrap` |
| Сайты `*.demostage.ru` не работают | проверьте `site_base_domain=demostage.ru` и A/AAAA `*.demostage.ru`; сертификат выпускается только для сайта с активным релизом |
| Ядро не стартует (exit 1) | `config.json` не проходит валидацию — смотрите стартовый лог; самая частая причина: отсутствует `acme_email` |
| Ошибка bind :80/:443 | capability `CAP_NET_BIND_SERVICE` не применён, либо порты заняты nginx |
| Сертификат не выпускается | домен не в `active`/DNS не подтверждён; в логах `tls_decision_denied` — порт 80 недоступен для ACME http-01 |
| Не нужен nginx/certbot | так и есть: это self-contained режим, внешний TLS-терминатор не требуется |

См. также основной runbook: [docs/runbooks/bare-metal.md](bare-metal.md).

---

# Альтернатива: HTTPS через nginx (внешний reverse-proxy)

Если nginx нужно оставить (например, он обслуживает другие сайты), ядро можно
запустить у него за спиной. Тогда **не** включайте `tls_enable`; вместо этого
используйте `allow_external_proxy`.

## A. Отличия в конфигурации

Вместо блока TLS в `/var/lib/mcp-hosting/config.json`:

```json
{
  "public_scheme": "https",
  "public_port": 443,
  "allow_external_proxy": true,
  "trusted_proxy_cidrs": ["127.0.0.1/32"],
  "oauth_issuer": "https://demostage.ru",
  "oauth_resource": "https://demostage.ru/mcp"
}
```

и **убрать** `tls_enable`, `tls_listen_addr`, `http_listen_addr`, `acme_email`,
`acme_ca`. `http_addr` остаётся `127.0.0.1:8080`.

> Валидация запрещает `public_scheme=https` без `tls_enable` и без
> `allow_external_proxy`; здесь включаем `allow_external_proxy`, а TLS
> терминирует nginx. `trusted_proxy_cidrs=127.0.0.1/32` — ядро доверяет
> `X-Forwarded-*` только от локального nginx.

## B. Конфигурация nginx

`/etc/nginx/sites-available/mcp-hosting`:

```nginx
# Панель управления (management) + MCP
server {
    listen 443 ssl http2;
    server_name demostage.ru;

    ssl_certificate     /etc/letsencrypt/live/demostage.ru/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/demostage.ru/privkey.pem;

    client_max_body_size 256m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Host  $host;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout  120s;
        proxy_send_timeout  120s;
        # MCP Streamable HTTP требует WebSocket-upgrade
        proxy_set_header Upgrade    $http_upgrade;
        proxy_set_header Connection $http_upgrade;
    }
}

# Публичные сайты: <slug>.demostage.ru
server {
    listen 443 ssl http2;
    server_name *.demostage.ru;

    ssl_certificate     /etc/letsencrypt/live/demostage.ru/fullchain.pem; # wildcard
    ssl_certificate_key /etc/letsencrypt/live/demostage.ru/privkey.pem;

    client_max_body_size 256m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Host  $host;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout  120s;
        proxy_send_timeout  120s;
    }
}

# HTTP → HTTPS
server {
    listen 80;
    server_name demostage.ru *.demostage.ru;
    return 301 https://$host$request_uri;
}
```

Активация:

```bash
sudo ln -s /etc/nginx/sites-available/mcp-hosting /etc/nginx/sites-enabled/
sudo nginx -t
sudo systemctl reload nginx
```

> Ядро классифицирует запросы по `Host` через `X-Forwarded-Host` (доверяемому
> только от `127.0.0.1`). Без `X-Forwarded-Host` панель и сайты не определятся.
>
> Без wildcard-сертификата замените `server_name *.demostage.ru` на явные
> `server_name` для каждого сайта со своим сертификатом.

## C. systemd без capability

В nginx-варианте ядро не слушает :80/:443, поэтому `AmbientCapabilities` не нужен;
unit совпадает с п. 3, но без строки `AmbientCapabilities=CAP_NET_BIND_SERVICE`.