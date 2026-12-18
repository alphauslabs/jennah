// Shared, framework-neutral formatting helpers. Safe to import from both
// server and client components (no "server-only").

const pad = (n: number) => String(n).padStart(2, "0");

// fmtDate renders an ISO timestamp in a fixed UTC format. Deterministic (does
// not depend on the runtime's timezone/locale), so it produces identical text
// on the server and on the client's first render; this is the value used for
// SSR / initial paint, before <LocalTime> swaps in the viewer's local time.
// Empty input renders a hyphen; unparseable input is returned as-is.
// With seconds, the time carries them too, for lists where several entries
// fall in the same minute (gateway traffic).
export function fmtDate(iso: string, seconds = false): string {
  if (!iso) return "-";
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const d = new Date(t);
  const date = `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())}`;
  const time = `${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}` + (seconds ? `:${pad(d.getUTCSeconds())}` : "");
  return `${date} ${time} UTC`;
}

// fmtDateLocal renders the same compact shape in the browser's local timezone.
// It is NOT deterministic across environments, so it must only run on the
// client after hydration (see <LocalTime>), never during SSR, or it would
// cause a hydration mismatch.
export function fmtDateLocal(iso: string, seconds = false): string {
  if (!iso) return "-";
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const d = new Date(t);
  const date = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
  const time = `${pad(d.getHours())}:${pad(d.getMinutes())}` + (seconds ? `:${pad(d.getSeconds())}` : "");
  const tz = localTzAbbrev(d);
  return tz ? `${date} ${time} ${tz}` : `${date} ${time}`;
}

// fmtTimeLocal renders only the time of day, with seconds, in the browser's
// local timezone (e.g. "14:05:09 GMT+9"). Client-only, like fmtDateLocal.
export function fmtTimeLocal(d: Date): string {
  const time = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  const tz = localTzAbbrev(d);
  return tz ? `${time} ${tz}` : time;
}

// localTzAbbrev returns the viewer's local timezone abbreviation for a given
// date (e.g. "GMT+8", "PST", "PDT"; DST-aware since it's tied to the date).
// Returns "" if the runtime can't resolve one.
function localTzAbbrev(d: Date): string {
  try {
    const part = new Intl.DateTimeFormat(undefined, { timeZoneName: "short" })
      .formatToParts(d)
      .find((p) => p.type === "timeZoneName");
    return part?.value ?? "";
  } catch {
    return "";
  }
}

// statusLabel turns an AGENT_STATUS_* wire enum into a short lowercase token
// ("active", "creating", …). The lowercase form doubles as the CSS modifier in
// `status status-${statusLabel(...)}`, so keep it lowercase.
export function statusLabel(s: string): string {
  return s.replace(/^AGENT_STATUS_/, "").toLowerCase() || "unspecified";
}

// datasetStatusLabel turns a DATASET_STATUS_* wire enum into the same short
// lowercase token statusLabel produces for agents, so both reuse the
// `status status-${label}` CSS modifiers. Kept separate rather than generalising
// statusLabel's prefix strip, because the two enums are independent and a shared
// helper would silently pass an unrecognised value through as if it were valid.
export function datasetStatusLabel(s: string): string {
  return s.replace(/^DATASET_STATUS_/, "").toLowerCase() || "unspecified";
}

// geographyLabel renders a location's geography as a short name plus the trade it
// implies. The trade is the point: a dataset's location is permanent, so the form
// has to say what the choice costs at the moment it is made, not in documentation
// the user reads afterwards. Returns "" for an undeclared geography, so a caller
// renders the location without inventing a promise about it.
export function geographyLabel(g: string): string {
  switch (g) {
    case "GEOGRAPHY_SINGLE_REGION":
      return "single-region: lowest write latency; reads from elsewhere pay the round trip";
    case "GEOGRAPHY_MULTI_REGION":
      return "multi-region: consistent low-latency reads across a continent, slower writes";
    case "GEOGRAPHY_GLOBAL":
      return "global: widest read reach, highest write cost";
    default:
      return "";
  }
}

// geographyShort is just the kind, for a compact option label.
export function geographyShort(g: string): string {
  switch (g) {
    case "GEOGRAPHY_SINGLE_REGION":
      return "single-region";
    case "GEOGRAPHY_MULTI_REGION":
      return "multi-region";
    case "GEOGRAPHY_GLOBAL":
      return "global";
    default:
      return "";
  }
}

// roleLabel maps a ROLE_* wire enum to its human display name. Accepts a plain
// string so it serves both Membership.role (string) and the Role union.
export function roleLabel(role: string): string {
  switch (role) {
    case "ROLE_ROOT":
      return "Owner";
    case "ROLE_ADMIN":
      return "Admin";
    case "ROLE_MEMBER":
      return "Member";
    default:
      return "-";
  }
}

// membershipRoleLabel is the display label for a membership's role. When the
// membership holds a custom role, the wire `role` is ROLE_UNSPECIFIED and the
// real role lives in `customRoleId`, so roleLabel alone would render "-".
// A caller that has the active enterprise's custom-role list can pass it to
// resolve the name; otherwise (e.g. enterprises you're only a member of, whose
// role catalog isn't loadable here) we fall back to a generic "Custom".
export function membershipRoleLabel(
  m: { role: string; customRoleId: string },
  roles?: { roleId: string; name: string }[],
): string {
  if (m.customRoleId) {
    return roles?.find((r) => r.roleId === m.customRoleId)?.name ?? "Custom";
  }
  return roleLabel(m.role);
}
