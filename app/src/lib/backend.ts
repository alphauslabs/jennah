import "server-only";
import { normalizeGrants, type BundleGrant } from "./grants";
import type { DescMethodUnary, JsonValue } from "@bufbuild/protobuf";
import {
  Client,
  code as statusCode,
  Connection,
  ConnectError,
  fromJson,
  SERVICES,
  StaticSource,
  toJson,
} from "jennah-sdk-ts";
import { getConfig, callbackURL, type AppConfig } from "./config";
import { TtlCache } from "./ttlcache";
import { errorInfoReason, httpStatusFromCode, retryDelaySeconds } from "./grpcstatus";
import { enumName, sortMapKeys } from "./wirejson";
import { normalizeTags, type Tags, type WireFilter } from "./memory";
import { scopeKindOf, type ScopeKind } from "./memoryscopes";
import { normalizeQuestion, normalizeAnswer, type Question, type Answer } from "./approvals";
import {
  hasUnpresentedReach,
  selectorNamespaces,
  type PrincipalReach,
  type SelectorSets,
} from "./selectors";

// Server-to-server client for the jennah proxy. The browser never calls these;
// only the BFF does, attaching the session's access token where needed.

export type Provider = "google" | "github" | "microsoft" | "oidc";

export interface TokenBundle {
  accessToken: string;
  refreshToken: string;
  expiresIn: number; // seconds
  isNewUser: boolean;
}

export interface Membership {
  enterpriseId: string;
  role: string; // "ROLE_ROOT" | "ROLE_ADMIN" | "ROLE_MEMBER" | ...
  customRoleId: string; // set (with role=ROLE_UNSPECIFIED) when the caller holds a custom role
  enterpriseName: string; // display name; "" when unset
}

// Entitlement is the caller's tier/trial state as the backend resolved it
// (WhoAmI.entitlement). WhoAmI stays callable when a trial has lapsed precisely
// so the console can read this and say so; every other RPC is rejected with a
// TRIAL_EXPIRED error.
export interface Entitlement {
  tier: string; // e.g. "trial"; "" when the backend didn't report one
  trialEndsAt: string; // RFC3339, or "" when not on a trial / no known deadline
  // The server's decision: true while the trial is valid (or the tier isn't a
  // trial). Defaults to true when the field is absent, matching the backend's
  // fail-open behaviour for tokens minted before the claim existed.
  trialActive: boolean;
  // When the agent gateway stops (RFC3339) because the plan no longer includes
  // it, or "" when it does not apply. A time already past means it has stopped.
  gatewayStopsAt: string;
}

export interface Identity {
  userId: string;
  email: string;
  emailVerified: boolean;
  name: string;
  picture: string;
  provider: string; // "PROVIDER_GOOGLE" | ...
  linkedProviders: string[];
  activeEnterpriseId: string;
  memberships: Membership[];
  // The caller's effective permissions in the active enterprise, resolved
  // server-side (WhoAmI.permissions). Empty when the backend hasn't populated it
  // yet or RBAC isn't configured; callers fall back to the built-in role (see
  // lib/perms.capabilitiesFor).
  permissions: string[];
  // Tier/trial state, a sibling of identity on the WhoAmI response, flattened
  // here (like permissions) so every page that holds an identity can render
  // account status without a second call.
  entitlement: Entitlement;
}

// AgentInstance is one agent workspace in the caller's active enterprise
// (AgentService /v1/agents). Non-secret metadata only.
export interface AgentInstance {
  enterpriseId: string;
  agentInstanceId: string;
  agentName: string;
  region: string;
  status: string; // "AGENT_STATUS_ACTIVE" | "AGENT_STATUS_PROVISIONING" | ...
  statusDetail: string;
  createdAt: string; // RFC3339, or "" if unset
}

// ApiKey is the non-secret metadata for an enterprise-scoped API key. The
// plaintext secret is returned exactly once, at creation (see CreateApiKey).
export interface ApiKey {
  keyId: string;
  enterpriseId: string;
  label: string;
  last4: string; // non-secret display fragment (last 4 chars)
  createdByUserId: string;
  createdAt: string; // RFC3339, or "" if unset
  lastUsedAt: string;
  expiresAt: string;
  revokedAt: string; // non-empty once revoked
  // The RBAC permissions this key authenticates with, fixed at creation. EMPTY is
  // not "no permissions": it means the key carries no explicit scope and resolves
  // to the member-equivalent data-plane default (authz.DefaultAPIKeyScopes),
  // tracking that bundle rather than a frozen copy. Management-class permissions
  // never appear here: a key can never hold one.
  scopes: string[];
  // Agents this key may reach, as agent selectors. Empty means NO agent; a key
  // never inherits the reach of the user who minted it. Also empty when the
  // caller lacks agent.access:read, in which case the field is simply absent from
  // the response; the UI must not read empty as "no access granted" unless the
  // caller can actually see selectors.
  agentSelectors: string[];
  // Datasets this key may reach, in the DATASET namespace. Read exactly like
  // agentSelectors above, and independent of it: the backend contains each
  // namespace separately and gates each behind its own read permission, so a key
  // minted on the Datasets page carries dataset reach and no agent reach at all.
  datasetSelectors: string[];
  // Subject scopes this key may reach, in the SUBJECT namespace, gated by
  // agent.subjects:read. Read exactly like the two above and independent of both:
  // blanket agent reach grants nothing over a person's memory. Note the asymmetry
  // worth knowing when reading a key: a key can HOLD subject reach but can never
  // hold agent.subjects:manage, which is management-class, so no key can widen
  // anyone's reach over a person's memory, including its own successor's.
  subjectSelectors: string[];
  // unpresentedReach is true when the response carried reach in a namespace this
  // console has no entry for. Presenting such a key as reaching nothing is the
  // failure mode this flag exists to prevent (see selectors.hasUnpresentedReach).
  unpresentedReach: boolean;
}

// TRIAL_EXPIRED is the google.rpc.ErrorInfo reason the entitlements gate attaches
// when it rejects a call because the enterprise's trial has ended. Keyed on
// instead of the human-readable message text.
export const REASON_TRIAL_EXPIRED = "TRIAL_EXPIRED";

// isTrialExpired reports whether a thrown error is the entitlements gate saying
// the trial has ended, so a caller can render that state rather than a generic
// "unavailable" notice. Keys on the ErrorInfo reason only: the gate's status maps
// to a plain 400, which any malformed request also yields.
export function isTrialExpired(e: unknown): boolean {
  return e instanceof BackendError && e.reason === REASON_TRIAL_EXPIRED;
}

export class BackendError extends Error {
  constructor(
    readonly status: number,
    message: string,
    // reason is the machine-readable google.rpc.ErrorInfo reason from the
    // gateway error body, when present (e.g. "TRIAL_EXPIRED"). Empty for plain
    // infrastructure errors that carry no ErrorInfo detail.
    readonly reason: string = "",
    // serverMessage is the caller-facing text the BACKEND authored for this
    // failure, or "" when it wrote none (or when the caller didn't ask for it).
    // Kept apart from `message`, which is this client's own dev-facing string
    // ("create role failed (403)") and is what the logs want: a route may forward
    // serverMessage to the browser precisely because it is empty unless the backend
    // said something worth reading, whereas `message` is never empty and would
    // surface an HTTP status as if it were an explanation.
    readonly serverMessage: string = "",
    // retryAfterSeconds is the platform's RetryInfo delay, when it attached one (a
    // query refused by the per-second rate limit does), else 0.
    readonly retryAfterSeconds: number = 0,
  ) {
    super(message);
    this.name = "BackendError";
  }
}

// ENTITLEMENT_REQUIRED is the ErrorInfo reason for a method the caller's PLAN does
// not include, as opposed to a permission their role lacks. On Free it is what
// creating a dataset answers (add-free-tier).
export const REASON_ENTITLEMENT_REQUIRED = "ENTITLEMENT_REQUIRED";

// QUERY_RATE_LIMITED is the ErrorInfo reason for a query refused by the plan's
// per-second rate; it carries a retry delay.
export const REASON_QUERY_RATE_LIMITED = "QUERY_RATE_LIMITED";

// isPlanRequired reports whether a thrown error is the plan, not the role, refusing.
export function isPlanRequired(e: unknown): boolean {
  return e instanceof BackendError && e.reason === REASON_ENTITLEMENT_REQUIRED;
}

// errorReason extracts the google.rpc.ErrorInfo.reason from a grpc-gateway
// error response, if present. The gateway serializes status details as an array
// of `@type`-tagged objects; we return the reason of the first ErrorInfo. Reads
// the body defensively so a non-JSON or detail-less error just yields "".
async function errorReason(res: Response): Promise<string> {
  try {
    const j = await res.json();
    const details = (j?.details ?? []) as Array<Record<string, unknown>>;
    for (const d of details) {
      if (String(d?.["@type"] ?? "").endsWith("google.rpc.ErrorInfo")) {
        return String(d?.["reason"] ?? "");
      }
    }
  } catch {
    // Non-JSON or empty body: no machine-readable reason available.
  }
  return "";
}

// loginRedirectURL is the backend login-start URL the browser is 302'd to. It
// requests CODE response mode so tokens are delivered to this server (as a
// one-time code), never to the browser.
export function loginRedirectURL(
  provider: Provider,
  cfg: AppConfig = getConfig(),
  state?: string,
): string {
  const params = new URLSearchParams({
    response_mode: "code",
    redirect_uri: callbackURL(cfg, state),
  });
  return `${cfg.backendPublicBaseURL}/auth/${provider}/login?${params.toString()}`;
}

const FETCH_TIMEOUT_MS = 15_000;

