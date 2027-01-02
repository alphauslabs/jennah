"use client";

import { createContext, useContext, useEffect, useRef, type ReactNode } from "react";
import { useRouter } from "next/navigation";

const LayoutIdentityFingerprintContext = createContext<string | null>(null);

// Provides the identity fingerprint currently rendered by the persistent
// `(console)/layout.tsx` shell so navigated pages can detect permission,
// enterprise-name, or entitlement drift and refresh the layout in place.
export function IdentitySyncProvider({
  fingerprint,
  children,
}: {
  fingerprint: string;
  children: ReactNode;
}) {
  return (
    <LayoutIdentityFingerprintContext.Provider value={fingerprint}>
      {children}
    </LayoutIdentityFingerprintContext.Provider>
  );
}

// Mounted inside `(console)/template.tsx` on every client-side navigation.
// Fires a single `router.refresh()` per navigation only when the fresh page
// identity differs from the persistent layout's rendered fingerprint, keeping
// sidebar links, enterprise names, and plan strips up to date without
// unmounting the sidebar.
export function IdentitySyncReporter({ fingerprint }: { fingerprint: string }) {
  const layoutFingerprint = useContext(LayoutIdentityFingerprintContext);
  const router = useRouter();
  const requestedRef = useRef<string | null>(null);

  useEffect(() => {
    if (layoutFingerprint === null) return;
    if (fingerprint === layoutFingerprint) return;
    if (requestedRef.current === fingerprint) return;
    requestedRef.current = fingerprint;
    router.refresh();
  }, [fingerprint, layoutFingerprint, router]);

  return null;
}
