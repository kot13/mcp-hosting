# Runbook: установка и запуск (два бинарника)

Этап 008 (ADR-0030) делает платформу самодостаточной: запуск требует только два
бинарника (`hosting-server` и `hosting`) плюс `hosting-render-worker` и каталога данных. Это единственный
поддерживаемый способ установки: copy-and-run, без внешних рантаймов и TLS-прокси.

## Предварительные условия

- Linux amd64/arm64 (Ubuntu 22.04+ поддерживается; проверить `hosting version`).
- Бинарники `hosting-server`, `hosting` и `hosting-render-worker` в одном
  каталоге, с `+x`. Рендер-воркер — отдельный процесс, который Core запускает на
  каждый рендер динамической страницы и убивает по дедлайну; путь к нему задаёт
  `RENDER_WORKER_PATH`.
- Свободный порт для управляющего HTTP (по умолчанию `8080`, loopback).
- Для публичного HTTPS: порты `80` и `443`, DNS A/AAAA на IP сервера, ACME-email.

Для публикации на собственном домене с HTTPS см. [publication.md](publication.md):
конфигурация `config.json`, systemd unit с `CAP_NET_BIND_SERVICE`, bootstrap и
диагностика. Ниже — основной запуск и особенности эксплуатации.

## 1. Каталог данных и переменные окружения

```bash
mkdir -p /var/lib/mcp-hosting
export DATA_DIR=/var/lib/mcp-hosting
export HTTP_ADDR=127.0.0.1:8080
export MANAGEMENT_HOSTS=localhost,127.0.0.1     # production: ваш admin-домен
export SITE_BASE_DOMAIN=localhost                # production: sites.example.org
export PUBLIC_SCHEME=http
export PUBLIC_PORT=8080
```

Базовый запуск — локальный HTTP-профиль без TLS и DNS (как этапы 001/002):

```bash
hosting init --data-dir "$DATA_DIR"
hosting-server                        # или оформить как systemd unit
hosting bootstrap --json              # печатает admin-токен один раз
```

## 2. Публичный HTTPS (TLS внутри Core, CertMagic)

Public-профиль задаёт **полный** блок переменных — не только TLS-параметры: здесь же
заменяются локальные значения и задаются production OAuth endpoints. Переменные
задать и **перезапустить** `hosting-server`:

```bash
export TLS_ENABLE=true
export TLS_LISTEN_ADDR=0.0.0.0:443
export HTTP_LISTEN_ADDR=0.0.0.0:80
export ACME_EMAIL=ops@example.com
export ACME_CA=https://acme-v02.api.letsencrypt.org/directory   # или staging для теста

# Заменить локальные значения на публичные origin:
export PUBLIC_SCHEME=https
export PUBLIC_PORT=443
export MANAGEMENT_HOSTS=admin.example.org
export SITE_BASE_DOMAIN=sites.example.org
export OAUTH_ISSUER=https://admin.example.org
export OAUTH_RESOURCE=https://admin.example.org/mcp
```

- `:80` обслуживает только ACME http-01 challenge и перенаправление на HTTPS;
  сам сайт по HTTP не раздаётся (`PUBLIC_SCHEME=https`).
- Сертификаты выпускаются **on-demand** для: management host (`admin.example.org`),
  slug-сайтов `<slug>.sites.example.org` с активным релизом, и custom-доменов в
  состоянии `verified|provisioning_tls|active` с активным релизом (fail-closed;
  перебор SNI не приводит к ACME-запросу).
- CertMagic-кэш ключей/сертификатов/ACME-аккаунта лежит в `$DATA_DIR/certs`
  (`ACME_STORAGE_DIR` меняет путь — тогда укажите тот же путь в резервной копии).
  Права каталога ключей — `0700`, бекап каталога `$DATA_DIR` восстанавливает HTTPS
  без перевыпуска.

## 3. Порты 80/443 и привилегии (bare-metal)

Слушатель `:80`/`:443` требует capability `CAP_NET_BIND_SERVICE`. Без неё бинарник
**не стартует на этих портах честно** (exit 1 с понятной ошибкой), а не молчит.

