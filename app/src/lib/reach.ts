// How the console interprets an EMPTY listing of selector-scoped resources.
//
// Every selector-scoped listing on the platform (agent workspaces, datasets,
// memory scopes) is FILTERED rather than gated: the caller sees exactly what their
// selectors in the governing namespace match, and a resource they cannot reach is
// indistinguishable from one that does not exist. That is the correct security
// property and it makes one console question unanswerable from the response alone:
// an empty page means either "you reach nothing here" or "this enterprise holds
// nothing", and the two need opposite next steps.
//
// The answer comes from the CALLER'S OWN REACH instead, which the console can often
// resolve with no extra round trip. These helpers are namespace-generic because the
// rule is: `datastore.ts` and the subject surface both read them rather than keeping
// a copy each.

import { BLANKET_SELECTOR } from "./selectors";

// Reach is how much of one namespace a caller reaches, as far as the console can
// tell: everything, nothing, or not knowable here.
export type Reach = "all" | "none" | "unknown";

// reachFromMembership resolves a caller's reach from their membership.
//
// The built-in roles carry their selector sets as CODE CONSTANTS, not stored rows
// (backend internal/authz/roles.go ExpandSelectors, authz.BlanketGrants): root and
// admin hold the blanket selector, member holds none. So for a built-in role the
// console knows the reach exactly, with no round trip and no possibility of drift
// within a release.
//
// A CUSTOM role's selectors are stored per enterprise and are readable only with
// that namespace's `access:read`, which a custom-role holder typically does not
// have. The console therefore reports "unknown" rather than guessing: telling
// someone "this enterprise has none" when in truth they simply reach none is the
// failure this three-way answer exists to prevent.
//
// It takes NO namespace, and that is deliberate rather than an omission. The
// built-in roles are blanket in EVERY namespace or in none of them, because
// BlanketGrants is written as an iteration over the namespace registry precisely so
// a namespace added later is not silently withheld from the roles defined to reach
// everything. If a built-in role ever holds reach in one namespace and not another,
// this is the single function that has to learn about namespaces, and a parameter
// nothing reads today would not have made that day easier.
export function reachFromMembership(m: { role: string; customRoleId: string }): Reach {
  if (m.customRoleId) return "unknown";
  switch (m.role) {
    case "ROLE_ROOT":
    case "ROLE_ADMIN":
      return "all";
    case "ROLE_MEMBER":
      return "none";
    default:
      // An unrecognised role name. Claiming either certainty would be an invention.
      return "unknown";
  }
}

// reachFromSelectors is the same answer derived from an ACTUAL selector set, for the
// cases where one is in hand (a key's or role's reach the caller may read). Kept
// beside reachFromMembership so the blanket rule is written once.
export function reachFromSelectors(selectors: string[]): Reach {
  if (selectors.includes(BLANKET_SELECTOR)) return "all";
  return selectors.length === 0 ? "none" : "unknown";
}

// EmptyListingKind is WHY a listing came back empty, which decides the next step the
// empty view offers:
//
//   "no-reach"   the caller reaches nothing in the namespace, so the emptiness says
//                nothing about whether the enterprise holds any; the next step is a
//                selector grant from an admin.
//   "none-exist" the caller reaches everything and saw nothing, so the enterprise
//                genuinely holds none. The next step is to create one.
//   "either"     reach is unknown, so both next steps are real possibilities and the
//                view must present both rather than pick one.
export type EmptyListingKind = "no-reach" | "none-exist" | "either";

// emptyListingKind classifies an EMPTY SUCCESSFUL listing. Only call it for a
// listing that succeeded and returned nothing: a failed read is a different state
// (the platform was unreachable) and must not be dressed up as an explanation.
export function emptyListingKind(reach: Reach): EmptyListingKind {
  switch (reach) {
    case "none":
      return "no-reach";
    case "all":
      return "none-exist";
    default:
      return "either";
  }
}
