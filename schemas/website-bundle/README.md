# Website Bundle v1

A Website Bundle is an immutable ZIP produced **outside** the platform by any
local tool (plain HTML, Astro, Vite, Hugo, …). Hosting never runs `npm install`,
compilers, scripts or server code from the archive.

## Layout

```text
website.zip
  manifest.json          # required, strict schema (manifest-v1.schema.json)
  public/                # required browser-ready files
    index.html           # required
    404.html             # optional, referenced by routing.not_found
    assets/style.css
    catalog/index.html
  backend/               # reserved for stages 003/005 — rejected in 002
```

## Publication rules

- Only `manifest.json`, `public/` and `backend/` may exist at the archive root.
- Paths are canonical relative paths: no absolute paths, drive prefixes, `..`,
  backslashes, NUL, empty or hidden segments (`.well-known/` is allowed).
  Duplicate paths, including case-insensitive duplicates, are rejected.
- Only regular files/directories are allowed; symlinks, hardlinks, devices,
  FIFOs, sockets, encrypted entries and executable files are rejected.
- File types must be in the allowlist: html, htm, css, js, mjs, json, txt, xml,
  svg, png, jpg/jpeg, gif, webp, avif, ico, woff/woff2, ttf/otf, eot, pdf, mp4,
  webm, mp3, ogg, wasm. Source maps, nested archives, SQLite files, keys and
  server executables are rejected.
- The root segments `_api`, `_forms`, `_media`, `_analytics`, `_platform` are
  reserved by the platform and cannot be published.
- Operator limits (defaults): 100 MiB ZIP, 500 MiB extracted, 20 000 files,
  100 MiB per file, compression ratio 100, manifest ≤ 64 KiB.

## Manifest

See `manifest-v1.schema.json`. `schema_version` must be `1`; unknown versions and
unknown fields are rejected. `backend` references and `backend/` files return
`capability_unavailable` until stages 003/005. `features` declarations are
accepted with `capability_planned` warnings until stage 006.

## Serving contract

- `/` → `public/index.html`; exact files are served as-is.
- Clean URLs: `/path/` → `public/path/index.html`; `/path` redirects (301) to
  `/path/` when the directory index exists.
- Unknown paths return the configured `routing.not_found` page with HTTP 404
  (or a platform 404 when none is configured). There is no SPA fallback in v1.
- GET/HEAD only; `ETag`/`If-None-Match`, `Last-Modified`/`If-Modified-Since`,
  correct MIME, `X-Content-Type-Options: nosniff`, revalidation for HTML and
  immutable caching only for content-hashed assets.
- `bundle.zip`, `files.json`, staging and other tenants' files are never served.
