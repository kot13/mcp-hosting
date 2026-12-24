# Runbook: обновление и откат

## Политика

- Обновление допускается только с проверенным pre-upgrade snapshot.
- Обратный откат бинарника разрешён **только** при совместимой схеме БД. Если миграции несовместимы — откат выполняется восстановлением snapshot, а не downgrade.
- Downgrade платформы после применённых несовместимых миграций запрещён.
- Миграции БД применяются **автоматически** при старте `hosting-server`; отдельной команды миграции нет.

Перед откатом на версию без SSR запустите `hosting doctor --check-static-downgrade --json`.
Если есть активные динамические релизы, команда завершится с ошибкой и перечислит
сайты. После проверенного backup переключите их на совместимые статические
релизы и повторите проверку.

Сборки после 0.2.0 запускают SSR-воркер из `hosting-server`.
Если в systemd unit задан `RENDER_WORKER_PATH`, удалите его и выполните
`sudo systemctl daemon-reload` перед перезапуском.

## Обновление до 0.4.1 под systemd

Актуально для запуска двумя бинарниками (`hosting-server` + `hosting`) под
systemd (ADR-0030). См. [bare-metal.md](bare-metal.md).

При обновлении с 0.4.0 применяется миграция `0009`: `platform.sqlite`
получает таблицу `integration_secrets`, `schema_version` становится `9`.
Чтобы настраивать Telegram-токен и Webhook-ключ через портал, владелец или
администратор выдаёт OAuth-клиенту scope `integrations:secrets:write` и
подтверждает его в браузере. PAT и сервисные токены этот scope не получают.
Новые MCP tools — `integrations_secret_prepare` и
`integrations_secret_status`.

Значения, сохранённые через портал, шифруются и находятся в `platform.sqlite`;
их ключ — отдельный `<DATA_DIR>/integration-secrets.key` с правами `0600`.
Если такие значения уже есть, сохраните отдельную защищённую копию ключа до
обновления или переноса: без неё их придётся ввести заново. Существующий
операторский `<DATA_DIR>/integration-secrets.json` продолжает работать и
имеет приоритет. Если обновляетесь с версии ниже 0.4.0, для интеграций также
нужны ранее введённые scope `integrations:read` и `integrations:write`.

