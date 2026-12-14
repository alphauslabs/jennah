// Selector helpers for the console. A selector says WHICH resources a role or API
// key may reach: the second, orthogonal half of authorization (permissions say
// what KIND of operation). Access is default-deny: an empty selector set reaches
// nothing, which is what a freshly invited member holds.
//
// Selectors live in NAMESPACES, one per resource family (agent, dataset). The
// grammar is shared, because every selector-addressable id has the same shape.
// Reach is NOT shared: the backend resolves and contains each namespace
// separately (internal/authz/selector.go), so blanket agent reach grants nothing
// over datasets and cannot fund a dataset grant. Describing one namespace's reach
// with another's noun would imply the opposite of that rule, which is why the
// helpers here take a namespace rather than assuming "agent".
//
// The backend is the authority. Everything here is a client-side convenience so
// the form can reject a typo immediately instead of round-tripping; it must never
// be the only check, and it deliberately mirrors the server grammar rather than
// inventing a looser one.

import { PERMISSIONS, type Capabilities } from "./perms";

// BLANKET reaches every resource in the namespace. Granting it requires that
// namespace's access:manage permission (see SelectorNamespace.managePermission).
export const BLANKET_SELECTOR = "*";

// SELECTOR_SEPARATOR is the hierarchy separator inside a resource id. It is "."
// and never "/": the id occupies a single REST path segment, so an id with a "/"
// is unreachable through the HTTP gateway.
export const SELECTOR_SEPARATOR = ".";

// MAX_SELECTORS_PER_GRANT mirrors authz.MaxSelectorsPerGrant.
export const MAX_SELECTORS_PER_GRANT = 32;

// MAX_SELECTOR_LEN mirrors authz.MaxSelectorLen.
export const MAX_SELECTOR_LEN = 128;

// RESOURCE_ID_RE mirrors authz.IsValidResourceID: lowercase letters, digits, ".",
// "_" and "-", starting and ending on a letter or digit. One expression serves
// every namespace because the grammar is namespace-invariant on the backend too;
// only the noun in an error message differs.
const RESOURCE_ID_RE = /^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$/;

// selectorError returns null when s is a valid selector in a namespace whose
// resources are called `noun`, or a human-readable reason it is not. The three
// legal forms are an exact id, a "prefix.*" subtree, and the blanket "*".
function selectorError(s: string, noun: string): string | null {
  if (!s) return "A selector cannot be empty.";
  if (s.length > MAX_SELECTOR_LEN) return `A selector cannot exceed ${MAX_SELECTOR_LEN} characters.`;
  if (s === BLANKET_SELECTOR) return null;
  const stars = (s.match(/\*/g) ?? []).length;
  if (stars > 1) return 'A selector may contain at most one "*".';
  if (stars === 1) {
    if (!s.endsWith(`${SELECTOR_SEPARATOR}*`)) {
      // Catches "sup*.bot" (mid-string) and "support*" (no separator before the
      // star). The latter matters: as a raw prefix it would also match
      // "supportive-bot", which is exactly the over-grant the grammar prevents.
      return 'A wildcard selector must be "*" or end with ".*".';
    }
    const prefix = s.slice(0, -2);
    if (!RESOURCE_ID_RE.test(prefix)) {
      return `The part before ".*" must be a valid ${noun} ID (lowercase letters, digits, ".", "_", "-").`;
    }
    return null;
  }
  if (!RESOURCE_ID_RE.test(s)) {
    return `An exact selector must be a valid ${noun} ID (lowercase letters, digits, ".", "_", "-").`;
  }
  return null;
}

// SelectorField is the name a namespace's selector set carries on the console's
// own models (ApiKey, CustomRole) and in its BFF request bodies. It is also the
// gateway's camelCase field name, so one key serves the model, the request, and
// the response.
export type SelectorField = "agentSelectors" | "datasetSelectors" | "subjectSelectors";

// SelectorNamespace is everything the console needs to present and collect reach
// in one resource family. Adding a family is one entry here rather than an edit
// to every component that renders reach; that drift produced the defect this
// table exists to fix (keys grew agent selectors, roles never grew dataset ones).
export interface SelectorNamespace {
  // id matches the backend's authz.Namespace value, and is what appears in the
  // refusal messages the backend authors.
  id: "agent" | "dataset" | "subject";
  // field is the camelCase field on ApiKey/CustomRole and in BFF request bodies.
  field: SelectorField;
  // wireField is the snake_case field on the backend's own JSON.
  wireField: string;
  // noun/plural name the resources reached, for copy that must not borrow another
  // namespace's word.
  noun: string;
  plural: string;
  // label titles the namespace's input and its reach line.
  label: string;
  // example is a placeholder showing the grammar's three forms in this namespace.
  example: string;
  // consequence is what a grant in this namespace CONFERS, in one sentence, shown
  // where reach is offered. Optional because most namespaces need no warning beyond
  // the resource's own name: "reaches dataset acme.prod" says what it does. The
  // subject namespace does need one, because "reaches subject acme.user.4821" does
  // not read as "can read everything the platform holds about that person", and a
  // blanket grant there covers every person in the enterprise, present and future.
  //
  // It lives on the table rather than as a conditional in the three components that
  // render reach, so a fourth namespace with its own consequence is an entry and not
  // another branch.
  consequence?: string;
  // validate is the grammar check for one selector. Namespace-invariant apart
  // from the noun in its message, matching authz.ParseSelector.
  validate: (s: string) => string | null;
  // readCap gates SEEING this namespace's reach on a role or key; manageCap gates
  // setting it and granting the blanket selector. Separate flags per namespace,
  // because the backend enforces containment per namespace: an enterprise can
  // centralize agent reach and dataset reach with different administrators.
  readCap: keyof Capabilities;
  manageCap: keyof Capabilities;
  // The catalog permission ids behind those flags, named in copy so a caller who
  // sees "hidden" learns which permission would reveal it.
  readPermission: string;
  managePermission: string;
}

