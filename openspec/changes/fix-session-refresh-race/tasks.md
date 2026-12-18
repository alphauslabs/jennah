# Tasks

## 1. Store

- [ ] 1.1 Add the nullable rotation column on both stores: `ALTER TABLE Sessions ADD COLUMN IF NOT EXISTS RotatedAt TIMESTAMP` in `pkg/authstore/ddl.go`, `rotated_at TIMESTAMPTZ` in `pkg/authstore/postgres/ddl.go`, and the column in the startup inventory (`pkg/authstore/inventory.go`). Verify: the inventory and DDL tests pass, and `jennah migrate` against the Spanner emulator and PostgreSQL adds the column.
- [ ] 1.2 Add `authstore.RotationGrace` (30s). `RotateSession` keeps the old row, sets its `RotatedAt` only if empty, inserts the new row with the old `ExpiresAt`, and accepts an old row inside the grace. `VerifySession` applies the same validity rule. Both stores. Verify: the conformance cases in 1.4.
- [ ] 1.3 In the `RotateSession` transaction, delete the user's rows rotated more than the grace ago and rows past their `ExpiresAt`, on both stores. Verify: a conformance case that rotates a login 24 times, an hour apart, and finds at most two rows for that user.
- [ ] 1.4 Conformance cases for both stores:
  - three rotations of one token inside the grace all succeed, and each new token verifies;
  - a rotation 31 seconds after the first fails;
  - a rotated token used past the login's `ExpiresAt` fails, inside the grace or not;
  - removing the member invalidates a token rotated 5 seconds earlier;
  - revoking a new token leaves its siblings working.

  Update the existing case that expects the old token to fail at once after a rotation. Verify: `go test ./pkg/authstore/...` with `SPANNER_EMULATOR_HOST` and `TEST_POSTGRES_DSN` set.
- [ ] 1.5 Without the column, rotation deletes the old row as today. The store learns whether the column exists from the information schema on first use, and checks again every 5 minutes while it is missing. Verify: a test against a database without the column, where sign-in, refresh, and a second refresh with the old token behave as before (the last one fails), and after adding the column the grace applies within 5 minutes without a restart (use an injectable clock).

## 2. Server

- [ ] 2.1 `RefreshToken` (`jennah/services/auth.go`) needs no new logic beyond the store, but its comments and the `RotateSession` doc must describe the grace. Add a service test with three concurrent `RefreshToken` calls on one token that all return distinct, working refresh tokens. Verify: `go test ./jennah/services/ -run Refresh`.

## 3. Web Console

- [ ] 3.1 `freshAccessToken` (`app/src/lib/auth.ts`) no longer destroys the session on a failed refresh. It returns null and leaves the cookie as it was. Verify: a test where the backend refresh fails and the session is neither destroyed nor saved.
- [ ] 3.2 `/api/auth/refresh` calls the refresh itself and tells failures apart:
  - a `401` clears the session and redirects to `/login`;
  - any other failure keeps the session and answers `503` with a link back to the destination;
  - the second arrival for the same destination clears the session before redirecting to `/login`.

  Verify: route tests for the three cases plus success, and `npm test` passes.

## 4. Docs and release

- [ ] 4.1 Docs: in the self-hosting page's upgrade notes, say that v0.8.0 needs `jennah migrate` for the sessions column, and what happens without it. Verify: the strict docs build passes.
- [ ] 4.2 Run the full suite on fsys (both stores) and the console tests. With the user's OK, commit, push, and release OSS v0.8.0 (title `server-v0.8.0`), with notes that lead with the migration.
- [ ] 4.3 Jennah Cloud, with the user's OK at each step:
  - compare the live MainDB schema with v0.8.0 and run `jennah migrate --control-plane-only`;
  - bump `jennah-enterprise` and release the server, the console, and the docs;
  - check in the server logs that `RefreshToken: rotate session: session invalid` no longer appears in bursts while the console is in use.

## Workflow follow-up

- Archive `fix-session-refresh-race` after the Cloud check.
