# jennah web console

The production web app for Jennah: sign in (Google / GitHub) and manage your
enterprise. Built as a **Next.js BFF** (Backend-For-Frontend) deployed to Cloud
Run. This supersedes the old dependency-free `index.html` test harness.

> **Scope.** Login, first-login enterprise onboarding, profile/WhoAmI, switch
> active enterprise, session refresh, sign out, plus an authenticated console
> with a left menu covering the enterprise's agent state and administration:
> **Agents** (agent workspaces, memory inspection, vocabularies, pending
> approvals, and CLI install instructions), **Subjects** (subject memory scopes),
> **Datasets** (application datasets, schemas, and data browser), **Approvals**
> (human approval and question inbox), **Team**, **Billing**, and **Settings**.

## Architecture (why a BFF)

```
browser ──(only)──► Next.js server (this app) ──► jennah proxy/backend (jennah.alphaus.cloud)
```

The browser talks **only** to this server. The jennah access + refresh tokens
are held **server-side** in a stateless, AES-encrypted `httpOnly` session cookie
(`iron-session`); they never reach client JS. Login uses jennah's
**confidential-client** delivery: the OAuth callback returns a single-use
`?code` (never tokens), which this server redeems back-channel via
`POST /auth/token`. So no jennah token ever appears in a URL, response body, or
readable cookie.

The session cookie is the only state, so the app is horizontally scalable
(multi-instance / scale-to-zero safe) with no shared store.

## Routes

- **Pages**: `/login`, `/onboarding` (first login), and the authenticated
  console: `/` (Agents) and `/settings` (API keys), which share a sidebar
  (`components/AppShell`) showing the signed-in user, active enterprise, and
  sign-out.
- **BFF API**: `/api/auth/{login,callback,logout,switch,refresh}` and
  `/api/apikeys` (POST create) + `/api/apikeys/{keyId}/revoke` (POST) are
  server-side only; the browser never calls the jennah backend directly. The
  agent list and API-key list are fetched server-side during page render.

## Local development

```sh
npm install
cp .env.example .env.local     # then set SESSION_SECRET (>=32 chars)
npm run dev                    # http://localhost:3000
```

Point `BACKEND_BASE_URL` at a reachable jennah proxy (e.g. the live
`https://jennah.alphaus.cloud`). Full login also requires this app's origin to
be registered in the backend's `allowedAppOrigins` (see below).

### Tests

```sh
npm test
```

Node's own test runner over `src/**/*.test.ts`, with no framework and no build step
(node executes the TypeScript directly). `test/register.mjs` supplies the one
resolution rule node lacks: the app's modules import each other without a file
extension.

Scope is deliberately the framework-free seams where a silent wrong answer is
possible: permission gating (`lib/perms`) and the typed binding of a filter value
(`lib/datastore`). Component rendering is out, since it would need a DOM and a
second toolchain.

### Configuration (env)

| Var | Purpose |
|-----|---------|
| `BACKEND_BASE_URL` | jennah proxy origin the BFF calls server-to-server (`/auth/*`, `/v1/*`). |
| `UI_ORIGIN` | This app's public origin; used to build the OAuth `redirect_uri` (`${UI_ORIGIN}/api/auth/callback`). |
| `SESSION_SECRET` | Seals the encrypted session cookie (≥32 chars). From Secret Manager in prod. |
| `SESSION_COOKIE_NAME` | Optional; defaults to `jennah_session`. |

## Deployment

Build and run the standalone Next.js container using `app/Dockerfile`:

```bash
docker build -t jennah-console app/
docker run -p 3000:3000 \
  -e BACKEND_BASE_URL=http://host.docker.internal:8090 \
  -e UI_ORIGIN=http://localhost:3000 \
  -e SESSION_SECRET="$(openssl rand -hex 32)" \
  jennah-console
```

- **Secret**: `SESSION_SECRET` seals the encrypted session cookie (at least 32 characters).
- **Origin registration**: Add your `UI_ORIGIN` to the backend's `auth.allowedAppOrigins` so Jennah accepts the OAuth `redirect_uri`.

## The backend contract this app consumes

| Step | Request | Response |
|------|---------|----------|
| Login | `GET {backend}/auth/{google\|github}/login?response_mode=code&redirect_uri={UI_ORIGIN}/api/auth/callback` | 302 to the provider (backend sets its own `__Host-` state cookie) |
| Callback | provider → backend callback → 302 to `{UI_ORIGIN}/api/auth/callback?code=…` | this server receives a single-use one-time code |
| Token exchange | `POST {backend}/auth/token` `{ "code": … }` | `{ access_token, refresh_token, token_type, expires_in, is_new_user }` |
| WhoAmI | `GET {backend}/v1/whoami` (Bearer) | `{ identity: { userId, email, provider, memberships[], activeEnterpriseId, … } }` |
| Refresh / switch | `POST {backend}/auth/refresh` `{ refresh_token, enterprise_id? }` | `{ access_token, refresh_token, expires_in }`; pass `enterprise_id` to switch |
| Logout | `POST {backend}/auth/logout` (Bearer) `{ refresh_token }` | 204 |
| List agents | `GET {backend}/v1/agents` (Bearer) | `{ agents[], nextPageToken }` (unavailable when the backend has no data plane) |
| List API keys | `GET {backend}/v1/apikeys` (Bearer) | `{ keys[], nextPageToken }`, non-secret metadata |
| Create API key | `POST {backend}/v1/apikeys` (Bearer) `{ label }` | `{ secret, key }`, where `secret` is shown once, never re-retrievable |
| Revoke API key | `POST {backend}/v1/apikeys/{key_id}:revoke` (Bearer) | 200/204 |
| Read a dataset | `GET {backend}/v1/datasets/{dataset_id}` (Bearer) | `{ dataset }`; 403 when no selector reaches it, 404 when it does not exist |
| Read a schema | `GET {backend}/v1/datasets/{dataset_id}/schema` (Bearer) | `{ tables[], usage }`; the poll surface for a table still applying |
| Read rows | `POST {backend}/v1/datasets/{dataset_id}/data:query` (Bearer) | `{ relational, vector, readTimestamp, nextPageToken }`; read-only, and `data:commit` is deliberately not consumed by this app |
