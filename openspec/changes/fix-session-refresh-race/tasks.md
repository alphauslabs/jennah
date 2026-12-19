# Tasks

## 1. Store

- [x] 1.1 Add the nullable rotation column on both stores: `ALTER TABLE Sessions ADD COLUMN IF NOT EXISTS RotatedAt TIMESTAMP` in `pkg/authstore/ddl.go`, `rotated_at TIMESTAMPTZ` in `pkg/authstore/postgres/ddl.go`, and the column in the startup inventory (`pkg/authstore/inventory.go`). Verify: the inventory and DDL tests pass, and `jennah migrate` against the Spanner emulator and PostgreSQL adds the column.
- [x] 1.2 Add `authstore.RotationGrace` (30s). `RotateSession` keeps the old row, sets its `RotatedAt` only if empty, inserts the new row with the old `ExpiresAt`, and accepts an old row inside the grace. `VerifySession` applies the same validity rule. Both stores. Verify: the conformance cases in 1.4.
- [x] 1.3 In the `RotateSession` transaction, delete the user's rows rotated more than the grace ago and rows past their `ExpiresAt`, on both stores. Run cleanup only on the first rotation of `oldHash` (`!rotatedAt.Valid`). On PostgreSQL, select spent `token_hash` rows with `ORDER BY token_hash FOR UPDATE SKIP LOCKED` before deleting them so concurrent refreshes across logins of the same user cannot deadlock. Verify: a conformance case that rotates a login 24 times, an hour apart, and finds at most two rows for that user, plus a concurrent multi-login refresh test for the same user.
- [x] 1.4 Conformance cases for both stores:
  - three rotations of one token inside the grace all succeed, and each new token verifies;
  - a rotation 31 seconds after the first fails;
  - a rotated token used past the login's `ExpiresAt` fails, inside the grace or not;
  - removing the member invalidates a token rotated 5 seconds earlier;
  - revoking a new token leaves its siblings working.

  Update the existing case that expects the old token to fail at once after a rotation. Verify: `go test ./pkg/authstore/...` with `SPANNER_EMULATOR_HOST` and `TEST_POSTGRES_DSN` set.
- [x] 1.5 Without the column, rotation deletes the old row as today. The store learns whether the column exists from the information schema on first use (shared by both `VerifySession` and `RotateSession`), and checks again every 5 minutes while it is missing. On PostgreSQL, filter `information_schema.columns` by `current_schema()` instead of hardcoding `public`. Verify: a test against a database without the column, where `VerifySession` and `RotateSession` behave as before (the old token fails immediately after rotation), and after adding the column the grace applies within 5 minutes without a restart (use an injectable clock).

## 2. Server

- [x] 2.1 Update `RefreshToken` (`jennah/services/auth.go`) to map only `authstore.ErrSessionInvalid`, `authstore.ErrNotMember`, and `authstore.ErrUserNotFound` to `codes.Unauthenticated` (or `codes.PermissionDenied` for a rejected enterprise switch), and return `codes.Internal` on unexpected store errors. Update its comments and the `RotateSession` doc to describe the grace. Add a service test with three concurrent `RefreshToken` calls on one token that all return distinct, working refresh tokens, plus a unit test verifying a transient store error returns `codes.Internal`. Verify: `go test ./jennah/services/ -run Refresh`.

## 3. Web Console

- [x] 3.1 `freshAccessToken` (`app/src/lib/auth.ts`) no longer destroys the session on a failed refresh. It returns null and leaves the cookie as it was. Add per-token in-process single-flight coalescing so concurrent calls on the same instance with the same refresh token share one backend refresh. Verify: a test where the backend refresh fails and the session is neither destroyed nor saved, and a test where parallel calls with the same refresh token issue one backend refresh.
- [x] 3.2 `/api/auth/refresh` calls the refresh itself and tells failures apart:
  - a `401` clears the session and redirects to `/login`;
  - any other failure keeps the session and answers `503` with a link back to the destination;
  - the second arrival for the same destination clears the session before redirecting to `/login`.

  Verify: route tests for the three cases plus success, and `npm test` passes.
- [x] 3.3 Update `requireIdentity` (`app/src/lib/guard.ts`) to redirect to `/api/auth/refresh` only when `backend.whoami` throws a `BackendError` with status `401`, and re-throw non-`401` errors. Verify: unit tests showing `401` redirects to `/api/auth/refresh` while `503` and network errors do not redirect or clear the session.

## 4. Docs and release

- [x] 4.1 Docs: in the self-hosting page's upgrade notes, say that v0.9.0 needs `jennah migrate` for the sessions column, and what happens without it. Verify: the strict docs build passes.
- [x] 4.2 Run the full suite locally (both stores) and the console tests. With the user's OK, commit, push, and release OSS v0.9.0 (title `server-v0.9.0`), with notes that lead with the migration.
- [ ] 4.3 Jennah Cloud, with the user's OK at each step:
  - compare the live MainDB schema with v0.9.0 and run `jennah migrate --control-plane-only`;
  - bump `jennah-enterprise` and release the server, the console, and the docs;
  - check in the server logs that `RefreshToken: rotate session: session invalid` no longer appears in bursts while the console is in use.

## Workflow follow-up

- Archive `fix-session-refresh-race` after the Cloud check.
