// Memory-metadata helpers for the console: the published tag grammar, the
// normalization a renderer needs, and the sentences that state what a narrowed read
// promises. Framework-neutral (no "server-only"), no React, so the BFF route, a
// client component and a test all read the same rules.
//
// NOT to be confused with ./datastore.ts, which mirrors the APPLICATION datastore's
// predicate grammar. The two grammars look alike and differ in one load-bearing way:
// a datastore predicate binds a TYPED value resolved from the dataset's schema, so
// its comparisons order numerically where the column says so, while a memory tag is
// a string with no type attached and its ordered comparisons are LEXICOGRAPHIC. That
// is the platform's choice, not an omission here, and it is why these two modules do
// not share a value binder: there is nothing to bind.
//
// The backend is the authority for all of it (jennah/services/memory.go's
// validateMetadata / toStoreMetadataFilters). Everything here mirrors it so the
// browser can present the grammar and refuse a typo without a round trip; it is
// never the only check.

// ---------------------------------------------------------------------------
// The tag grammar
// ---------------------------------------------------------------------------

// OPERATORS is the platform's PUBLISHED metadata-filter operator set, in full
// (agent/v1 MetadataFilter.Operator), with nothing added and nothing left out.
//
// Offering the full set is the point: the grammar is uniform across every memory
// kind and every client, so a console that quietly served equality alone would be a
// narrower dialect of it. What the platform DOESN'T have stays absent here too:
// there is no negation and no disjunction, both considered and cut rather than
// overlooked, so a bounded range is two filters on the same key.
export const OPERATORS = [
  { value: "OPERATOR_EQUALS", label: "=" },
  { value: "OPERATOR_LESS_THAN", label: "<" },
  { value: "OPERATOR_LESS_THAN_OR_EQUAL", label: "≤" },
  { value: "OPERATOR_GREATER_THAN", label: ">" },
  { value: "OPERATOR_GREATER_THAN_OR_EQUAL", label: "≥" },
] as const;

export type Operator = (typeof OPERATORS)[number]["value"];

// isOperator reports whether a raw string is one of the published operators.
//
// The BFF checks this rather than forwarding whatever arrived, and the check is
// load-bearing rather than belt-and-braces. Measured against prod: an unrecognised
// operator NAME over REST is silently resolved to equality (the gateway maps an
// unknown enum name to 0, and 0 means equality), so the platform's promise that an
// unimplemented operator is refused rather than quietly downgraded does not hold for
// that spelling. A numeric operator out of range IS refused, with 501.
//
// So this is the check that keeps the console out of that hole: only the five names
// below ever leave here, and anything else is refused before it can be reinterpreted.
// A filter that silently meant something other than what was asked for would return a
// plausible result set that is wrong.
export function isOperator(s: string): s is Operator {
  return OPERATORS.some((o) => o.value === s);
}

// MAX_FILTERS mirrors agentstore.MaxMetadataFilters: filters per SECTION, not per
// request, and the same bound in every section.
export const MAX_FILTERS = 8;

// MAX_KEY_LEN mirrors agentstore.MaxMetadataKeyLen.
export const MAX_KEY_LEN = 128;

// KEY_RE mirrors agentstore.ValidMetadataKey. The charset is narrow for the same
// reason `properties` is not filterable at all: a key reaches the data plane as a
// bound parameter against a normalized column, and keeping it to this alphabet is
// what makes that provable rather than argued.
const KEY_RE = /^[A-Za-z0-9_.-]+$/;

// validateKey returns null when s is a usable metadata key, or a human-readable
// reason it is not.
export function validateKey(s: string): string | null {
  if (!s) return "A filter needs a key.";
  if (s.length > MAX_KEY_LEN) {
    return `A metadata key cannot exceed ${MAX_KEY_LEN} characters.`;
  }
  if (!KEY_RE.test(s)) {
    return 'A metadata key may contain only letters, digits, ".", "_" and "-".';
  }
  return null;
}

// WireFilter is one metadata predicate in the shape the platform's JSON transcoding
// expects (agent/v1 MetadataFilter). `operator` is always sent explicitly: it
// defaults to equality on the wire, and sending what was chosen rather than relying
// on a default keeps the request readable in a trace.
export interface WireFilter {
  key: string;
  value: string;
  operator: Operator;
}

