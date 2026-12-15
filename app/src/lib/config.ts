import "server-only";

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
}

function required(name: string): string {
  const v = process.env[name];
  if (!v) throw new Error(`missing required env ${name}`);
  return v;
}

function parseBool(v: string | undefined): boolean {
  if (!v) return false;
  const s = v.trim().toLowerCase();
  return s === "true" || s === "1" || s === "yes";
}

export function getConfig(): AppConfig {
  const sessionSecret = required("SESSION_SECRET");
  if (sessionSecret.length < 32) {
    throw new Error("SESSION_SECRET must be at least 32 characters");
  }
  const backendBaseURL = required("BACKEND_BASE_URL").replace(/\/$/, "");
  const backendPublicBaseURL = (process.env.BACKEND_PUBLIC_BASE_URL || backendBaseURL).replace(/\/$/, "");
  return {
    backendBaseURL,
    backendPublicBaseURL,
    backendGrpcEndpoint: process.env.BACKEND_GRPC_ENDPOINT || undefined,
    backendGrpcInsecure: parseBool(process.env.BACKEND_GRPC_INSECURE),
    uiOrigin: required("UI_ORIGIN").replace(/\/$/, ""),
    sessionSecret,
    sessionCookieName: process.env.SESSION_COOKIE_NAME || "jennah_session",
  };
}

// The OAuth callback the backend redirects the browser back to (in CODE mode,
// carrying a one-time ?code). Must be a registered allowedAppOrigin on the
// backend.
export function callbackURL(cfg: AppConfig): string {
  return `${cfg.uiOrigin}/api/auth/callback`;
}
