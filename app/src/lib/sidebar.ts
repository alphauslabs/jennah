// Cookie helpers for persisting the desktop console sidebar collapse state.

export const SIDEBAR_COOKIE_NAME = "jennah_sidebar_collapsed";
export const SIDEBAR_COOKIE_MAX_AGE = 60 * 60 * 24 * 365;

export function parseSidebarCollapsed(value: string | undefined): boolean {
  return value === "1";
}

export function serializeSidebarCookie(collapsed: boolean, secure = false): string {
  const flag = collapsed ? "1" : "0";
  return `${SIDEBAR_COOKIE_NAME}=${flag}; Path=/; Max-Age=${SIDEBAR_COOKIE_MAX_AGE}; SameSite=Lax${secure ? "; Secure" : ""}`;
}
