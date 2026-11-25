# 007 — Release: production readiness, установка и open-source релиз

**Статус:** release candidate: артефакты и матрица AC готовы, известные ограничения в отчёте · **Зависимости:** 001–006 · **Результат:** воспроизводимый, документированный self-hosted MVP, готовый к публичному выпуску.

Нормативные документы: [Конституция](../../CONSTITUTION.md), [спецификация MVP](../../SPECIFICATION.md), §11–16. Не реализовывать billing, managed cloud, multi-node orchestration, marketplace, Helm/K3s или server-side build pipeline.

## 1. Сценарии

- P1. Инженер устанавливает платформу одной командой из проверенного release bundle, подключает агента через OAuth (браузер), публикует сайт, принимает заявку и делает backup.
- P1. Оператор обновляет платформу с сохранением данных, диагностирует отказ и восстанавливает её по документации.
- P1. Пользователь получает исходный код, может self-host без регистрации/лицензионного сервера и переносить свои данные.
- P1. Команда подтверждает практическую плотность размещения и изоляцию нагрузкой и security tests, а не предположениями.

## 2. Дистрибуция и one-command install

- FR-131. OCI images Core для Linux amd64/arm64, фиксированные версии Go/build deps/Caddy, multi-stage build, непривилегированный пользователь, минимальный runtime. Version tags + immutable digest, checksums, подписи release artifacts, SBOM и dependency scan. Никаких неподписанных произвольных release scripts, секретов в image layers и обязательного AI/cloud backend. Проверить оба целевых architecture, не маркировать непроверенную сборку как поддерживаемую.
- FR-132. Release bundle: compose.yaml, local/production configs, Caddyfile, .env.example без секретов, install.sh, checksums/signature verification instructions, README и upgrade/restore runbooks. `docker compose up -d --wait` — базовый запуск подготовленного bundle при наличии Docker/Compose. Local mode работает без DNS, внешнего S3, SMTP, LLM; bind loopback, выводит management URL и bootstrap instructions. Public mode требует DNS и ports 80/443.
- FR-133. `sudo ./install.sh --domain sites.example.org` — целевой one-command UX после скачивания и проверки дистрибутива. Preflight: supported Linux/architecture, disk/memory, Docker Engine/Compose versions, ports, permissions, DNS hints. Не менять firewall, системные пакеты, чужие контейнеры или DNS без явного согласия; при отсутствии Docker — понятная инструкция либо отдельный opt-in для установки. Installer создаёт защищённые config/secrets, volumes, запускает pinned images, ждёт readiness с timeout, выводит endpoint, bootstrap command и external backup warning. Не логировать токены, не сбрасывать существующие credentials и не удалять данные при повторном запуске. Если команды требуют root, объяснить зачем; Core работает non-root. Никакой обязательной регистрации.
- FR-134. CLI `doctor`, `version`, bootstrap, backup/export/restore, status. Отдельные local и public recipes. Upgrade: preflight, проверенный pre-upgrade backup, maintenance/stop policy, миграции, health/smoke, документированный rollback совместимого бинарника или restore (downgrade несовместимой БД запрещён). Не обещать rollback бинарника без проверки схем. Uninstall сохраняет volumes по умолчанию; destructive purge только с явным подтверждением. Crash/failed upgrade проверяются тестами.

## 3. Open-source готовность и расширяемость

- FR-135. Владелец проекта утверждает OSI-compatible license до публичного release; варианты: AGPL-3.0-only core + Apache-2.0 самостоятельные спецификации/SDK либо Apache-2.0 для всего. Проверить dependency license compatibility, SPDX, NOTICE, CONTRIBUTING, SECURITY.md, release policy. Лицензия не считается выбранной до явного решения. Бесплатный коммерческий self-hosted без искусственных ограничений сайтов/запросов; operator quotas — только для технической защиты.
- FR-136. Публичная документация: Website Bundle v1 JSON Schema, config schemas, OpenAPI, MCP tools/resources и compatibility matrix, export format, версии и политика backward compatibility. AGENTS.md с краткой ссылкой на конституцию и активную spec; инструкции не дублируют расходящуюся архитектуру. Примеры: plain HTML, Astro static, Vite, каталог с API, форма. Внешняя сборка примеров разрешена в developer/CI environment, не на hosting server.
- FR-137. ADR по будущим модулям: namespaced built-in capabilities, versioned config, permissions, events и adapters; ограничения стороннего кода/egress; lifecycle enable/disable без удаления данных. Проверить реальную extension seam на встроенных действиях и SMTP adapter. Не публиковать как стабильный plugin API неиспользуемые гипотетические interfaces, не делать marketplace. ADR по future cloud: общий runtime, portability, site placement/fencing/isolated worker groups, storage и эксплуатация; реализация отложена.

## 4. Нагрузочное тестирование

