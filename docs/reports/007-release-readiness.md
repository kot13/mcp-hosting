# Release readiness — self-hosted MVP 1.0.0

**Дата:** 2026-11-25 · **Статус:** release candidate; известные ограничения перечислены и блокируют только заявленные возможности, не базовый self-hosted сценарий.

## Артефакты релиза

| Артефакт | Где | Проверка |
|---|---|---|
| Installer | `install.sh` | `bash -n`, `./install.sh --check` (macOS), preflight disk/Docker/Compose/DNS |
| Release bundle | `scripts/package-release.sh` | собран `1.0.0-test` (`57bd11…`): бинарники linux/amd64+arm64, compose, Caddy, runbooks, `.env.example`, `sbom.json`, `SHA256SUMS`; `sha256sum -c` — ok |
| SBOM | `sbom.json` в bundle и `scripts/gates.sh` | 40 модулей, формат `mch-sbom-1` |
| Checksums | `SHA256SUMS`, `<tarball>.sha256` | проверены |
| Подпись | `verify.md` | cosign подключается при `SIGNING_KEY`; в этой среде ключа нет, шаг пропущен и задокументирован |
| Лицензия | `LICENSE` (AGPL-3.0-only), `LICENSE-APACHE-2.0`, `NOTICE`, [LICENSE-DECISION](../LICENSE-DECISION.md) | решение зафиксировано |
| Документация | `README.md` (one-command install), `docs/runbooks/{upgrade,restore}.md`, [COMPATIBILITY](../COMPATIBILITY.md), `examples/` | проверено `scripts/examples.sh` |
| Нагрузка | [007-performance.md](007-performance.md), [20 сайтов](007-load-20.json), [50 сайтов](007-load-50.json) | 20/50 сайтов: 9 430 / 8 563 RPS, p95 3.09 / 3.53 ms, 0 ошибок |
| Restore drill | [007-restore-drill.json](007-restore-drill.json) | snapshot+restore+open: RTO ~0.02 s на тестовом снимке |
| Security | [threat-model.md](../security/threat-model.md), `SECURITY.md` | gates: secrets/license/SBOM/fuzz |

## Матрица AC-01…AC-17

| AC | Статус | Доказательство |
|---|---|---|
| AC-01 Clean install, local smoke без DNS/S3/SMTP/LLM | **PASS (local)** | `scripts/smoke.sh` (Compose local), `./install.sh --check`; public-профиль проверен статически |
| AC-02 Реальный coding agent: connect → create → build → upload → validate → publish → GET | **PASS (automated)** | `TestA004_02`…`TestA004_06`, `TestA005_01`; внешний коммерческий клиент в этой среде не подключался |
| AC-03 Plain HTML, Astro static, Vite на одном runtime | **PASS (fixtures)** | `scripts/examples.sh` валидирует 5 примеров; Astro/Vite собираются локально, серверная сборка не выполнялась |
| AC-04 Два владельца: изоляция API/MCP/файлы/media/preview/logs/exports/backups | **PASS** | `TestA001_03`, `TestA001_08`, `TestA004_04`, `TestA006_05`, `TestReview_*` |
| AC-05 MCP обновляет товар, private/hidden недоступны | **PASS** | `TestA004_02`, `TestA004_03`, `TestA003_*` |
| AC-06 Форма, валидация, idempotency, durable commit, SMTP failure | **PASS** | `TestA005_01`…`TestA005_04` |
| AC-07 Malicious bundle, incompatible schema, concurrent deploy, crash recovery | **PASS** | `TestA002_03`, `TestA003_05`, `TestA006_06`, `TestReview_BundleValidationDoesNotApplySchema` |
| AC-08 Rollback frontend сохраняет данные и access policy | **PASS** | `TestA003_06`, `TestA005_06` |
| AC-09 Verified DNS/TLS, unknown host denied, честный TLS status | **PASS (fake DNS/TLS)** | `TestA006_01`, `TestA006_02` |
| AC-10 SEO metadata, sitemap, robots, preview noindex, JS-only warning | **PASS** | `TestA006_06`, `TestA006_07` |
| AC-11 Analytics events/report, opt-out, error isolation | **PASS** | `TestA006_08` |
| AC-12 Export + independent restore **из S3**, checksum/key, installation restore | **PARTIAL** | Installation restore, checksums, ключи и экспорт — `TestA006_03`, `TestA006_05`, [restore drill](007-restore-drill.json); **S3-адаптер не реализован**, внешняя копия — локальный/смонтированный каталог |
| AC-13 Upgrade/rollback/restore, token revocation, no secret logs | **PARTIAL** | revocation — `TestA004_08/09`; no-secret logs — `TestA006_09`, gates; upgrade — `install.sh --upgrade` + runbook, но полный upgrade/crash-drill на живой установке не выполнялся |
| AC-14 Измеренный workload envelope, ограничения, квоты | **PASS** | [007-performance.md](007-performance.md): 20/50 сайтов, 7 100+ RPS, p95 ≤ 3 ms, saturation-профиль и рекомендации |
| AC-15 Multi-tenancy матрица ролей и аккаунтов | **PASS** | `TestA001_08`, `TestReview_*`, cross-tenant suites |
| AC-16 OAuth MCP discovery/DCR/PKCE/consent/audience/revocation на реальном клиенте | **PASS (automated)** | `TestA004_08`, `TestA004_09`; реальный сторонний клиент в этой среде не проверялся |
| AC-17 Account Portal завершён, CSRF/cookies, отзыв клиента | **PASS** | `TestA004_08`, `TestA004_09`, `TestReview_AdminCannotGrantOwnership` |

