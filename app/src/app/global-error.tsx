"use client";

import { useEffect, useState } from "react";
import { readThemeCookie, type ThemePreference } from "@/lib/theme";

const GLOBAL_ERROR_DARK_TOKENS =
  "--ge-bg: #0e1116; --ge-card: #161b22; --ge-border: #2b3340; --ge-fg: #e6edf3; --ge-muted: #8b949e; --ge-accent: #d4ae47; color-scheme: dark;";

// Root-level error boundary rendered only if the root layout itself fails.
// Keeps minimal inline styles because globals.css may not be loaded.
export default function GlobalError({
  error,
  reset,
}: {
  error: Error & { digest?: string };
  reset: () => void;
}) {
  const [theme, setTheme] = useState<ThemePreference>("system");

  useEffect(() => {
    setTheme(readThemeCookie(document.cookie));
  }, []);

  return (
    <html lang="en" data-theme={theme}>
      <head>
        <style>{`
          :root { --ge-bg: #f6f7f9; --ge-card: #ffffff; --ge-border: #e2e5ea; --ge-fg: #1a1d21; --ge-muted: #6b7280; --ge-accent: #cba43d; color-scheme: light; }
          :root[data-theme="dark"] { ${GLOBAL_ERROR_DARK_TOKENS} }
          @media (prefers-color-scheme: dark) {
            :root:not([data-theme="light"]) { ${GLOBAL_ERROR_DARK_TOKENS} }
          }
        `}</style>
      </head>
      <body
        style={{
          margin: 0,
          background: "var(--ge-bg)",
          color: "var(--ge-fg)",
          fontFamily: "system-ui, -apple-system, Segoe UI, Roboto, sans-serif",
          lineHeight: 1.5,
        }}
      >
        <main style={{ maxWidth: 460, margin: "72px auto", padding: "0 20px" }}>
          <div
            style={{
              background: "var(--ge-card)",
              border: "1px solid var(--ge-border)",
              borderRadius: 12,
              padding: 24,
            }}
          >
            <h1 style={{ fontSize: 20, margin: "0 0 8px" }}>Something went wrong</h1>
            <p style={{ color: "var(--ge-muted)", margin: "0 0 16px", fontSize: 14 }}>
              The console hit an unexpected error. Try reloading the page.
            </p>
            {error.digest && (
              <p style={{ color: "var(--ge-muted)", fontSize: 12, margin: "0 0 16px" }}>
                Reference: <code>{error.digest}</code>
              </p>
            )}
            <button
              type="button"
              onClick={reset}
              style={{
                padding: "9px 16px",
                borderRadius: 8,
                border: "1px solid var(--ge-accent)",
                background: "var(--ge-accent)",
                color: "#14161f",
                font: "inherit",
                fontSize: 14,
                cursor: "pointer",
              }}
            >
              Try again
            </button>
          </div>
        </main>
      </body>
    </html>
  );
}
