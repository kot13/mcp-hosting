# Deployment and publishing

Deployments are immutable releases. Follow the pipeline order; each step
validates the artifact or the current state.

## Pipeline

1. `prepare_deployment` with `size_bytes` and `sha256` → returns an `upload_url`
   and a short-lived upload credential.
2. HTTP PUT the ZIP to `upload_url`.
3. `validate_deployment` → returns a validation report; read it before
   publishing.
4. `publish_deployment` with `expected_active_deployment_id` and an
   `idempotency_key`.
5. HTTP GET the published URL and confirm the content.
6. `rollback_deployment` restores the previous release when available.

## Idempotency and state

- Repeating `prepare_deployment`/`create_site`/`publish_deployment` with the
  same `idempotency_key` does not duplicate the object.
- `expected_active_deployment_id` guards against publishing over a deployment
  that changed concurrently.
- Check the deployment `state` with `get_deployment`/`list_deployments` before
  each step; follow the order, do not skip validation.

If the deployment capability is available, retryable failures (e.g. concurrent
change) are indicated by stable error codes in the development contract.