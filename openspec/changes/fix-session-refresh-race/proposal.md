# Proposal

## Why

Web Console users are signed out at random, about once in each hour of use. When the console's access token is about to expire, a page's parallel requests each refresh it with the same refresh token. The first refresh rotates the token and deletes the old one, so the others fail with `session invalid`. The console then clears the session cookie on each failed request, and when one of those responses reaches the browser last, the user is signed out. Jennah Cloud's logs show these failed rotations in bursts, on both server instances at the same moment, several times a day.

## What Changes

- After a refresh rotates a session, the old refresh token keeps working for 30 seconds, so parallel refreshes started with it also succeed. It still stops at the login's hard expiry, a revoke, or the member's removal, as today.
- A refresh with a token that was rotated more than 30 seconds ago fails as it does today.
- Rotated sessions are deleted once their 30 seconds are over, so a login keeps a few rows, not one per hour.
- The console no longer clears the session cookie when a refresh fails inside a request. The request fails on its own, and the session cookie that another response set is kept. It also coalesces concurrent refreshes for the same refresh token in-process to avoid redundant rotations on the same server instance.
- The server returns `5xx` (`Internal`) rather than `401` (`Unauthenticated`) on transient store failures during refresh, so the console never clears a valid session because of a database blip.
- The console clears the session only when the sign-in refresh route, which a page navigates to, is told that the refresh token is no longer valid, and on sign-out.
- **Database:** the sessions table gets one new nullable column, the time the session was rotated. `jennah migrate` adds it. Until it exists, the server rotates sessions as it does today.

## Capabilities

### New Capabilities
- `sign-in-sessions`: how refresh tokens are rotated, how long a rotated one keeps working, and when the Web Console keeps or clears its session.

### Modified Capabilities

None.

## Impact

- `pkg/authstore` (Spanner) and `pkg/authstore/postgres`: the new column, `RotateSession` and `VerifySession`, cleanup of the login's expired rotated sessions, and the conformance suite.
- `jennah/services/auth.go`: `RefreshToken` uses a rotated session inside the grace window, maps only session, membership, and account domain errors to `Unauthenticated` (`401`), and returns `Internal` (`5xx`) on transient store errors.
- `app/src/lib/auth.ts`, `app/src/app/api/auth/refresh/route.ts`, and `app/src/lib/guard.ts`: when the console clears its session, in-process refresh coalescing, and `401`-only refresh redirects from the page guard.
- Release: an OSS minor version with a schema change. On Jennah Cloud, run `jennah migrate` before the server release. Self-hosted deployments that skip the migration keep today's behavior.
- No API or SDK change.