// parseFilters validates a caller-supplied filter list against the published
// grammar and returns it in wire shape. Throws with a caller-facing reason.
//
// This is the BFF's re-check of what arrived from the browser, not a substitute for
// the platform's own. It refuses the shapes the platform defines as illegal (an
// unknown operator, a key outside the charset, more filters than a section takes) so
// the only thing that can reach the platform is a request in a form it defines. It
// does NOT interpret the filters: a key it accepts is still just a key, and whether
// anything carries it is the platform's answer to give.
export function parseFilters(raw: unknown): WireFilter[] {
  if (!Array.isArray(raw)) return [];
  if (raw.length > MAX_FILTERS) {
    throw new Error(`At most ${MAX_FILTERS} filters per section.`);
  }
  return raw.map((f) => {
    const o = (f ?? {}) as Record<string, unknown>;
    const key = String(o.key ?? "").trim();
    const bad = validateKey(key);
    if (bad) throw new Error(bad);
    // Operator defaults to equality when the browser sends none, matching the wire
    // default. Anything present but unknown is refused rather than defaulted: a
    // caller who named an operator meant it.
    const raw_op = String(o.operator ?? "");
    if (raw_op && !isOperator(raw_op)) {
      throw new Error("That comparison is not one the platform supports.");
    }
    const operator = (raw_op || "OPERATOR_EQUALS") as Operator;
    // A value is NOT trimmed and NOT required to be non-empty: the stored value is
    // whatever was written, an empty string included, and trimming here would fail
    // to match a tag whose value legitimately carries a space.
    const value = typeof o.value === "string" ? o.value : String(o.value ?? "");
    return { key, value, operator };
  });
}

// ---------------------------------------------------------------------------
// Reading tags back out
// ---------------------------------------------------------------------------

// Tags is an item's metadata as the console holds it: a flat string map, empty when
// the item carries none.
export type Tags = Record<string, string>;

// normalizeTags reads a wire metadata map into a Tags. An absent map, an empty one,
// and a non-object all yield {} — the platform omits an empty map from JSON, so
// absent and empty are the same answer and there is nothing to distinguish.
//
// Non-string values are DROPPED rather than stringified. The platform's map is
// <string, string> so this cannot happen against a real backend; if it somehow did,
// showing `[object Object]` as a tag value would be inventing one.
export function normalizeTags(raw: unknown): Tags {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return {};
  const out: Tags = {};
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    if (typeof v === "string") out[k] = v;
  }
  return out;
}

// tagEntries returns an item's tags as key-ordered pairs, so two renders of
// identical data agree. JSON object order follows insertion, which follows whatever
// order the backend's map iteration produced, so an unsorted render could reshuffle
// between two polls of unchanged data.
export function tagEntries(tags: Tags | undefined | null): [string, string][] {
  return Object.entries(tags ?? {}).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
}

// hasTags reports whether anything should be rendered for an item's tags. An item
// carrying none renders NOTHING: no label, no empty list, so a scope that tags
// nothing looks exactly as it did before tags were shown at all.
export function hasTags(tags: Tags | undefined | null): boolean {
  return tagEntries(tags).length > 0;
}

// ---------------------------------------------------------------------------
// The two labels, and why they are two
// ---------------------------------------------------------------------------

// TAGS_LABEL / PROPS_LABEL label the two halves of a graph row. Both carry whether
// they are filterable, and that is the load-bearing part rather than decoration:
// `properties` and `metadata` are the PAYLOAD and the filterable INDEX of the same
// item, only one of them can be narrowed on, and a view that showed them as one
// property bag (or showed the payload alone, which is what this console did) teaches
// a reader the wrong model of what they can ask for.
export const TAGS_LABEL = "Metadata (filterable)";
export const PROPS_LABEL = "Properties (not filterable)";

// showPropsLabel decides whether a graph row's PAYLOAD block carries its label. It is
// labelled only where tags sit beside it, and unlabelled otherwise.
//
// This reconciles two requirements that pull against each other on the same row. The
// separation requirement's antecedent is "where an item carries BOTH a free-form
// payload and tags", so it is disambiguation between two visible things that is being
// asked for. The no-change requirement is unconditional: an item carrying no tags is
// presented as it was before tags were presented at all. A row with properties and no
// tags satisfies only the second, so labelling it would be a visible change to an
// untagged scope in exchange for disambiguating it from something not on screen.
//
// The tags half needs no such rule: it renders nothing at all when empty, so it can
// always carry its label when it renders.
export function showPropsLabel(tags: Tags | undefined | null): boolean {
  return hasTags(tags);
}

