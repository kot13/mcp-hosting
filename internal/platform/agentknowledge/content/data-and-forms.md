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