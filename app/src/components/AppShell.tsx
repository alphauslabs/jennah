import { cookies } from "next/headers";
import type { Identity } from "@/lib/backend";
import type { Capabilities } from "@/lib/perms";
import { parseSidebarCollapsed, SIDEBAR_COOKIE_NAME } from "@/lib/sidebar";
import { parseThemePreference, THEME_COOKIE_NAME } from "@/lib/theme";
import { membershipRoleLabel } from "@/lib/format";
import { consoleExtensions, type ExtensionNavIcon, type ExtensionNavItem } from "@/extensions";
import type { PaletteEnterprise, PaletteNavItem } from "@/components/CommandPalette";
import ConsoleFrame from "@/components/ConsoleFrame";
import ExtensionBanners from "@/components/ExtensionBanners";
import GatewayStopStrip from "@/components/GatewayStopStrip";
import NavLink from "@/components/NavLink";
import SidebarEnterpriseSwitcher from "@/components/SidebarEnterpriseSwitcher";
import ThemeToggle from "@/components/ThemeToggle";
import { SidebarTooltip } from "@/components/Tooltip";

type CoreNav = "agent-gateway" | "agents" | "subjects" | "datasets" | "approvals" | "team" | "settings";
type Nav = CoreNav | (string & {});

// AppShell is the authenticated console chrome: a left menu (Agents, Datasets,
// Team, Billing, Settings) plus a footer showing the logged-in enterprise and a sign-out
// control. Each authenticated page renders its content inside it, passing the
// active nav item and the identity resolved by requireIdentity(). The trial-ended
// strip sits above the whole thing, sidebar included, since a lapsed trial blocks
// every menu section alike.
export default async function AppShell({
  active,
  id,
  activeEnterprise,
  caps,
  wide,
  now,
  children,
}: {
  // Optional when rendered from the persistent `(console)/layout.tsx`, where
  // NavLink and ConsoleFrame derive active state and wide mode from pathname.
  // Retained for backward compatibility with extension pages that wrap
  // themselves in AppShell directly.
  active?: Nav;
  id: Identity;
  activeEnterprise: string;
  // Optional, and used to hide an entry from a caller who cannot use it: the
  // Billing link without billing.plan:read, the Datasets link without
  // datastore.datasets:read, so the menu never offers a link that lands on a
  // denial. Omitting it leaves every entry visible, which is what the pages that
  // don't pass it have always done.
  caps?: Capabilities;
  // Drops the content column's width cap, for a page whose own content is the wide
  // thing: the datastore browser (column count is the tenant's schema) and the agent
  // memory canvas. Every other page keeps the cap, since their tables have a fixed
  // column count and only lose legibility when stretched. Per-page and explicit
  // rather than derived from `active`, because the agents *list* wants the cap while
  // the agent detail page does not.
  wide?: boolean;
  // Optional timestamp shared with `(console)/layout.tsx`'s identity
  // fingerprint so `GatewayStopStrip` and `identityShellFingerprint` evaluate
  // grace-vs-stopped against the exact same instant.
  now?: number;
  children: React.ReactNode;
}) {
  // Show the active enterprise's name (fallback to its id), truncated to fit the
  // narrow sidebar; the full id is in the title. Switching/renaming lives in
  // Settings, where there's room to render long names and ids.
  const activeName =
    id.memberships.find((m) => m.enterpriseId === activeEnterprise)
      ?.enterpriseName || activeEnterprise;

  const cookieStore = await cookies();
  const initialCollapsed = parseSidebarCollapsed(cookieStore.get(SIDEBAR_COOKIE_NAME)?.value);
  const initialTheme = parseThemePreference(cookieStore.get(THEME_COOKIE_NAME)?.value);

  const navAfterGateway = consoleExtensions.navItems.filter(
    (item) =>
      (item.placement === "after-agent-gateway" || item.placement === "after-llm-proxy") &&
      item.visible?.(caps) !== false,
  );
  const navBeforeSettings = consoleExtensions.navItems.filter(
    (item) => item.placement === "before-settings" && item.visible?.(caps) !== false,
  );

  const paletteNavItems: PaletteNavItem[] = [
    { id: "agent-gateway", label: "Agent gateway", href: "/", keywords: ["proxy", "llm", "models", "policies", "gateway"] },
    ...navAfterGateway.map((item) => ({ id: item.id, label: item.label, href: item.href })),
    { id: "agents", label: "Agent memory", href: "/memories", keywords: ["agents", "workspaces", "memories"] },
    ...(caps?.readAgents === false
      ? []
      : [{ id: "subjects", label: "Subjects", href: "/subjects", keywords: ["users", "scopes", "memory"] }]),
    ...(caps?.readDatasets === false
      ? []
      : [{ id: "datasets", label: "Datasets", href: "/datasets", keywords: ["datastore", "tables", "schemas"] }]),
    { id: "approvals", label: "Approvals", href: "/approvals", keywords: ["inbox", "requests", "questions"] },
    { id: "team", label: "Team", href: "/team", keywords: ["members", "roles", "invites", "users"] },
    ...navBeforeSettings.map((item) => ({ id: item.id, label: item.label, href: item.href })),
    { id: "settings", label: "Settings", href: "/settings", keywords: ["api keys", "enterprise", "account", "vocabulary"] },
  ];

  const paletteEnterprises: PaletteEnterprise[] = id.memberships.map((m) => ({
    enterpriseId: m.enterpriseId,
    enterpriseName: m.enterpriseName || m.enterpriseId,
    roleLabel: membershipRoleLabel(m),
  }));

  const nav = (
    <nav className="sidebar-nav">
      <div className="nav-group">
        <div className="nav-group-label" aria-hidden="true">
          Agents &amp; governance
        </div>
        <SidebarTooltip label="Agent gateway">
          <NavLink
            href="/"
            active={active !== undefined ? active === "agent-gateway" : undefined}
            aria-label="Agent gateway"
          >
            <NavIcon of="agent-gateway" />
            <span className="nav-label">Agent gateway</span>
          </NavLink>
        </SidebarTooltip>
        {navAfterGateway.map((item) => (
          <ExtensionNavLink
            key={item.id}
            item={item}
            active={active !== undefined ? active === item.id : undefined}
          />
        ))}
        {/* Approvals is shown to EVERY member, with no capability check, and
            that is deliberate: the personal queue needs no permission because
            it returns only what was addressed to the caller. Hiding it behind
            approval.requests:read would hide it from precisely the people
            being asked to decide something. */}
        <SidebarTooltip label="Approvals">
          <NavLink
            href="/approvals"
            active={active !== undefined ? active === "approvals" : undefined}
            aria-label="Approvals"
          >
            <NavIcon of="approvals" />
            <span className="nav-label">Approvals</span>
          </NavLink>
        </SidebarTooltip>
      </div>

      <div className="nav-group">
        <div className="nav-group-label" aria-hidden="true">
          Agent state
        </div>
        <SidebarTooltip label="Agent memory">
          <NavLink
            href="/memories"
            active={active !== undefined ? active === "agents" : undefined}
            aria-label="Agent memory"
          >
            <NavIcon of="agents" />
            <span className="nav-label">Agent memory</span>
          </NavLink>
        </SidebarTooltip>
        {/* Subjects is the SUBJECT-kind view of memory scopes, beside Agents
            rather than merged into it. Gated on the same capability as Agents. */}
        {caps?.readAgents === false ? null : (
          <SidebarTooltip label="Subjects">
            <NavLink
              href="/subjects"
              active={active !== undefined ? active === "subjects" : undefined}
              aria-label="Subjects"
            >
              <NavIcon of="subjects" />
              <span className="nav-label">Subjects</span>
            </NavLink>
          </SidebarTooltip>
        )}
        {caps?.readDatasets === false ? null : (
          <SidebarTooltip label="Datasets">
            <NavLink
              href="/datasets"
              active={active !== undefined ? active === "datasets" : undefined}
              aria-label="Datasets"
            >
              <NavIcon of="datasets" />
              <span className="nav-label">Datasets</span>
            </NavLink>
          </SidebarTooltip>
        )}
      </div>

      <div className="nav-group">
        <div className="nav-group-label" aria-hidden="true">
          Organization
        </div>
        <SidebarTooltip label="Team">
          <NavLink
            href="/team"
            active={active !== undefined ? active === "team" : undefined}
            aria-label="Team"
          >
            <NavIcon of="team" />
            <span className="nav-label">Team</span>
          </NavLink>
        </SidebarTooltip>
        {navBeforeSettings.map((item) => (
          <ExtensionNavLink
            key={item.id}
            item={item}
            active={active !== undefined ? active === item.id : undefined}
          />
        ))}
        <SidebarTooltip label="Settings">
          <NavLink
            href="/settings"
            extraPrefixes={["/mcp"]}
            active={active !== undefined ? active === "settings" : undefined}
            aria-label="Settings"
          >
            <NavIcon of="settings" />
            <span className="nav-label">Settings</span>
          </NavLink>
        </SidebarTooltip>
      </div>

      {/* The docs live in the menu rather than the footer, but they leave the
          console, so they're grouped below the pages and carry the ↗ marker. */}
      <div className="nav-external">
        <SidebarTooltip label="Documentation">
          <a
            className="nav-link"
            href="https://getjennah.alphaus.cloud/docs/"
            target="_blank"
            rel="noreferrer"
            aria-label="Documentation"
          >
            <NavIcon of="docs" />
            <span className="nav-label">Documentation</span>
            <span className="nav-ext" aria-hidden="true">
              ↗
            </span>
          </a>
        </SidebarTooltip>
        <SidebarTooltip label="API Reference">
          <a
            className="nav-link"
            href="https://getjennah.alphaus.cloud/api/"
            target="_blank"
            rel="noreferrer"
            aria-label="API Reference"
          >
            <NavIcon of="api" />
            <span className="nav-label">API Reference</span>
            <span className="nav-ext" aria-hidden="true">
              ↗
            </span>
          </a>
        </SidebarTooltip>
      </div>
    </nav>
  );

  const footer = (
    <div className="sidebar-foot">
      <div className="foot-details">
        <div className="foot-label">Signed in as</div>
        <div className="foot-user" title={id.email}>
          {id.name || id.email || "-"}
        </div>
        <div className="foot-label" style={{ marginTop: 10 }}>
          Enterprise
        </div>
        <SidebarEnterpriseSwitcher
          enterprises={paletteEnterprises}
          activeEnterpriseId={activeEnterprise}
          activeName={activeName}
        />
      </div>
      <ThemeToggle initialTheme={initialTheme} />
      <form className="signout-form" action="/api/auth/logout" method="post">
        <SidebarTooltip label={`Sign out (${id.name || id.email || activeName || "-"})`}>
          <button
            className="btn small signout-btn"
            type="submit"
            aria-label="Sign out"
          >
            <svg
              className="nav-icon signout-icon"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.75"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" />
              <path d="M16 17l5-5-5-5" />
              <path d="M21 12H9" />
            </svg>
            <span className="signout-label">Sign out</span>
          </button>
        </SidebarTooltip>
      </form>
    </div>
  );

  const extensionBannerSlots =
    active === undefined && consoleExtensions.banners.length > 0
      ? Object.fromEntries(
          [...new Set([...paletteNavItems.map((item) => item.id), ""])].map((navId) => [
            navId,
            <>
              {consoleExtensions.banners.map((Banner, i) => (
                <Banner key={i} entitlement={id.entitlement} activeNav={navId} />
              ))}
            </>,
          ]),
        )
      : null;

  const canReadGateway = caps
    ? caps.readGatewayPolicies || caps.readGatewayBudgets || caps.readGatewayEvents
    : true;

  return (
    <>
      {active !== undefined ? (
        consoleExtensions.banners.map((Banner, i) => (
          <Banner key={i} entitlement={id.entitlement} activeNav={active} />
        ))
      ) : extensionBannerSlots ? (
        <ExtensionBanners
          slotsByNav={extensionBannerSlots}
          extensionItems={paletteNavItems}
        />
      ) : null}
      <GatewayStopStrip entitlement={id.entitlement} now={now ?? Date.now()} />

      <ConsoleFrame
        initialCollapsed={initialCollapsed}
        wide={wide}
        canReadGateway={canReadGateway}
        nav={nav}
        footer={footer}
        paletteNavItems={paletteNavItems}
        activeNavId={active}
        paletteEnterprises={paletteEnterprises}
        activeEnterpriseId={activeEnterprise}
      >
        {children}
      </ConsoleFrame>
    </>
  );
}

