// Cookie helpers for persisting the console color theme preference.
// "system" follows the OS prefers-color-scheme media query; "light" and "dark"
// force an explicit palette via <html data-theme="..."> so SSR matches the
// client's first paint without a flash of the wrong theme.

export type ThemePreference = "system" | "light" | "dark";

export const THEME_COOKIE_NAME = "jennah_theme";
export const THEME_COOKIE_MAX_AGE = 60 * 60 * 24 * 365;

export function parseThemePreference(value: string | undefined): ThemePreference {
  if (value === "light" || value === "dark") return value;
  return "system";
}

export function serializeThemeCookie(pref: ThemePreference, secure = false): string {
  return `${THEME_COOKIE_NAME}=${pref}; Path=/; Max-Age=${THEME_COOKIE_MAX_AGE}; SameSite=Lax${secure ? "; Secure" : ""}`;
}

export function nextThemePreference(pref: ThemePreference): ThemePreference {
  if (pref === "system") return "light";
  if (pref === "light") return "dark";
  return "system";
}

export function readThemeCookie(cookieString: string): ThemePreference {
  for (const part of cookieString.split(";")) {
    const eq = part.indexOf("=");
    if (eq < 0) continue;
    const name = part.slice(0, eq).trim();
    if (name === THEME_COOKIE_NAME) {
      return parseThemePreference(part.slice(eq + 1).trim());
    }
  }
  return "system";
}
