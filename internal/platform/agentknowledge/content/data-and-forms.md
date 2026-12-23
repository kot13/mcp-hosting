# Data and forms

## Collections and records

- Collections are typed and declared in `backend/collections.json`; schema
  changes are additive and versioned.
- `list_collections` / `get_collection_schema` read the schema.
- `plan_schema_change` returns a diff, impact and confirmations; then
  `apply_schema_change` applies it with the expected revision.
- `list_records` / `get_record` / `upsert_records` change content immediately;
  `delete_records` is a two-step dry-run + confirmation token.
- The public read API is `/_api/v1/collections/<collection>`; if the public
  Data API capability is available, private fields and hidden records are never
  exposed.

## Forms and media (when available)

- Forms are submitted to `/_forms/v1/<form>`; submissions are validated and
  durably committed. If forms are unavailable on the installation, do not claim
  otherwise.
- Media uses `prepare_media_upload`, an HTTP PUT, then `list_media`/`delete_media`.
  Reference checks prevent deleting media still referenced by a record.

Feature availability for data and forms is reported by `get_capabilities`;
apply these flows only when the corresponding capability is available.

## Declaring a form

`backend/forms.json` is strict: unknown keys are rejected. A field rule
(`forms[i].fields.<name>`) narrows public input and has exactly three keys:
`required`, `max_length` and `format` (`text`, `email`, `tel` or `url`).

- The field **type** (`string`, `text`, `integer`, ...) is declared once, in
  `backend/collections.json`. A field rule has no `type`: adding
  `"type": "string"` to `forms[i].fields.<name>` is rejected as an unknown
  field. That error belongs to the field rule, not to the action.
- A form field must reference a collection field; a required collection field
  must be covered by the form or carry a server-side default.
- `actions` takes registered action objects only: exactly one
  `{"type": "core.record.create"}` and optionally one
  `{"type": "core.owner.notify"}`.
- `protection` adds `rate_limit_per_minute` (0-600) and a `honeypot` field name;
  the honeypot field is not listed in `fields`.

JSON Schema for the declaration: `platform://schema/forms/v1` (also
`schemas/forms/v1.schema.json` in the repository). It mirrors the server rules;
the server remains the authority.

## Key paths in declaration errors

An invalid declaration is reported with the file and the exact key path, using
one dialect for `manifest.json`, `backend/collections.json` and
`backend/forms.json`:

~~~text
backend/forms.json:forms[0].fields.name.type  unknown field
backend/collections.json:collections[0].fields.name.max_lenght  unknown field
manifest.json  manifest.json is invalid or contains unsupported fields at build_command: unknown field
~~~

Read the path as a JSON pointer in dotted form: `forms[0]` is the first form,
`.fields.name` the field rule of `name`, `.type` the offending key. A path that
stops at a form or field means the object itself is wrong (an unknown key or a
value of the wrong type); a path that ends in `.actions[i]` means the action is
wrong. Fix the key the report names, rebuild the ZIP and validate again.

## Working example

The full demo-request bundle below validates as-is and accepts submissions.
Reproduce the common mistake by adding `"type": "string"` to
`forms[0].fields.name`: validation then fails with
`backend/forms.json:forms[0].fields.name.type`, and removing the key fixes it.
The original bundle keeps working, because forms are only replaced when a new
release is published.

{{forms_example}}

## Commerce (optional)

For a storefront add `backend/commerce.json` and reference it as `backend.commerce`
in the manifest. The catalog maps one collection's public fields; the
`public_read` allowlist still applies on every request. `POST /_api/commerce/v1/checkout`
requires the `quote_token` from the current cart, an `Idempotency-Key`, the
session cookie, same-origin request and `X-Commerce-CSRF`; the headless SDK at
`/_platform/commerce/v1.js` handles those headers. A 409 `confirmation_required`
means show the refreshed cart and submit again; do not loop automatically.
Orders remain after product deletion and release rollback. Order PII requires
`commerce:pii:read`; the list never includes it. The sign-off scopes are
`commerce:orders:read`, `commerce:orders:write`, `commerce:pii:read` and
`commerce:pii:erase`.
