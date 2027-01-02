import { resolveIdentityForLayout } from "@/lib/guard";
import { capabilitiesFor } from "@/lib/perms";
import { identityShellFingerprint } from "@/lib/console-nav";
import AppShell from "@/components/AppShell";
import { IdentitySyncProvider } from "@/components/IdentitySync";

export const dynamic = "force-dynamic";

// Persistent authenticated console layout. Because all core console pages live
// inside the `(console)` route group, the sidebar stays mounted across route
// transitions (no flicker, preserved collapse state) and `(console)/loading.tsx`
// only replaces the main content column. `resolveIdentityForLayout` shares the
// same `React.cache()`-memoized whoami call as child pages' `requireIdentity`,
// and defers redirects to the child page so stale-token refreshes preserve the
// exact requested path (including dynamic segments like `/approvals/ap-1`).
// `IdentitySyncProvider` pairs with `<ConsoleIdentitySync>` in each child page
// to refresh the mounted shell in place whenever permissions, enterprise names,
// or entitlement change during a session.
export default async function ConsoleLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  const resolved = await resolveIdentityForLayout();
  if (!resolved) {
    return <>{children}</>;
  }
  const { session, id } = resolved;
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  const now = Date.now();
  const fingerprint = identityShellFingerprint(id, active, now);

  return (
    <IdentitySyncProvider fingerprint={fingerprint}>
      <AppShell id={id} activeEnterprise={active} caps={caps} now={now}>
        {children}
      </AppShell>
    </IdentitySyncProvider>
  );
}
