// Pure runtime parsing for enabled interactive sign-in providers. Kept free of
// `server-only` so node:test unit tests can import and verify it directly.

export interface LoginProvidersConfig {
  googleEnabled: boolean;
  githubEnabled: boolean;
  microsoftEnabled: boolean;
  oidcEnabled: boolean;
  oidcLabel: string;
}

export function parseBoolFlag(v: string | undefined, defaultValue: boolean): boolean {
  if (v === undefined) return defaultValue;
  const s = v.trim().toLowerCase();
  if (s === "") return defaultValue;
  if (s === "true" || s === "1" || s === "yes") return true;
  if (s === "false" || s === "0" || s === "no") return false;
  return defaultValue;
}

// resolveLoginProviders reads provider visibility flags from env. Google and
// GitHub default to enabled so hosted deployments that configure both require
// no extra environment variables; Microsoft and OIDC default to disabled so
// deployments opt in once configured. Self-hosted deployments using only OIDC
// (such as local Docker Compose with Dex) can set GOOGLE_ENABLED=false and
// GITHUB_ENABLED=false to hide unconfigured providers on /login.
export function resolveLoginProviders(
  env: Record<string, string | undefined>,
): LoginProvidersConfig {
  return {
    googleEnabled: parseBoolFlag(env.GOOGLE_ENABLED, true),
    githubEnabled: parseBoolFlag(env.GITHUB_ENABLED, true),
    microsoftEnabled: parseBoolFlag(env.MICROSOFT_ENABLED, false),
    oidcEnabled: parseBoolFlag(env.OIDC_ENABLED, false),
    oidcLabel: env.OIDC_LABEL?.trim() || "SSO (OIDC)",
  };
}

export function isLoginProviderEnabled(
  cfg: LoginProvidersConfig,
  provider: string,
): boolean {
  switch (provider) {
    case "google":
      return cfg.googleEnabled;
    case "github":
      return cfg.githubEnabled;
    case "microsoft":
      return cfg.microsoftEnabled;
    case "oidc":
      return cfg.oidcEnabled;
    default:
      return false;
  }
}
