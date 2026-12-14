// Bundle grants (add-ripple-bundle-grant): what Alphaus provides an enterprise
// under a contract made outside Jennah, such as the managed agents included with
// a Ripple contract. Operators record them; the billing state reports those in
// effect, without any internal contract detail.

export interface BundleGrant {
  grant: string; // "managed-agents"
  source: string; // "ripple"
  endsAt: string; // RFC3339, exclusive: the grant covers every day before it
}

export const GRANT_MANAGED_AGENTS = "managed-agents";
export const SOURCE_RIPPLE = "ripple";

// grantLastDay is the last day a grant covers, YYYY-MM-DD in UTC, as operators
// record it: the day before endsAt.
export function grantLastDay(endsAt: string): string {
  const t = Date.parse(endsAt);
  if (Number.isNaN(t)) return "";
  return new Date(t - 1).toISOString().slice(0, 10);
}

// rippleManagedAgents is the Ripple grant of managed agents among grants, if any.
export function rippleManagedAgents(grants: BundleGrant[]): BundleGrant | undefined {
  return grants.find((g) => g.grant === GRANT_MANAGED_AGENTS && g.source === SOURCE_RIPPLE);
}

// grantLabel names a grant for people.
export function grantLabel(g: BundleGrant): string {
  const what = g.grant === GRANT_MANAGED_AGENTS ? "Managed agents" : g.grant;
  const from = g.source === SOURCE_RIPPLE ? "your Ripple contract" : `your ${g.source} contract`;
  const day = grantLastDay(g.endsAt);
  return `${what}, included with ${from}${day ? ` until ${day}` : ""}`;
}

// normalizeGrants reads the wire form, which may be camelCase or snake_case and
// is absent from older backends.
export function normalizeGrants(v: unknown): BundleGrant[] {
  if (!Array.isArray(v)) return [];
  return v
    .map((x) => {
      const o = (x ?? {}) as Record<string, unknown>;
      return {
        grant: String(o.grant ?? ""),
        source: String(o.source ?? ""),
        endsAt: String(o.endsAt ?? o.ends_at ?? ""),
      };
    })
    .filter((g) => g.grant !== "");
}
