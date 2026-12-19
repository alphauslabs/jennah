# Design

## Context

See proposal.md (Why) for the failure. The current state that shapes the fix:

- A login is one row in the sessions table (`Sessions` on Spanner, `sessions` on PostgreSQL), keyed by the refresh token's hash, with `ExpiresAt` (the login's hard expiry, `auth.refreshTTL`, 720h by default) and `RevokedAt`.
- `RefreshToken` (`jennah/services/auth.go`) calls `VerifySession`, re-checks membership, then `RotateSession`, which inserts a row for the new token with the same `ExpiresAt` and deletes the old row in one transaction. A second refresh with the old token finds no row and gets `Unauthenticated`.
- Removing a member revokes every session row of that user in that enterprise, by `UserId` and `EnterpriseId`. Logout revokes the one presented token.
- Nothing deletes expired session rows today.
- The console keeps both tokens in a sealed cookie. `freshAccessToken` (`app/src/lib/auth.ts`) refreshes within 60 seconds of the access token's expiry, and on any failure calls `session.destroy()`, which sets an empty cookie on that response. 39 route handlers call it. Pages cannot set cookies, so they redirect to `/api/auth/refresh`, which forces a refresh. A second arrival for the same destination within 30 seconds goes to `/login`. `/login` sends a session that still holds both tokens back to its destination.
- The startup schema check (`pkg/authstore/inventory.go`) lists every column MainDB should have and logs any that are missing. The server keeps running.

## Goals / Non-Goals

**Goals:**
- Parallel refreshes of one login all succeed, on both stores and across server instances.
- A failed refresh in one console request never signs the user out by itself.
- No new way for a refresh token to outlive its login.

**Non-Goals:**
- Expiring session rows in general. Only the rotated rows this change keeps are cleaned up. A sweep of hard-expired rows is separate work.
- Revoking a login's earlier tokens on logout. See Risks.

## Decisions

### D1. Keep the rotated row and mark when it was rotated

Add a nullable `RotatedAt` timestamp (`rotated_at` on PostgreSQL). `RotateSession` no longer deletes the old row. It sets `RotatedAt` to now if it is empty, leaves it if it is set, and inserts the new row with the old row's `ExpiresAt`. `VerifySession` and `RotateSession` treat a row as valid when it is not revoked, `now < ExpiresAt`, and `RotatedAt` is empty or `now < RotatedAt + 30s`.

The grace is a constant (`authstore.RotationGrace`), not a setting. 30 seconds covers a page's parallel requests and the network between the console and the server, and nobody needs to tune it.

Alternatives considered:
- Shorten the old row's `ExpiresAt` to now + 30s instead of a new column. A second refresh inside the grace would then copy the shortened expiry onto its new row, and a user whose browser kept that row's cookie would be signed out at the next refresh. The new rows need the original expiry, which only a separate column keeps.
- Return the same new token to every refresh inside the grace. The server stores only hashes, so it would have to keep the raw new token somewhere. Several valid sibling tokens are simpler and just as safe, because all of them stop at the same hard expiry.

### D2. Delete a login's spent rows during its next refresh

Inside the `RotateSession` transaction, delete this user's rows whose `RotatedAt` is older than the grace, and rows whose `ExpiresAt` has passed. Run this cleanup only on the first rotation of `oldHash` (when `RotatedAt` is empty), so parallel retries inside the grace window avoid redundant scans and write-lock contention.

On Spanner, rows are read through `SessionsByUser`. Because `SessionsByUser` indexes `UserId` without storing `ExpiresAt` or `RotatedAt`, Spanner resolves the user's rows via the index plus base-table lookups, which is why skipping cleanup on parallel retries inside the grace matters.

On PostgreSQL, select spent `token_hash` rows with `ORDER BY token_hash FOR UPDATE SKIP LOCKED` before deleting them, so concurrent refreshes from two different logins of the same user cannot deadlock on overlapping deletes. That bounds a login at its current row plus the rows rotated in the last 30 seconds, and needs no sweeper. A user's other logins are not touched while they are valid.

