# Compatibility matrix

| Компонент | Версия | Политика |
|---|---|---|
| Core API | `v1` (`/management/v1`) | аддитивные изменения в пределах v1; breaking → v2 |
| Публичный Data API | `v1` | read-only; новые поля аддитивны |
| Website Bundle | `schema_version: 1` | неизвестные поля отклоняются; новая версия — явная миграция |
| Collections schema | `schema_version: 1` | только аддитивные изменения при publish; destructive — через план/подтверждение |
| Forms | `schema_version: 1` | allowlist полей/действий; новая версия — явная |
| MCP transport | `2025-06-18`, `2025-11-25`, `2026-07-28` | сервер объявляет поддерживаемые ревизии |
| MCP tools | аддитивно | удаление/переименование — major release с deprecation |
| Analytics report | `v1` | поля аддитивны; методика документирована |
| Export/snapshot format | `1` | обратная совместимость чтения в пределах major |
| Go | 1.26.x | сборка из исходников; CGO не требуется |
| Docker | Engine 24+, Compose v2 | образы linux/amd64, linux/arm64 |

Backward compatibility: данные и bundle, созданные в 1.x, читаются в 1.y (y≥x).
Downgrade после несовместимых миграций запрещён; откат — restore snapshot.
