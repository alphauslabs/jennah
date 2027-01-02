import { requireIdentity } from "@/lib/guard";
import { capabilitiesFor } from "@/lib/perms";
import AppShell from "@/components/AppShell";

export const dynamic = "force-dynamic";

// Persistent authenticated console layout. Because all core console pages live
// inside the `(console)` route group, the sidebar stays mounted across route
// transitions (no flicker, preserved collapse state) and `(console)/loading.tsx`
// only replaces the main content column. `requireIdentity` is memoized per
// request via `React.cache()`, so child pages calling it share the same whoami
// round-trip.
export default async function ConsoleLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  const { session, id } = await requireIdentity("/");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  return (
    <AppShell id={id} activeEnterprise={active} caps={caps}>
      {children}
    </AppShell>
  );
}