- FR-138. Воспроизводимый генератор dataset: 10 000 сайтов, 10 000 SQLite-файлов, по одному релизу; отдельно 1 000 активных сайтов. Начальный baseline для обсуждения: каталог по 100 записей на сайт, HTML 20 KiB, API list 20 records, формы с небольшим payload, assets 100 KiB, изменяемые размеры и распределение hot/cold. Не считать dataset размером в несколько файлов реальным тестом тысяч сайтов. Зафиксировать hardware, OS/filesystem, runtime/image versions, cache/connection limits, dataset, random seed и workload.
- FR-139. Сценарии: cold open/eviction, warm static, random reads разных DB, concurrent writes разных DB, contention одного hot site, uploads, migrations, backup under traffic, restart, slow clients, disk pressure. Измерять 100/500/1000 aggregate RPS по отдельным профилям; baseline mixed profile для уточнения: 60% HTML, 25% assets, 14% public API reads, 1% submissions. Отдельно нагрузить management writes и spike hot site. Указывать длительность, concurrency, warmup, achieved RPS, cache hit и error codes. Выполнить длительный soak test (предложение ≥1h) для обнаружения роста RSS/FD/WAL.
- FR-140. Отчёт: p50/p95/p99 latency, throughput, HTTP errors/429, SQLite busy, DB handles, CPU/RSS/FD, disk usage/IOPS, WAL, job backlog, backup duration и recovery time. Отдельно оценить влияние одного перегруженного сайта на остальных и поведение admission control. 10 000 сайтов — проектная гипотеза, не production SLA. До релиза определить и опубликовать консервативный поддерживаемый envelope по результатам тестов, рекомендуемый hardware и квоты. Если не достигнуты целевые показатели, указать измеренные ограничения или заблокировать заявленную нагрузку, а не скрывать результаты.

## 5. Security и reliability gates

- FR-141. Threat model: multi-tenant ownership, roles/memberships, OAuth flow (PKCE, state, CSRF, redirect URI, code reuse, audience, revocation), untrusted ZIP/browser code, auth/Origin, public Data API/PII, forms spam, SSRF, TLS allowlist, backup/export, job retries, supply chain. Проверить cross-tenant matrix всех endpoints/tools и файлов для пользователей с несколькими аккаунтами и разных ролей, malformed archives, SQL injection, XSS via platform-generated metadata, path traversal, host spoofing, idempotency replay, quotas, token revocation и secret redaction. Общий процесс не является OS-level tenant sandbox — ограничение явно в docs; arbitrary server code запрещён.
- FR-141a. **Завершение Account Portal**: регистрация с политикой `open|invite|closed`, вход/выход, восстановление пароля оператором, список аккаунтов и сайтов, управление участниками и ролями, PAT/сервисные токены, подключение MCP-клиентов и отзыв разрешений. Интерфейс серверный, без обязательного frontend build pipeline, не является CMS. Проверить CSRF, сессионные cookies, brute-force/rate limits и отсутствие утечек между аккаунтами.
- FR-142. CI: gofmt/vet, unit/integration/e2e, race tests критических concurrency paths, fuzz ZIP/parser/query, dependency vulnerability & license scan, secret scan, container scan, SBOM. Release blocker: известные неисправленные exploitable critical/high issues без принятого documented mitigation, утечки между сайтами, потеря подтверждённых заявок, непроверенный restore, небезопасный installer, неверная compatibility claim. Остальные риски фиксировать в release notes.
- FR-143. Recovery drill: восстановление отдельного сайта и всей установки на независимом сервере из проверенной внешней копии, RPO/RTO measurement; recovery after killed publish, migration, restore и upgrade. Проверить отказ S3, SMTP, заполнение диска, restart Caddy/Core. Никогда не сообщать успех операции до durable commit; уведомления at-least-once, analytics best-effort — документированные исключения.

## 6. Финальная матрица приёмки MVP

| Общий AC | Проверка |
|---|---|
| AC-01 | Clean install из release bundle, local smoke без DNS/S3/SMTP/LLM. |
| AC-02 | Реальный coding agent: connect → create site → local build → upload → validate → publish → HTTP GET URL. |
| AC-03 | Plain HTML, Astro static, Vite fixtures на одном runtime без серверной сборки. |
| AC-04 | Два владельца: negative isolation по API, MCP, файлам, media, previews, logs, exports/backups. |
| AC-05 | MCP обновляет товар, API/frontend видят изменение; private fields и hidden records недоступны. |
| AC-06 | Форма, валидация, idempotency, durable commit и SMTP failure test. |
| AC-07 | Malicious bundle, incompatible schema, concurrent deploy и crash recovery. |
| AC-08 | Rollback frontend сохраняет данные и access policy. |
| AC-09 | Verified DNS/TLS, unknown host denied; TLS status честный. |
| AC-10 | SEO metadata, sitemap, robots, noindex preview, warnings для JS-only. |
| AC-11 | Analytics events/report, opt-out, error isolation. |
| AC-12 | Export + independent restore из S3, checksum/key checks, installation restore. |
| AC-13 | Upgrade/rollback/restore, token revocation и no secret logs. |
| AC-14 | Измеренный workload envelope, отчёт с ограничениями и рекомендованными квотами. |
| AC-15 | Multi-tenancy: пользователь с несколькими аккаунтами и ролями не получает доступ к чужим сайтам ни через один endpoint/tool; owner/admin/member/viewer проверены матрицей. |
| AC-16 | OAuth MCP: discovery/DCR/PKCE/consent/audience/revocation проходят на реальном клиенте; негативная матрица не выдаёт доступ; PAT и сервисные токены продолжают работать. |
| AC-17 | Account Portal завершён и проверен: вход, сайты, участники, токены, подключение и отзыв MCP-клиента; CSRF и cookie-политика протестированы. |

## 7. Definition of Done

Все обязательные A001–A006 и AC-01–AC-14 проходят или явно блокируют release. CI, security report, performance report, restore evidence, pinned OCI artifacts, release signatures/checksums, SBOM, license decision, docs, examples и changelog опубликованы. Проверена установка на поддерживаемых Linux/архитектурах. Облачный сервис, модули сторонних разработчиков, HA и SSR не заявляются готовыми, если не реализованы и не проверены. OAuth для MCP обязателен и проверяется как часть release gate; внешний OIDC-провайдер остаётся опциональным. Платформа self-hosted полностью функциональна без зависимости от будущего коммерческого cloud.
