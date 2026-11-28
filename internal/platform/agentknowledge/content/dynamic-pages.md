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

## Not available in this build (merge hold)

`core.dynamic_pages` is reported as `planned`, not `available`. Bundles that declare
`backend.routes` are not supported by this build: the stage 010 implementation is
held out of the release until the security review is repeated. The review findings
are fixed on the branch, but full interruption of a runaway render and the
site write-lock behaviour of a pinned page read are still open design decisions.
Until it is released, answer `capability_unavailable` and do not paste templates
or routes into a bundle. The rest of this topic describes the intended contract.
