"use client";

// Root-level error boundary rendered only if the root layout itself fails.
// Keeps minimal inline styles because globals.css may not be loaded.
export default function GlobalError({
  error,
  reset,
}: {
  error: Error & { digest?: string };
  reset: () => void;
}) {
  return (
    <html lang="en">
      <body
        style={{
          margin: 0,
          background: "#f6f7f9",
          color: "#1a1d21",
          fontFamily: "system-ui, -apple-system, Segoe UI, Roboto, sans-serif",
          lineHeight: 1.5,
        }}
      >
        <main style={{ maxWidth: 460, margin: "72px auto", padding: "0 20px" }}>
          <div
            style={{
              background: "#fff",
              border: "1px solid #e2e5ea",
              borderRadius: 12,
              padding: 24,
            }}
          >
            <h1 style={{ fontSize: 20, margin: "0 0 8px" }}>Something went wrong</h1>
            <p style={{ color: "#6b7280", margin: "0 0 16px", fontSize: 14 }}>
              The console hit an unexpected error. Try reloading the page.
            </p>
            {error.digest && (
              <p style={{ color: "#6b7280", fontSize: 12, margin: "0 0 16px" }}>
                Reference: <code>{error.digest}</code>
              </p>
            )}
            <button
              type="button"
              onClick={reset}
              style={{
                padding: "9px 16px",
                borderRadius: 8,
                border: "1px solid #cba43d",
                background: "#cba43d",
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