Вариант A — setcap на бинарник (переживает перезапуск до пересборки):

```bash
sudo setcap 'cap_net_bind_service=+ep' /usr/local/bin/hosting-server
```

Вариант B — systemd socket-activation (предпочтительный, без поднятия привилегий
самого процесса). Пример `mcp-hosting.socket`:

```ini
[Socket]
ListenStream=80
ListenStream=443
[Install]
WantedBy=sockets.target
```

и `mcp-hosting.service`, принимающий сокеты через `--`/`SD_LISTEN_FDS` (описать
`SYSTEMD_FDS`-совместимый запуск в будущей версии; сейчас используйте setcap).

> Local-профиль (`TLS_ENABLE=false`) не трогает 80/443 и не требует привилегий.
> В systemd всё делается декларативно: `AmbientCapabilities=CAP_NET_BIND_SERVICE`
> в unit (см. [publication.md](publication.md#3-запуск-через-systemd)) — setcap не
> нужен и не слетает при обновлении бинарника.

## 3a. Первичная инициализация

```bash
sudo -u www-user hosting init --data-dir /var/lib/mcp-hosting
sudo -u www-user hosting bootstrap --json
```

`bootstrap` **один раз** выводит административный токен (`token`) и, при наличии,
пароль Portal-администратора: сохраните токен сразу. Все операторские команды
выполняются от пользователя, под которым работает сервис, иначе CLI не откроет
`platform.sqlite` (`sqlite: ping: unable to open database file (14)`):

```bash
sudo -u www-user hosting account create --name <org>
sudo -u www-user hosting token create --account <account_id> --scope sites:read,sites:write
```

После этого `https://<management-host>/portal` — панель, `https://<management-host>/mcp` —
OAuth-вход MCP-клиентов.

## 4. Повседневная эксплуатация

- Проверка: `hosting doctor --json`, `hosting status --url http://127.0.0.1:8080`,
  `hosting healthcheck --url http://127.0.0.1:8080/readyz --host localhost`.
- Агент/панель: тот же management origin; connect MCP через OAuth на `https://<management>`.
- Бекап: один каталог `$DATA_DIR` (СУБД + certs). `hosting backup create` +
  внешний target — как в [restore.md](restore.md).

### Обновление

Обновление = pre-upgrade snapshot → замена двух бинарников → `systemctl restart`.
Миграции БД применяются автоматически при старте `hosting-server`. Полная
пошаговая процедура и откат — в [upgrade.md](upgrade.md).

## 5. Совместимость с прежними конфигурациями

Прежние контейнерные профили установки удалены (ADR-0030). После перехода на
два бинарника:

1. Данные переносятся целиком: `platform.sqlite` и подкаталоги из прежнего
   каталога данных копируются в `$DATA_DIR` (сервис не должен быть запущен).
2. Переменные прежнего профиля (`TLS_ASK_TOKEN`, `TLS_ASK_REQUIRE_PROXY`,
   `TLS_ASK_HOSTS`) больше не нужны: секрета ask-эндпоинта нет, TLS выпускается
   in-process. Для совместимости старых env-файлов они принимаются как no-op.
3. Запустить `hosting-server` как в п. 2–3 и проверить `hosting doctor --json`
   (нет `migration_error`, `bootstrapped=true`).

## 6. Диагностика

- `hosting-server` не слушает 80/443 при `TLS_ENABLE=true` → проверьте setcap или
  `AmbientCapabilities=CAP_NET_BIND_SERVICE` в systemd unit; для локальной
  проверки запустите с `TLS_LISTEN_ADDR=127.0.0.1:8443`.
- Ошибка bind :80/:443 → порты заняты другим сервисом или нет capability на
  привилегированный порт (`ss -ltnp | grep -E ':80|:443'`).
- Сертификат не выпускается → домен не в `active`/не подтверждён DNS TXT; смотрите
  логи (fail-closed `tls_decision_denied`), повторный `verify_domain` идемпотентен.
- Лог запуска — `platform_starting` с перечнем listeners; отказ листenerа — exit 1.