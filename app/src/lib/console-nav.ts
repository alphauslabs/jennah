import { gatewayStop } from "./gateway";

// Pure route-matching helpers shared by NavLink and ConsoleFrame so the
// persistent `(console)/layout.tsx` shell knows which sidebar entry is active
// and which routes use the wide content column without remounting on navigation.

export interface ConsoleRouteMeta {
  activeNav: string;
  wide: boolean;
}

export interface ResolveConsoleRouteOptions {
  canReadGateway?: boolean;
}

export function resolveConsoleRoute(
  pathname: string,
  extensionItems: readonly { id: string; href: string }[] = [],
  options: ResolveConsoleRouteOptions = {},
): ConsoleRouteMeta {
  const path = pathname.length > 1 && pathname.endsWith("/") ? pathname.slice(0, -1) : pathname;

  if (path === "/") {
    return { activeNav: "agent-gateway", wide: options.canReadGateway !== false };
  }
  if (path === "/memories") {
    return { activeNav: "agents", wide: false };
  }
  if (path.startsWith("/memories/")) {
    return { activeNav: "agents", wide: true };
  }
  if (path === "/subjects") {
    return { activeNav: "subjects", wide: false };
  }
  if (path.startsWith("/subjects/")) {
    return { activeNav: "subjects", wide: true };
  }
  if (path === "/datasets") {
    return { activeNav: "datasets", wide: false };
  }
  if (path.startsWith("/datasets/")) {
    return { activeNav: "datasets", wide: true };
  }
  if (path === "/approvals" || path.startsWith("/approvals/")) {
    return { activeNav: "approvals", wide: false };
  }
  if (path === "/team" || path.startsWith("/team/")) {
    return { activeNav: "team", wide: false };
  }
  if (path === "/settings" || path.startsWith("/settings/") || path === "/mcp" || path.startsWith("/mcp/")) {
    return { activeNav: "settings", wide: false };
  }
  for (const item of extensionItems) {
    if (path === item.href || path.startsWith(`${item.href}/`)) {
      return { activeNav: item.id, wide: false };
    }
  }
  return { activeNav: "", wide: false };
}

export function isNavItemActive(
  pathname: string,
  href: string,
  extraPrefixes: readonly string[] = [],
): boolean {
  const path = pathname.length > 1 && pathname.endsWith("/") ? pathname.slice(0, -1) : pathname;
  if (href === "/") return path === "/";
  if (path === href || path.startsWith(`${href}/`)) return true;
  return extraPrefixes.some((p) => path === p || path.startsWith(`${p}/`));
}

export interface ShellIdentitySnapshot {
  name: string;
  email: string;
  memberships: readonly {
    enterpriseId: string;
    enterpriseName: string;
    role: string;
    customRoleId: string;
  }[];
  permissions: readonly string[];
  entitlement: {
    tier: string;
    trialEndsAt: string;
    trialActive: boolean;
    gatewayStopsAt: string;
  };
}

// Deterministic fingerprint of the identity fields rendered by the persistent
// `(console)/layout.tsx` AppShell (sidebar nav gates, enterprise switcher,
// account footer, and plan/gateway-stop banners). Compared across soft
// navigations so the mounted layout refreshes in place only when identity state
// actually changes.
export function identityShellFingerprint(
  id: ShellIdentitySnapshot,
  activeEnterprise: string,
  now: number = Date.now(),
): string {
  const memberships = [...id.memberships]
    .map((m) => [m.enterpriseId, m.enterpriseName, m.role, m.customRoleId] as const)
    .sort((a, b) => a[0].localeCompare(b[0]));
  const permissions = [...id.permissions].sort();
  return JSON.stringify({
    activeEnterprise,
    name: id.name,
    email: id.email,
    memberships,
    permissions,
    entitlement: {
      tier: id.entitlement.tier,
      trialEndsAt: id.entitlement.trialEndsAt,
      trialActive: id.entitlement.trialActive,
      gatewayStopsAt: id.entitlement.gatewayStopsAt,
      gatewayStopState: gatewayStop(id.entitlement.gatewayStopsAt, now)?.state ?? "",
    },
  });
}