const NAMESPACES: SelectorNamespace[] = [
  {
    id: "agent",
    field: "agentSelectors",
    wireField: "agent_selectors",
    noun: "agent",
    plural: "agents",
    label: "Agent access",
    example: "demo.*, support.*, finance.ledger",
    validate: (s) => selectorError(s, "agent"),
    readCap: "readAgentAccess",
    manageCap: "manageAgentAccess",
    readPermission: PERMISSIONS.accessRead,
    managePermission: PERMISSIONS.accessManage,
  },
  {
    id: "subject",
    field: "subjectSelectors",
    wireField: "subject_selectors",
    noun: "subject scope",
    plural: "subject scopes",
    label: "Subject access",
    example: "acme.user.4821, acme.user.*",
    validate: (s) => selectorError(s, "subject scope"),
    readCap: "readSubjectAccess",
    manageCap: "manageSubjectAccess",
    readPermission: PERMISSIONS.subjectAccessRead,
    managePermission: PERMISSIONS.subjectAccessManage,
    consequence:
      "Grants access to memory stored for matching subjects (such as a person or " +
      "account). The * selector covers every subject scope in this enterprise, " +
      "including ones created later.",
  },
  {
    id: "dataset",
    field: "datasetSelectors",
    wireField: "dataset_selectors",
    noun: "dataset",
    plural: "datasets",
    label: "Dataset access",
    example: "analytics, acme.prod, reports.*",
    validate: (s) => selectorError(s, "dataset"),
    readCap: "readDatasetAccess",
    manageCap: "manageDatasetAccess",
    readPermission: PERMISSIONS.datasetAccessRead,
    managePermission: PERMISSIONS.datasetAccessManage,
  },
];

// SelectorSets is a per-namespace selector map. A field that is ABSENT means "not
// specified", which the role-update path forwards as "leave the stored set
// alone"; a field present but empty means "clear it". Conflating the two is what
// would let a rename silently revoke a team's access, so presence is tracked per
// namespace all the way from the browser to the wire.
export type SelectorSets = Partial<Record<SelectorField, string[]>>;

// normalizeSelectorSets coerces a request body's per-namespace selector lists into
// arrays of unique, non-empty strings, one entry per namespace in the table.
//
// A namespace is OMITTED from the result when its field is absent from the body,
// which the item route forwards as "leave the role's selectors in that namespace
// untouched"; a present-but-empty array means "clear them". Conflating the two
// would let a rename silently revoke a team's access, and tracking it per
// namespace is what keeps an edit by a caller who cannot see dataset reach from
// clearing it while changing agent reach. The backend re-validates the grammar and
// enforces anti-escalation per namespace; this only shapes the payload.
export function normalizeSelectorSets(body: unknown): SelectorSets {
  const out: SelectorSets = {};
  if (body == null || typeof body !== "object") return out;
  const o = body as Record<string, unknown>;
  for (const ns of selectorNamespaces()) {
    if (!(ns.field in o)) continue;
    const raw = o[ns.field];
    if (raw === undefined || raw === null) continue;
    if (!Array.isArray(raw)) {
      out[ns.field] = [];
      continue;
    }
    const seen = new Set<string>();
    for (const v of raw) {
      const s = String(v ?? "").trim();
      if (s) seen.add(s);
    }
    out[ns.field] = [...seen];
  }
  return out;
}

// PrincipalReach is the reach half of a principal (an API key, a custom role) as
// the console models it: one selector set per namespace, plus whether the response
// carried reach in a namespace this console has no entry for.
export interface PrincipalReach {
  agentSelectors: string[];
  datasetSelectors: string[];
  subjectSelectors: string[];
  unpresentedReach: boolean;
}

// selectorNamespaces returns every namespace the console presents, in a stable
// order. Read through this accessor rather than importing the array: the backend
// owns the real registry (authz.Namespaces) and does not expose it over the API
// today, so if a listing ever arrives this is the one function that changes.
export function selectorNamespaces(): SelectorNamespace[] {
  return NAMESPACES;
}