Для прямого обновления с версии до 0.1.2 выполните
[проверку активных доменов](#обновление-с-версий-до-012) до перезапуска.

1. Создать и проверить снимок, затем зафиксировать текущую версию.

   ```bash
   DATA_DIR=/var/lib/mcp-hosting
   sudo -u www-user hosting backup create --data-dir "$DATA_DIR"
   BACKUP_ID=backup_id_from_output  # подставьте ID из backup create
   sudo -u www-user hosting backup verify --data-dir "$DATA_DIR" --id "$BACKUP_ID"
   sudo -u www-user hosting version
   sudo -u www-user hosting doctor --data-dir "$DATA_DIR" --json
   ```

2. Скачать release bundle нужной версии и проверить контрольную сумму:

   ```bash
   VERSION=0.4.1
   ARCH=amd64   # или arm64
   cd "$(mktemp -d)"
   curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
     "https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz"
   curl -fL -o "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256" \
     "https://github.com/kot13/mcp-hosting/releases/download/v${VERSION}/mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"
   sha256sum -c "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz.sha256"
   ```

3. Заменить оба бинарника (конфиг `config.json` и каталог данных не трогаются):

   ```bash
   sudo mkdir -p /opt/mcp-hosting
   sudo tar -xzf "mcp-hosting-${VERSION}-linux-${ARCH}.tar.gz" \
     -C /opt/mcp-hosting --strip-components=1
   sudo install -m 0755 /opt/mcp-hosting/bin/hosting-server /usr/local/bin/hosting-server
   sudo install -m 0755 /opt/mcp-hosting/bin/hosting           /usr/local/bin/hosting
   ```

   > Если привилегии на bind :80/:443 давались через
   > `sudo setcap 'cap_net_bind_service=+ep'`, повторите setcap после замены
   > бинарника. В системе, где используется
   > `AmbientCapabilities=CAP_NET_BIND_SERVICE` в systemd unit, ничего делать не
   > нужно (переживает обновление).

4. Перезапустить сервис — миграции применяются при старте:

   ```bash
   sudo systemctl restart mcp-hosting
   ```

5. Проверить:

   ```bash
   sudo -u www-user hosting version
   sudo -u www-user hosting doctor --data-dir "$DATA_DIR" --json
   MANAGEMENT_HOST=admin.example.org  # подставьте управляющий домен
   sudo -u www-user hosting healthcheck --url http://127.0.0.1:8080/readyz --host "$MANAGEMENT_HOST"
   sudo systemctl status mcp-hosting --no-pager
   ```

   Ожидается версия `0.4.1`, в `doctor` — `ready=true`,
   `bootstrapped=true` и `schema_version=9`. В MCP-контракте должна быть
   capability `core.integrations`. При переносе каталога данных
   сохраните `account-invite.key` и `integration-secrets.key`, чтобы ранее
   выданные ссылки-приглашения и секреты интеграций продолжали действовать.

6. Проверить публичный сайт, форму и `get_capabilities` через OAuth-подключение.
   Для динамического каталога откройте листинг и карточку товара. Затем
   проверьте SEO-файлы по действующему публичному адресу:

   ```bash
   SITE_URL=https://catalog.example.org  # подставьте публичный адрес сайта
   curl -fsS "$SITE_URL/robots.txt"
   curl -fsS "$SITE_URL/sitemap.xml"
   ```

   У сгенерированного `robots.txt` первая строка — `User-agent: *`.
   Проверьте домен в директиве `Sitemap` и в элементах `<loc>`.
   Убедитесь, что карта содержит включённые динамические маршруты и URL
   публичных товаров, а скрытые товары отсутствуют. В MCP-контракте должна
   присутствовать capability `core.commerce`, а SDK магазина доступен по
   `/_platform/commerce/v1.js`. Для этапа 012 проверьте наличие capability
   `core.integrations`, tools `integrations_list`/`integration_deliveries_list`
   и при необходимости выполните подтверждённую пробу `integrations_test`.
   В `get_development_contract` поле `integrations.secret_setup.available`
   должно быть `true`, а tools `integrations_secret_prepare` и
   `integrations_secret_status` — доступны при выданном scope
   `integrations:secrets:write`.

## Обновление с версий до 0.1.2

Перед перезапуском проверьте, что у каждого сайта максимум один активный
домен (миграция `0006`, ADR-0032):

```bash
sudo -u www-user sqlite3 /var/lib/mcp-hosting/platform.sqlite \
  "SELECT site_id, COUNT(*) FROM domains WHERE status='active' GROUP BY site_id HAVING COUNT(*)>1;"
```

При наличии строк оставьте по одному активному домену на сайт до
перезапуска. Миграция `0006` применит это ограничение при старте.

## Если обновление не стало ready

1. Сохранить каталог данных (`/var/lib/mcp-hosting`).
2. Собрать логи без токенов: `journalctl -u mcp-hosting -n 200` и `doctor --json`.
3. Если схема совместима с предыдущей версией: вернуть прежние бинарники и
   `sudo systemctl restart mcp-hosting`. Сравнить `schema_version` в `doctor`.
4. Иначе восстановить snapshot по [restore.md](restore.md) на чистый каталог/установку.
5. Зафиксировать инцидент в release notes и не помечать релиз успешным.

## Проверка после отката

- `doctor` сообщает `ready=true`, `schema_version` соответствует версии.
- Сайты, записи, формы и медиа на месте.
- OAuth-клиенты и токены продолжают работать; отозванные остаются отозванными.
- `https://<management-host>` открывается, сертификат валиден; сайты
  `https://<slug>.<site_base_domain>` отвечают, порты 80/443 слушает сам
  `hosting-server` (`AmbientCapabilities=CAP_NET_BIND_SERVICE` в systemd unit).
