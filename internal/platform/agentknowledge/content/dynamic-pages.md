# Dynamic pages (declarative SSR)

Dynamic pages let a site render HTML **from collections at request time**, so adding,
changing or unpublishing a record is reflected on the next request without a new
deployment. The server never runs user code: a dynamic route is configuration.

This capability is reported in the development contract as `dynamic_pages` and in
the capability catalog as `core.dynamic_pages`.

## Enable it in a bundle

1. Declare `backend.routes` in `manifest.json`:

   ```json
   { "backend": { "collections": "backend/collections.json", "routes": "backend/routes.json" } }
   ```

2. Add `backend/routes.json` (see `platform://schema/routes/v1`).
3. Add private templates under `templates/pages/*.html` and optional
   `templates/partials/*.html`.

`templates/` and `backend/` are **never served over HTTP**. They are part of the
immutable release.

## Home page rule

A bundle needs exactly one home page: either `public/index.html` or one dynamic route
with `"path": "/"`. Declaring both (or neither) is a validation error.

## Guarantees

- Data is read on each request through the same public access policy (allowlisted
  fields, server-side predicate) as the public Data API.
- Unpublished / private records are indistinguishable from missing ones (404).
- Output is bounded; unsafe template constructs are rejected at validation.
- Static and dynamic pages coexist in one bundle; bundling no routes changes nothing.

## Runtime availability

Check `core.dynamic_pages` before using this contract. The installation reports
the feature as available after the isolated renderer passes its startup probe.
An installation without an isolated renderer returns `capability_unavailable`
for bundles with `backend.routes`. Read effective limits from the development
contract.
