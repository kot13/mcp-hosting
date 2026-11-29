# Runbook: публикация на своём домене (HTTPS)

Цель: развернуть платформу на Ubuntu 22.04 с собственным доменом (пример —
`demostage.ru`): панель управления — `https://demostage.ru`, сайты пользователей —
`https://<slug>.demostage.ru`.

TLS терминирует сам сервис: CertMagic внутри `hosting-server` выпускает и
продлевает сертификаты через ACME (Let's Encrypt) **on-demand и fail-closed**,
поэтому внешний TLS-терминатор, сопроводительные утилиты и контейнеры не нужны.
Архитектура: два Go-бинарника — `hosting-server` (ядро) и `hosting` (CLI
оператора) — и каталог данных (ADR-0030).

## 0. Предварительные условия

- Ubuntu 22.04, архитектура amd64 (или arm64).
- Порты `80` и `443` свободны и принадлежат `hosting-server`.
- DNS A/AAAA `demostage.ru` и `*.demostage.ru` указывают на IP сервера.
- Для ACME обязателен порт 80 (http-01 challenge) и email владельца домена.

> `HTTP-01`-challenge Let's Encrypt не выдаёт wildcard `*.demostage.ru`. Это не
> мешает: сервис выпускает сертификат **on-demand для каждого** `<slug>.demostage.ru`
> при первом обращении к опубликованному сайту, без wildcard.

Если `demostage.ru` уже занят другим сервисом (например, статической площадкой на
том же сервере), сначала освободите 80/443: проверить занятость —
`sudo ss -ltnp | grep -E ':80|:443'`.

---

## 1. Скачать и установить бинарники

С последнего релиза `https://github.com/kot13/mcp-hosting/releases/latest`
скачайте архив под вашу архитектуру (amd64):

```bash
VERSION=0.1.7
ARCH=amd64   # или arm64
curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
  "https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz"
curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256" \
  "https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"
sha256sum -c "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"
```

Распаковать и установить:

```bash
sudo mkdir -p /opt/mcp-hosting
sudo tar -xzf "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
  -C /opt/mcp-hosting --strip-components=1
sudo install -m 0755 /opt/mcp-hosting/bin/hosting-server /usr/local/bin/hosting-server
sudo install -m 0755 /opt/mcp-hosting/bin/hosting           /usr/local/bin/hosting
hosting version
```

---

## 2. Каталог данных и конфигурация

```bash
sudo useradd --system --create-home --home-dir /var/lib/mcp-hosting www-user  # если пользователя ещё нет
sudo chown -R www-user:www-user /var/lib/mcp-hosting
```

Конфигурация — JSON-файл `/var/lib/mcp-hosting/config.json` (предпочтительнее
разбросанных env-переменных в systemd):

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
| `tls_enable` | `true` | встроенный TLS через Let's Encrypt (CertMagic) |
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

Unit `/etc/systemd/system/mcp-hosting.service`:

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
# Изолированный рендер динамических страниц (ADR-0033 §3). Без этой переменной
# рендер идёт в процессе Core и не может быть прерван по дедлайну.
Environment=RENDER_WORKER_PATH=/usr/local/bin/hosting-render-worker
Environment=RENDER_WORKERS=2
ExecStart=/usr/local/bin/hosting-server
Restart=on-failure
RestartSec=3
# Данные и сертификаты должны быть доступны процессу.
WorkingDirectory=/var/lib/mcp-hosting
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/mcp-hosting

# Приём TLS-подключений на :80/:443 без запуска от root.
AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=multi-user.target
UNIT
```

`AmbientCapabilities=CAP_NET_BIND_SERVICE` — рекомендуемый способ дать право на
привилегированные порты: setcap на бинарник не нужен и не слетает при обновлении.

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now mcp-hosting
sudo systemctl status mcp-hosting --no-pager
hosting healthcheck --url http://127.0.0.1:8080/readyz --host demostage.ru
# ready: status=200 ...
```

Первичная инициализация и bootstrap — п. 3a в [bare-metal.md](bare-metal.md).
После этого панель: `https://demostage.ru/portal`, MCP-вход:
`https://demostage.ru/mcp`.

---

## 4. Проверка и эксплуатация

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
`BACKUP_EXTERNAL_DIR`/`BACKUP_KEY` и выносить копию вовне — см. [restore.md](restore.md).

Обновление до новой версии — замена двух бинарников и `systemctl restart`
(миграции применяются автоматически): полная процедура и откат в
[upgrade.md](upgrade.md).

---

## 5. Диагностика

| Симптом | Причина / решение |
|---|---|
| Панель не открывается по `https://demostage.ru` | `management_hosts` не содержит `demostage.ru`; либо порты 80/443 заняты другим процессом (`ss -ltnp`) |
| `doctor` показывает `bootstrapped=false` | не выполнен `hosting bootstrap` |
| Сайты `*.demostage.ru` не работают | проверьте `site_base_domain=demostage.ru` и A/AAAA `*.demostage.ru`; сертификат выпускается только для сайта с активным релизом |
| Ядро не стартует (exit 1) | `config.json` не проходит валидацию — смотрите стартовый лог; самая частая причина: отсутствует `acme_email` |
| Ошибка bind :80/:443 | capability `CAP_NET_BIND_SERVICE` не применён, либо порты заняты другим процессом |
| Сертификат не выпускается | домен не в `active`/DNS не подтверждён; в логах `tls_decision_denied` — порт 80 недоступен для ACME http-01 |

Внешний TLS-терминатор не требуется: это self-contained режим. Если по каким-то
причинам TLS терминирует чужая инфраструктура, ядро запускается с
`allow_external_proxy: true` и `trusted_proxy_cidrs` (только адреса этого
терминатора), а `tls_enable` и `acme_*` убираются из конфигурации.

См. также основной runbook: [bare-metal.md](bare-metal.md).