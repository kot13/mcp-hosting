# Verification

- Build and validate locally before uploading: run the same checks the platform
  enforces (canonical relative paths, no hidden/system files, required
  `manifest.json` and `public/index.html`).
- After `validate_deployment`, read the validation report. An invalid bundle
  moves the deployment to `failed` and cannot be re-uploaded: fix locally and
  call `prepare_deployment` again for a fresh deployment. Never publish an
  invalid artifact.
- After `publish_deployment`, perform a real HTTP GET of the published URL and
  confirm the expected body, then report the URL and the release/deployment id
  to the user.
- Verification is your responsibility on the client side; the platform does not
  verify the final HTTP result for you.