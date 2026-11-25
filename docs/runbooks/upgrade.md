# Runbook: обновление и откат

## Политика

- Обновление допускается только с проверенным pre-upgrade snapshot.
- Обратный откат бинарника разрешён **только** при совместимой схеме БД. Если миграции несовместимы — откат выполняется восстановлением snapshot, а не downgrade.
- Downgrade платформы после применённых несовместимых миграций запрещён.

## Обновление

1. Скачать release bundle, проверить `sha256sum -c SHA256SUMS` и (если есть) подпись.
2. Сохранить текущий `.env` и pinned `CORE_IMAGE`.
3. Запустить из каталога установки:
   ```bash
   ./install.sh --upgrade
   ```
   Скрипт создаёт snapshot (`hosting backup create`), затем подтягивает образ и перезапускает compose с ожиданием readiness.
4. Проверить:
   ```bash
   docker compose --project-name mcp-hosting exec -T core /hosting status --json
   docker compose --project-name mcp-hosting exec -T core /hosting doctor --json
   curl -fsS https://<management>/readyz
   ```
   `doctor` не должен показывать `warnings` с `no_backup`/`low_disk_space`; `status` — `backup_state=verified` при настроенном внешнем target.
5. Проверить публичный сайт, форму и MCP `get_capabilities`.

## Если обновление не стало ready

1. Не удалять volumes и не запускать `down -v`.
2. Собрать `docker compose logs core` (без токенов) и `status --json`.
3. Если схема совместима с предыдущей версией: вернуть прежний `CORE_IMAGE` (digest) и выполнить `docker compose up -d --wait`. Убедиться, что миграции не применялись: сравнить `schema_version` в `doctor`.
4. Иначе восстановить snapshot по [restore.md](restore.md) на чистый каталог/установку.
5. Зафиксировать инцидент в release notes и не помечать релиз успешным.

## Проверка после отката

- `doctor` сообщает `ready=true`, `schema_version` соответствует версии.
- Сайты, записи, формы и медиа на месте.
- OAuth-клиенты и токены продолжают работать; отозванные остаются отозванными.
