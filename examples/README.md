# Примеры Website Bundle v1

| Пример | Проверяет |
|---|---|
| `plain-html/` | минимальный статический сайт без сборки |
| `astro-static/` | исходники Astro и собранный `public/` (сборка выполняется локально, не на сервере) |
| `vite-static/` | SPA-подобная статика; SEO-аудит предупредит о JS-only shell |
| `catalog/` | коллекции, публичный Data API с allowlist и `where` |
| `contact-form/` | форма, honeypot, idempotency, уведомление владельцу |

Проверка без сервера:

```bash
scripts/examples.sh
```

Сборка выполняется разработчиком/CI (Astro/Vite), на хостинг загружается только
готовый `public/` внутри ZIP; серверная сборка не поддерживается.