function ExtensionNavLink({ item, active }: { item: ExtensionNavItem; active?: boolean }) {
  return (
    <SidebarTooltip label={item.label}>
      <NavLink href={item.href} active={active} aria-label={item.label}>
        <NavIcon of={item.icon} />
        <span className="nav-label">{item.label}</span>
      </NavLink>
    </SidebarTooltip>
  );
}

// Every menu entry that draws an icon. A superset of CoreNav + extension icons:
// the two doc links sit in the menu but are external, so they're never an
// `active` page.
type NavGlyph = CoreNav | ExtensionNavIcon | "docs" | "api";

// One inline stroke icon per menu entry, drawn on a 24-unit grid and scaled down
// by the stylesheet. Inline rather than an icon package: a handful of glyphs don't
// justify a dependency, and `stroke="currentColor"` lets the active/hover colors
// carry into the icon without a second set of rules. Decorative, so aria-hidden —
// the link text is already the accessible name.
function NavIcon({ of }: { of: NavGlyph }) {
  return (
    <svg
      className="nav-icon"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.75"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      {navPath(of)}
    </svg>
  );
}

function navPath(of: NavGlyph) {
  switch (of) {
    case "agent-gateway": // opposing arrows: requests and responses routed through a gateway
      return (
        <>
          <path d="M16 4l4 4-4 4" />
          <path d="M4 8h16" />
          <path d="M8 20l-4-4 4-4" />
          <path d="M20 16H4" />
        </>
      );
    case "approvals": // a checkmark inside a speech bubble: a human answering
      return (
        <>
          <path d="M21 12a8 8 0 0 1-8 8H8l-5 3 1.5-4.5A8 8 0 1 1 21 12Z" />
          <path d="M8.5 12l2.5 2.5 4.5-4.5" />
        </>
      );
    case "agents": // a bot's head: antenna, face, ears, eyes
      return (
        <>
          <path d="M12 8V4H8" />
          <rect x="4" y="8" width="16" height="12" rx="2" />
          <path d="M2 14h2" />
          <path d="M20 14h2" />
          <path d="M9 13v2" />
          <path d="M15 13v2" />
        </>
      );
    case "subjects": // a person: head and shoulders, for memory held about someone
      return (
        <>
          <circle cx="12" cy="8" r="3.5" />
          <path d="M5 20a7 7 0 0 1 14 0" />
        </>
      );
    case "managed": // a shield with a check: agents that guard something for you
      return (
        <>
          <path d="M12 3l8 3v6c0 4.5-3.4 8.2-8 9-4.6-.8-8-4.5-8-9V6l8-3Z" />
          <path d="M8.5 12l2.5 2.5 4.5-4.5" />
        </>
      );
    case "datasets": // stacked cylinder
      return (
        <>
          <ellipse cx="12" cy="5" rx="9" ry="3" />
          <path d="M3 5v14a9 3 0 0 0 18 0V5" />
          <path d="M3 12a9 3 0 0 0 18 0" />
        </>
      );
    case "team": // two people
      return (
        <>
          <path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2" />
          <circle cx="9" cy="7" r="4" />
          <path d="M22 21v-2a4 4 0 0 0-3-3.87" />
          <path d="M16 3.13a4 4 0 0 1 0 7.75" />
        </>
      );
    case "billing": // card with a magnetic stripe
      return (
        <>
          <rect x="2" y="5" width="20" height="14" rx="2" />
          <path d="M2 10h20" />
        </>
      );
    case "settings": // sliders
      return (
        <>
          <path d="M4 6h10" />
          <path d="M18 6h2" />
          <path d="M4 12h2" />
          <path d="M10 12h10" />
          <path d="M4 18h10" />
          <path d="M18 18h2" />
          <circle cx="16" cy="6" r="2" />
          <circle cx="8" cy="12" r="2" />
          <circle cx="16" cy="18" r="2" />
        </>
      );
    case "docs": // an open book
      return (
        <>
          <path d="M12 7v14" />
          <path d="M3 18V4a1 1 0 0 1 1-1h5a3 3 0 0 1 3 3 3 3 0 0 1 3-3h5a1 1 0 0 1 1 1v14a1 1 0 0 1-1 1h-6a2 2 0 0 0-2 2 2 2 0 0 0-2-2H4a1 1 0 0 1-1-1Z" />
        </>
      );
    case "api": // angle brackets around a slash
      return (
        <>
          <path d="M8 7l-5 5 5 5" />
          <path d="M16 7l5 5-5 5" />
          <path d="M13.5 5l-3 14" />
        </>
      );
  }
}
