// API-key SCOPE helpers for the console. A scope says what KIND of operation a
// key may perform: the permission half of authorization, orthogonal to the
// selectors in ./selectors.ts, which say WHICH resources it reaches. A usable key
// needs both: an unscoped key holds the datastore data plane and still reaches no
// dataset until a selector grants it one.
//
// Two rules from the platform shape everything here, and both are easy to get
// wrong from a form:
//
//   1. An explicit scope REPLACES the default, it does not extend it. The backend
//      applies the member-equivalent data-plane bundle only when the scope list is
//      empty (authz.DefaultAPIKeyScopes), so naming one permission produces a key
//      that holds ONLY that permission. A picker therefore has to say so, and a
//      preset has to name every permission its use case needs.
//   2. A management-class permission can never be held by a key, whichever surface
//      mints it (services.validateKeyScopes rejects it). Those entries are dropped
//      from the picker rather than shown and refused.
//
// The backend is the authority for both. Everything here mirrors it so the form
// can present the choice honestly; it is never the only check.
//
// Framework-neutral (no "server-only"), no React: imported by the settings client
// component, the datasets client component, and the BFF routes alike. The
// Permission import is type-only, so the server-only backend module is erased.

import type { Permission } from "./backend";

// APP_KEY_SCOPES is the scope set for a key that will declare its own tables and
// then use them: what the Datasets page mints for an application, and the preset
// the settings picker offers for the same job.
//
// It names all four datastore permissions rather than just schema:manage because
// explicit scopes replace the default (rule 1 above): schema:manage alone would
// produce a key that can create a table and then not write to it. Every entry is
// data-plane class, which is what lets a key hold them at all.
export const APP_KEY_SCOPES = [
  "datastore.data:read",
  "datastore.data:write",
  "datastore.schema:read",
  "datastore.schema:manage",
];

// ScopeGroup is one group of the catalog as the picker renders it: the group name
// and its key-grantable permissions, sorted.
export interface ScopeGroup {
  group: string;
  perms: Permission[];
}

// keyScopeGroups buckets the permission catalog into the groups a key may be
// scoped with, dropping management-class entries entirely.
//
// Dropping rather than disabling is deliberate: "iam.members:manage, unavailable"
// invites the reader to look for the permission that would unlock it, and there
// isn't one: no caller, however privileged, can put a management permission on a
// key. The picker's note carries that fact once, instead of every row implying a
// negotiable restriction.
export function keyScopeGroups(permissions: Permission[]): ScopeGroup[] {
  const byGroup = new Map<string, Permission[]>();
  for (const p of permissions) {
    if (p.management) continue;
    const list = byGroup.get(p.group) ?? [];
    list.push(p);
    byGroup.set(p.group, list);
  }
  return [...byGroup.entries()]
    .map(([group, perms]) => ({
      group,
      perms: perms.slice().sort((a, b) => a.id.localeCompare(b.id)),
    }))
    .sort((a, b) => a.group.localeCompare(b.group));
}

// isKeyGrantable reports whether a catalog id is one the given catalog lists as
// key-grantable. Used to keep a preset honest: APP_KEY_SCOPES is a console
// constant, so a permission the deployed platform has renamed or reclassified
// must not be silently checked into a request the backend will refuse.
//
// An EMPTY catalog (the listing failed) yields false for everything, which is why
// callers gate the preset on having a catalog at all rather than on this alone.
export function isKeyGrantable(id: string, permissions: Permission[]): boolean {
  return permissions.some((p) => p.id === id && !p.management);
}

// scopeLabel is a scope id with its group prefix removed
// ("datastore.data:write" → "data:write"), for the compact chips in a listing
// where the group is either obvious or in the hover title. An id that does not
// carry a group prefix is returned unchanged rather than mangled.
export function scopeLabel(id: string): string {
  const dot = id.indexOf(".");
  return dot > 0 ? id.slice(dot + 1) : id;
}

// describeKeyScopes renders a key's stored scope set as a short sentence, keeping
// the two states distinct, and they are genuinely different keys, not a
// presentation detail:
//
//   empty     no explicit scope; the key resolves to the member-equivalent
//             data-plane default, and TRACKS that bundle rather than a frozen copy
//   non-empty exactly these permissions and nothing else
//
// Rendering the empty case as "no permissions" would describe the opposite of what
// such a key can do, so it never says that.
export function describeKeyScopes(scopes: string[]): string {
  if (scopes.length === 0) return "Default (member)";
  return scopes.length === 1 ? "1 permission" : `${scopes.length} permissions`;
}

// MAX_KEY_SCOPES is a sanity ceiling on a single request's scope list. The
// platform has no such limit of its own (it validates each entry against the
// catalog, which is finite and small), so this exists only to keep a malformed or
// hostile body from being forwarded at size.
export const MAX_KEY_SCOPES = 64;

// parseScopeList normalizes a scope list arriving in a BFF request body: strings
// only, trimmed, blanks dropped, deduplicated, order preserved, capped. Both mint
// paths (POST /api/apikeys and POST /api/datasets) run it, so neither forwards a
// shape the other would have rejected.
//
// It deliberately does NOT check the ids against the catalog: only the platform
// knows which permissions exist, which are management-class, and which the caller
// holds, and it says so precisely. Guessing here would mean authoring a refusal
// message the console cannot get right.
export function parseScopeList(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const seen = new Set<string>();
  for (const s of raw) {
    if (typeof s !== "string") continue;
    const id = s.trim();
    if (id) seen.add(id);
    if (seen.size >= MAX_KEY_SCOPES) break;
  }
  return [...seen];
}