// parseSelectorInput splits a comma-, whitespace- or newline-separated field into
// a deduplicated selector list, returning the first validation error if any entry
// is malformed. An empty input is valid and means "reaches nothing in this
// namespace", the platform's default-deny direction, not an omission.
export function parseSelectorInput(
  raw: string,
  ns: SelectorNamespace,
): { selectors: string[]; error: string | null } {
  const parts = raw
    .split(/[\s,]+/)
    .map((p) => p.trim())
    .filter(Boolean);
  const seen = new Set<string>();
  for (const p of parts) {
    const err = ns.validate(p);
    if (err) return { selectors: [], error: `${ns.label} (${p}): ${err}` };
    seen.add(p);
  }
  const selectors = [...seen];
  if (selectors.length > MAX_SELECTORS_PER_GRANT) {
    return {
      selectors: [],
      error: `${ns.label}: at most ${MAX_SELECTORS_PER_GRANT} selectors may be granted.`,
    };
  }
  return { selectors, error: null };
}

// formatSelectors renders a selector set for display.
export function formatSelectors(selectors: string[]): string {
  return selectors.join(", ");
}

// describeSelectors renders a selector set as a short human sentence, keeping the
// three states distinct: unrestricted, scoped, and (the one that matters) no
// access at all. "No agent access" must never be confused with "no agents exist",
// nor with "you may not see this"; see the reach component for that third state.
export function describeSelectors(selectors: string[], ns: SelectorNamespace): string {
  if (selectors.length === 0) return `No ${ns.noun} access`;
  if (selectors.includes(BLANKET_SELECTOR)) return `All ${ns.plural}`;
  const subtrees = selectors.filter((s) => s.endsWith(`${SELECTOR_SEPARATOR}*`)).length;
  const exact = selectors.length - subtrees;
  const parts: string[] = [];
  if (subtrees > 0) parts.push(`${subtrees} subtree${subtrees === 1 ? "" : "s"}`);
  if (exact > 0) parts.push(`${exact} ${exact === 1 ? ns.noun : ns.plural}`);
  return parts.join(" + ");
}

// hasUnpresentedReach reports whether a principal message (an ApiKey or a
// CustomRole, as raw JSON) carries a non-empty selector set in a namespace this
// console has no entry for.
//
// It exists because dropping an unrecognized field silently is precisely the
// defect this change fixes, generalized to every future resource family: a
// correctly-scoped credential then renders as one that reaches nothing. The
// console cannot name or format such reach, but it can refuse to report its
// absence.
export function hasUnpresentedReach(o: Record<string, unknown>): boolean {
  const known = new Set<string>();
  for (const ns of NAMESPACES) {
    known.add(ns.field);
    known.add(ns.wireField);
  }
  for (const [k, v] of Object.entries(o)) {
    if (known.has(k)) continue;
    if (!/(_selectors|Selectors)$/.test(k)) continue;
    if (Array.isArray(v) && v.length > 0) return true;
  }
  return false;
}

// DATASET_ID_RE mirrors the dataset_id constraint, which the proto documents as
// the same shape as an agent_instance_id and calls load-bearing for authorization
// rather than cosmetic: "." is the selector hierarchy separator, so an id allowed
// to carry a selector metacharacter could be crafted to collide with a pattern and
// widen access. "/" is excluded too, since dataset_id binds as a single REST path
// segment.
const DATASET_ID_RE = RESOURCE_ID_RE;

// MAX_DATASET_ID_LEN mirrors the proto's 128-character cap.
export const MAX_DATASET_ID_LEN = 128;

// validateDatasetId returns null when s is a usable dataset id, or a
// human-readable reason it is not. This is the id of a dataset being CREATED, not
// a selector: no wildcard form is allowed, which is why it is separate from the
// dataset namespace's selector validator. Client-side convenience only: the
// backend is the authority, and this deliberately mirrors its grammar rather than
// a looser one.
export function validateDatasetId(s: string): string | null {
  if (!s) return "A dataset ID cannot be empty.";
  if (s.length > MAX_DATASET_ID_LEN) {
    return `A dataset ID cannot exceed ${MAX_DATASET_ID_LEN} characters.`;
  }
  if (!DATASET_ID_RE.test(s)) {
    return 'A dataset ID must be lowercase letters, digits, ".", "_" or "-", starting and ending with a letter or digit.';
  }
  return null;
}

// selectorMatches mirrors authz.Selector.Match: the blanket "*" matches every id,
// "prefix.*" matches the prefix itself and anything under "prefix.", and any
// other selector matches exactly.
export function selectorMatches(selector: string, id: string): boolean {
  if (selector === BLANKET_SELECTOR) return true;
  if (selector.endsWith(`${SELECTOR_SEPARATOR}*`)) {
    const p = selector.slice(0, -2);
    return id === p || id.startsWith(p + SELECTOR_SEPARATOR);
  }
  return selector === id;
}
