"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { isNavItemActive } from "@/lib/console-nav";

// NavLink highlights the active console route directly from usePathname() so
// the persistent `(console)/layout.tsx` sidebar updates immediately on click
// without unmounting. When an explicit `active` prop is passed (e.g. by a
// legacy or extension page wrapping itself in AppShell), that takes precedence.
export default function NavLink({
  href,
  active,
  extraPrefixes,
  "aria-label": ariaLabel,
  children,
}: {
  href: string;
  active?: boolean;
  extraPrefixes?: readonly string[];
  "aria-label": string;
  children: React.ReactNode;
}) {
  const pathname = usePathname() ?? "/";
  const isActive = active ?? isNavItemActive(pathname, href, extraPrefixes);
  return (
    <Link
      className={isActive ? "nav-link active" : "nav-link"}
      href={href}
      aria-label={ariaLabel}
      aria-current={isActive ? "page" : undefined}
    >
      {children}
    </Link>
  );
}
