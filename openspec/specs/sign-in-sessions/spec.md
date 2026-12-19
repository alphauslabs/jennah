# sign-in-sessions Specification

## Purpose

Defines how refresh tokens are rotated, how long a rotated token keeps working, how spent rotated sessions are cleaned up, and when the Web Console keeps or clears its session.

## Requirements

### Requirement: A rotated refresh token keeps working briefly
After a refresh rotates a sign-in session, the replaced refresh token SHALL keep working for 30 seconds, counted from the first rotation and not extended by later use. Each refresh in that time SHALL return its own new refresh token. A rotated token SHALL still stop working at the login's hard expiry, on revocation, and on the member's removal.

#### Scenario: Parallel refreshes with one token
- **WHEN** three requests refresh with the same refresh token within one second
- **THEN** all three succeed, and each returns a refresh token that works

#### Scenario: Token rotated more than 30 seconds ago
- **WHEN** a refresh uses a token that another refresh rotated 31 seconds earlier
- **THEN** it fails as an invalid refresh token

#### Scenario: Grace does not extend the login
- **WHEN** a session is rotated 10 seconds before the login's hard expiry and the old token is used 15 seconds later
- **THEN** the refresh fails, and no refresh token from that login works past the hard expiry

#### Scenario: Member removed during the grace period
- **WHEN** a member is removed from the enterprise and a token that was rotated 5 seconds earlier is then used
- **THEN** the refresh fails

### Requirement: Rotated sessions are cleaned up
The server SHALL delete a login's rotated sessions once their grace period is over, no later than that login's next refresh, so that a login does not keep one stored session for every refresh.

#### Scenario: A day of hourly refreshes
- **WHEN** a login refreshes once an hour for 24 hours
- **THEN** that login has at most the sessions created in its last grace period, plus the current one

### Requirement: Refresh without the rotation column
A server whose database does not yet have the rotation column SHALL keep refreshing sessions as before this change: the old refresh token stops working as soon as it is rotated. It SHALL NOT fail refreshes because the column is missing.

#### Scenario: Server upgraded before migrating
- **WHEN** the new server runs against a database where `jennah migrate` has not added the column
- **THEN** sign-in and refresh work, and a parallel refresh with a rotated token fails as it did before

### Requirement: The Web Console keeps its session when a refresh fails inside a request
When the Web Console fails to refresh the access token while serving a request, it SHALL fail only that request and SHALL NOT clear or rewrite the session cookie. It SHALL clear the session only on sign-out, and when the sign-in refresh route, which a page navigates to, is told that the refresh token is no longer valid.

#### Scenario: One parallel request loses a refresh
- **WHEN** a page's parallel requests refresh together and one of them fails
- **THEN** that request returns an error, and the user stays signed in with the session cookie the successful refresh set

#### Scenario: Backend unreachable
- **WHEN** the refresh route cannot reach the Jennah server
- **THEN** the session cookie is kept, and the user is not signed out

#### Scenario: Refresh token no longer valid
- **WHEN** the refresh route is told that the refresh token has expired or been revoked
- **THEN** the session is cleared and the user is sent to sign in

#### Scenario: Transient store failure during refresh
- **WHEN** the backend store fails transiently during a refresh
- **THEN** the server returns an internal or unavailable error (not an unauthenticated error), and the refresh route keeps the session cookie and answers `503`

#### Scenario: Transient whoami failure on a page load
- **WHEN** a page's identity check fails with a non-`401` backend error
- **THEN** the console does not redirect to `/api/auth/refresh` and does not clear the session cookie