async function postJSON(path: string, body: unknown, bearer?: string): Promise<Response> {
  const cfg = getConfig();
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (bearer) headers["Authorization"] = `Bearer ${bearer}`;
  return fetch(`${cfg.backendBaseURL}${path}`, {
    method: "POST",
    headers,
    body: JSON.stringify(body),
    cache: "no-store",
    signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
}

// getMaybeAuthed is a GET that attaches the bearer only when one is given, for
// public endpoints (e.g. /v1/locations) callable with or without a session.
async function getMaybeAuthed(
  path: string,
  bearer?: string,
): Promise<Response> {
  const cfg = getConfig();
  const headers: Record<string, string> = {};
  if (bearer) headers["Authorization"] = `Bearer ${bearer}`;
  return fetch(`${cfg.backendBaseURL}${path}`, {
    headers,
    cache: "no-store",
    signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
}

// --- The platform, through the SDK --------------------------------------------
//
// Every credentialed platform operation goes through rpc() below, over the
// published TypeScript SDK and the platform's gRPC front door. What stays on
// fetch, against jennah-proxy, is what the SDK does not serve: the session
// workflows (sign-in, code exchange, refresh, sign-out), which exist for
// cookie-holding browser clients, and the few operations the platform answers
// without any credential, since an SDK client cannot be built without one.
//
// rpc() is shaped so the functions built on it keep what the pages rely on:
//   - The request is the same proto3 JSON these functions always built, parsed
//     into the SDK's request message by fromJson exactly as the gateway parsed it:
//     both field-name spellings accepted, and a key the proto does not have
//     DISCARDED (the gateway's DiscardUnknown), so no request that worked through
//     REST can start failing here.
//   - The response is rendered back to proto3 JSON the way the gateway rendered
//     it (camelCase, enum names, unpopulated fields present, map keys sorted), so
//     every normalizer below reads exactly what it read before.
//   - A failure becomes the same BackendError the function threw before: the HTTP
//     status the gateway would have answered, and the ErrorInfo reason and the
//     backend's own message only where the function captured them before (see
//     ErrorDetail), because a route may forward serverMessage to the browser.

// ErrorDetail is how much of a failure a function captures, preserved per
// function from its REST form: the status alone; the status and ErrorInfo
// reason; or both plus the backend-authored message.
type ErrorDetail = "status" | "reason" | "message";

type Services = typeof SERVICES;

// One HTTP/2 connection per server process, shared by every request. Each call
// builds a client on it with that request's user token, so the connection is
// reused while every call carries its own credential.
let sharedConnection: Connection | undefined;

function connection(): Connection {
  const cfg = getConfig();
  sharedConnection ??= new Connection({
    endpoint: cfg.backendGrpcEndpoint,
    insecure: cfg.backendGrpcInsecure,
  });
  return sharedConnection;
}

function toBackendError(e: unknown, fail: string, detail: ErrorDetail): unknown {
  const grpc = statusCode(e);
  // No platform status anywhere: not an answer from the platform (a local bug,
  // say), so it propagates as itself, as a fetch failure always did.
  if (grpc === undefined) return e;
  const status = httpStatusFromCode(grpc);
  // The SDK's own errors (a refused credential) keep the platform's rejection as
  // their cause; the reason and message live on that.
  let wire: unknown = e;
  while (wire != null && !(wire instanceof ConnectError)) wire = (wire as { cause?: unknown }).cause;
  const ce = wire instanceof ConnectError ? wire : undefined;
  const reason = detail !== "status" && ce ? errorInfoReason(ce.details) : "";
  const serverMessage = detail === "message" && ce ? ce.rawMessage : "";
  const retry = ce ? retryDelaySeconds(ce.details) : 0;
  return new BackendError(status, `${fail} (${status})`, reason, serverMessage, retry);
}

// rpc issues one platform operation for the signed-in user and returns its
// response as proto3 JSON. `request` holds every request field, path and query
// parameters included, under their proto3 JSON names.
async function rpc<S extends keyof Services>(
  accessToken: string,
  service: S,
  method: keyof Services[S]["method"] & string,
  request: Record<string, unknown>,
  fail: string,
  detail: ErrorDetail,
): Promise<Record<string, unknown>> {
  const desc = (SERVICES[service].method as Record<string, DescMethodUnary>)[method];
  if (desc === undefined) throw new Error(`no ${service}.${method} in the SDK`);
  let input;
  try {
    input = fromJson(desc.input, request as JsonValue, { ignoreUnknownFields: true });
  } catch (e) {
    // What the gateway would have answered for a body it could not parse.
    const message = detail === "message" && e instanceof Error ? e.message : "";
    throw new BackendError(400, `${fail} (400)`, "", message);
  }
  const client = new Client({ connection: connection(), credentials: new StaticSource(accessToken) });
  let output;
  try {
    const call = (client.service(desc.parent) as Record<string, (req: unknown) => Promise<unknown>>)[desc.localName];
    output = await call!(input);
  } catch (e) {
    throw toBackendError(e, fail, detail);
  }
  const json = toJson(desc.output, output as never, { alwaysEmitImplicit: true });
  return sortMapKeys(desc.output, json) as Record<string, unknown>;
}

// exchangeCode redeems the one-time code from a CODE-mode callback for tokens.
export async function exchangeCode(code: string): Promise<TokenBundle> {
  const res = await postJSON("/auth/token", { code });
  if (!res.ok) throw new BackendError(res.status, `token exchange failed (${res.status})`);
  const j = await res.json();
  return {
    accessToken: j.access_token,
    refreshToken: j.refresh_token,
    expiresIn: Number(j.expires_in ?? 0),
    isNewUser: Boolean(j.is_new_user),
  };
}

// rippleLogin relays one Ripple sign-in attempt to the proxy in CODE mode, so
// the answer is a one-time code (redeemed with exchangeCode) or a challenge,
// never a token. clientIp is forwarded as X-Forwarded-For so the throttles see
// the user rather than this server. The raw status and body are returned for
// parseRippleReply; the credentials are never logged.
export async function rippleLogin(
  input: { username: string; password: string; mfaCode?: string; emailCode?: string },
  clientIp: string,
): Promise<{ status: number; body: unknown }> {
  const cfg = getConfig();
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (clientIp) headers["X-Forwarded-For"] = clientIp;
  const res = await fetch(`${cfg.backendBaseURL}/auth/ripple/login`, {
    method: "POST",
    headers,
    body: JSON.stringify({
      username: input.username,
      password: input.password,
      mfa_code: input.mfaCode ?? "",
      email_code: input.emailCode ?? "",
      response_mode: "code",
    }),
    cache: "no-store",
    signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
  let body: unknown = null;
  try {
    body = await res.json();
  } catch {
    // non-JSON (an LB error page): parseRippleReply maps it by status
  }
  return { status: res.status, body };
}

// rippleEmailCode asks the proxy to have Ripple email a one-time code. The
// proxy answers 204 whether or not the username exists.
export async function rippleEmailCode(username: string, clientIp: string): Promise<number> {
  const cfg = getConfig();
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (clientIp) headers["X-Forwarded-For"] = clientIp;
  const res = await fetch(`${cfg.backendBaseURL}/auth/ripple/email-code`, {
    method: "POST",
    headers,
    body: JSON.stringify({ username }),
    cache: "no-store",
    signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
  return res.status;
}

// refresh re-mints the access token. Pass enterpriseId to switch the active
// enterprise (re-mint scoped to it); omit to refresh in place.
export async function refresh(
  refreshToken: string,
  enterpriseId?: string,
): Promise<{ accessToken: string; refreshToken: string; expiresIn: number }> {
  const body: Record<string, string> = { refresh_token: refreshToken };
  if (enterpriseId) body.enterprise_id = enterpriseId;
  const res = await postJSON("/auth/refresh", body);
  if (!res.ok) throw new BackendError(res.status, `refresh failed (${res.status})`);
  const j = await res.json();
  return {
    accessToken: j.access_token,
    refreshToken: j.refresh_token,
    expiresIn: Number(j.expires_in ?? 0),
  };
}

// logout revokes the session server-side. Best-effort: backend errors are
// surfaced so the caller can still clear the local session.
export async function logout(accessToken: string, refreshToken: string): Promise<void> {
  const res = await postJSON("/auth/logout", { refresh_token: refreshToken }, accessToken);
  if (!res.ok && res.status !== 204) {
    throw new BackendError(res.status, `logout failed (${res.status})`);
  }
}

// whoami fetches the caller identity. The gateway emits camelCase with string
// enum names; we read camelCase first and fall back to snake_case so the client
// is robust to a marshaler config change.
export async function whoami(accessToken: string): Promise<Identity> {
  const j = await rpc(accessToken, "auth", "whoAmI", {}, "whoami failed", "status");
  const identity = normalizeIdentity((j.identity ?? {}) as Record<string, unknown>);
  // permissions and entitlement are siblings of identity on the WhoAmI response,
  // not inside it.
  identity.permissions = pick<string[]>(j, "permissions", "permissions", []);
  identity.entitlement = normalizeEntitlement(j.entitlement);
  return identity;
}

// normalizeEntitlement maps WhoAmI.entitlement. A missing entitlement (an older
// backend, or auth disabled) reads as active, so a console against such a
// deployment never claims a trial ended. When the object IS present, an absent
// trial_active reads as false: the gateway emits unpopulated fields today, but
// plain proto3 JSON would omit `false`, and that omission is exactly the expired
// case, which must not fail open.
function normalizeEntitlement(o: unknown): Entitlement {
  if (o == null) return { tier: "", trialEndsAt: "", trialActive: true, gatewayStopsAt: "" };
  const e = o as Record<string, unknown>;
  return {
    tier: pick(e, "tier", "tier", ""),
    trialEndsAt: pick(e, "trialEndsAt", "trial_ends_at", ""),
    trialActive: pick<boolean>(e, "trialActive", "trial_active", false) === true,
    gatewayStopsAt: pick(e, "gatewayStopsAt", "gateway_stops_at", ""),
  };
}

function pick<T>(o: Record<string, unknown>, camel: string, snake: string, fallback: T): T {
  const v = o[camel] ?? o[snake];
  return (v ?? fallback) as T;
}

// selectorReach reads the reach half of a principal message (an ApiKey or a
// CustomRole): one selector set per namespace, plus the flag saying the response
// carried reach in a namespace this console has no entry for.
//
// Both key and role go through here so the two cannot drift again: the defect this
// change fixes was exactly that, one normalizer growing a namespace the other
// never did.
function selectorReach(o: Record<string, unknown>): PrincipalReach {
  const reach: PrincipalReach = {
    agentSelectors: [],
    datasetSelectors: [],
    subjectSelectors: [],
    unpresentedReach: hasUnpresentedReach(o),
  };
  for (const ns of selectorNamespaces()) {
    reach[ns.field] = pick<string[]>(o, ns.field, ns.wireField, []);
  }
  return reach;
}

function normalizeIdentity(o: Record<string, unknown>): Identity {
  const memberships = pick<unknown[]>(o, "memberships", "memberships", []);
  return {
    userId: pick(o, "userId", "user_id", ""),
    email: pick(o, "email", "email", ""),
    emailVerified: pick(o, "emailVerified", "email_verified", false),
    name: pick(o, "name", "name", ""),
    picture: pick(o, "picture", "picture", ""),
    provider: enumName(pick<unknown>(o, "provider", "provider", ""), "PROVIDER_UNSPECIFIED"),
    linkedProviders: pick<unknown[]>(o, "linkedProviders", "linked_providers", []).map((p) =>
      enumName(p, "PROVIDER_UNSPECIFIED"),
    ),
    activeEnterpriseId: pick(o, "activeEnterpriseId", "active_enterprise_id", ""),
    // Both populated by whoami() from the response's top-level fields.
    permissions: [],
    entitlement: { tier: "", trialEndsAt: "", trialActive: true, gatewayStopsAt: "" },
    memberships: memberships.map((m) => {
      const mm = (m ?? {}) as Record<string, unknown>;
      return {
        enterpriseId: pick(mm, "enterpriseId", "enterprise_id", ""),
        role: pick(mm, "role", "role", "ROLE_UNSPECIFIED"),
        customRoleId: pick(mm, "customRoleId", "custom_role_id", ""),
        enterpriseName: pick(mm, "enterpriseName", "enterprise_name", ""),
      };
    }),
  };
}

// AgentPage is one keyset page of the agent listing. An empty nextPageToken means
// the walk is exhausted, not that this page happened to end.
export interface AgentPage {
  agents: AgentInstance[];
  nextPageToken: string;
}

export interface ListAgentsOptions {
  pageSize?: number;
  pageToken?: string;
}

// listAgents returns one page of the agent workspaces in the caller's active
// enterprise (GET /v1/agents). The platform pages this listing (50 rows when no
// size is given), so a caller that wants more than the first page must follow
// nextPageToken. Throws BackendError if the agent platform is unavailable (e.g.
// the backend has no data-plane configured), which the caller renders as an
// "unavailable" state rather than a hard failure.
export async function listAgents(
  accessToken: string,
  opts: ListAgentsOptions = {},
): Promise<AgentPage> {
  const req: Record<string, unknown> = {};
  if (opts.pageSize) req.page_size = opts.pageSize;
  if (opts.pageToken) req.page_token = opts.pageToken;
  const j = await rpc(accessToken, "agents", "listAgents", req, "list agents failed", "reason");
  const agents = pick<unknown[]>(j, "agents", "agents", []);
  return {
    agents: agents.map(normalizeAgent),
    nextPageToken: pick(j, "nextPageToken", "next_page_token", ""),
  };
}

// getAgent returns a single agent workspace by id (GET /v1/agents/{id}) in the
// caller's active enterprise. Throws BackendError, with 404 when the id is
// unknown, which the caller renders distinctly rather than as a hard page
// failure.
export async function getAgent(
  accessToken: string,
  agentInstanceId: string,
): Promise<AgentInstance> {
  const j = await rpc(
    accessToken,
    "agents",
    "getAgent",
    { agent_instance_id: agentInstanceId },
    "get agent failed",
    "reason",
  );
  return normalizeAgent(pick(j, "agent", "agent", {}));
}

function normalizeAgent(o: unknown): AgentInstance {
  const a = (o ?? {}) as Record<string, unknown>;
  return {
    enterpriseId: pick(a, "enterpriseId", "enterprise_id", ""),
    agentInstanceId: pick(a, "agentInstanceId", "agent_instance_id", ""),
    agentName: pick(a, "agentName", "agent_name", ""),
    region: pick(a, "region", "region", ""),
    status: pick(a, "status", "status", "AGENT_STATUS_UNSPECIFIED"),
    statusDetail: pick(a, "statusDetail", "status_detail", ""),
    createdAt: pick(a, "createdAt", "created_at", ""),
  };
}

// Location is one place tenant resources may live, and what it is provisioned for.
// It replaces the old Region: a region and a location are the same kind of thing
// (an operator-defined placement id), and the platform publishes them as one list
// so a caller sees one name per place across both surfaces.
export interface Location {
  id: string;
  description: string; // free-form human place, e.g. "Tokyo, Japan"; may be empty
  geography: string; // "GEOGRAPHY_SINGLE_REGION" | "GEOGRAPHY_MULTI_REGION" | "GEOGRAPHY_GLOBAL" | unspecified
  // PRESENCE is the capability signal: null means this place does not serve that
  // surface at all, which is different from serving it with default settings.
  agents: { isDefault: boolean } | null;
  datasets: { isDefault: boolean; embeddingDimensions: number } | null;
}

// Operator placement topology is public and rarely changes, so a short TTL
// avoids repeating GET /v1/locations on every navigation across /memories,
// /subjects, /datasets, and /datasets/[datasetId].
const LOCATIONS_TTL_MS = 60_000;
const locationsCache = new TtlCache<Location[]>(LOCATIONS_TTL_MS, {
  shouldRetryFollower: (e) => e instanceof BackendError && e.status === 401,
});

// listLocations returns the placement topology (GET /v1/locations). Public
// discovery (operator topology, no tenant data), so the token is optional;
// passing the session token is harmless and keeps it consistent with the other
// reads. Cached briefly in-process with in-flight coalescing. Throws BackendError
// on a non-2xx so the caller can decide whether to degrade (e.g. fall back to a
// free-text field).
export async function listLocations(accessToken?: string): Promise<Location[]> {
  return locationsCache.get(() => fetchLocations(accessToken));
}

async function fetchLocations(accessToken?: string): Promise<Location[]> {
  let j: Record<string, unknown>;
  if (accessToken) {
    j = await rpc(accessToken, "platform", "listLocations", {}, "list locations failed", "reason");
  } else {
    // No session: the platform answers this one without a credential, and an SDK
    // client cannot be built without one, so it stays a public gateway read.
    const res = await getMaybeAuthed("/v1/locations");
    if (!res.ok) {
      throw new BackendError(
        res.status,
        `list locations failed (${res.status})`,
        await errorReason(res),
      );
    }
    j = ((await res.json()) ?? {}) as Record<string, unknown>;
  }
  const raw = pick<unknown[]>(j, "locations", "locations", []);
  return raw.map((o) => {
    const l = (o ?? {}) as Record<string, unknown>;
    const agents = l["agents"] as Record<string, unknown> | undefined;
    const datasets = l["datasets"] as Record<string, unknown> | undefined;
    return {
      id: pick(l, "id", "id", ""),
      description: pick(l, "description", "description", ""),
      geography: pick(l, "geography", "geography", "GEOGRAPHY_UNSPECIFIED"),
      // Absent (undefined) stays null. protojson omits an unset message field, so
      // this is exactly the presence test the proto intends; never coerce it to an
      // empty object, which would claim support that is not configured.
      agents: agents ? { isDefault: pick(agents, "isDefault", "is_default", false) } : null,
      datasets: datasets
        ? {
            isDefault: pick(datasets, "isDefault", "is_default", false),
            // int32 arrives as a number, but protojson may render it as a string;
            // Number() covers both. 0 means no managed embedding here.
            embeddingDimensions:
              Number(pick(datasets, "embeddingDimensions", "embedding_dimensions", 0)) || 0,
          }
        : null,
    };
  });
}

// agentLocations / datasetLocations narrow the list to the places that actually
// serve a surface. Filtering on presence rather than a flag is what makes an
// unconfigured surface unrepresentable in the UI.
export function agentLocations(all: Location[]): Location[] {
  return all.filter((l) => l.agents !== null);
}

export function datasetLocations(all: Location[]): Location[] {
  return all.filter((l) => l.datasets !== null);
}

// defaultLocationFor returns the id of the default place for a surface, or "".
export function defaultLocationFor(all: Location[], surface: "agents" | "datasets"): string {
  return all.find((l) => l[surface]?.isDefault)?.id ?? "";
}

// CreateAgentInput is the caller-supplied metadata for a new workspace. The
// enterprise is never sent; the backend derives it from the access token.
export interface CreateAgentInput {
  agentInstanceId: string; // required, unique within the enterprise
  agentName?: string; // optional, defaults to the id server-side
  region?: string; // optional, must be in the allowlist; empty → default region
}

// createAgent provisions a new agent workspace (POST /v1/agents) in the caller's
// active enterprise and returns it (ACTIVE; provisioning is row-level, no async
// wait). Throws BackendError, whose status the caller maps to a specific
// message: 409 (id already taken) or 400 (invalid id/region).
export async function createAgent(
  accessToken: string,
  input: CreateAgentInput,
): Promise<AgentInstance> {
  const body: Record<string, unknown> = {
    agent_instance_id: input.agentInstanceId,
  };
  if (input.agentName) body.agent_name = input.agentName;
  if (input.region) body.region = input.region;
  const j = await rpc(accessToken, "agents", "createAgent", body, "create agent failed", "reason");
  return normalizeAgent(pick(j, "agent", "agent", {}));
}

// DeletionReceipt is what the backend returns when a workspace is destroyed
// (DeleteAgent cascade-deletes all interleaved memory): the instant the erasure
// committed, and nothing else.
//
// It carries no row counts. The platform stopped making an itemised erasure claim
// on any surface (drop-erasure-counts), so there is nothing for the console to
// render and, deliberately, nothing for it to reconstruct locally either — a
// figure the console assembled itself would read as platform-attested evidence.
export interface DeletionReceipt {
  deletedAt: string; // RFC3339, or "" if unset
}

// deleteAgent permanently destroys an agent workspace and all of its memory
// (DELETE /v1/agents/{id}) in the caller's active enterprise, returning the
// deletion receipt. Throws BackendError, with 404 when the id is unknown.
export async function deleteAgent(
  accessToken: string,
  agentInstanceId: string,
): Promise<DeletionReceipt> {
  const j = await rpc(
    accessToken,
    "agents",
    "deleteAgent",
    { agent_instance_id: agentInstanceId },
    "delete agent failed",
    "reason",
  );
  return { deletedAt: pick(j, "deletedAt", "deleted_at", "") };
}

// --- Memory scopes (ScopeService /v1/scopes) ---

// MemoryScope is one scope of either kind (ScopeService /v1/scopes). It is a
// sibling of AgentInstance rather than a replacement: the agent surface remains the
// agent-kind view and keeps its own message.
export interface MemoryScope {
  enterpriseId: string;
  scopeId: string;
  scopeName: string;
  kind: ScopeKind;
  region: string;
  status: string; // the AgentStatus enum: both kinds share one status column
  statusDetail: string;
  createdAt: string; // RFC3339, or "" if unset
}

// normalizeScope maps a wire scope to the console's model. The kind-defaulting rule
// lives in lib/memoryscopes so a test can reach it without importing this
// server-only module, and so there is one definition of what an absent kind means.
function normalizeScope(o: unknown): MemoryScope {
  const s = (o ?? {}) as Record<string, unknown>;
  return {
    enterpriseId: pick(s, "enterpriseId", "enterprise_id", ""),
    scopeId: pick(s, "scopeId", "scope_id", ""),
    scopeName: pick(s, "scopeName", "scope_name", ""),
    kind: scopeKindOf(pick<string>(s, "kind", "kind", "")),
    region: pick(s, "region", "region", ""),
    status: pick(s, "status", "status", "AGENT_STATUS_UNSPECIFIED"),
    statusDetail: pick(s, "statusDetail", "status_detail", ""),
    createdAt: pick(s, "createdAt", "created_at", ""),
  };
}

// ScopePage is one page of a scope listing plus the cursor for the next.
//
// The token is opaque and is forwarded verbatim, never inspected or constructed:
// a rejected token must surface as a 400 the caller handles by restarting the walk,
// not as a silent restart at page one.
export interface ScopePage {
  scopes: MemoryScope[];
  nextPageToken: string;
}

// ListScopesOptions narrows a listing. An absent kind returns both kinds; the
// console's subject surface always names SCOPE_KIND_SUBJECT, because a page that
// silently included agent workspaces would put every workspace on two surfaces.
export interface ListScopesOptions {
  kind?: ScopeKind;
  pageSize?: number;
  pageToken?: string;
}

// listScopes reads one page of the enterprise's memory scopes (GET /v1/scopes).
//
// The listing is FILTERED to what the caller's selectors reach, per namespace and
// per row's kind, so an empty page can mean either "you reach none" or "there are
// none" — the two are told apart from the caller's own reach, not from this
// response (see lib/reach.ts).
export async function listScopes(
  accessToken: string,
  opts: ListScopesOptions = {},
): Promise<ScopePage> {
  const req: Record<string, unknown> = {};
  if (opts.kind) req.kind = opts.kind;
  if (opts.pageSize) req.page_size = opts.pageSize;
  if (opts.pageToken) req.page_token = opts.pageToken;
  const j = await rpc(accessToken, "scopes", "listScopes", req, "list scopes failed", "reason");
  const scopes = pick<unknown[]>(j, "scopes", "scopes", []);
  return {
    scopes: scopes.map(normalizeScope),
    nextPageToken: pick(j, "nextPageToken", "next_page_token", ""),
  };
}

// getScope reads one scope of either kind by id (GET /v1/scopes/{scope_id}).
//
// This is the point lookup the subject surface resolves an identifier through: a
// subject population is people-sized, so finding one person by paging a listing is
// not a usable path. A scope the caller cannot reach is reported as 404, exactly as
// one that does not exist is.
export async function getScope(
  accessToken: string,
  scopeId: string,
): Promise<MemoryScope> {
  const j = await rpc(accessToken, "scopes", "getScope", { scope_id: scopeId }, "get scope failed", "reason");
  return normalizeScope(pick(j, "scope", "scope", {}));
}

// CreateScopeInput is what the console sends to create a scope. The enterprise is
// never sent; the backend derives it from the access token.
export interface CreateScopeInput {
  scopeId: string; // required, unique within the enterprise ACROSS both kinds
  kind: ScopeKind; // required, never defaulted: it selects the authorization regime
  scopeName?: string; // optional, defaults to the id server-side
  region?: string; // optional, must be a location the platform offers
}

// createScope creates a scope of an explicit kind (POST /v1/scopes).
//
// `kind` is a required field of the input type rather than an optional one with a
// default, because the platform rejects an unspecified kind rather than defaulting
// it, and for the same reason: the kind decides which selector namespace governs the
// scope for its whole life.
//
// Throws BackendError, whose status the caller maps to a specific message: 409 (the
// id already names a scope of EITHER kind), 403 (no selector in the requested kind's
// namespace covers the id), or 400 (invalid id or region).
export async function createScope(
  accessToken: string,
  input: CreateScopeInput,
): Promise<MemoryScope> {
  const body: Record<string, unknown> = {
    scope_id: input.scopeId,
    kind: input.kind,
  };
  if (input.scopeName) body.scope_name = input.scopeName;
  if (input.region) body.region = input.region;
  const j = await rpc(accessToken, "scopes", "createScope", body, "create scope failed", "reason");
  return normalizeScope(pick(j, "scope", "scope", {}));
}

// deleteScope destroys a scope of either kind and every memory row beneath it in
// one transaction (DELETE /v1/scopes/{scope_id}), returning the receipt: the instant
// the erasure committed, and nothing else.
//
// For a subject scope this IS subject erasure, and the receipt is the platform's
// only attestation of it. What it erases is the memory held in that scope; it does
// not reach memory an agent workspace independently recorded about the same person,
// and the surface offering this has to say so.
export async function deleteScope(
  accessToken: string,
  scopeId: string,
): Promise<DeletionReceipt> {
  const j = await rpc(accessToken, "scopes", "deleteScope", { scope_id: scopeId }, "delete scope failed", "reason");
  return { deletedAt: pick(j, "deletedAt", "deleted_at", "") };
}

// --- Memory inspection (MemoryService /v1/scopes/{id}/memory:inspect) ---

// Every item kind below carries `metadata`: the flat string tags written with it,
// and the ONLY half of an item a query can narrow on. The platform returns them on
// all four kinds and in every listing (add-uniform-metadata), so reading them costs
// no extra request. An item carrying none has an empty map, because protojson omits
// an empty map and absent and empty are therefore the same answer.
//
// On the two graph kinds `metadata` sits BESIDE `properties` rather than inside it,
// and the separation is the point: `properties` is the free-form payload the item
// carries and is not filterable at all, `metadata` is its filterable index. See
// lib/memory for the labels the views use to keep the two apart.

// MemoryLogStep is one recorded execution-log step (newest first in a listing).
// `timestamp` is the server commit time (RFC3339, or "" if unset).
export interface MemoryLogStep {
  stepId: string;
  thoughtProcess: string;
  toolUsed: string;
  toolInput: string;
  toolOutput: string;
  timestamp: string;
  metadata: Tags;
}

// MemoryVectorChunk is a stored semantic chunk WITHOUT its embedding (the
// embedding is never returned by the inspect surface). `updatedAt` is the
// last-write commit time (chunks are upserted).
export interface MemoryVectorChunk {
  chunkId: string;
  rawContent: string;
  updatedAt: string;
  metadata: Tags;
}

// MemoryGraphNode / MemoryGraphEdge are stored graph rows (the raw dump, not a
// traversal). `properties` is the free-form JSON property bag; `updatedAt` is
// the last-write commit time.
export interface MemoryGraphNode {
  nodeId: string;
  label: string;
  // The entity CLASS, assigned by formation against the scope's memory
  // vocabulary. A different thing from `label`, which holds the entity's NAME:
  // a listing showing only the label looks fully populated while carrying no
  // classification at all. Empty where the node was never classified, which is
  // the normal state for memory formed before a vocabulary existed.
  nodeType: string;
  properties: Record<string, unknown>;
  updatedAt: string;
  metadata: Tags;
}

export interface MemoryGraphEdge {
  edgeId: string;
  sourceNodeId: string;
  targetNodeId: string;
  relationshipType: string;
  properties: Record<string, unknown>;
  updatedAt: string;
  metadata: Tags;
}

// MemoryInspection is one read-snapshot dump of an agent's stored memory. Every
// section observes the same `readTimestamp`. Sections not requested come back
// as empty arrays.
//
// Each listing carries its own continuation token. An EMPTY token means that
// listing is EXHAUSTED, not merely that this page ended, so the caller can tell
// "this is everything stored" from "there is more". Listings exhaust
// independently: the log can be done while chunks still have more.
export interface MemoryInspection {
  log: MemoryLogStep[];
  vectors: MemoryVectorChunk[];
  graphNodes: MemoryGraphNode[];
  graphEdges: MemoryGraphEdge[];
  readTimestamp: string;
  nextChunkToken: string;
  nextNodeToken: string;
  nextEdgeToken: string;
  nextLogToken: string;
}

// MemorySection names one requestable inspect section. A section left out of
// `InspectMemoryOptions.sections` is skipped server-side, which is what makes a
// single-section "load more" cheap: paging the graph must not re-read the log.
export type MemorySection = "vectors" | "graph" | "log";

// InspectMemoryOptions bounds each section of an inspect read. Omitted limits
// let the backend apply its per-section default (clamped to a server max).
//
// The `*PageToken` fields resume a walk of one listing; each is the matching
// `next*Token` from the prior response. Tokens are opaque and server-generated;
// never construct or edit one, because the backend rejects an uninterpretable
// token with INVALID_ARGUMENT rather than silently restarting at the first page.
export interface InspectMemoryOptions {
  vectorLimit?: number;
  graphNodeLimit?: number;
  graphEdgeLimit?: number;
  logLimit?: number;
  logSince?: string; // RFC3339 recency lower bound for the log section
  vectorPageToken?: string;
  graphNodePageToken?: string;
  graphEdgePageToken?: string;
  logPageToken?: string;
  // Pin every section to one historical instant (RFC3339). Set it to the first
  // page's `readTimestamp` when walking a listing to exhaustion, so concurrent
  // commits don't shift the pages underneath the walk. Bounded by the backend's
  // version-retention window (about an hour).
  asOf?: string;
  // Sections to request; defaults to all three.
  sections?: MemorySection[];
}

// inspectMemory lists a SCOPE's stored memory at one read snapshot
// (POST /v1/scopes/{id}/memory:inspect), the read-only diagnostic surface, not
// a retrieval path. By default all three sections (log, vectors, graph) are
// requested so a caller can switch views without a refetch. Throws BackendError
// (404 when the scope id is unknown, 400 when a page token is rejected), which
// the caller renders distinctly rather than as a hard failure.
//
// Addressed by SCOPE, so one viewer serves an agent workspace and a subject scope
// alike. The platform serves this operation under two paths, `/v1/agents/{id}/...`
// and `/v1/scopes/{id}/...`, which are one operation reached two ways; the
// scope-addressed spelling is the documented primary and the only one that reads a
// subject scope, so the console speaks only that one.
export async function inspectMemory(
  accessToken: string,
  scopeId: string,
  opts: InspectMemoryOptions = {},
): Promise<MemoryInspection> {
  const want = new Set<MemorySection>(opts.sections ?? ["vectors", "graph", "log"]);
  const body: Record<string, unknown> = {};
  if (want.has("vectors")) {
    body.vectors = {
      limit: opts.vectorLimit ?? 0,
      page_token: opts.vectorPageToken ?? "",
    };
  }
  if (want.has("graph")) {
    body.graph = {
      node_limit: opts.graphNodeLimit ?? 0,
      edge_limit: opts.graphEdgeLimit ?? 0,
      node_page_token: opts.graphNodePageToken ?? "",
      edge_page_token: opts.graphEdgePageToken ?? "",
    };
  }
  if (want.has("log")) {
    const log: Record<string, unknown> = {
      limit: opts.logLimit ?? 0,
      page_token: opts.logPageToken ?? "",
    };
    if (opts.logSince) log.since = opts.logSince;
    body.log = log;
  }
  if (opts.asOf) body.as_of = opts.asOf;
  body.scope_id = scopeId;
  const j = await rpc(accessToken, "memory", "inspectMemory", body, "inspect memory failed", "reason");
  return normalizeInspection(j);
}

function normalizeInspection(j: Record<string, unknown>): MemoryInspection {
  const vectors = (pick(j, "vectors", "vectors", {}) ?? {}) as Record<string, unknown>;
  const graph = (pick(j, "graph", "graph", {}) ?? {}) as Record<string, unknown>;
  const logSec = (pick(j, "log", "log", {}) ?? {}) as Record<string, unknown>;

  const chunks = pick<unknown[]>(vectors, "chunks", "chunks", []);
  const nodes = pick<unknown[]>(graph, "nodes", "nodes", []);
  const edges = pick<unknown[]>(graph, "edges", "edges", []);
  const steps = pick<unknown[]>(logSec, "steps", "steps", []);

  return {
    readTimestamp: pick(j, "readTimestamp", "read_timestamp", ""),
    // Continuation tokens live on the response, not inside each section result.
    nextChunkToken: pick(j, "nextChunkToken", "next_chunk_token", ""),
    nextNodeToken: pick(j, "nextNodeToken", "next_node_token", ""),
    nextEdgeToken: pick(j, "nextEdgeToken", "next_edge_token", ""),
    nextLogToken: pick(j, "nextLogToken", "next_log_token", ""),
    log: steps.map((o) => {
      const s = (o ?? {}) as Record<string, unknown>;
      return {
        stepId: pick(s, "stepId", "step_id", ""),
        thoughtProcess: pick(s, "thoughtProcess", "thought_process", ""),
        toolUsed: pick(s, "toolUsed", "tool_used", ""),
        toolInput: pick(s, "toolInput", "tool_input", ""),
        toolOutput: pick(s, "toolOutput", "tool_output", ""),
        timestamp: pick(s, "timestamp", "timestamp", ""),
        metadata: normalizeTags(s.metadata),
      };
    }),
    vectors: chunks.map((o) => {
      const c = (o ?? {}) as Record<string, unknown>;
      return {
        chunkId: pick(c, "chunkId", "chunk_id", ""),
        rawContent: pick(c, "rawContent", "raw_content", ""),
        updatedAt: pick(c, "updatedAt", "updated_at", ""),
        metadata: normalizeTags(c.metadata),
      };
    }),
    graphNodes: nodes.map((o) => {
      const n = (o ?? {}) as Record<string, unknown>;
      return {
        nodeId: pick(n, "nodeId", "node_id", ""),
        label: pick(n, "label", "label", ""),
        nodeType: pick(n, "nodeType", "node_type", ""),
        properties: pick(n, "properties", "properties", {}),
        updatedAt: pick(n, "updatedAt", "updated_at", ""),
        metadata: normalizeTags(n.metadata),
      };
    }),
    graphEdges: edges.map((o) => {
      const e = (o ?? {}) as Record<string, unknown>;
      return {
        edgeId: pick(e, "edgeId", "edge_id", ""),
        sourceNodeId: pick(e, "sourceNodeId", "source_node_id", ""),
        targetNodeId: pick(e, "targetNodeId", "target_node_id", ""),
        relationshipType: pick(e, "relationshipType", "relationship_type", ""),
        properties: pick(e, "properties", "properties", {}),
        updatedAt: pick(e, "updatedAt", "updated_at", ""),
        metadata: normalizeTags(e.metadata),
      };
    }),
  };
}

// --- Memory narrowing (MemoryService /v1/scopes/{id}/memory:query) ---
//
// A DIFFERENT OPERATION from inspection, not a filtered version of it, and the whole
// reason the console presents it as its own mode. Inspection enumerates what a scope
// holds and pages to exhaustion, and takes no predicate of any kind. A query returns
// a bounded slice — ranked for the semantic section, recency-bounded for the log —
// with no continuation token, because there is nothing to continue: the answer is the
// top of a result, not the first page of one.

// MemorySemanticMatch is one ranked semantic hit. `distance` is cosine distance, so
// SMALLER IS CLOSER. `scopeId` is always populated, even for the single-scope query
// this console sends, so a hit can always be attributed to where it came from.
export interface MemorySemanticMatch {
  chunkId: string;
  rawContent: string;
  distance: number;
  scopeId: string;
  metadata: Tags;
}

// MemoryQueryResult is one narrowed read. Sections not requested come back as
// empty arrays. There is no next-page token, by design: see above.
export interface MemoryQueryResult {
  semantic: MemorySemanticMatch[];
  log: MemoryLogStep[];
  readTimestamp: string;
}

// MemoryQueryOptions is one narrowed read's request.
//
// The graph section is deliberately absent. The platform can narrow graph elements,
// but only INSIDE a traversal, and the console lists graph rows rather than walking
// them, so there is no view here for a graph query to answer. Adding the field
// without a view would be a control that cannot be served.
export interface MemoryQueryOptions {
  // The semantic section, omitted entirely when absent. `queryText` is REQUIRED
  // when it is present: the platform refuses a semantic section carrying neither a
  // query text nor a precomputed embedding, and a browser has no embedding model.
  // Nearness has to be nearness to something, so a filter alone is not a search.
  semantic?: { queryText: string; limit: number; filters: WireFilter[] };
  // The log section, omitted entirely when absent. Filters alone are a complete
  // request here: recency is an ordering the platform already has.
  log?: { limit: number; since?: string; filters: WireFilter[] };
}

// queryMemory runs one narrowed read of a SCOPE's memory
// (POST /v1/scopes/{id}/memory:query). Filters travel through untouched: the BFF's
// job is to hold the access token server-side and relay, and the platform owns the
// grammar's meaning.
//
// Throws BackendError. Its status carries meaning the caller must keep distinct: 400
// for a request the platform rejected (a bad key, too many filters), 403 for a
// missing permission, 404 for a scope that is gone or out of reach, and 501 for an
// operator or a section shape this platform version does not implement. See
// lib/memory's queryFailure for how each is read back.
export async function queryMemory(
  accessToken: string,
  scopeId: string,
  opts: MemoryQueryOptions,
): Promise<MemoryQueryResult> {
  const body: Record<string, unknown> = { scope_id: scopeId };
  if (opts.semantic) {
    body.semantic = {
      query_text: opts.semantic.queryText,
      limit: opts.semantic.limit,
      filters: opts.semantic.filters,
    };
  }
  if (opts.log) {
    const log: Record<string, unknown> = {
      limit: opts.log.limit,
      metadata: opts.log.filters,
    };
    if (opts.log.since) log.since = opts.log.since;
    body.log = log;
  }
  // "message", not "reason": every refusal on this path is one the backend words
  // better than the console can. It names the offending filter key, the filter
  // cap, or the operator it does not implement, none of which is reconstructable
  // from a status code.
  const j = await rpc(accessToken, "memory", "queryMemory", body, "query memory failed", "message");
  const semantic = (pick(j, "semantic", "semantic", {}) ?? {}) as Record<string, unknown>;
  const logSec = (pick(j, "log", "log", {}) ?? {}) as Record<string, unknown>;
  const matches = pick<unknown[]>(semantic, "matches", "matches", []);
  const steps = pick<unknown[]>(logSec, "steps", "steps", []);
  return {
    readTimestamp: pick(j, "readTimestamp", "read_timestamp", ""),
    semantic: matches.map((o) => {
      const m = (o ?? {}) as Record<string, unknown>;
      return {
        chunkId: pick(m, "chunkId", "chunk_id", ""),
        rawContent: pick(m, "rawContent", "raw_content", ""),
        distance: Number(pick(m, "distance", "distance", 0)) || 0,
        scopeId: pick(m, "scopeId", "scope_id", ""),
        metadata: normalizeTags(m.metadata),
      };
    }),
    log: steps.map((o) => {
      const s = (o ?? {}) as Record<string, unknown>;
      return {
        stepId: pick(s, "stepId", "step_id", ""),
        thoughtProcess: pick(s, "thoughtProcess", "thought_process", ""),
        toolUsed: pick(s, "toolUsed", "tool_used", ""),
        toolInput: pick(s, "toolInput", "tool_input", ""),
        toolOutput: pick(s, "toolOutput", "tool_output", ""),
        timestamp: pick(s, "timestamp", "timestamp", ""),
        metadata: normalizeTags(s.metadata),
      };
    }),
  };
}

// listApiKeys returns the non-secret metadata for the active enterprise's API
// keys (GET /v1/apikeys).
export async function listApiKeys(accessToken: string): Promise<ApiKey[]> {
  const j = await rpc(accessToken, "auth", "listApiKeys", {}, "list api keys failed", "status");
  const keys = pick<unknown[]>(j, "keys", "keys", []);
  return keys.map(normalizeApiKey);
}

// createApiKey mints a new API key (POST /v1/apikeys). The returned
// `secret` is the plaintext key shown to the user exactly once; it is never
// persisted server-side and cannot be retrieved again.
//
// `scopes` is the key's permission half: concrete catalog ids, each of which must
// be one the caller holds (anti-escalation) and none management-class. An empty
// list is the documented signal to apply the member-equivalent data-plane default,
// so it is OMITTED from the body rather than sent as []; see the note below.
export async function createApiKey(
  accessToken: string,
  label: string,
  expiresAt?: string,
  selectors: SelectorSets = {},
  scopes: string[] = [],
): Promise<{ secret: string; key: ApiKey }> {
  const body: Record<string, unknown> = { label };
  if (expiresAt) body.expires_at = expiresAt;
  // Scopes and selectors are treated OPPOSITELY on the wire, and deliberately: an
  // empty scope list means "apply the default bundle", while an empty selector set
  // means "reach nothing". So an empty scope list is left off the request and an
  // empty selector set is sent explicitly.
  if (scopes.length > 0) body.scopes = scopes;
  // Every namespace is always sent, even when empty: an empty set is the
  // meaningful default (the key reaches nothing in that namespace), not an
  // omission the backend should fill in. Iterating the table rather than naming
  // the fields means a new resource family needs no edit here.
  for (const ns of selectorNamespaces()) {
    body[ns.wireField] = selectors[ns.field] ?? [];
  }
  const j = await rpc(accessToken, "auth", "createApiKey", body, "create api key failed", "message");
  return {
    secret: pick(j, "secret", "secret", ""),
    key: normalizeApiKey(pick(j, "key", "key", {})),
  };
}

// revokeApiKey permanently revokes a key by id
// (POST /v1/apikeys/{key_id}:revoke).
export async function revokeApiKey(accessToken: string, keyId: string): Promise<void> {
  await rpc(accessToken, "auth", "revokeApiKey", { key_id: keyId }, "revoke api key failed", "status");
}

function normalizeApiKey(o: unknown): ApiKey {
  const k = (o ?? {}) as Record<string, unknown>;
  return {
    keyId: pick(k, "keyId", "key_id", ""),
    enterpriseId: pick(k, "enterpriseId", "enterprise_id", ""),
    label: pick(k, "label", "label", ""),
    last4: pick(k, "last4", "last4", ""),
    createdByUserId: pick(k, "createdByUserId", "created_by_user_id", ""),
    createdAt: pick(k, "createdAt", "created_at", ""),
    lastUsedAt: pick(k, "lastUsedAt", "last_used_at", ""),
    expiresAt: pick(k, "expiresAt", "expires_at", ""),
    revokedAt: pick(k, "revokedAt", "revoked_at", ""),
    scopes: pick<string[]>(k, "scopes", "scopes", []),
    ...selectorReach(k),
  };
}

// --- Enterprise members & invitations (AuthService /v1/members, /v1/invitations) ---

// Role is the wire enum name a member/invite carries. Grantable roles are
// ROLE_ADMIN and ROLE_MEMBER; ROLE_ROOT is the single owner, never grantable.
export type Role = "ROLE_ROOT" | "ROLE_ADMIN" | "ROLE_MEMBER" | "ROLE_UNSPECIFIED";

// Member is one member of the active enterprise (non-secret). A member holds
// EITHER a built-in role (`role`) OR a custom role (`customRoleId`, joinable
// against listRoles); when a custom role is held, `role` is ROLE_UNSPECIFIED.
export interface Member {
  userId: string;
  email: string;
  role: Role;
  customRoleId: string; // "" for a built-in role
  joinedAt: string; // RFC3339, or "" if unset
}

// RoleAssignment is a member's target role for changeMemberRole: either a
// grantable built-in role or a custom role's id (never both).
export type RoleAssignment = { role: Role } | { customRoleId: string };

// Invitation is a pending enterprise invitation's non-secret metadata. The
// invite token is never carried here; it is returned once, at creation.
export interface Invitation {
  invitationId: string;
  enterpriseId: string;
  email: string;
  role: Role;
  invitedByUserId: string;
  status: string; // "INVITATION_STATUS_PENDING" | ...
  createdAt: string;
  expiresAt: string;
}

// listMembers returns the members of the caller's active enterprise
// (GET /v1/members). Available to any member.
export async function listMembers(accessToken: string): Promise<Member[]> {
  const j = await rpc(accessToken, "auth", "listMembers", {}, "list members failed", "status");
  const members = pick<unknown[]>(j, "members", "members", []);
  return members.map(normalizeMember);
}

// listInvitations returns the active enterprise's pending invitations
// (GET /v1/invitations). Gated to root/admin on the backend.
export async function listInvitations(accessToken: string): Promise<Invitation[]> {
  const j = await rpc(accessToken, "auth", "listInvitations", {}, "list invitations failed", "status");
  const invites = pick<unknown[]>(j, "invitations", "invitations", []);
  return invites.map(normalizeInvitation);
}

// inviteMember creates a pending invitation (POST /v1/invitations). The returned
// `token` is the one-time invite token shown to the inviter exactly once; it is
// never persisted server-side and cannot be retrieved again.
export async function inviteMember(
  accessToken: string,
  email: string,
  role: Role,
): Promise<{ token: string; invitation: Invitation }> {
  const j = await rpc(accessToken, "auth", "inviteMember", { email, role }, "invite failed", "reason");
  return {
    token: pick(j, "token", "token", ""),
    invitation: normalizeInvitation(pick(j, "invitation", "invitation", {})),
  };
}

// revokeInvitation revokes a pending invitation by id
// (POST /v1/invitations/{invitation_id}:revoke).
export async function revokeInvitation(accessToken: string, invitationId: string): Promise<void> {
  await rpc(
    accessToken,
    "auth",
    "revokeInvitation",
    { invitation_id: invitationId },
    "revoke invitation failed",
    "status",
  );
}

// acceptInvitation accepts an invitation for the signed-in caller
// (POST /v1/invitations:accept), returning the joined enterprise and role.
export async function acceptInvitation(
  accessToken: string,
  token: string,
): Promise<{ enterpriseId: string; role: Role; alreadyMember: boolean }> {
  const j = await rpc(accessToken, "auth", "acceptInvitation", { token }, "accept invitation failed", "reason");
  return {
    enterpriseId: pick(j, "enterpriseId", "enterprise_id", ""),
    role: pick(j, "role", "role", "ROLE_UNSPECIFIED") as Role,
    alreadyMember: pick(j, "alreadyMember", "already_member", false),
  };
}

// changeMemberRole sets a member's role (POST /v1/members/{user_id}:setRole) to
// either a built-in role or a custom one. Throws BackendError, with 403 when the
// assignment would grant permissions the caller lacks (anti-escalation), 400
// when the owner's role is targeted, 404 when the custom role/member is unknown.
export async function changeMemberRole(
  accessToken: string,
  userId: string,
  assignment: RoleAssignment,
): Promise<void> {
  const body =
    "customRoleId" in assignment
      ? { user_id: userId, custom_role_id: assignment.customRoleId }
      : { user_id: userId, role: assignment.role };
  await rpc(accessToken, "auth", "changeMemberRole", body, "change role failed", "reason");
}

// removeMember removes a member from the active enterprise
// (DELETE /v1/members/{user_id}).
export async function removeMember(accessToken: string, userId: string): Promise<void> {
  await rpc(accessToken, "auth", "removeMember", { user_id: userId }, "remove member failed", "status");
}

// transferRoot hands ownership of the active enterprise to another member
// (POST /v1/org:transferRoot). ONLY the current owner (ROLE_ROOT) may call it;
// an admin is refused with 403 even though it holds the same permissions. The
// caller is demoted to admin as part of the same operation.
export async function transferRoot(
  accessToken: string,
  newRootUserId: string,
): Promise<void> {
  await rpc(
    accessToken,
    "auth",
    "transferRoot",
    { new_root_user_id: newRootUserId },
    "transfer ownership failed",
    "reason",
  );
}

// updateEnterprise renames the caller's active enterprise
// (PATCH /v1/org). Root/admin only. Returns the updated name. The route says
// "org" while everything else here says "enterprise": `org` is the URL-surface
// vocabulary only, chosen because `enterprise` is also a pricing tier
// (entitlements.TierEnterprise) and the two would read as related in the docs.
export async function updateEnterprise(
  accessToken: string,
  name: string,
): Promise<{ enterpriseId: string; name: string }> {
  const j = await rpc(accessToken, "auth", "updateEnterprise", { name }, "update enterprise failed", "reason");
  const e = (pick(j, "enterprise", "enterprise", {}) ?? {}) as Record<string, unknown>;
  return {
    enterpriseId: pick(e, "enterpriseId", "enterprise_id", ""),
    name: pick(e, "name", "name", ""),
  };
}

function normalizeMember(o: unknown): Member {
  const m = (o ?? {}) as Record<string, unknown>;
  return {
    userId: pick(m, "userId", "user_id", ""),
    email: pick(m, "email", "email", ""),
    role: pick(m, "role", "role", "ROLE_UNSPECIFIED") as Role,
    customRoleId: pick(m, "customRoleId", "custom_role_id", ""),
    joinedAt: pick(m, "joinedAt", "joined_at", ""),
  };
}

function normalizeInvitation(o: unknown): Invitation {
  const i = (o ?? {}) as Record<string, unknown>;
  return {
    invitationId: pick(i, "invitationId", "invitation_id", ""),
    enterpriseId: pick(i, "enterpriseId", "enterprise_id", ""),
    email: pick(i, "email", "email", ""),
    role: pick(i, "role", "role", "ROLE_UNSPECIFIED") as Role,
    invitedByUserId: pick(i, "invitedByUserId", "invited_by_user_id", ""),
    status: pick(i, "status", "status", "INVITATION_STATUS_UNSPECIFIED"),
    createdAt: pick(i, "createdAt", "created_at", ""),
    expiresAt: pick(i, "expiresAt", "expires_at", ""),
  };
}

// --- RBAC: permission catalog & custom roles (AuthService /v1/permissions, /v1/roles) ---

// Permission is one entry of the fixed RBAC catalog: a concrete
// "group.resource:action" grant plus whether it is management-class (never
// grantable to an API key). The catalog is operator-defined and identical for
// every enterprise, so listPermissions needs only a session, not any grant.
export interface Permission {
  id: string; // "group.resource:action"
  group: string; // e.g. "agent"
  resource: string; // e.g. "agents"
  action: string; // e.g. "create"
  management: boolean;
}

// CustomRole is an enterprise-scoped named subset of the permission catalog.
// Built-in roles (root/admin/member) are never represented here; they are
// virtual and managed via member role, not this surface.
export interface CustomRole {
  roleId: string;
  enterpriseId: string;
  name: string;
  permissions: string[]; // catalog permission ids
  // Agents holders of this role may reach, as agent selectors ("support.*",
  // "support.tier1.bot-01", or "*"). Empty means holders reach NO agent, which
  // is the default. Absent (also empty here) when the caller lacks
  // agent.access:read.
  agentSelectors: string[];
  // Datasets holders may reach, in the DATASET namespace. Same three states as
  // agentSelectors and gated by datastore.access:read, independently: the two
  // namespaces are contained separately, so agent reach never funds dataset reach.
  datasetSelectors: string[];
  // Subject scopes holders may reach, in the SUBJECT namespace, gated by
  // agent.subjects:read. Same three states as the two above, contained separately
  // from both.
  subjectSelectors: string[];
  // unpresentedReach is true when the response carried reach in a namespace this
  // console has no entry for; see ApiKey.unpresentedReach.
  unpresentedReach: boolean;
  createdAt: string; // RFC3339, or "" if unset
  updatedAt: string; // "" until first update
}

// listPermissions returns the fixed RBAC permission catalog (GET
// /v1/permissions). Authenticated but grant-free; it is discovery metadata the
// role editor uses to show what is grantable.
export async function listPermissions(accessToken: string): Promise<Permission[]> {
  const j = await rpc(accessToken, "auth", "listPermissions", {}, "list permissions failed", "status");
  const perms = pick<unknown[]>(j, "permissions", "permissions", []);
  return perms.map(normalizePermission);
}

// listRoles returns the active enterprise's custom roles (GET /v1/roles). Gated
// to iam.roles:read on the backend (root/admin).
export async function listRoles(accessToken: string): Promise<CustomRole[]> {
  const j = await rpc(accessToken, "auth", "listRoles", {}, "list roles failed", "status");
  const roles = pick<unknown[]>(j, "roles", "roles", []);
  return roles.map(normalizeCustomRole);
}

// createRole defines a custom role (POST /v1/roles). Gated to iam.roles:manage;
// the backend also enforces anti-escalation (only permissions the caller holds).
// Throws BackendError, with 409 (name taken), 400 (reserved/invalid name or unknown
// permission), 403 (a permission the caller does not hold).
export async function createRole(
  accessToken: string,
  name: string,
  permissions: string[],
  selectors: SelectorSets = {},
): Promise<CustomRole> {
  const body: Record<string, unknown> = { name, permissions };
  // On create there is no "unchanged" state, so every namespace is sent as a plain
  // list: absent means the empty set, which is a role that reaches nothing in that
  // namespace: legitimate, and the default-deny direction.
  for (const ns of selectorNamespaces()) {
    body[ns.wireField] = selectors[ns.field] ?? [];
  }
  const j = await rpc(accessToken, "auth", "createRole", body, "create role failed", "message");
  return normalizeCustomRole(pick(j, "role", "role", {}));
}

// updateRole replaces a custom role's name and permission set (PATCH
// /v1/roles/{role_id}). Same gating/validation as createRole.
//
// Each namespace in `selectors` is OPTIONAL and presence-detectable end to end,
// INDEPENDENTLY of the others: omit a namespace to leave the role's stored set for
// it untouched, or pass an array (including an empty one) to replace it. The wire
// form is a wrapper object ({selectors: [...]}) precisely so "unset" and "empty"
// stay distinguishable, which is what stops a rename from silently revoking a
// team's access, and tracking it per namespace is what stops an edit by a caller
// who cannot see dataset reach from clearing it.
export async function updateRole(
  accessToken: string,
  roleId: string,
  name: string,
  permissions: string[],
  selectors: SelectorSets = {},
): Promise<CustomRole> {
  const body: Record<string, unknown> = { role_id: roleId, name, permissions };
  for (const ns of selectorNamespaces()) {
    const set = selectors[ns.field];
    if (set !== undefined) body[ns.wireField] = { selectors: set };
  }
  const j = await rpc(accessToken, "auth", "updateRole", body, "update role failed", "message");
  return normalizeCustomRole(pick(j, "role", "role", {}));
}

// deleteRole removes a custom role (DELETE /v1/roles/{role_id}). The backend
// hard-fails (400 FailedPrecondition) when the role is still assigned to a
// member; the caller must reassign those members first.
export async function deleteRole(accessToken: string, roleId: string): Promise<void> {
  await rpc(accessToken, "auth", "deleteRole", { role_id: roleId }, "delete role failed", "message");
}

function normalizePermission(o: unknown): Permission {
  const p = (o ?? {}) as Record<string, unknown>;
  return {
    id: pick(p, "id", "id", ""),
    group: pick(p, "group", "group", ""),
    resource: pick(p, "resource", "resource", ""),
    action: pick(p, "action", "action", ""),
    management: pick(p, "management", "management", false),
  };
}

function normalizeCustomRole(o: unknown): CustomRole {
  const r = (o ?? {}) as Record<string, unknown>;
  return {
    roleId: pick(r, "roleId", "role_id", ""),
    enterpriseId: pick(r, "enterpriseId", "enterprise_id", ""),
    name: pick(r, "name", "name", ""),
    permissions: pick<string[]>(r, "permissions", "permissions", []),
    ...selectorReach(r),
    createdAt: pick(r, "createdAt", "created_at", ""),
    updatedAt: pick(r, "updatedAt", "updated_at", ""),
  };
}

// --- Billing (add-aws-marketplace-billing) -------------------------------

// Machine-readable ErrorInfo reasons the billing surface attaches. The console
// keys on these rather than on message text, because each one needs a different
// recovery path. An admin-role failure offers an enterprise switch, a
// bound-elsewhere failure offers support, and an invalid handle sends the buyer
// back to AWS.
export const REASON_SUBSCRIPTION_CANCELLED = "SUBSCRIPTION_CANCELLED";
export const REASON_HANDLE_INVALID = "REGISTRATION_HANDLE_INVALID";
export const REASON_BOUND_ELSEWHERE = "SUBSCRIPTION_BOUND_ELSEWHERE";
export const REASON_ADMIN_REQUIRED = "ENTERPRISE_ADMIN_REQUIRED";
export const REASON_SOURCE_CONFLICT = "BILLING_SOURCE_CONFLICT";
// The formation refusal at the end of a billable enterprise's overage band
// (add-marketplace-overage-metering). Distinct from the plain allowance refusal:
// a root or administrator can lift it by raising the overage multiple.
export const REASON_FORMATION_OVERAGE_LIMIT = "FORMATION_OVERAGE_LIMIT";

// TIER_CANCELLED is the terminal tier an ended subscription lands on. It is NOT
// an expired trial, and the two must never be rendered the same way: telling a
// former subscriber their *trial* ended is both wrong and useless, since the
// action that restores their access is at the marketplace, not an upgrade here.
export const TIER_CANCELLED = "cancelled";

// TIER_FREE is the permanent free plan (add-free-tier). A trial past its deadline
// reports it from WhoAmI straight away, before its billing record catches up.
export const TIER_FREE = "free";
export const TIER_TRIAL = "trial";

// FREE_LIMITS is what the Free plan allows, for the console to state. The platform
// enforces them; these are the same numbers the public docs publish.
export const FREE_LIMITS = {
  // add-formation-units: the daily ceiling counts formation units, not formations.
  formationUnitsPerDay: 10,
  submissionTokens: 8192,
  queriesPerDay: 1000,
  queriesPerSecond: 5,
  agents: 5,
  subjectScopes: 5,
  chunksPerScope: 25000,
  inactivityDays: 90,
  // add-free-cost-bounds
  formationOutputTokensPerDay: 50000,
  memoryWritesPerDay: 1000,
  memoryWritesPerSecond: 2,
  memoryItemBytes: 8192,
  logStepBytes: 32768,
} as const;

// isSubscriptionCancelled reports whether a rejection is the entitlements gate
// saying an external subscription ended, as distinct from a lapsed trial.
export function isSubscriptionCancelled(e: unknown): boolean {
  return e instanceof BackendError && e.reason === REASON_SUBSCRIPTION_CANCELLED;
}

// BillingSource mirrors the proto enum. A source newer than this client reads as
// UNSPECIFIED, which is exactly why nothing branches on it. See externallyManaged.
export type BillingSource =
  | "BILLING_SOURCE_UNSPECIFIED"
  | "BILLING_SOURCE_PLATFORM"
  | "BILLING_SOURCE_OPERATOR"
  | "BILLING_SOURCE_AWS_MARKETPLACE";

export type SubscriptionState =
  | "SUBSCRIPTION_STATE_UNSPECIFIED"
  | "SUBSCRIPTION_STATE_UNBOUND"
  | "SUBSCRIPTION_STATE_ACTIVE"
  | "SUBSCRIPTION_STATE_PENDING_VERIFICATION"
  | "SUBSCRIPTION_STATE_NEEDS_ATTENTION"
  | "SUBSCRIPTION_STATE_CANCELLED";

export interface BoundSubscription {
  source: BillingSource;
  // The provider's agreement identity. For AWS Marketplace, the LicenseArn.
  subscriptionId: string;
  // The buyer's AWS account id: the value a customer actually recognizes.
  accountRef: string;
  productRef: string;
  tier: string;
  expiresAt: string; // RFC3339, or "" when unknown
  state: SubscriptionState;
  quantity: number;
}

export interface BillingState {
  tier: string;
  source: BillingSource;
  sourceId: string;
  // externallyManaged is the field to switch on when deciding whether to offer an
  // in-app plan change. It is computed server-side, so it stays correct for a
  // billing source this client's build does not know about, where the `source`
  // enum would read UNSPECIFIED and a naive comparison would wrongly offer an
  // upgrade button the server is guaranteed to reject.
  externallyManaged: boolean;
  subscriptions: BoundSubscription[];
  // Where the plan is managed at its owning source; "" when platform-owned.
  manageUrl: string;
  // This month's formation units against the allowance and the overage band
  // (add-marketplace-overage-metering). Units only: prices live on the listing.
  // formationUnitsAllowance is -1 on a tier with no formation ceiling.
  formationUnitsAllowance: number;
  formationUnitsUsed: number;
  formationOverageUnits: number;
  // The stored multiple, or the default 2 when none was set.
  overageMultiple: number;
  overageUnitBand: number;
  // True when formations past the allowance are admitted and billed.
  overageBillable: boolean;
  // Formations this window that were sent to the enterprise's own formation model
  // (add-byo-formation-model), failed ones included. They consume no units and
  // are not in formationUnitsUsed.
  byoFormations: number;
  // Bundle grants in effect (add-ripple-bundle-grant), such as managed agents
  // included with a Ripple contract. Empty from a backend that predates them.
  grants: BundleGrant[];
}

// getBillingState reads the active enterprise's plan (GET /v1/billing). It stays
// callable for a caller blocked by an expired trial or a cancelled subscription.
// It is on the backend's exempt allowlist, because a blocked customer has to be
// able to reach the state that explains how to recover.
export async function getBillingState(accessToken: string): Promise<BillingState> {
  return normalizeBillingState(
    await rpc(accessToken, "billing", "getBillingState", {}, "billing state failed", "reason"),
  );
}

export interface BindResult {
  subscription: BoundSubscription | null;
  tier: string;
  accessTokenRefreshRequired: boolean;
}

// bindMarketplaceRegistration attaches the subscription behind a single-use
// handle to the caller's active enterprise (POST /v1/billing/aws:bind).
export async function bindMarketplaceRegistration(
  accessToken: string,
  handle: string,
): Promise<BindResult> {
  const j = await rpc(accessToken, "billing", "bindMarketplaceRegistration", { handle }, "bind failed", "reason");
  return {
    subscription: j.subscription ? normalizeSubscription(j.subscription) : null,
    tier: pick(j, "tier", "tier", ""),
    accessTokenRefreshRequired:
      pick<boolean>(j, "accessTokenRefreshRequired", "access_token_refresh_required", false) === true,
  };
}

// setFormationOverageCap sets the active enterprise's overage multiple, 0 to 10 in
// steps of 0.5. Only a signed-in root or administrator can; the backend checks the
// live role, refuses API keys, and records who changed it. Returns the stored
// multiple.
export async function setFormationOverageCap(accessToken: string, overageMultiple: number): Promise<number> {
  const j = await rpc(
    accessToken, "billing", "setFormationOverageCap", { overageMultiple },
    "overage limit change failed", "reason",
  );
  return Number(pick(j, "overageMultiple", "overage_multiple", overageMultiple));
}

function normalizeBillingState(o: unknown): BillingState {
  const b = (o ?? {}) as Record<string, unknown>;
  const subs = pick<unknown[]>(b, "subscriptions", "subscriptions", []);
  return {
    tier: pick(b, "tier", "tier", ""),
    source: pick(b, "source", "source", "BILLING_SOURCE_UNSPECIFIED"),
    sourceId: pick(b, "sourceId", "source_id", ""),
    externallyManaged: pick<boolean>(b, "externallyManaged", "externally_managed", false) === true,
    subscriptions: subs.map(normalizeSubscription),
    manageUrl: pick(b, "manageUrl", "manage_url", ""),
    // int64 fields arrive as JSON strings.
    formationUnitsAllowance: Number(pick(b, "formationUnitsAllowance", "formation_units_allowance", 0)) || 0,
    formationUnitsUsed: Number(pick(b, "formationUnitsUsed", "formation_units_used", 0)) || 0,
    formationOverageUnits: Number(pick(b, "formationOverageUnits", "formation_overage_units", 0)) || 0,
    overageMultiple: Number(pick(b, "overageMultiple", "overage_multiple", 0)) || 0,
    overageUnitBand: Number(pick(b, "overageUnitBand", "overage_unit_band", 0)) || 0,
    overageBillable: pick<boolean>(b, "overageBillable", "overage_billable", false) === true,
    byoFormations: Number(pick(b, "byoFormations", "byo_formations", 0)) || 0,
    grants: normalizeGrants(b.grants),
  };
}

// ─── Formation model (add-byo-formation-model) ──────────────────────────────
//
// The enterprise's own formation model. All four calls are authorized by the
// caller's live root or admin role, never by a permission, and refuse API keys.

export type FormationProvider = "bedrock" | "vertex" | "anthropic" | "openai_compatible";

export interface FormationModel {
  provider: FormationProvider;
  // Bedrock.
  roleArn: string;
  region: string;
  // Vertex.
  project: string;
  location: string;
  // OpenAI-compatible (agentgateway, vLLM, SGLang, Ollama, or OpenAI).
  baseUrl: string;
  // Anthropic (the Claude API) and OpenAI-compatible. The key itself is never
  // returned: only the last four characters of the one that is set.
  inferenceGeo: string;
  apiKeyHint: string;
  model: string;
  thinkingLevel: string; // "" for the provider's default
  maxOutputTokens: number; // 0 for the provider default
  updateTime: string;
  updatedBy: string;
}

export interface BedrockSetup {
  principalArn: string;
  externalId: string;
  sessionName: string;
  // The published role template and a console link that opens it with the values
  // above filled in; both "" when the deployment publishes no template.
  roleTemplateUrl: string;
  launchStackUrl: string;
}

export interface FormationModelView {
  model: FormationModel | null;
  bedrockSetup: BedrockSetup | null;
  vertexServiceAccount: string; // "" when vertex was never prepared
}

const PROVIDER_ENUM: Record<FormationProvider, string> = {
  bedrock: "FORMATION_MODEL_PROVIDER_BEDROCK",
  vertex: "FORMATION_MODEL_PROVIDER_VERTEX",
  anthropic: "FORMATION_MODEL_PROVIDER_ANTHROPIC",
  openai_compatible: "FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE",
};

function providerFromEnum(v: string): FormationProvider {
  if (v === PROVIDER_ENUM.vertex) return "vertex";
  if (v === PROVIDER_ENUM.anthropic) return "anthropic";
  if (v === PROVIDER_ENUM.openai_compatible) return "openai_compatible";
  return "bedrock";
}

function normalizeFormationModel(o: unknown): FormationModel | null {
  if (!o) return null;
  const m = o as Record<string, unknown>;
  const b = (m.bedrock ?? null) as Record<string, unknown> | null;
  const v = (m.vertex ?? null) as Record<string, unknown> | null;
  const a = (m.anthropic ?? null) as Record<string, unknown> | null;
  const c = (m.openaiCompatible ?? m.openai_compatible ?? null) as Record<string, unknown> | null;
  return {
    provider: providerFromEnum(pick(m, "provider", "provider", "")),
    roleArn: b ? pick(b, "roleArn", "role_arn", "") : "",
    region: b ? pick(b, "region", "region", "") : "",
    project: v ? pick(v, "project", "project", "") : "",
    location: v ? pick(v, "location", "location", "") : "",
    baseUrl: c ? pick(c, "baseUrl", "base_url", "") : "",
    // The hint only. api_key is input only and never set on a response; it is not
    // read here even so, so nothing the console renders can carry a key.
    inferenceGeo: a ? pick(a, "inferenceGeo", "inference_geo", "") : "",
    apiKeyHint: a ? pick(a, "apiKeyHint", "api_key_hint", "") : c ? pick(c, "apiKeyHint", "api_key_hint", "") : "",
    model:
      (b ? pick(b, "model", "model", "") : "") ||
      (v ? pick(v, "model", "model", "") : "") ||
      (a ? pick(a, "model", "model", "") : "") ||
      (c ? pick(c, "model", "model", "") : ""),
    thinkingLevel: pick(m, "thinkingLevel", "thinking_level", ""),
    maxOutputTokens: Number(pick(m, "maxOutputTokens", "max_output_tokens", 0)) || 0,
    updateTime: pick(m, "updateTime", "update_time", ""),
    updatedBy: pick(m, "updatedBy", "updated_by", ""),
  };
}

function normalizeBedrockSetup(o: unknown): BedrockSetup | null {
  if (!o) return null;
  const b = o as Record<string, unknown>;
  const externalId = pick(b, "externalId", "external_id", "");
  if (!externalId) return null;
  return {
    principalArn: pick(b, "principalArn", "principal_arn", ""),
    externalId,
    sessionName: pick(b, "sessionName", "session_name", ""),
    roleTemplateUrl: pick(b, "roleTemplateUrl", "role_template_url", ""),
    launchStackUrl: pick(b, "launchStackUrl", "launch_stack_url", ""),
  };
}

// formationModelLabel names a model the way the platform's messages and token
// usage do: provider, where it is called, and the model id.
export function formationModelLabel(m: FormationModel): string {
  if (m.provider === "bedrock") return `bedrock:${m.region}/${m.model}`;
  if (m.provider === "anthropic") return m.inferenceGeo ? `anthropic:${m.inferenceGeo}/${m.model}` : `anthropic:${m.model}`;
  if (m.provider === "openai_compatible") {
    let host = m.baseUrl;
    try {
      const u = new URL(m.baseUrl);
      if (u.host) host = u.host;
    } catch {
      // Fall back to the raw base URL when unparseable.
    }
    return `openai_compat:${host}/${m.model}`;
  }
  return `vertex:${m.project}/${m.location}/${m.model}`;
}

export async function getFormationModel(accessToken: string): Promise<FormationModelView> {
  const j = await rpc(accessToken, "memory", "getFormationModel", {}, "formation model read failed", "message");
  const vertex = (j.vertexSetup ?? null) as Record<string, unknown> | null;
  return {
    model: normalizeFormationModel(j.model),
    bedrockSetup: normalizeBedrockSetup(j.bedrockSetup),
    vertexServiceAccount: vertex ? pick(vertex, "serviceAccountEmail", "service_account_email", "") : "",
  };
}

// prepareFormationModel issues (or re-reads) the values the enterprise grants
// access with. Idempotent.
export async function prepareFormationModel(
  accessToken: string,
  provider: FormationProvider,
): Promise<{ bedrock: BedrockSetup | null; vertexServiceAccount: string }> {
  const j = await rpc(
    accessToken, "memory", "prepareFormationModel", { provider: PROVIDER_ENUM[provider] },
    "formation model prepare failed", "message",
  );
  const vertex = (j.vertex ?? null) as Record<string, unknown> | null;
  return {
    bedrock: normalizeBedrockSetup(j.bedrock),
    vertexServiceAccount: vertex ? pick(vertex, "serviceAccountEmail", "service_account_email", "") : "",
  };
}

export interface FormationModelInput {
  provider: FormationProvider;
  roleArn?: string;
  region?: string;
  project?: string;
  location?: string;
  baseUrl?: string;
  inferenceGeo?: string;
  // A bearer API key (Claude API or OpenAI-compatible), passed through to the
  // platform and never kept here. Empty keeps any key already set.
  apiKey?: string;
  model: string;
  thinkingLevel?: string;
  maxOutputTokens?: number;
}

// setFormationModel probes the model and stores it only when the probe passes. A
// failed probe is a BackendError whose reason is FORMATION_MODEL_PROBE_FAILED and
// whose serverMessage names the failed step.
export async function setFormationModel(accessToken: string, m: FormationModelInput): Promise<FormationModel | null> {
  const model: Record<string, unknown> = {
    provider: PROVIDER_ENUM[m.provider],
    thinkingLevel: m.thinkingLevel ?? "",
    maxOutputTokens: m.maxOutputTokens ?? 0,
  };
  if (m.provider === "bedrock") {
    model.bedrock = { roleArn: m.roleArn ?? "", region: m.region ?? "", model: m.model };
  } else if (m.provider === "anthropic") {
    model.anthropic = anthropicBody(m);
  } else if (m.provider === "openai_compatible") {
    model.openaiCompatible = openAICompatibleBody(m);
  } else {
    model.vertex = { project: m.project ?? "", location: m.location ?? "", model: m.model };
  }
  const j = await rpc(accessToken, "memory", "setFormationModel", { model }, "formation model set failed", "message");
  return normalizeFormationModel(j.model);
}

// anthropicBody is the `anthropic` block of a set request. The key is included only
// when one was entered: an empty key means "keep the stored one".
export function anthropicBody(m: Pick<FormationModelInput, "model" | "inferenceGeo" | "apiKey">): Record<string, string> {
  const out: Record<string, string> = { model: m.model, inferenceGeo: m.inferenceGeo ?? "" };
  if (m.apiKey) out.apiKey = m.apiKey;
  return out;
}

// openAICompatibleBody is the `openaiCompatible` block of a set request. The key
// is included only when one was entered: an empty key means either keyless or
// "keep the stored one".
export function openAICompatibleBody(m: Pick<FormationModelInput, "baseUrl" | "model" | "apiKey">): Record<string, string> {
  const out: Record<string, string> = { baseUrl: m.baseUrl ?? "", model: m.model };
  if (m.apiKey) out.apiKey = m.apiKey;
  return out;
}

export interface FormationModelCheck {
  ok: boolean;
  step: string; // "access" | "model" | "answer" when !ok
  message: string;
}

// checkFormationModel runs the set-time check against the stored model and saves
// nothing. A failed check is a normal answer with ok=false; a 404 means no model
// is set.
export async function checkFormationModel(accessToken: string): Promise<FormationModelCheck> {
  const j = await rpc(accessToken, "memory", "checkFormationModel", {}, "formation model check failed", "message");
  return {
    ok: pick<boolean>(j, "ok", "ok", false) === true,
    step: pick(j, "step", "step", ""),
    message: pick(j, "message", "message", ""),
  };
}

export async function removeFormationModel(accessToken: string): Promise<boolean> {
  const j = await rpc(accessToken, "memory", "removeFormationModel", {}, "formation model remove failed", "message");
  return pick<boolean>(j, "removed", "removed", false) === true;
}

function normalizeSubscription(o: unknown): BoundSubscription {
  const s = (o ?? {}) as Record<string, unknown>;
  return {
    source: pick(s, "source", "source", "BILLING_SOURCE_UNSPECIFIED"),
    subscriptionId: pick(s, "subscriptionId", "subscription_id", ""),
    accountRef: pick(s, "accountRef", "account_ref", ""),
    productRef: pick(s, "productRef", "product_ref", ""),
    tier: pick(s, "tier", "tier", ""),
    expiresAt: pick(s, "expiresAt", "expires_at", ""),
    state: pick(s, "state", "state", "SUBSCRIPTION_STATE_UNSPECIFIED"),
    quantity: Number(pick(s, "quantity", "quantity", 0)) || 0,
  };
}

// ─── Application datastore ──────────────────────────────────────────────────
//
// The datastore is the first TENANT-DATA surface in the console; every other view
// is identity or commercial. It differs from them in one way that shapes the code
// below: dataset access is DEFAULT-DENY. A caller can hold
// datastore.datasets:read and legitimately see an empty list, because permissions
// say what kind of operation is allowed and selectors say which datasets are
// reachable. So an empty list here is a real state to render, never an error to
// report.

// Dataset is one application dataset. Deliberately omits the physical database
// that backs it: that is fleet topology, the API does not return it, and the
// console must not reconstruct or display it either.
export interface Dataset {
  datasetId: string;
  displayName: string;
  // location is the dataset's fixed home, e.g. "us-central-1". Chosen once at
  // creation and immutable for the dataset's lifetime.
  location: string;
  status: string; // "DATASET_STATUS_ACTIVE" | "DATASET_STATUS_PROVISIONING" | ...
  // statusDetail carries the provisioning phase or the failure reason for a
  // non-terminal or failed status; empty for a plain ACTIVE dataset.
  statusDetail: string;
  createdAt: string;
}

// DatasetPage is one page of datasets plus the continuation token. The token is
// returned rather than followed internally because an EMPTY token means
// exhausted, as distinct from "this page happened to end", and only the caller
// can decide whether to keep walking.
export interface DatasetPage {
  datasets: Dataset[];
  nextPageToken: string;
}

// listDatasets reads one page of datasets (GET /v1/datasets).
export async function listDatasets(
  accessToken: string,
  pageSize?: number,
  pageToken?: string,
): Promise<DatasetPage> {
  const req: Record<string, unknown> = {};
  if (pageSize && pageSize > 0) req.page_size = pageSize;
  if (pageToken) req.page_token = pageToken;
  const j = await rpc(accessToken, "datasets", "listDatasets", req, "list datasets failed", "reason");
  return {
    datasets: pick<unknown[]>(j, "datasets", "datasets", []).map(normalizeDataset),
    nextPageToken: pick(j, "nextPageToken", "next_page_token", ""),
  };
}

// getDataset reads one dataset (GET /v1/datasets/{dataset_id}).
//
// Unlike the LISTING, this names a dataset, so the platform answers rather than
// filters: 403 when the caller's selectors do not cover the id, 404 when no such
// dataset exists in the enterprise. That distinction is the reason the detail page
// reads through here instead of searching a page of the list, where both cases would
// present as an absent row.
export async function getDataset(
  accessToken: string,
  datasetId: string,
): Promise<Dataset> {
  const j = await rpc(
    accessToken,
    "datasets",
    "getDataset",
    { dataset_id: datasetId },
    "get dataset failed",
    "message",
  );
  return normalizeDataset(pick(j, "dataset", "dataset", {}));
}

// NewDataset is a freshly created dataset, with the one-time key secret when one
// was minted alongside it. `apiKeySecret` is the plaintext key: it is never
// persisted server-side and cannot be retrieved again, so a caller that fails to
// show it has destroyed it.
export interface NewDataset {
  dataset: Dataset;
  apiKeySecret: string;
  apiKeyId: string;
}

// createDataset creates a dataset (POST /v1/datasets), optionally minting an API
// key scoped to exactly it.
//
// On `createApiKey`: the backend requires iam.apikeys:create IN ADDITION TO
// datastore.datasets:create, because minting a credential is a management-class
// act wherever it happens; creating a dataset is not a way around it. That is
// enforced inside the single mint path rather than per-RPC. It also means only a
// USER session can do this: iam.apikeys:create is management-class, and a
// management-class permission can never appear in an API key's scope, so no key
// can mint a key. The console holds a user session, which is why this flow lives
// here rather than in the CLI or an app's own bootstrap.
export async function createDataset(
  accessToken: string,
  datasetId: string,
  displayName: string,
  location: string,
  createApiKey: boolean,
  apiKeyScopes: string[] = [],
): Promise<NewDataset> {
  const body: Record<string, unknown> = { dataset_id: datasetId };
  if (displayName) body.display_name = displayName;
  // Omitted rather than sent empty: an empty location means "the platform default",
  // and the backend distinguishes absent from a blank string it would have to
  // reject.
  if (location) body.location = location;
  if (createApiKey) {
    body.create_api_key = true;
    // Only sent when non-empty: an empty list is the documented signal to apply the
    // member-equivalent default scope, which is not the same as naming no scopes.
    if (apiKeyScopes.length > 0) body.api_key_scopes = apiKeyScopes;
  }
  const j = await rpc(accessToken, "datasets", "createDataset", body, "create dataset failed", "message");
  return {
    dataset: normalizeDataset(pick(j, "dataset", "dataset", {})),
    apiKeySecret: pick(j, "apiKeySecret", "api_key_secret", ""),
    apiKeyId: pick(j, "apiKeyId", "api_key_id", ""),
  };
}

// deleteDataset permanently deletes a dataset and everything in it
// (DELETE /v1/datasets/{dataset_id}), returning the deletion receipt.
//
// The receipt is a DeletionReceipt, the same shape the agent surface returns: the
// instant the teardown committed, with no enumeration of what was dropped. The two
// used to differ, and no longer do — there is one receipt shape because there is one
// claim (see DeletionReceipt).
export async function deleteDataset(
  accessToken: string,
  datasetId: string,
): Promise<DeletionReceipt> {
  const j = await rpc(
    accessToken,
    "datasets",
    "deleteDataset",
    { dataset_id: datasetId },
    "delete dataset failed",
    "reason",
  );
  return { deletedAt: pick(j, "deletedAt", "deleted_at", "") };
}

// ---------------------------------------------------------------------------
// Dataset schema (SchemaService), read-only.
//
// The console reads the catalog and never declares: DeclareTables issues DDL, is
// additive-only, and belongs in version control rather than a browser form. There
// is deliberately no declare/alter/drop call in this client.
// ---------------------------------------------------------------------------

// VectorOptions is a vector column's width and generation mode. `sourceColumn` is
// the whole of the server-side-generation opt-in: set, and a row committed without
// the vector has it generated from that column's content; unset, and an absent
// vector is a typed error. Which one it is decides what a writer must supply, so
// the viewer renders it rather than only the width.
export interface VectorOptions {
  dimensions: number;
  sourceColumn: string;
  embeddingGeneration: string;
}

export interface ColumnSchema {
  name: string;
  type: string; // COLUMN_TYPE_*
  nullable: boolean;
  vector: VectorOptions | null; // set for a vector column
  // managed marks a column the PLATFORM added rather than the tenant (today, the
  // two truncation sidecars of a managed vector column). It is readable like any
  // other column but cannot be declared, altered or written by a caller.
  managed: boolean;
}

export interface IndexSchema {
  name: string;
  columns: string[];
  unique: boolean;
}

export interface TableSchema {
  name: string;
  columns: ColumnSchema[];
  // primaryKey is the key AS DECLARED. The platform prepends
  // (EnterpriseId, DatasetId), which is not a tenant concept and is not listed
  // here, since naming it would imply it were optional.
  primaryKey: string[];
  indexes: IndexSchema[];
  status: string; // SCHEMA_STATUS_*
  statusDetail: string;
  createdAt: string;
  updatedAt: string;
}

// SchemaUsage is usage against the tier's ceilings. A limit of -1 means unlimited.
// The response cannot say whether a ceiling is being ENFORCED yet. That is
// deliberate, since a caller should build against the published value either way, so
// the view states the enforcement position rather than pretending to read it here.
export interface SchemaUsage {
  tables: number;
  maxTables: number;
  indexes: number;
  maxIndexes: number;
  maxColumnsPerTable: number;
}

export interface DatasetSchema {
  tables: TableSchema[];
  usage: SchemaUsage;
}

// getSchema reads a dataset's logical schema (GET /v1/datasets/{id}/schema).
// Requires datastore.schema:read. This is also the poll surface for a declaration
// still applying: a PENDING table becomes READY here and nowhere else.
export async function getSchema(
  accessToken: string,
  datasetId: string,
): Promise<DatasetSchema> {
  const j = await rpc(accessToken, "schema", "getSchema", { dataset_id: datasetId }, "get schema failed", "message");
  const usage = pick<Record<string, unknown>>(j, "usage", "usage", {});
  return {
    tables: pick<unknown[]>(j, "tables", "tables", []).map(normalizeTable),
    usage: {
      // int64 fields arrive as JSON strings (protojson), so Number() rather than a
      // cast. -1 is a real value here (unlimited) and must survive.
      tables: num(pick(usage, "tables", "tables", 0)),
      maxTables: num(pick(usage, "maxTables", "max_tables", 0)),
      indexes: num(pick(usage, "indexes", "indexes", 0)),
      maxIndexes: num(pick(usage, "maxIndexes", "max_indexes", 0)),
      maxColumnsPerTable: num(
        pick(usage, "maxColumnsPerTable", "max_columns_per_table", 0),
      ),
    },
  };
}

function normalizeTable(o: unknown): TableSchema {
  const t = (o ?? {}) as Record<string, unknown>;
  return {
    name: pick(t, "name", "name", ""),
    columns: pick<unknown[]>(t, "columns", "columns", []).map(normalizeColumn),
    primaryKey: pick<string[]>(t, "primaryKey", "primary_key", []),
    indexes: pick<unknown[]>(t, "indexes", "indexes", []).map((i) => {
      const x = (i ?? {}) as Record<string, unknown>;
      return {
        name: pick(x, "name", "name", ""),
        columns: pick<string[]>(x, "columns", "columns", []),
        unique: pick(x, "unique", "unique", false),
      };
    }),
    status: pick(t, "status", "status", "SCHEMA_STATUS_UNSPECIFIED"),
    statusDetail: pick(t, "statusDetail", "status_detail", ""),
    createdAt: pick(t, "createdAt", "created_at", ""),
    updatedAt: pick(t, "updatedAt", "updated_at", ""),
  };
}

function normalizeColumn(o: unknown): ColumnSchema {
  const c = (o ?? {}) as Record<string, unknown>;
  const v = pick<Record<string, unknown> | null>(c, "vector", "vector", null);
  return {
    name: pick(c, "name", "name", ""),
    type: pick(c, "type", "type", "COLUMN_TYPE_UNSPECIFIED"),
    nullable: pick(c, "nullable", "nullable", false),
    vector: v
      ? {
          dimensions: num(pick(v, "dimensions", "dimensions", 0)),
          sourceColumn: pick(v, "sourceColumn", "source_column", ""),
          embeddingGeneration: pick(v, "embeddingGeneration", "embedding_generation", ""),
        }
      : null,
    managed: pick(c, "managed", "managed", false),
  };
}

// num coerces a protojson numeric (int64 renders as a string) to a number, keeping
// a negative sentinel like -1 intact. Non-numeric input yields 0 rather than NaN,
// which would render as "NaN" in a ceiling.
function num(v: unknown): number {
  const n = Number(v);
  return Number.isFinite(n) ? n : 0;
}

// ---------------------------------------------------------------------------
// Dataset rows (DataService), read-only.
//
// QueryData only. CommitData is deliberately absent: a row write is transactional
// across tables, and a browser form shows a caller fields rather than the operation
// that is atomic, so writes stay in `jnh` and the SDK where the whole submission is
// visible before it runs.
// ---------------------------------------------------------------------------

// WireValue is a typed column value exactly as protojson renders it. Left opaque
// here (lib/datastore renders it) because this client's job is transport: a value
// this console cannot name must still round-trip rather than be dropped.
export type WireValue = Record<string, unknown>;

// WireRow is one row: logical column name -> value.
export type WireRow = Record<string, WireValue>;

// WirePredicate is one conjunctive predicate. The value is BOUND (already typed
// from the schema): this client never infers a type from text.
export interface WirePredicate {
  column: string;
  operator: string;
  value: WireValue;
}

export interface RelationalQuery {
  table: string;
  where?: WirePredicate[];
  orderBy?: { column: string; descending: boolean }[];
  limit?: number;
  pageToken?: string;
}

// VectorQuery is exact-KNN ranking over one vector column. The console only ever
// sends `queryText`: a browser cannot produce an embedding, and query_text requires
// the column to declare a source column, so the control is offered for exactly the
// columns where it can work.
export interface VectorQuery {
  table: string;
  column: string;
  queryText: string;
  where?: WirePredicate[];
  limit?: number;
}

export interface QueryRowsResult {
  rows: WireRow[];
  matches: { row: WireRow; distance: number }[];
  readTimestamp: string;
  // nextPageToken belongs to the RELATIONAL section only, and EMPTY means
  // exhausted rather than "this page ended". The vector section is a top-limit
  // ranking with nothing to resume.
  nextPageToken: string;
}

// queryRows evaluates a structured read against one dataset
// (POST /v1/datasets/{id}/data:query). Requires datastore.data:read and a dataset
// selector matching the id.
//
// Both sections are optional and are evaluated at ONE read snapshot when both are
// present, which is why they go in a single call rather than two.
export async function queryRows(
  accessToken: string,
  datasetId: string,
  q: {
    relational?: RelationalQuery;
    vector?: VectorQuery;
    // readTimestamp pins the whole query to one past instant. Used to keep a PAGED
    // walk stable: pages are independently snapshotted otherwise, so a commit
    // landing mid-walk can shift rows between them. Bounded by the backend's
    // version-retention window (about an hour), and an older timestamp is refused
    // rather than silently served.
    readTimestamp?: string;
  },
): Promise<QueryRowsResult> {
  const body: Record<string, unknown> = { dataset_id: datasetId };
  if (q.readTimestamp) {
    body.staleness = { read_timestamp: q.readTimestamp };
  }
  if (q.relational) {
    const r: Record<string, unknown> = { table: q.relational.table };
    if (q.relational.where?.length) r.where = q.relational.where;
    if (q.relational.orderBy?.length) r.order_by = q.relational.orderBy;
    if (q.relational.limit) r.limit = q.relational.limit;
    if (q.relational.pageToken) r.page_token = q.relational.pageToken;
    body.relational = r;
  }
  if (q.vector) {
    const v: Record<string, unknown> = {
      table: q.vector.table,
      column: q.vector.column,
      query_text: q.vector.queryText,
    };
    if (q.vector.where?.length) v.where = q.vector.where;
    if (q.vector.limit) v.limit = q.vector.limit;
    body.vector = v;
  }
  const j = await rpc(accessToken, "data", "queryData", body, "query data failed", "message");
  const rel = pick<Record<string, unknown>>(j, "relational", "relational", {});
  const vec = pick<Record<string, unknown>>(j, "vector", "vector", {});
  return {
    rows: pick<unknown[]>(rel, "rows", "rows", []).map(normalizeRow),
    matches: pick<unknown[]>(vec, "matches", "matches", []).map((m) => {
      const x = (m ?? {}) as Record<string, unknown>;
      return {
        row: normalizeRow(pick(x, "row", "row", {})),
        distance: Number(pick(x, "distance", "distance", 0)) || 0,
      };
    }),
    readTimestamp: pick(j, "readTimestamp", "read_timestamp", ""),
    nextPageToken: pick(j, "nextPageToken", "next_page_token", ""),
  };
}

function normalizeRow(o: unknown): WireRow {
  const r = (o ?? {}) as Record<string, unknown>;
  const cols = pick<Record<string, unknown>>(r, "columns", "columns", {});
  const out: WireRow = {};
  for (const [k, v] of Object.entries(cols ?? {})) {
    out[k] = (v ?? {}) as WireValue;
  }
  return out;
}

function normalizeDataset(o: unknown): Dataset {
  const d = (o ?? {}) as Record<string, unknown>;
  return {
    datasetId: pick(d, "datasetId", "dataset_id", ""),
    displayName: pick(d, "displayName", "display_name", ""),
    location: pick(d, "location", "location", ""),
    status: pick(d, "status", "status", "DATASET_STATUS_UNSPECIFIED"),
    statusDetail: pick(d, "statusDetail", "status_detail", ""),
    createdAt: pick(d, "createdAt", "created_at", ""),
  };
}

// ---------------------------------------------------------------------------
// Human approvals (add-human-approvals)
// ---------------------------------------------------------------------------

export interface Approver {
  approverId: string;
  email: string;
  userId: string;
  isExternal: boolean;
  deliveryState: string; // DELIVERY_STATE_*
  deliveryAttempts: number;
  lastDeliveryError: string;
  lastAttemptAt: string;
  decided: boolean;
}

// The question shapes (add-approval-questions) live in ./approvals, which is
// framework-neutral, so the wire normalization is unit-tested there.
export type { QuestionChoice, Question, Answer } from "./approvals";

export interface ApprovalDecision {
  decisionId: string;
  approverId: string;
  decision: string; // DECISION_VALUE_*
  comment: string;
  decidedAt: string;
  actorUserId: string;
  viaToken: boolean;
  sourceIp: string;
  userAgent: string;
  seenDigest: string;
  answer: Answer | null;
}

export interface Approval {
  approvalId: string;
  kind: string; // APPROVAL_KIND_*
  question: Question | null;
  // The resolving answer of an ANSWERED question; null for anything else.
  answer: Answer | null;
  agentId: string;
  title: string;
  summary: string;
  payload: unknown;
  quorum: string; // QUORUM_*
  requiredApprovals: number;
  approvalsRecorded: number;
  requireAuthenticatedDecider: boolean;
  status: string; // APPROVAL_STATUS_*
  decidedAt: string;
  createdByUserId: string;
  createdByKeyId: string;
  createdAt: string;
  expiresAt: string;
  onExpire: string; // ON_EXPIRE_*
  approvers: Approver[];
}

export interface ApproverAllowlistEntry {
  entryId: string;
  kind: string; // ALLOWLIST_KIND_*
  value: string;
  addedByUserId: string;
  createdAt: string;
}

// REASON_APPROVAL_INVALID marks a request or decision refused for its own
// content, such as an answer that does not fit the question. It arrives as a bad
// request, as an already-decided approval does, and this reason is what tells the
// two apart.
export const REASON_APPROVAL_INVALID = "APPROVAL_REQUEST_INVALID";

// TokenApprovalView is the narrow render a capability-token holder gets. It is
// deliberately NOT an Approval: the holder of a mailed token may see the question
// put to them, not the enterprise's internal record — no approver roster, no
// creator identity, no delivery state.
export interface TokenApprovalView {
  approvalId: string;
  enterpriseName: string;
  title: string;
  summary: string;
  payload: unknown;
  approverEmail: string;
  status: string;
  requiredApprovals: number;
  approvalsRecorded: number;
  expiresAt: string;
  decidedAt: string;
  decidable: boolean;
  requireAuthenticatedDecider: boolean;
  renderedDigest: string;
  kind: string; // APPROVAL_KIND_*
  question: Question | null;
  // The recorded answer, once the question is ANSWERED.
  answer: Answer | null;
}

function normalizeApprover(raw: unknown): Approver {
  const o = (raw ?? {}) as Record<string, unknown>;
  return {
    approverId: String(pick(o, "approverId", "approver_id", "")),
    email: String(pick(o, "email", "email", "")),
    userId: String(pick(o, "userId", "user_id", "")),
    isExternal: Boolean(pick(o, "isExternal", "is_external", false)),
    deliveryState: String(pick(o, "deliveryState", "delivery_state", "")),
    deliveryAttempts: Number(pick(o, "deliveryAttempts", "delivery_attempts", 0)),
    lastDeliveryError: String(pick(o, "lastDeliveryError", "last_delivery_error", "")),
    lastAttemptAt: String(pick(o, "lastAttemptAt", "last_attempt_at", "")),
    decided: Boolean(pick(o, "decided", "decided", false)),
  };
}

function normalizeApproval(raw: unknown): Approval {
  const o = (raw ?? {}) as Record<string, unknown>;
  const approvers = pick<unknown[]>(o, "approvers", "approvers", []);
  return {
    approvalId: String(pick(o, "approvalId", "approval_id", "")),
    kind: String(pick(o, "kind", "kind", "")),
    question: normalizeQuestion(pick<unknown>(o, "question", "question", null)),
    answer: normalizeAnswer(pick<unknown>(o, "answer", "answer", null)),
    agentId: String(pick(o, "agentId", "agent_id", "")),
    title: String(pick(o, "title", "title", "")),
    summary: String(pick(o, "summary", "summary", "")),
    payload: pick<unknown>(o, "payload", "payload", null),
    quorum: String(pick(o, "quorum", "quorum", "")),
    requiredApprovals: Number(pick(o, "requiredApprovals", "required_approvals", 0)),
    approvalsRecorded: Number(pick(o, "approvalsRecorded", "approvals_recorded", 0)),
    requireAuthenticatedDecider: Boolean(
      pick(o, "requireAuthenticatedDecider", "require_authenticated_decider", false),
    ),
    status: String(pick(o, "status", "status", "")),
    decidedAt: String(pick(o, "decidedAt", "decided_at", "")),
    createdByUserId: String(pick(o, "createdByUserId", "created_by_user_id", "")),
    createdByKeyId: String(pick(o, "createdByKeyId", "created_by_key_id", "")),
    createdAt: String(pick(o, "createdAt", "created_at", "")),
    expiresAt: String(pick(o, "expiresAt", "expires_at", "")),
    onExpire: String(pick(o, "onExpire", "on_expire", "")),
    approvers: approvers.map(normalizeApprover),
  };
}

function normalizeAllowlistEntry(raw: unknown): ApproverAllowlistEntry {
  const o = (raw ?? {}) as Record<string, unknown>;
  return {
    entryId: String(pick(o, "entryId", "entry_id", "")),
    kind: String(pick(o, "kind", "kind", "")),
    value: String(pick(o, "value", "value", "")),
    addedByUserId: String(pick(o, "addedByUserId", "added_by_user_id", "")),
    createdAt: String(pick(o, "createdAt", "created_at", "")),
  };
}

// listApprovals reads the caller's approvals. `awaitingMe` narrows to the queue
// waiting on THIS person — a listing that needs no permission, because it returns
// only what was addressed to them.
//
// One page, newest first. An empty nextPageToken means there are no older
// approvals; pass a non-empty one back as pageToken for the next page.
export interface ApprovalPage {
  approvals: Approval[];
  nextPageToken: string;
}

export async function listApprovals(
  accessToken: string,
  opts: { awaitingMe?: boolean; agentId?: string; status?: string; pageSize?: number; pageToken?: string } = {},
): Promise<ApprovalPage> {
  const req: Record<string, unknown> = {};
  if (opts.awaitingMe) req.onlyAwaitingMe = true;
  if (opts.agentId) req.agentId = opts.agentId;
  if (opts.status) req.status = opts.status;
  if (opts.pageSize) req.pageSize = opts.pageSize;
  if (opts.pageToken) req.pageToken = opts.pageToken;
  const j = await rpc(accessToken, "approvals", "listApprovals", req, "list approvals failed", "reason");
  return {
    approvals: pick<unknown[]>(j, "approvals", "approvals", []).map(normalizeApproval),
    nextPageToken: String(pick(j, "nextPageToken", "next_page_token", "")),
  };
}

export async function getApproval(
  accessToken: string,
  approvalId: string,
): Promise<{ approval: Approval; decisions: ApprovalDecision[] }> {
  const j = await rpc(
    accessToken,
    "approvals",
    "getApproval",
    { approval_id: approvalId },
    "get approval failed",
    "reason",
  );
  const decisions = pick<unknown[]>(j, "decisions", "decisions", []).map((raw) => {
    const o = (raw ?? {}) as Record<string, unknown>;
    return {
      decisionId: String(pick(o, "decisionId", "decision_id", "")),
      approverId: String(pick(o, "approverId", "approver_id", "")),
      decision: String(pick(o, "decision", "decision", "")),
      comment: String(pick(o, "comment", "comment", "")),
      decidedAt: String(pick(o, "decidedAt", "decided_at", "")),
      actorUserId: String(pick(o, "actorUserId", "actor_user_id", "")),
      viaToken: Boolean(pick(o, "viaToken", "via_token", false)),
      sourceIp: String(pick(o, "sourceIp", "source_ip", "")),
      userAgent: String(pick(o, "userAgent", "user_agent", "")),
      seenDigest: String(pick(o, "seenDigest", "seen_digest", "")),
      answer: normalizeAnswer(pick<unknown>(o, "answer", "answer", null)),
    };
  });
  return { approval: normalizeApproval(pick(j, "approval", "approval", {})), decisions };
}

export async function cancelApproval(accessToken: string, approvalId: string): Promise<Approval> {
  const j = await rpc(
    accessToken,
    "approvals",
    "cancelApproval",
    { approval_id: approvalId },
    "cancel approval failed",
    "reason",
  );
  return normalizeApproval(pick(j, "approval", "approval", {}));
}

// describeApprovalByToken renders one approval to the holder of an emailed token.
//
// NO BEARER TOKEN IS ATTACHED, and that is the point: the caller may have no
// jennah account at all. The capability token in the BODY is the credential, and
// the platform authenticates it there. That is also why this stays a gateway call
// rather than going through rpc(): an SDK client cannot be built without a
// credential.
//
// Read-only and repeatable: a mail scanner fetching the emailed URL changes
// nothing, which is the property the whole render/decide split exists to preserve.
export async function describeApprovalByToken(token: string): Promise<TokenApprovalView> {
  const res = await postJSON("/v1/approvals:describe", { token });
  if (!res.ok) {
    throw new BackendError(res.status, `describe approval failed (${res.status})`, await errorReason(res));
  }
  const o = ((await res.json()) ?? {}) as Record<string, unknown>;
  return {
    approvalId: String(pick(o, "approvalId", "approval_id", "")),
    enterpriseName: String(pick(o, "enterpriseName", "enterprise_name", "")),
    title: String(pick(o, "title", "title", "")),
    summary: String(pick(o, "summary", "summary", "")),
    payload: pick<unknown>(o, "payload", "payload", null),
    approverEmail: String(pick(o, "approverEmail", "approver_email", "")),
    status: String(pick(o, "status", "status", "")),
    requiredApprovals: Number(pick(o, "requiredApprovals", "required_approvals", 0)),
    approvalsRecorded: Number(pick(o, "approvalsRecorded", "approvals_recorded", 0)),
    expiresAt: String(pick(o, "expiresAt", "expires_at", "")),
    decidedAt: String(pick(o, "decidedAt", "decided_at", "")),
    decidable: Boolean(pick(o, "decidable", "decidable", false)),
    requireAuthenticatedDecider: Boolean(
      pick(o, "requireAuthenticatedDecider", "require_authenticated_decider", false),
    ),
    renderedDigest: String(pick(o, "renderedDigest", "rendered_digest", "")),
    kind: String(pick(o, "kind", "kind", "")),
    question: normalizeQuestion(pick<unknown>(o, "question", "question", null)),
    answer: normalizeAnswer(pick<unknown>(o, "answer", "answer", null)),
  };
}

// submitApprovalDecision records a decision. `token` is the capability path (no
// bearer); `accessToken` is the signed-in-approver path. Exactly one is used.
export async function submitApprovalDecision(
  input: {
    token?: string;
    approvalId?: string;
    decision: "DECISION_VALUE_APPROVE" | "DECISION_VALUE_REJECT" | "DECISION_VALUE_ANSWER";
    // Required with DECISION_VALUE_ANSWER. Only the ids and the text are sent; the
    // platform fills the labels from the question it stored.
    answer?: { choiceIds: string[]; text: string };
    comment?: string;
    seenDigest?: string;
  },
  accessToken?: string,
): Promise<{ status: string; decidedAt: string }> {
  const body: Record<string, unknown> = { decision: input.decision };
  if (input.answer) body.answer = { choice_ids: input.answer.choiceIds, text: input.answer.text };
  if (input.token) body.token = input.token;
  if (input.approvalId) body.approval_id = input.approvalId;
  if (input.comment) body.comment = input.comment;
  if (input.seenDigest) body.seen_digest = input.seenDigest;
  let o: Record<string, unknown>;
  if (accessToken) {
    o = await rpc(accessToken, "approvals", "submitApprovalDecision", body, "decide failed", "reason");
  } else {
    // The capability-token path carries no credential but the token in the body,
    // so, like describeApprovalByToken, it stays a gateway call.
    const res = await postJSON("/v1/approvals:decide", body);
    if (!res.ok) {
      throw new BackendError(res.status, `decide failed (${res.status})`, await errorReason(res));
    }
    o = ((await res.json()) ?? {}) as Record<string, unknown>;
  }
  return {
    status: String(pick(o, "status", "status", "")),
    decidedAt: String(pick(o, "decidedAt", "decided_at", "")),
  };
}

export async function listApprovers(accessToken: string): Promise<ApproverAllowlistEntry[]> {
  const j = await rpc(accessToken, "approvals", "listApprovers", {}, "list approvers failed", "reason");
  return pick<unknown[]>(j, "entries", "entries", []).map(normalizeAllowlistEntry);
}

export async function addApprover(
  accessToken: string,
  kind: "ALLOWLIST_KIND_EMAIL" | "ALLOWLIST_KIND_DOMAIN",
  value: string,
): Promise<ApproverAllowlistEntry> {
  const j = await rpc(accessToken, "approvals", "addApprover", { kind, value }, "add approver failed", "message");
  return normalizeAllowlistEntry(pick(j, "entry", "entry", {}));
}

export async function removeApprover(accessToken: string, entryId: string): Promise<void> {
  await rpc(accessToken, "approvals", "removeApprover", { entry_id: entryId }, "remove approver failed", "reason");
}

// ---------------------------------------------------------------------------
// Memory vocabulary
// ---------------------------------------------------------------------------
//
// The shapes, the presence-preserving normalizer and the state logic live in
// ./vocabulary, which is a pure module so it can be unit-tested: this file cannot
// be, because the test runner strips types rather than compiling them and
// BackendError uses constructor parameter properties.

import {
  type MemoryVocabulary,
  type MemoryVocabularyView,
  normalizeVocabulary,
  vocabularyViewFrom,
} from "./vocabulary";

export type {
  EntityClass,
  MemoryVocabulary,
  MemoryVocabularyView,
  RelationSignature,
  RelationType,
} from "./vocabulary";

// vocabularyLevel addresses one level. An empty scope id means the ENTERPRISE
// level, which is the platform's own encoding of it, so the enterprise form
// carries no scope id rather than an empty one.
function vocabularyLevel(scopeId?: string): Record<string, unknown> {
  const id = (scopeId ?? "").trim();
  return id ? { scopeId: id } : {};
}

// getMemoryVocabulary reads what is DECLARED at one level and what RESOLVES for
// it (GET /v1/memory/vocabulary). Gated on agent.vocabulary:read, which is
// data-plane; a scope-level read additionally requires reach over that scope, and
// a caller without it gets the same 404 a missing scope gets.
export async function getMemoryVocabulary(
  accessToken: string,
  scopeId?: string,
): Promise<MemoryVocabularyView> {
  return vocabularyViewFrom(
    await rpc(
      accessToken,
      "memory",
      "getMemoryVocabulary",
      vocabularyLevel(scopeId),
      "read memory vocabulary failed",
      "reason",
    ),
  );
}

// declareMemoryVocabulary REPLACES the declaration at one level
// (PUT /v1/memory/vocabulary). Gated on agent.vocabulary:manage, which is
// management-class, so no API key can reach it.
//
// The vocabulary is REQUIRED even when empty: an empty one turns classification
// off at that level, and the platform rejects an unset field rather than guessing
// between that and a removal.
export async function declareMemoryVocabulary(
  accessToken: string,
  vocabulary: MemoryVocabulary,
  scopeId?: string,
): Promise<MemoryVocabulary> {
  const body: Record<string, unknown> = { vocabulary, ...vocabularyLevel(scopeId) };
  const j = await rpc(
    accessToken,
    "memory",
    "declareMemoryVocabulary",
    body,
    "declare memory vocabulary failed",
    "message",
  );
  return normalizeVocabulary(j["vocabulary"]);
}

// removeMemoryVocabulary removes the declaration at one level
// (DELETE /v1/memory/vocabulary), restoring inheritance at a scope rather than
// turning classification off.
//
// The platform's removal is IDEMPOTENT and answers identically whether or not a
// declaration was there, so a caller must establish that one exists before
// reporting a removal. The console does that by offering the control only where
// the read returned a declaration.
export async function removeMemoryVocabulary(
  accessToken: string,
  scopeId?: string,
): Promise<void> {
  await rpc(
    accessToken,
    "memory",
    "removeMemoryVocabulary",
    vocabularyLevel(scopeId),
    "remove memory vocabulary failed",
    "reason",
  );
}

// ---------------------------------------------------------------------------
// Gateway governance (GatewayService: LLM proxy policies, budgets, and events)
// ---------------------------------------------------------------------------

import {
  approvalTermsToProto,
  effectToProtoEnum,
  normalizeBudget,
  normalizeEffect,
  normalizeEvent,
  normalizePolicy,
  normalizePrice,
  normalizePriceChange,
  normalizePriceResolution,
  termsToProto,
  normalizeStatus,
  tokenKindToProtoEnum,
  type GatewayTokenKind,
  normalizeToken,
  normalizeUsage,
  normalizeUsageSeries,
  outcomeToProtoEnum,
  periodToProtoEnum,
  scopeToProtoEnum,
  type GatewayApprovalQuorum,
  type GatewayBudget,
  type GatewayUsageGranularity,
  type GatewayUsageSeries,
  type GatewayBudgetPeriod,
  type GatewayBudgetScope,
  type GatewayEffect,
  type GatewayEventPage,
  type GatewayPolicy,
  type GatewayPolicyList,
  type GatewayPrice,
  type GatewayPriceChange,
  type GatewayPriceResolution,
  type GatewayPriceTerms,
  type GatewayStatus,
  type GatewayToken,
  type GatewayUsage,
} from "./gateway";

export type {
  GatewayBudget,
  GatewayBudgetPeriod,
  GatewayBudgetScope,
  GatewayEffect,
  GatewayEventPage,
  GatewayPolicy,
  GatewayPolicyList,
  GatewayStatus,
  GatewayToken,
  GatewayUsage,
};

export async function getGatewayStatus(
  accessToken: string,
  opts: { bypassCache?: boolean } = {},
): Promise<GatewayStatus> {
  const body: Record<string, unknown> = {};
  if (opts.bypassCache) body.bypassCache = true;
  return normalizeStatus(
    await rpc(accessToken, "gateway", "getGatewayStatus", body, "gateway status failed", "reason"),
  );
}

export async function listGatewayPolicies(accessToken: string): Promise<GatewayPolicyList> {
  const j = await rpc(
    accessToken,
    "gateway",
    "listGatewayPolicies",
    {},
    "list gateway policies failed",
    "reason",
  );
  return {
    policies: Array.isArray(j["policies"]) ? j["policies"].map(normalizePolicy) : [],
    operatorPolicies: Array.isArray(j["operatorPolicies"])
      ? j["operatorPolicies"].map(normalizePolicy)
      : [],
    defaultEffect: normalizeEffect(j["defaultEffect"]),
  };
}

export interface UpsertGatewayPolicyInput {
  policyId: string;
  priority: number;
  enabled: boolean;
  effect: GatewayEffect;
  description?: string;
  roles?: string[];
  keyIds?: string[];
  models?: string[];
  mcpTools?: string[];
  paths?: string[];
  requireApproval?: boolean;
  approvers?: string[];
  approvalQuorum?: GatewayApprovalQuorum;
  approvalTtlSeconds?: number;
  captureDataset?: string;
  captureBodies?: boolean;
}

export async function upsertGatewayPolicy(
  accessToken: string,
  input: UpsertGatewayPolicyInput,
): Promise<GatewayPolicy> {
  const j = await rpc(
    accessToken,
    "gateway",
    "upsertGatewayPolicy",
    {
      policyId: input.policyId,
      priority: input.priority,
      enabled: input.enabled,
      effect: effectToProtoEnum(input.effect),
      description: input.description ?? "",
      roles: input.roles ?? [],
      keyIds: input.keyIds ?? [],
      models: input.models ?? [],
      mcpTools: input.mcpTools ?? [],
      paths: input.paths ?? [],
      requireApproval: input.requireApproval ?? false,
      ...approvalTermsToProto(input),
      captureDataset: input.captureDataset ?? "",
      captureBodies: input.captureBodies ?? false,
    },
    "upsert gateway policy failed",
    "message",
  );
  return normalizePolicy(j["policy"]);
}

export async function deleteGatewayPolicy(
  accessToken: string,
  policyId: string,
): Promise<boolean> {
  const j = await rpc(
    accessToken,
    "gateway",
    "deleteGatewayPolicy",
    { policyId },
    "delete gateway policy failed",
    "reason",
  );
  return j["deleted"] === true;
}

export async function listGatewayBudgets(accessToken: string): Promise<GatewayBudget[]> {
  const j = await rpc(
    accessToken,
    "gateway",
    "listGatewayBudgets",
    {},
    "list gateway budgets failed",
    "reason",
  );
  return Array.isArray(j["budgets"]) ? j["budgets"].map(normalizeBudget) : [];
}

export interface UpsertGatewayBudgetInput {
  budgetId: string;
  scopeKind: GatewayBudgetScope;
  scopeId?: string;
  period: GatewayBudgetPeriod;
  maxTokens: number;
  maxUsdMicros: number;
  enabled: boolean;
}

export async function upsertGatewayBudget(
  accessToken: string,
  input: UpsertGatewayBudgetInput,
): Promise<GatewayBudget> {
  const j = await rpc(
    accessToken,
    "gateway",
    "upsertGatewayBudget",
    {
      budgetId: input.budgetId,
      scopeKind: scopeToProtoEnum(input.scopeKind),
      scopeId: input.scopeKind === "api_key" ? (input.scopeId ?? "") : "",
      period: periodToProtoEnum(input.period),
      maxTokens: String(Math.max(0, Math.trunc(input.maxTokens))),
      maxUsdMicros: String(Math.max(0, Math.trunc(input.maxUsdMicros))),
      enabled: input.enabled,
    },
    "upsert gateway budget failed",
    "message",
  );
  return normalizeBudget(j["budget"]);
}

export async function deleteGatewayBudget(
  accessToken: string,
  budgetId: string,
): Promise<boolean> {
  const j = await rpc(
    accessToken,
    "gateway",
    "deleteGatewayBudget",
    { budgetId },
    "delete gateway budget failed",
    "reason",
  );
  return j["deleted"] === true;
}

export async function listGatewayPrices(
  accessToken: string,
  includeHistory = false,
): Promise<{ prices: GatewayPrice[]; history: GatewayPriceChange[] }> {
  const j = await rpc(accessToken, "gateway", "listGatewayPrices", { includeHistory }, "list gateway prices failed", "reason");
  return {
    prices: Array.isArray(j["prices"]) ? j["prices"].map(normalizePrice) : [],
    history: Array.isArray(j["history"]) ? j["history"].map(normalizePriceChange) : [],
  };
}

export async function setGatewayPrice(
  accessToken: string,
  pattern: string,
  terms: GatewayPriceTerms,
): Promise<GatewayPrice> {
  const j = await rpc(
    accessToken,
    "gateway",
    "setGatewayPrice",
    { pattern, terms: termsToProto(terms) },
    "set gateway price failed",
    "message",
  );
  return normalizePrice(j["price"]);
}

export async function deleteGatewayPrice(accessToken: string, pattern: string): Promise<boolean> {
  const j = await rpc(accessToken, "gateway", "deleteGatewayPrice", { pattern }, "delete gateway price failed", "reason");
  return j["deleted"] === true;
}

export async function resolveGatewayPrice(accessToken: string, model: string): Promise<GatewayPriceResolution> {
  return normalizePriceResolution(
    await rpc(accessToken, "gateway", "resolveGatewayPrice", { model }, "resolve gateway price failed", "reason"),
  );
}

// listGatewayTokens includes revoked tokens, so that past traffic keeps its
// gateway's name.
export async function listGatewayTokens(accessToken: string): Promise<GatewayToken[]> {
  const j = await rpc(
    accessToken,
    "gateway",
    "listGatewayTokens",
    { includeRevoked: true },
    "list gateway tokens failed",
    "reason",
  );
  return Array.isArray(j["tokens"]) ? j["tokens"].map(normalizeToken) : [];
}

// createGatewayToken returns the raw token, which the platform shows only here.
export async function createGatewayToken(
  accessToken: string,
  name: string,
  kind: GatewayTokenKind = "gateway",
): Promise<{ token: GatewayToken; rawToken: string }> {
  const j = await rpc(
    accessToken,
    "gateway",
    "createGatewayToken",
    { name, kind: tokenKindToProtoEnum(kind) },
    "create gateway token failed",
    "message",
  );
  return {
    token: normalizeToken(j["token"]),
    rawToken: typeof j["rawToken"] === "string" ? j["rawToken"] : "",
  };
}

export async function revokeGatewayToken(accessToken: string, tokenId: string): Promise<boolean> {
  const j = await rpc(accessToken, "gateway", "revokeGatewayToken", { tokenId }, "revoke gateway token failed", "reason");
  return j["revoked"] === true;
}

export interface ListGatewayEventsInput {
  pageSize?: number;
  pageToken?: string;
  outcome?: string;
  model?: string;
  mcpTool?: string;
  keyId?: string;
  actorId?: string;
  gatewayTokenId?: string;
  since?: string;
  until?: string;
  bypassCache?: boolean;
}

export async function listGatewayEvents(
  accessToken: string,
  input: ListGatewayEventsInput = {},
): Promise<GatewayEventPage> {
  const body: Record<string, unknown> = {};
  if (input.pageSize && input.pageSize > 0) body.pageSize = input.pageSize;
  if (input.pageToken) body.pageToken = input.pageToken;
  if (input.outcome) body.outcome = outcomeToProtoEnum(input.outcome);
  if (input.model) body.model = input.model;
  if (input.mcpTool) body.mcpTool = input.mcpTool;
  if (input.keyId) body.keyId = input.keyId;
  if (input.actorId) body.actorId = input.actorId;
  if (input.gatewayTokenId) body.gatewayTokenId = input.gatewayTokenId;
  if (input.since) body.since = input.since;
  if (input.until) body.until = input.until;
  if (input.bypassCache) body.bypassCache = true;

  const j = await rpc(
    accessToken,
    "gateway",
    "listGatewayEvents",
    body,
    "list gateway events failed",
    "reason",
  );
  return {
    events: Array.isArray(j["events"]) ? j["events"].map(normalizeEvent) : [],
    nextPageToken: typeof j["nextPageToken"] === "string" ? j["nextPageToken"] : "",
    fromCache: j["fromCache"] === true,
    cachedAt: typeof j["cachedAt"] === "string" ? j["cachedAt"] : "",
  };
}

export async function getGatewayUsage(
  accessToken: string,
  opts: { since?: string; until?: string; allTime?: boolean; month?: string; bypassCache?: boolean } = {},
): Promise<GatewayUsage> {
  const body: Record<string, unknown> = {};
  if (opts.month) {
    body.month = opts.month;
  } else if (opts.allTime) {
    body.allTime = true;
  } else {
    if (opts.since) body.since = opts.since;
    if (opts.until) body.until = opts.until;
  }
  if (opts.bypassCache) body.bypassCache = true;
  return normalizeUsage(
    await rpc(accessToken, "gateway", "getGatewayUsage", body, "get gateway usage failed", "reason"),
  );
}

export async function getGatewayUsageSeries(
  accessToken: string,
  opts: {
    granularity?: GatewayUsageGranularity;
    since?: string;
    until?: string;
    model?: string;
    keyId?: string;
    actorId?: string;
    keyIds?: string[];
    actorIds?: string[];
    userId?: string;
    bypassCache?: boolean;
  } = {},
): Promise<GatewayUsageSeries> {
  const body: Record<string, unknown> = {
    granularity:
      opts.granularity === "monthly"
        ? "GATEWAY_USAGE_GRANULARITY_MONTHLY"
        : "GATEWAY_USAGE_GRANULARITY_DAILY",
  };
  if (opts.since) body.since = opts.since;
  if (opts.until) body.until = opts.until;
  if (opts.model) body.model = opts.model;
  if (opts.keyId) body.keyId = opts.keyId;
  if (opts.actorId) body.actorId = opts.actorId;
  if (opts.keyIds && opts.keyIds.length > 0) body.keyIds = opts.keyIds;
  if (opts.actorIds && opts.actorIds.length > 0) body.actorIds = opts.actorIds;
  if (opts.userId) body.userId = opts.userId;
  if (opts.bypassCache) body.bypassCache = true;
  return normalizeUsageSeries(
    await rpc(accessToken, "gateway", "getGatewayUsageSeries", body, "get gateway usage series failed", "reason"),
  );
}

// --- MCP OAuth 2.1 consent and connected apps (add-mcp-oauth) ----------------

export interface OAuthRequestDetails {
  requestId: string;
  clientId: string;
  clientName: string;
  clientUri: string;
  redirectUri: string;
  redirectHost: string;
  isCimd: boolean;
  resource: string;
  scope: string;
  expiresAt: string;
}

export interface OAuthGrantRecord {
  grantId: string;
  userId: string;
  enterpriseId: string;
  clientId: string;
  clientName: string;
  scopes: string[];
  agentSelectors: string[];
  datasetSelectors: string[];
  subjectSelectors: string[];
  memoryScope: string;
  approvers: string[];
  quorum: string;
  approvalTtlSeconds: number;
  resource: string;
  createdAt: string;
  lastUsedAt: string;
  revokedAt: string;
}

function asStringArray(v: unknown): string[] {
  return Array.isArray(v) ? v.map((x) => String(x)) : [];
}

function normalizeOAuthGrant(raw: unknown): OAuthGrantRecord {
  const j = (raw ?? {}) as Record<string, unknown>;
  return {
    grantId: String(j.grantId ?? j.grant_id ?? ""),
    userId: String(j.userId ?? j.user_id ?? ""),
    enterpriseId: String(j.enterpriseId ?? j.enterprise_id ?? ""),
    clientId: String(j.clientId ?? j.client_id ?? ""),
    clientName: String(j.clientName ?? j.client_name ?? ""),
    scopes: asStringArray(j.scopes),
    agentSelectors: asStringArray(j.agentSelectors ?? j.agent_selectors),
    datasetSelectors: asStringArray(j.datasetSelectors ?? j.dataset_selectors),
    subjectSelectors: asStringArray(j.subjectSelectors ?? j.subject_selectors),
    memoryScope: String(j.memoryScope ?? j.memory_scope ?? ""),
    approvers: asStringArray(j.approvers),
    quorum: String(j.quorum ?? ""),
    approvalTtlSeconds: Number(j.approvalTtlSeconds ?? j.approval_ttl_seconds ?? 0),
    resource: String(j.resource ?? ""),
    createdAt: String(j.createdAt ?? j.created_at ?? ""),
    lastUsedAt: String(j.lastUsedAt ?? j.last_used_at ?? ""),
    revokedAt: String(j.revokedAt ?? j.revoked_at ?? ""),
  };
}

export async function describeOAuthRequest(
  accessToken: string,
  requestId: string,
): Promise<OAuthRequestDetails> {
  const j = await rpc(
    accessToken,
    "oauth",
    "describeOAuthRequest",
    { requestId },
    "describe oauth request failed",
    "message",
  );
  return {
    requestId: String(j.requestId ?? j.request_id ?? ""),
    clientId: String(j.clientId ?? j.client_id ?? ""),
    clientName: String(j.clientName ?? j.client_name ?? ""),
    clientUri: String(j.clientUri ?? j.client_uri ?? ""),
    redirectUri: String(j.redirectUri ?? j.redirect_uri ?? ""),
    redirectHost: String(j.redirectHost ?? j.redirect_host ?? ""),
    isCimd: Boolean(j.isCimd ?? j.is_cimd),
    resource: String(j.resource ?? ""),
    scope: String(j.scope ?? ""),
    expiresAt: String(j.expiresAt ?? j.expires_at ?? ""),
  };
}

export async function approveOAuthRequest(
  accessToken: string,
  requestId: string,
  payload: {
    enterpriseId: string;
    scopes: string[];
    agentSelectors: string[];
    datasetSelectors: string[];
    subjectSelectors: string[];
    memoryScope: string;
    approvers: string[];
    quorum: string;
    approvalTtlSeconds: number;
  },
): Promise<{ redirectUrl: string; grant: OAuthGrantRecord }> {
  const j = await rpc(
    accessToken,
    "oauth",
    "approveOAuthRequest",
    {
      requestId,
      enterpriseId: payload.enterpriseId,
      scopes: payload.scopes,
      agentSelectors: payload.agentSelectors,
      datasetSelectors: payload.datasetSelectors,
      subjectSelectors: payload.subjectSelectors,
      memoryScope: payload.memoryScope,
      approvers: payload.approvers,
      quorum: payload.quorum,
      approvalTtlSeconds: String(payload.approvalTtlSeconds),
    },
    "approve oauth request failed",
    "message",
  );
  return {
    redirectUrl: String(j.redirectUrl ?? j.redirect_url ?? ""),
    grant: normalizeOAuthGrant(j.grant),
  };
}

export async function denyOAuthRequest(
  accessToken: string,
  requestId: string,
): Promise<{ redirectUrl: string }> {
  const j = await rpc(
    accessToken,
    "oauth",
    "denyOAuthRequest",
    { requestId },
    "deny oauth request failed",
    "message",
  );
  return { redirectUrl: String(j.redirectUrl ?? j.redirect_url ?? "") };
}

export async function listOAuthGrants(
  accessToken: string,
  includeEnterprise = false,
): Promise<OAuthGrantRecord[]> {
  const j = await rpc(
    accessToken,
    "oauth",
    "listOAuthGrants",
    { includeEnterprise },
    "list oauth grants failed",
    "message",
  );
  return Array.isArray(j.grants) ? j.grants.map(normalizeOAuthGrant) : [];
}

export async function revokeOAuthGrant(
  accessToken: string,
  grantId: string,
): Promise<{ revokedAt: string }> {
  const j = await rpc(
    accessToken,
    "oauth",
    "revokeOAuthGrant",
    { grantId },
    "revoke oauth grant failed",
    "message",
  );
  return { revokedAt: String(j.revokedAt ?? j.revoked_at ?? "") };
}

// ---------------------------------------------------------------------------
// Verified email domains & explicit domain team join (add-domain-team-join)
// ---------------------------------------------------------------------------

export interface EnterpriseDomain {
  domainId: string;
  enterpriseId: string;
  domain: string;
  status: string; // "pending" | "verified"
  txtHost: string;
  txtValue: string; // populated while pending; empty once verified
  verifiedAt: string;
  createdAt: string;
}

export interface JoinableEnterprise {
  enterpriseId: string;
  name: string;
  domain: string;
}

function normalizeEnterpriseDomain(raw: unknown): EnterpriseDomain {
  const o = (raw ?? {}) as Record<string, unknown>;
  return {
    domainId: pick(o, "domainId", "domain_id", ""),
    enterpriseId: pick(o, "enterpriseId", "enterprise_id", ""),
    domain: pick(o, "domain", "domain", ""),
    status: pick(o, "status", "status", "pending"),
    txtHost: pick(o, "txtHost", "txt_host", ""),
    txtValue: pick(o, "txtValue", "txt_value", ""),
    verifiedAt: pick(o, "verifiedAt", "verified_at", ""),
    createdAt: pick(o, "createdAt", "created_at", ""),
  };
}

export async function listEnterpriseDomains(accessToken: string): Promise<EnterpriseDomain[]> {
  const j = await rpc(accessToken, "auth", "listEnterpriseDomains", {}, "list domains failed", "message");
  const rows = pick<unknown[]>(j, "domains", "domains", []);
  return rows.map(normalizeEnterpriseDomain);
}

export async function addEnterpriseDomain(accessToken: string, domain: string): Promise<EnterpriseDomain> {
  const j = await rpc(accessToken, "auth", "addEnterpriseDomain", { domain }, "add domain failed", "message");
  return normalizeEnterpriseDomain(pick(j, "domain", "domain", {}));
}

export async function verifyEnterpriseDomain(accessToken: string, domainId: string): Promise<EnterpriseDomain> {
  const j = await rpc(accessToken, "auth", "verifyEnterpriseDomain", { domainId }, "verify domain failed", "message");
  return normalizeEnterpriseDomain(pick(j, "domain", "domain", {}));
}

export async function removeEnterpriseDomain(accessToken: string, domainId: string): Promise<void> {
  await rpc(accessToken, "auth", "removeEnterpriseDomain", { domainId }, "remove domain failed", "message");
}

export async function listJoinableEnterprises(accessToken: string): Promise<JoinableEnterprise[]> {
  const j = await rpc(accessToken, "auth", "listJoinableEnterprises", {}, "list joinable enterprises failed", "message");
  const rows = pick<unknown[]>(j, "enterprises", "enterprises", []);
  return rows.map((raw) => {
    const o = (raw ?? {}) as Record<string, unknown>;
    return {
      enterpriseId: pick(o, "enterpriseId", "enterprise_id", ""),
      name: pick(o, "name", "name", ""),
      domain: pick(o, "domain", "domain", ""),
    };
  });
}

export async function joinEnterpriseByDomain(
  accessToken: string,
  enterpriseId: string,
): Promise<{ enterpriseId: string; role: Role }> {
  const j = await rpc(
    accessToken,
    "auth",
    "joinEnterpriseByDomain",
    { enterpriseId },
    "join enterprise failed",
    "message",
  );
  return {
    enterpriseId: pick(j, "enterpriseId", "enterprise_id", ""),
    role: pick(j, "role", "role", "ROLE_MEMBER") as Role,
  };
}
