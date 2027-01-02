import { Suspense } from "react";
import { resolveIdentityForLayout } from "@/lib/guard";
import { identityShellFingerprint } from "@/lib/console-nav";
import { IdentitySyncReporter } from "@/components/IdentitySync";

// Re-runs on every client-side navigation inside `(console)/layout.tsx`.
// Wrapped in a null-fallback Suspense boundary so it never delays
// `(console)/loading.tsx`; shares the child page's `React.cache()`-memoized
// `whoami` call (zero extra RPCs) and refreshes the persistent shell in place
// only if permissions, enterprise names, or entitlement drifted.
async function IdentityDriftCheck() {
  const resolved = await resolveIdentityForLayout();
  if (!resolved) return null;
  const active = resolved.session.activeEnterpriseId || resolved.id.activeEnterpriseId;
  return (
    <IdentitySyncReporter
      fingerprint={identityShellFingerprint(resolved.id, active)}
    />
  );
}

export default function ConsoleTemplate({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <>
      <Suspense fallback={null}>
        <IdentityDriftCheck />
      </Suspense>
      {children}
    </>
  );
}
