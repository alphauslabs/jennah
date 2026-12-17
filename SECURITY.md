# Security Policy

## Reporting a Vulnerability

Please do not open a public GitHub issue for security vulnerabilities.

Report vulnerabilities privately through GitHub Security Advisories for `alphauslabs/jennah`, or email `security@alphaus.cloud` with:

- A clear description of the issue and affected component (`jennah`, `jennah-proxy`, `jnh`, `app`, or `pkg/*`).
- Steps to reproduce or a minimal proof of concept.
- Any relevant configuration details (storage backend, gateway policy, or auth provider).

We aim to acknowledge reports within 2 business days and coordinate a fix and disclosure timeline with you.

## Supported Versions

Security fixes are applied to the `main` branch and released in the next minor or patch tag (`vMAJOR.MINOR.PATCH`).

## Security Invariants

Jennah enforces the following core invariants in CI:

- **Tenant isolation:** Every data-plane and control-plane query clamps `(enterprise_id, agent_instance_id)` and is verified by automated SQL tenancy guard tests across both PostgreSQL and Spanner drivers.
- **Anti-spoofing gateway headers:** `pkg/gateway` never reads a client-supplied `x-jennah-*` header when resolving the target model or tool (`x-jennah-approval-id` is the only one it reads), and strips every client-supplied `x-jennah-*` header before injecting verified identity headers. A request body that is not a single JSON object with unique top-level keys, or a path model that disagrees with the body model, is rejected before policy evaluation, and the `model` key is matched exactly as written, the way the provider reads it.
- **Approval capability tokens:** Approval links place Ed25519-signed capability tokens in the URL fragment (`#t=...`) so tokens never traverse HTTP logs or referrer headers.
- **Secret handling:** Production credentials should always use secret references (`env://`, `file://`, `aws-sm://`, `aws-ssm://`, or `gcp-sm://`) rather than plaintext values in YAML files.
