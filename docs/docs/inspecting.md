# Reading a workspace back

`memory:inspect` lists what a workspace actually holds - the stored chunks, the
graph nodes and edges, and the execution-log steps - without requiring a search query.

It is a **diagnostic and audit** surface, not a retrieval path. Use it to check
what a writer produced, to audit stored history, or to hand someone a complete
account of what you hold about them. Don't use it to feed an agent - that's what
`memory:query` is for.

It is addressed by [scope](scopes.md), so it reads a subject scope exactly as it
reads an agent workspace: `POST /v1/scopes/{scopeId}/memory:inspect`, with
`/v1/agents/{id}/memory:inspect` serving the same operation for agent-shaped
callers. That matters for the last of those uses above, because what one subject's
memory amounts to is a question about a subject scope. The console reads it too, on
either kind's detail page, with the same paging and the same pinning to a single
instant described below; it is read-only there, and commits and supersessions stay
in the CLI and the SDK.

The console renders a log step's thought process as Markdown using the same
subset and safety rules as [approval summaries](approvals.md#formatting-the-summary), and displays tool
input and output as raw source text. Stored values and CLI or API responses are
unchanged.

## Requesting sections

Each section is requested by including it; leave one out and it isn't read. All
present sections are evaluated at **one snapshot**, so they agree with each
other.

```json
{
  "vectors": { "limit": 50 },
  "graph":   { "nodeLimit": 100, "edgeLimit": 100 },
  "log":     { "limit": 50 }
}
```

A request that names no section returns `INVALID_ARGUMENT`.

Chunks come back with their content and metadata but **never their embedding
vector** - it is large and unreadable, and no caller has wanted it.

Inspect is subject to your plan's per-second query rate, but it does not count
against the daily query allowance.

## Paging to the end

Every listing is bounded, and the bounds are lower than people expect:

| Section | Default | Maximum per page |
|---------|---------|------------------|
| `vectors` | 50 | 200 |
| `graph` nodes | 100 | 500 |
| `graph` edges | 100 | 500 |
| `log` | 50 | 200 |

A busy workspace passes those within its first year, so a single response is a
**page**, not an inventory. Each section returns its own continuation token;
feed it back on the next request until the token comes back empty:

```json
{
  "vectors": {
    "limit": 200,
    "pageToken": "<nextChunkToken from the previous response>"
  }
}
```

The graph section pages its two listings separately, with `nodePageToken` and
`edgePageToken`. The log section takes `pageToken`, plus an optional `since`
timestamp that lists only steps from that instant on:

```json
{
  "graph": {
    "nodePageToken": "<nextNodeToken>",
    "edgePageToken": "<nextEdgeToken>"
  },
  "log": { "since": "2026-10-01T00:00:00Z", "pageToken": "..." }
}
```

The response carries one token per listing:

```json
{
  "vectors": { "chunks": [ ... ] },
  "nextChunkToken": "CjE3NTQw...",
  "nextNodeToken": "",
  "nextEdgeToken": "",
  "nextLogToken": ""
}
```

!!! important "Pagination completion"
    An empty `next*Token` in the response indicates that the listing has been returned in full. The pagination loop terminates when that token comes back empty, not upon receiving a short page.

Sections exhaust **independently**. A workspace with thousands of chunks and a
few hundred log steps will report the log done while chunks keep going - keep
paging each listing on its own token.

## Consistency while you page

By default each page is read at its own instant, so a commit landing mid-walk can
show up. That's usually fine for a debug listing and wrong for an audit.

For a stable walk, set `asOf` to the read timestamp of your **first** page and
send the same value on every subsequent request:

```json
{
  "vectors": { "limit": 200, "pageToken": "..." },
  "asOf": "2026-07-31T04:31:16.999646Z"
}
```

Every page then observes the workspace as it was at that instant. The first
response's `readTimestamp` is the value to pin.

!!! note "Storage backend behavior"
    Pinning `asOf` across pages relies on physical time-travel reads and is supported on Google Cloud Spanner (including Jennah Cloud). On self-hosted PostgreSQL and YugabyteDB deployments, each `memory:inspect` call reads at its own current `REPEATABLE READ` snapshot.

!!! warning "`asOf` cannot reach back indefinitely"
    Historical reads are bounded to about an hour. Once the pinned `asOf` is older
    than that, requests fail with `INTERNAL` ("Failed to inspect memory."), so for
    a very large workspace either page faster (raise `limit` to the maximum) or
    accept the unpinned walk.

## Tokens are opaque

Tokens are server-generated position cursors:
- **Do not construct or modify tokens.** Invalid tokens return `INVALID_ARGUMENT`.
- **Tokens are scoped to specific workspaces.** Tokens cannot be used across different scopes.
- **Tokens are transient.** Do not store tokens as persistent bookmarks.

## Worked example

Reading every chunk in a workspace:

=== "Python"

    ```python
    from jennah import Client
    from jennah.agent.v1 import memory_pb2 as mp

    with Client() as client:
        token, chunks = "", []
        while True:
            r = client.memory.InspectMemory(
                mp.InspectMemoryRequest(
                    agent_instance_id=agent_id,
                    vectors=mp.InspectVectors(
                        limit=200, page_token=token),
                ))
            chunks += r.vectors.chunks
            token = r.next_chunk_token
            if not token:
                break        # exhausted - not merely a short page
    ```

=== "TypeScript"

    ```ts
    import { Client } from "jennah-sdk-ts";
    import type {
      VectorChunkInfo,
    } from "jennah-sdk-ts/gen/jennah/agent/v1/memory_pb";

    const client = new Client();
    let token = "";
    const chunks: VectorChunkInfo[] = [];
    while (true) {
      const r = await client.memory.inspectMemory({
        agentInstanceId: agentId,
        vectors: { limit: 200, pageToken: token },
      });
      chunks.push(...(r.vectors?.chunks ?? []));
      token = r.nextChunkToken;
      if (!token) {
        break; // exhausted - not merely a short page
      }
    }
    ```

=== "Go"

    ```go
    agent := jc.Agent(agentID)
    var token string
    var chunks []*jennah.VectorChunkInfo
    for {
    	r, err := agent.Memory.Inspect(ctx, jennah.InspectInput{
    		Vectors: &jennah.InspectVectors{Limit: 200, PageToken: token},
    	})
    	if err != nil {
    		return err
    	}
    	chunks = append(chunks, r.GetVectors().GetChunks()...)
    	token = r.GetNextChunkToken()
    	if token == "" {
    		break // exhausted - not merely a short page
    	}
    }
    ```

    `agent.Vectors.AllChunks` runs this same loop for you as an iterator.

## From the command line

`jnh agents memory inspect` (and `jnh scopes memory inspect`) lists the same
sections. With no section flag it lists all three; narrow with `--chunks`,
`--graph`, and `--log`. `--limit` sets the rows per section (default 50, except
with `--all`; see below).

```bash
# One page per section, with its continuation tokens
jnh agents memory inspect my.agent --chunks

# Every chunk, paged to the end at one pinned instant
jnh agents memory inspect my.agent --chunks --all

# Follow new log steps as they land
jnh agents memory inspect my.agent --log --tail --interval 5s
```

`--all` handles pagination: it walks each requested listing to its
end, pins every page to the first page's read timestamp, and prints one listing
with no tokens. Without `--limit`, it requests the largest page the platform
allows for each section to minimize the number of requests; pass `--limit`
for smaller pages. Like a manual pinned walk, it fails rather than mixing snapshots
if it outlives the hour. `--tail` polls every `--interval` (default 2s) and
prints only rows it has not printed before, until interrupted; it cannot be
combined with `--all`.

To audit embedding truncation across stored chunks, see
[Chunking](chunking.md#reading-the-truncation-report).

Listings include superseded records, since inspect reports what a workspace
holds rather than what is current. Each chunk and edge carries its validity
window; superseded records include an `invalidAt` timestamp (see
[Temporal memory](temporal.md#seeing-what-a-workspace-holds)).