// ---------------------------------------------------------------------------
// What a narrowed read promises
// ---------------------------------------------------------------------------

// NARROWING_RULE states where the filter is applied, which is the one property of a
// narrowed read a caller cannot infer from the result they get back.
//
// It is stated in the interface, not just the docs, because the wrong model is the
// intuitive one: a reader who assumes a post-filter will read an empty result as
// "this tag has no memory" when it actually means "another session has been busier".
export const NARROWING_RULE =
  "Filters are applied before selecting results. A filtered log read returns that tag's most recent steps, not the most recent steps overall; a filtered search returns the nearest matching chunks.";

// SMALL_RESULT_NOTE explains a result shorter than the requested maximum. Fewer
// matches is the caller's own narrowing, reproducible from the filters they sent, so
// it must not be dressed up as truncation.
export const SMALL_RESULT_NOTE =
  "If fewer items matched than the maximum, all matching items are shown.";

// MISSING_KEY_NOTE is the rule that surprises people: an item that does not carry
// the filtered key matches no operator at all, equality included.
export const MISSING_KEY_NOTE =
  "Items without the filtered key do not match any operator.";

// LEXICOGRAPHIC_NOTE is why "10" sorts before "9". A metadata value is a string with
// no type attached and the platform never guesses at one.
export const LEXICOGRAPHIC_NOTE =
  "Range comparisons use lexicographic (byte) order, which works for ISO-8601 dates and zero-padded numbers.";

// NO_PAGING_NOTE says what this mode does not do. The listing pages to exhaustion
// and a narrowed read does not page at all, so the absence of a pager is the honest
// rendering of the operation rather than a gap.
export const NO_PAGING_NOTE =
  "Filtered reads return a single bounded result set without pagination. Increase the maximum to see more results.";

// GRAPH_ABSENCE says why there is no graph section here, for a reader who would
// otherwise hunt for the control. It is a note, not a disabled control: the platform
// narrows graph elements INSIDE a traversal, and this console lists graph rows
// rather than walking them, so there is nothing here to attach a filter to.
export const GRAPH_ABSENCE =
  "Graph tags are shown in the listing tab. Graph filtering applies during graph traversal via the API.";

// ---------------------------------------------------------------------------
// Refusals
// ---------------------------------------------------------------------------

// queryFailure reads a refused narrowed read back to the caller.
//
// The statuses mean genuinely different things and each has a different next step,
// which is why this is a mapping rather than one generic message. Two of them are
// worth naming explicitly:
//
//   - 501 is an operator (or a section shape) this platform version does not
//     implement, and the backend's own words say WHICH. Collapsing it into a generic
//     failure would hide the one thing that would let a caller fix the request. It
//     also covers server-side query embedding not being configured for the region,
//     which is a deployment fact no console can reword usefully.
//   - 403 and 404 stay DISTINCT and are not collapsed into each other. A scope the
//     caller cannot reach is already answered as not-found by the platform
//     (fix-scope-existence-disclosure), so a 403 that arrives here can only be a
//     missing permission — the one refusal a caller can act on.
export function queryFailure(status: number, serverMessage: string, retryAfterSeconds = 0): string {
  const said = serverMessage.trim();
  switch (status) {
    case 429:
      // A plan limit (add-free-tier). The platform's words name which limit and when
      // it resets (the daily allowance at UTC midnight); a per-second refusal also
      // carries a retry delay.
      if (retryAfterSeconds > 0) {
        return `${said || "Too many queries per second for your plan."} Try again in ${retryAfterSeconds}s.`;
      }
      return said || "Your plan's query limit was reached. Try again later.";
    case 400:
      return (
        said ||
        "The platform refused that query. Check the filter keys and the maximum you asked for."
      );
    case 403:
      return "You don't have permission to read this scope's memory (agent.memory:read).";
    case 404:
      return "This memory is no longer readable. The scope may have been deleted, or your access to it may have been withdrawn.";
    case 501:
      return (
        said ||
        "The platform doesn't implement part of that query. It was refused rather than answered with something narrower."
      );
    default:
      return "Couldn't run that query. Nothing was changed; try again.";
  }
}