### D3. Fall back to deleting when the column is missing

The authstore learns whether `RotatedAt` exists from the information schema on first use (shared by both `VerifySession` and `RotateSession`), and checks again every 5 minutes while it is missing, so a migration run while the server is up takes effect without a restart. On PostgreSQL, the `information_schema.columns` query filters by `current_schema()` rather than hardcoding `public`. Without the column, rotation deletes the old row as today, and validity ignores the grace. This keeps a server that was upgraded before `jennah migrate` working, as the spec requires.

Alternative considered: fail at startup when the column is missing. A forgotten migration would then take sign-in down, which is worse than the bug.

### D4. The console clears the session only at the refresh route

`RefreshToken` (`jennah/services/auth.go`) maps only `authstore.ErrSessionInvalid`, `authstore.ErrNotMember`, and `authstore.ErrUserNotFound` to `codes.Unauthenticated` (or `codes.PermissionDenied` for a rejected enterprise switch), and returns `codes.Internal` on unexpected store errors. That ensures `/api/auth/refresh` never mistakes a transient database outage, timeout, or transaction abort for a `401`.

`freshAccessToken` (`app/src/lib/auth.ts`) stops calling `session.destroy()` and leaves the cookie alone when a refresh fails. Its callers already answer `401` when it returns null, so only that request fails. The browser keeps whatever cookie the successful refresh set. It also adds a lightweight per-token in-process single-flight coalescing map to complement (not replace) the 30-second server grace when HTTP/2 multiplexes parallel requests to the same Cloud Run instance.

`requireIdentity` (`app/src/lib/guard.ts`) redirects to `/api/auth/refresh` only when `backend.whoami` throws a `BackendError` with status `401`, and re-throws any other error. This prevents a transient `whoami` failure right after a successful refresh from tripping `RETRY_COOKIE` and clearing the session.

`/api/auth/refresh` calls the refresh itself, so it can tell failures apart:
- `401` from the server (the token expired, was revoked, or the member was removed): clear the session and redirect to `/login`.
- Anything else (the server is unreachable, or a `5xx`): keep the session and answer `503` with a short page that links back to the destination.
- The second arrival for the same destination (the existing retry cookie): clear the session before redirecting to `/login`. Otherwise `/login` would send a session that still holds both tokens back to the destination, and the loop would continue.

Sign-out is unchanged.

## Risks / Trade-offs

- [A stolen refresh token works for up to 30 seconds after the real client rotates it] → It already worked until that rotation. The window is short and capped by the login's expiry, revocation, and member removal. This matches the reuse intervals that common identity providers offer.
- [Logout revokes only the presented token, so the token it replaced can still refresh for up to 30 seconds after a refresh] → Only a client that held the previous token could use it, and the console keeps only the newest. Revoking a whole login needs a login ID on each row, which is out of scope.
- [Sibling tokens from parallel refreshes that the browser did not keep stay valid until their own next rotation, which never comes] → Without single-flight, each hourly burst of `k` parallel refreshes leaves `k - 1` unrotated sibling rows whose `RotatedAt` remains empty until the login's 30-day `ExpiresAt`, which can accumulate to hundreds of rows per active login. The lightweight in-process single-flight map in `freshAccessToken` eliminates most of these for single-instance HTTP/2 bursts, leaving only cross-instance races.
- [The information-schema check adds a read] → It runs once per process, and again every 5 minutes only while the column is missing.

## Migration Plan

1. Add the column to the DDL on both stores (`ALTER TABLE Sessions ADD COLUMN IF NOT EXISTS RotatedAt TIMESTAMP`, and the PostgreSQL equivalent) and to the startup inventory.
2. Release OSS as a minor version (v0.9.0). Its notes say to run `jennah migrate`, and that the fix takes effect once the column exists.
3. Jennah Cloud: check the live schema, run `jennah migrate --control-plane-only`, then release the server, the console, and the docs.
4. Rollback: an older server ignores the column and deletes rotated rows as before. The rows it does not know about expire with their login. The column can stay.
