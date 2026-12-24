# Runbook: восстановление после потери сервера

## Предусловия

- `BACKUP_KEY` (base64, 32 байта) хранится **вне** сервера (менеджер секретов/офлайн).
- Для восстановления секретов Telegram и Webhook, заданных в портале, нужна отдельная защищённая копия файла `integration-secrets.key` из исходного каталога данных.
- Внешний target (`BACKUP_EXTERNAL_DIR` или смонтированный S3-каталог) содержит `bak_*.tar.gz.enc`.
- Доступна чистая машина с той же версией Core и пустым data-каталогом.

## Порядок

1. Поднять Core на чистом каталоге и убедиться, что `/readyz` отвечает (миграции применяются автоматически). Исходная Platform DB **не нужна**.
2. Найти внешний архив `bak_*.tar.gz.enc` и отдельно сохранённый `BACKUP_KEY`.
3. Восстановление напрямую из архива (основной путь disaster recovery):
   ```bash
   hosting backup restore      --archive /backup/bak_....tar.gz.enc      --key-file /run/secrets/backup.key      --target-dir /srv/mcp-hosting-restored
   ```
   `--key-file` — base64-ключ (32 байта); вместо него можно передать `BACKUP_KEY` в окружении.
   Restore проверяет manifest и checksums, отказывается работать с непустым каталогом и
   отключает `pending`-события outbox, чтобы не разослать старые уведомления.
4. Альтернатива при доступной исходной Platform DB — восстановление по id:
   ```bash
   hosting backup list --json
   hosting backup verify --id bak_...
   hosting backup restore --id bak_... --target-dir /srv/mcp-hosting-restored
   ```
   `state=verified` обязателен; `failed`/`corrupt` — использовать предыдущий снимок.
5. Перед первым запуском восстановленного Core поместить исходный `integration-secrets.key` в восстановленный каталог данных с правами `0600` и владельцем процесса. Если исходного ключа нет, Core создаст новый. В этом случае значения, заданные в портале, нужно ввести повторно. Затем запустить Core с `MCP_HOSTING_DATA_DIR=/srv/mcp-hosting-restored`, проверить `/readyz`, management API и публичный URL сайта.
6. Домены: DNS уже указывает на новый сервер; `hosting-server` выпускает сертификаты on-demand (CertMagic, in-process) только для доменов в статусе verified/active. После смены IP выполнить `verify_domain` при необходимости.
7. SMTP: старые события outbox не отправляются автоматически (disable при restore); новые заявки идут в обычном режиме. Проверить `SMTP_*`/`BACKUP_*`.
8. Включить расписание бэкапов и убедиться, что первый новый снимок получил `external_state=verified`.

## Проверка после восстановления

- `GET /management/v1/sites` возвращает ожидаемые сайты.
- `GET /management/v1/sites/{id}/collections` — схема и данные на месте.
- Публичный URL отдаёт активный релиз; форма создаёт заявку.
- `hosting backup verify --id <новый снимок>` — ok.

## Цели (не SLA)

RPO ≤ 24h при успешной внешней копии; RTO ≤ 60 мин для сайта ≤ 100 MB. Restore drill выполняется регулярно; без успешного drill публичный релиз не считается готовым.
