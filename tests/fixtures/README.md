# Build fixtures for A002-01

These directories contain **already built** static output and a Bundle
`manifest.json`. The hosting runtime never installs dependencies and never runs
a build: the platform tests only zip these directories and deploy the archive.

- `plain/` — hand-written HTML/CSS/JS.
- `astro/` — output of an Astro static build (hashed assets, nested blog routes).
- `vite/` — output of a Vite build (hashed JS/CSS, SVG asset).

Their source projects live outside the repository; a real Astro/Vite build is
performed only in external development/CI environments, never on the hosting
server. `tests/bundle_helpers_test.go` zips a fixture into a Website Bundle v1.
