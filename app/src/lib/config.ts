import "server-only";
import { parseBoolFlag, resolveLoginProviders } from "./authproviders";

// Server-side runtime configuration, read from the environment at call time
// (never at module load, so `next build` doesn't require these to be present).
// All values are server-only; none are exposed to the browser.
export interface AppConfig {
  backendBaseURL: string; // jennah proxy origin the BFF calls server-to-server
  backendPublicBaseURL: string; // browser-facing proxy origin for OAuth redirects (defaults to backendBaseURL)
  // The platform's gRPC front door (host:port) the SDK calls. Undefined means the
  // SDK's own default, jennah-grpc.alphaus.cloud:443.
  backendGrpcEndpoint: string | undefined;
  // Use cleartext HTTP/2 (h2c) for backendGrpcEndpoint (local Docker Compose or
  // internal private VPC meshes). Defaults to false (TLS).
  backendGrpcInsecure: boolean;
  uiOrigin: string; // this app's public origin (for the OAuth redirect_uri)
  sessionSecret: string; // seals the stateless encrypted session cookie
  sessionCookieName: string;
  // Interactive sign-in providers rendered on /login. Google and GitHub default
  // to true; set GOOGLE_ENABLED=false or GITHUB_ENABLED=false when a deployment
  // does not configure those providers.
  googleEnabled: boolean;
  githubEnabled: boolean;
  // Enable the Microsoft Entra ID sign-in button on /login (requires
  // auth.microsoft configured on the jennah backend).
  microsoftEnabled: boolean;
  // Enable the generic OIDC / SSO sign-in button on /login (requires auth.oidc
  // configured on the jennah backend).
  oidcEnabled: boolean;
  oidcLabel: string;
  // Optional public agentgateway base URL rendered in the LLM proxy Connect tab.
  gatewayPublicURL: string;
}

function required(name: string): string {
  const v = process.env[name];
  if (!v) throw new Error(`missing required env ${name}`);
  return v;
}

export function getConfig(): AppConfig {
  const sessionSecret = required("SESSION_SECRET");
  if (sessionSecret.length < 32) {
    throw new Error("SESSION_SECRET must be at least 32 characters");
  }
  const backendBaseURL = required("BACKEND_BASE_URL").replace(/\/$/, "");
  const backendPublicBaseURL = (process.env.BACKEND_PUBLIC_BASE_URL || backendBaseURL).replace(/\/$/, "");
  const providers = resolveLoginProviders(process.env);
  return {
    backendBaseURL,
    backendPublicBaseURL,
    backendGrpcEndpoint: process.env.BACKEND_GRPC_ENDPOINT || undefined,
    backendGrpcInsecure: parseBoolFlag(process.env.BACKEND_GRPC_INSECURE, false),
    uiOrigin: required("UI_ORIGIN").replace(/\/$/, ""),
    sessionSecret,
    sessionCookieName: process.env.SESSION_COOKIE_NAME || "jennah_session",
    googleEnabled: providers.googleEnabled,
    githubEnabled: providers.githubEnabled,
    microsoftEnabled: providers.microsoftEnabled,
    oidcEnabled: providers.oidcEnabled,
    oidcLabel: providers.oidcLabel,
    gatewayPublicURL: (process.env.GATEWAY_PUBLIC_URL || "http://localhost:3000").replace(/\/$/, ""),
  };
}

// useSecureCookies marks cookies Secure whenever UI_ORIGIN is HTTPS, and allows
// non-Secure cookies on local plain-HTTP origins (such as http://localhost:3001)
// so Safari, Firefox, and Chrome all persist sessions during local development.
export function useSecureCookies(cfg: AppConfig = getConfig()): boolean {
  return cfg.uiOrigin.startsWith("https://");
}

// The OAuth callback the backend redirects the browser back to (in CODE mode,
// carrying a one-time ?code). Must be a registered allowedAppOrigin on the
// backend. When `state` is given, it is attached as a query param that the
// backend seals inside its OAuth state and preserves when appending `&code=`.
export function callbackURL(cfg: AppConfig, state?: string): string {
  const base = `${cfg.uiOrigin}/api/auth/callback`;
  return state ? `${base}?state=${encodeURIComponent(state)}` : base;
}
