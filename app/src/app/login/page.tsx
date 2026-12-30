import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { getConfig } from "@/lib/config";
import { getSession, isAuthenticated } from "@/lib/session";
import { safeLocalPath } from "@/lib/http";
import ProviderButtons from "@/components/ProviderButtons";
import { consoleExtensions } from "@/extensions";

export const metadata: Metadata = { title: "Sign in" };

const ERRORS: Record<string, string> = {
  unknown_provider: "Unknown sign-in provider.",
  provider_disabled: "That sign-in provider is not configured on this deployment.",
  missing_code: "Sign-in did not complete. Please try again.",
  invalid_state: "Your sign-in session expired. Please try again.",
  exchange_failed: "Could not complete sign-in. Please try again.",
};

export default async function LoginPage({
  searchParams,
}: {
  searchParams: Promise<{ error?: string; returnTo?: string }>;
}) {
  const { error, returnTo: rawReturnTo } = await searchParams;
  // Validated post-sign-in destination, forwarded through the OAuth flow.
  const returnTo = safeLocalPath(rawReturnTo, "");

  const session = await getSession();
  if (isAuthenticated(session)) redirect(returnTo || "/");

  const cfg = getConfig();
  const message = error ? (ERRORS[error] ?? "Sign-in failed. Please try again.") : null;

  return (
    <main className="auth shell">
      <div className="auth-card">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>

        {/* No .auth-sub under this title, so it carries the sub's bottom
            spacing itself; otherwise the buttons crowd the heading. */}
        <h1 className="auth-title" style={{ marginBottom: 28 }}>
          Sign in
        </h1>

        {message && <div className="auth-error" role="alert">{message}</div>}

        <ProviderButtons
          returnTo={returnTo}
          googleEnabled={cfg.googleEnabled}
          githubEnabled={cfg.githubEnabled}
          microsoftEnabled={cfg.microsoftEnabled}
          oidcEnabled={cfg.oidcEnabled}
          oidcLabel={cfg.oidcLabel}
        />

        {!cfg.googleEnabled &&
          !cfg.githubEnabled &&
          !cfg.microsoftEnabled &&
          !cfg.oidcEnabled &&
          consoleExtensions.loginProviders.length === 0 && (
            <p className="auth-sub">
              No interactive sign-in providers are configured on this deployment.
            </p>
          )}

        {consoleExtensions.loginProviders.map(({ id, dividerLabel, Component }) => (
          <div key={id}>
            {dividerLabel ? (
              <div className="auth-divider" role="separator">
                <span>{dividerLabel}</span>
              </div>
            ) : null}
            <Component returnTo={returnTo} />
          </div>
        ))}
      </div>
    </main>
  );
}
