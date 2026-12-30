"use client";

import Link from "next/link";

export default function AppError({
  error,
  reset,
}: {
  error: Error & { digest?: string };
  reset: () => void;
}) {
  return (
    <main className="auth shell">
      <div className="auth-card">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>
        <h1 className="auth-title">Something went wrong</h1>
        <p className="auth-sub">
          An unexpected error interrupted this page. Try again, or return to the console home.
        </p>
        {error.digest && (
          <p className="muted" style={{ fontSize: 12 }}>
            Reference: <code>{error.digest}</code>
          </p>
        )}
        <div className="create-actions" style={{ marginTop: 16 }}>
          <button className="btn primary" type="button" onClick={reset}>
            Try again
          </button>
          <Link className="btn" href="/">
            Back to console
          </Link>
        </div>
      </div>
    </main>
  );
}
