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
Удалите `RENDER_WORKER_PATH` из systemd unit при обновлении.

## Обновление (два бинарника под systemd)

Актуально для запуска двумя бинарниками (`hosting-server` + `hosting`) под
systemd (ADR-0030). См. [bare-metal.md](bare-metal.md).

1. Создать pre-upgrade snapshot и зафиксировать текущую версию:

   ```bash
   sudo -u www-user hosting backup create
   sudo -u www-user hosting version
   ```

2. Скачать release bundle нужной версии и проверить контрольную сумму:

   ```bash
   VERSION=0.1.8
   ARCH=amd64   # или arm64
   cd /tmp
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
   sudo -u www-user hosting doctor --json   # готовность, миграции, диск, backup
   sudo -u www-user hosting healthcheck --url http://127.0.0.1:8080/readyz --host <management-host>
   sudo systemctl status mcp-hosting --no-pager
   ```

   `doctor` не должен показывать `migration_error`; `bootstrapped=true`. Проверить
   публичный сайт, форму и MCP `get_capabilities`.

   Версия 0.1.8 добавляет миграции `0007` и `0008` для приглашений.
   После обновления `doctor` должен показать `schema_version=8`.
   При переносе каталога данных сохраните `account-invite.key`, чтобы
   ранее выданные ссылки-приглашения продолжали действовать.

   Обновление с 0.1.1 на 0.1.2 добавляет миграцию `0006`. Перед шагом 4
   проверьте, что ни у одного сайта нет нескольких `active` доменов (ADR-0032):

   ```bash
   sudo -u www-user sqlite3 /var/lib/mcp-hosting/platform.sqlite \
     "SELECT site_id, COUNT(*) FROM domains WHERE status='active' GROUP BY site_id HAVING COUNT(*)>1;"
   ```

   Пустой результат — обновляться можно как обычно. Если строки есть, оставьте
   по одному `active` домену на сайт до перезапуска: иначе миграция `0006`
   завершится ошибкой `UNIQUE constraint failed: domains.site_id`, сервис не
   поднимется (данные не изменятся), и придётся откатываться на прежние
   бинарники. После обновления у каждого сайта один публичный адрес: активный
   custom-домен **или** `<slug>.<site_base_domain>`, но не оба.

## Если обновление не стало ready

1. Не удалять каталог данных (`/var/lib/mcp-hosting`) и не удалять volumes.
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
