# Template functions

## Builtins

`and`, `or`, `not`, `eq`, `ne`, `lt`, `le`, `gt`, `ge`, `len`, `index`.

## Formatting

- `money minor currency` — integer minor units with an ISO 4217 code
  (`RUB`, `USD`, `EUR`, `GBP`, `KZT`, `BYN`, `UAH`, `PLN`, `TRY`, `CHF`, `JPY`,
  `CNY`). Exact, never float. Unknown currency is an error.
- `number value` — integer or canonical decimal string, no rounding.
- `date value format` — RFC3339 input; format is one of `date`, `datetime`, `iso`.
- `upper value`, `lower value`, `truncate value n` (n ≤ 4096).
- `default fallback value` — for `null` or `""` (not `false`/`0`).

## Links and assets

- `mediaURL id` — same-site public media path, or `""` for private/missing media.
- `assetURL path` — root-relative path to a static asset; traversal is rejected.
- `url route_name key value ...` — path of a named route with exact parameters.
- `pageURL current delta` — neighbouring page (`delta` is `-1` or `+1`); keeps other
  declared query values and omits `page=1`.

All helpers are pure: no network, filesystem, clock, randomness or SQL.