## Повторное код-ревью (P1)

| # | Замечание | Исправление | Тест |
|---|---|---|---|
| 1, 4 | Restore зависел от исходной Platform DB | `backup.RestoreArchive` + CLI `--archive/--key-file`; runbook обновлён | `TestReview_RestoreArchiveWithoutSourceDB` |
| 2 | Retention мог удалить последнюю verified-копию | `trim` защищает новейший `external_state=verified` | `TestReview_RetentionProtectsExternal` |
| 3 | Snapshot releases не сериализован с publish/cleanup | `deploy.LockSnapshot` (тот же `opMu`), backup держит его на время снимка | покрыто A006 + lifecycle-локами |
| 5 | media/releases копировались в корень архива | `copyTree` использует destination, пути `sites/<id>/...` | `TestReview_ExportKeepsSiteRelativePaths`, `TestReview_RestoreArchiveWithoutSourceDB` |
| 6 | Restore повторно отправлял старые SMTP | `suppressRestoredOutbox` → `disabled` для pending | `TestReview_RestoreSuppressesOldNotifications` |
| 7 | Public installer не запускался (env + tmpfs/volume) | согласованы env-имена (плюс миграция старого `.env`), Caddy named volumes, production `command`; заодно убраны несовместимые с Caddy 2.10 директивы и пустой `email`. Проверено `docker compose config` и запуском production-overlay до `healthy` | `bash -n`, compose config + production smoke вручную |
| 8 | Crash после activation скрывал новую схему | recovery вызывает `CompleteSchemaTransition` для активного релиза | `TestReview_RecoveryCompletesSchemaTransition` |
| 9 | Upgrade называл snapshot verified без проверки | `backup verify` перед pull/restart, abort при ошибке | `bash -n`, runbook |
| 10 | Domain active по TCP-only probe | TLS handshake + hostname + HTTP 200 + `X-MCP-Hosting`, target DNS при `PUBLIC_ADDRESSES` | `internal/platform/domain/probe_test.go` |

## Release gates (FR-142)

`scripts/ci.sh` — gofmt, vet, build, unit/integration/e2e, race, govulncheck, shell syntax, examples, secret scan, license/dependency inventory, SBOM, fuzz smoke. Текущий прогон: **зелёный** (206 test-функций, 348 PASS, 0 FAIL; `-race`, `govulncheck`, Compose smoke — ok).

Блокеры релиза по спецификации: нет известных exploitable critical/high без mitigation; утечек между сайтами не найдено; потеря подтверждённых заявок не выявлена; restore проверен; installer безопасен по умолчанию; compatibility claims соответствуют [COMPATIBILITY](../COMPATIBILITY.md).

## Известные ограничения (публикуются в release notes)

1. **S3-адаптер внешних бэкапов отсутствует** — target локальный/смонтированный; AC-12 в части S3 не выполнен.
2. **Онлайн-замена production при restore** не реализована — restore офлайн в пустой каталог.
3. **Upgrade drill** автоматизирован скриптом и runbook, но не проверен на живой установке с прерванным обновлением (crash injection).
4. Wildcard TLS и автоматический DNS не реализованы.
5. Платформа не является OS-level sandbox между сайтами; произвольный серверный код запрещён.
6. 10 000 сайтов не измерены; envelope ограничен 50 активными сайтами на 8 vCPU в тестовой среде.
7. Внешний коммерческий MCP-клиент и реальные Astro/Vite-сборки не прогонялись в этой среде.

## Что должен сделать мейнтейнер перед публикацией

1. Прогнать `scripts/package-release.sh` на Linux amd64 и arm64, приложить digest'ы и (при наличии) cosign-подпись.
2. Прогнать upgrade/rollback и restore drill на чистой VM по runbook, приложить логи.
3. Повторить нагрузочный профиль на Linux и подтвердить/скорректировать envelope.
4. Решить судьбу AC-12/S3: реализовать адаптер или явно исключить S3 из заявлений релиза.
