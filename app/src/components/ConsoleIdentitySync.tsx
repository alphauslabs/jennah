import { identityShellFingerprint, type ShellIdentitySnapshot } from "@/lib/console-nav";
import { IdentitySyncReporter } from "@/components/IdentitySync";

// Rendered by every `force-dynamic` page inside `(console)/` using the fresh
// identity from `requireIdentity()`. Because Next.js App Router only
// re-executes the active `page.tsx` on soft navigations (keeping shared
// `(console)/layout.tsx` mounted), placing this reporter inside each page
// guarantees the persistent sidebar refreshes in place whenever permissions,
// enterprise names, or entitlement change.
export default function ConsoleIdentitySync({
  id,
  activeEnterprise,
}: {
  id: ShellIdentitySnapshot;
  activeEnterprise: string;
}) {
  return <IdentitySyncReporter fingerprint={identityShellFingerprint(id, activeEnterprise)} />;
}
