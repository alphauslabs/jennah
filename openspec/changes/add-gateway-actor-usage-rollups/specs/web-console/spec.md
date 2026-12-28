# Spec Delta

## ADDED Requirements

### Requirement: Top callers and Gateway topology include non-API-key actor callers
In the `/` (**Agent gateway**) console, **Top callers** SHALL render a unified ranked list merging `usage.byKey` and `usage.byActor` (for both bounded windows and **All time**), sorted by `usdMicros` descending, `totalTokens` descending, and display label ascending, showing the top `10` entries. Actor rows SHALL use the same `callerLabel` formatting as **Recent traffic** (for example `otlp_claude_code:alice@example.com` or `jwt:8d0ee8fd`), with an `OTLP` badge when `authType` starts with `"otlp"`. In **Gateway topology**, the `CALLERS` column and gateway detail/overflow drawers SHALL include distinct observed actors from `by_gateway[].actors` alongside API keys from `by_gateway[].key_ids`, labeled with `callerLabel` and connected to their originating gateway or OTLP sink nodes.

#### Scenario: Top callers merges API keys and passive OTLP actors without double-counting
- **WHEN** `usage` contains API-key entries in `byKey` and non-API-key entries in `byActor` (for either a bounded window or **All time**)
- **THEN** **Top callers** renders both sets together sorted by estimated USD then total tokens, preserves exact email `actorId` values, tags `otlp*` actor rows with an `OTLP` badge, and preserves `revoked` badges on revoked API keys

#### Scenario: Gateway topology renders incoming actor caller nodes for passive OTLP sinks
- **WHEN** an OTLP sink entry in `by_gateway` has an empty `keyIds` list and `actors: [{ actorId: "alice@example.com", authType: "otlp_claude_code" }]`
- **THEN** **Gateway topology** renders a caller node labeled `otlp_claude_code:alice@example.com` connected to that OTLP sink node, and hovering or clicking the node or sink highlights the edge and lists the actor in the detail panel

## MODIFIED Requirements

### Requirement: Recent traffic caller filter stays aligned with table callers and refreshes live
In the `/` (**Agent gateway**) **Recent traffic** filter bar, the **All callers** selector SHALL list callers observed in loaded gateway events (both API-key callers with a non-empty `keyId` and non-API-key callers with an empty `keyId` and non-empty `actorId`), in `usage.byKey`, and in `usage.byActor` inside a primary `Observed callers` group, with labels consistent with the table's **Caller** column. Observed callers SHALL be retained cumulatively across filtered views during the page session so filtering to one caller does not remove the other options. Remaining enterprise API keys with no observed traffic in the current session SHALL appear in a secondary `Other API keys` group, omitted when empty. Selecting an API-key caller SHALL filter `/api/gateway/events` with `keyId`, and selecting a non-API-key caller SHALL filter `/api/gateway/events` with `actorId`. Live refresh (**Refresh** and 30-second **Auto-refresh**) SHALL fetch `GET /api/apikeys` to update key labels and revoked status, and SHALL stop calling `GET /api/apikeys` for the remainder of the session after receiving HTTP `403`. When `apiKeys` is empty (for example, when the member lacks `iam.apikeys:read`) but observed callers exist, the console SHALL still render the `<select>` caller dropdown instead of degrading to a raw text input. When rendering caller labels (`callerLabel`), email-shaped `actorId` values containing `@` SHALL be preserved without 8-character truncation, while non-email identifiers longer than 8 characters SHALL continue to be shortened to 8 characters.

#### Scenario: Passive OTLP or JWT caller visible in Recent traffic appears in the caller filter and filters events via actorId
- **WHEN** a non-API-key caller (`keyId = ""`, `actorId != ""`) appears in loaded **Recent traffic** events or in `usage.byActor` (even if not on the current page of events) and the operator selects that caller and clicks **Apply**
- **THEN** the caller appears in the `Observed callers` group with the same label shown in the table's **Caller** column, and the console fetches `/api/gateway/events` with `actorId` set to that caller's identifier

#### Scenario: Newly created or revoked API key updates in the caller filter and table on Refresh or Auto-refresh without a page reload
- **WHEN** an API key is created or revoked while `/` is open and the operator clicks **Refresh** or a 30-second **Auto-refresh** tick runs
- **THEN** the console calls `GET /api/apikeys`, refreshes the key list, updates the resolved label and `(revoked)` suffix in both the caller dropdown and the Recent traffic table, and requires no full page reload

#### Scenario: Filtering to one observed caller preserves the other observed callers in the dropdown
- **WHEN** the operator has observed callers A and B loaded in the session, selects caller A, and clicks **Apply** so the table contains only caller A's events
- **THEN** both caller A and caller B remain selectable inside the `Observed callers` group so the operator can switch directly back to caller B or **All callers**

#### Scenario: Enterprise API keys without observed traffic are separated under Other API keys
- **WHEN** an enterprise has API key `"unused-key"` with no traffic in the loaded `events` or `usage.byKey` alongside active callers with traffic
- **THEN** `"unused-key"` appears in the secondary `Other API keys` group rather than mixed into `Observed callers`, and `Other API keys` is omitted when every enterprise API key is already observed

#### Scenario: Member with gateway.events:read but without iam.apikeys:read still gets a working caller dropdown and avoids repeated 403 requests
- **WHEN** a member holds `gateway.events:read` without `iam.apikeys:read`, opens `/` with existing gateway events, and triggers **Refresh** or **Auto-refresh**
- **THEN** the caller dropdown remains a `<select>` populated from observed callers, the first `403` from `GET /api/apikeys` latches off further `/api/apikeys` requests for that session, and no repeated `403` polls are sent

#### Scenario: Email actorId values render cleanly without 8-character truncation while UUIDs remain shortened
- **WHEN** the table and caller filter render a passive OTLP event with `authType = "otlp_claude_code"` and `actorId = "alice@example.com"`, alongside a JWT event with `authType = "jwt"` and `actorId = "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9"`
- **THEN** the email caller displays as `"otlp_claude_code:alice@example.com"` without truncation, and the UUID caller continues to display as `"jwt:8d0ee8fd"`
