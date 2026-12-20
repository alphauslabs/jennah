"use client";

import { useState } from "react";

type Provider = "google" | "github" | "microsoft" | "oidc";

// ProviderButtons renders the OAuth and OIDC sign-in links. Each link is a plain
// navigation to /api/auth/login, which mints the state cookie and redirects on
// to the provider: a round trip through our server before the browser leaves
// the page, so we flag the clicked provider busy to swap its icon for a spinner
// and neutralize the links until the navigation lands. We don't
// preventDefault on the first click: the native navigation still carries it,
// and leaving the page tears this component down, clearing state.
export default function ProviderButtons({
  returnTo,
  googleEnabled = true,
  githubEnabled = true,
  microsoftEnabled = false,
  oidcEnabled = false,
  oidcLabel = "SSO (OIDC)",
}: {
  returnTo: string;
  googleEnabled?: boolean;
  githubEnabled?: boolean;
  microsoftEnabled?: boolean;
  oidcEnabled?: boolean;
  oidcLabel?: string;
}) {
  const [busy, setBusy] = useState<Provider | null>(null);

  const providerHref = (provider: Provider) => {
    const params = new URLSearchParams({ provider });
    if (returnTo) params.set("returnTo", returnTo);
    return `/api/auth/login?${params.toString()}`;
  };

  const link = (provider: Provider, label: string, icon: React.ReactNode) => (
    <a
      className={`btn provider${busy === provider ? " is-busy" : ""}`}
      href={providerHref(provider)}
      aria-disabled={busy !== null}
      onClick={(e) => {
        // Second click (or a click on the other provider) while a redirect is
        // already in flight: swallow it rather than restart the flow.
        if (busy !== null) {
          e.preventDefault();
          return;
        }
        setBusy(provider);
      }}
    >
      {busy === provider ? (
        <span className="spinner" role="status" aria-label={`Redirecting to ${label}`} />
      ) : (
        icon
      )}
      Continue with {label}
    </a>
  );

  if (!oidcEnabled && !googleEnabled && !githubEnabled && !microsoftEnabled) {
    return null;
  }

  return (
    <div className="stack">
      {oidcEnabled ? link("oidc", oidcLabel, <OIDCIcon />) : null}
      {googleEnabled ? link("google", "Google", <GoogleIcon />) : null}
      {githubEnabled ? link("github", "GitHub", <GitHubIcon />) : null}
      {microsoftEnabled ? link("microsoft", "Microsoft", <MicrosoftIcon />) : null}
    </div>
  );
}

function MicrosoftIcon() {
  return (
    <svg viewBox="0 0 21 21" aria-hidden="true">
      <rect x="1" y="1" width="9" height="9" fill="#F25022" />
      <rect x="11" y="1" width="9" height="9" fill="#7FBA00" />
      <rect x="1" y="11" width="9" height="9" fill="#00A4EF" />
      <rect x="11" y="11" width="9" height="9" fill="#FFB900" />
    </svg>
  );
}

function OIDCIcon() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
      <rect x="3" y="11" width="18" height="11" rx="2" ry="2" />
      <path d="M7 11V7a5 5 0 0 1 10 0v4" />
    </svg>
  );
}

function GoogleIcon() {
  return (
    <svg viewBox="0 0 48 48" aria-hidden="true">
      <path
        fill="#EA4335"
        d="M24 9.5c3.54 0 6.71 1.22 9.21 3.6l6.85-6.85C35.9 2.38 30.47 0 24 0 14.62 0 6.51 5.38 2.56 13.22l7.98 6.19C12.43 13.72 17.74 9.5 24 9.5z"
      />
      <path
        fill="#4285F4"
        d="M46.98 24.55c0-1.57-.15-3.09-.38-4.55H24v9.02h12.94c-.58 2.96-2.26 5.48-4.78 7.18l7.73 6c4.51-4.18 7.09-10.36 7.09-17.65z"
      />
      <path
        fill="#FBBC05"
        d="M10.53 28.59c-.48-1.45-.76-2.99-.76-4.59s.27-3.14.76-4.59l-7.98-6.19C.92 16.46 0 20.12 0 24c0 3.88.92 7.54 2.56 10.78l7.97-6.19z"
      />
      <path
        fill="#34A853"
        d="M24 48c6.48 0 11.93-2.13 15.89-5.81l-7.73-6c-2.15 1.45-4.92 2.3-8.16 2.3-6.26 0-11.57-4.22-13.47-9.91l-7.98 6.19C6.51 42.62 14.62 48 24 48z"
      />
    </svg>
  );
}

function GitHubIcon() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" fill="currentColor">
      <path d="M12 .5C5.37.5 0 5.87 0 12.5c0 5.3 3.44 9.8 8.21 11.39.6.11.82-.26.82-.58 0-.29-.01-1.05-.02-2.06-3.34.73-4.04-1.61-4.04-1.61-.55-1.39-1.34-1.76-1.34-1.76-1.09-.75.08-.73.08-.73 1.21.09 1.85 1.24 1.85 1.24 1.07 1.84 2.81 1.31 3.5 1 .11-.78.42-1.31.76-1.61-2.67-.3-5.47-1.34-5.47-5.95 0-1.31.47-2.39 1.24-3.23-.12-.3-.54-1.53.12-3.18 0 0 1.01-.32 3.3 1.23a11.5 11.5 0 0 1 3-.4c1.02 0 2.05.14 3 .4 2.29-1.55 3.3-1.23 3.3-1.23.66 1.65.24 2.88.12 3.18.77.84 1.24 1.92 1.24 3.23 0 4.62-2.81 5.64-5.49 5.94.43.37.81 1.1.81 2.22 0 1.6-.01 2.9-.01 3.29 0 .32.22.7.83.58A12.01 12.01 0 0 0 24 12.5C24 5.87 18.63.5 12 .5z" />
    </svg>
  );
}
