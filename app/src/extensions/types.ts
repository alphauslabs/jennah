import type { ComponentType } from "react";
import type { Identity } from "@/lib/backend";
import type { Capabilities } from "@/lib/perms";

export type ExtensionNavPlacement = "after-agent-gateway" | "after-llm-proxy" | "before-settings";

export type ExtensionNavIcon = "managed" | "billing";

export interface ExtensionNavItem {
  /** Active nav key passed to AppShell (for example, "managed" or "billing"). */
  id: string;
  href: string;
  label: string;
  icon: ExtensionNavIcon;
  placement: ExtensionNavPlacement;
  /** Optional capability gate; returning false hides the link. */
  visible?: (caps?: Capabilities) => boolean;
}

export interface BannerSlotProps {
  entitlement: Identity["entitlement"];
  activeNav: string;
}

export interface LoginProviderSlot {
  id: string;
  dividerLabel?: string;
  Component: ComponentType<{ returnTo: string }>;
}

export interface ConsoleExtensions {
  /** Optional top-level banners rendered above AppShell's sidebar and content. */
  banners: ComponentType<BannerSlotProps>[];
  /** Optional extra sidebar navigation links. */
  navItems: ExtensionNavItem[];
  /** Optional extra login sections rendered below the OAuth/OIDC provider buttons. */
  loginProviders: LoginProviderSlot[];
  /** Optional billing page route (undefined in self-hosted OSS builds). */
  billingHref?: string;
  /** Optional replacement card rendered on `/` when gateway.enabled is false. */
  gatewayDisabledCard?: ComponentType;
}
