import type { Metadata } from "next";
import Link from "next/link";

export const metadata: Metadata = {
  title: "Page not found",
};

export default function NotFound() {
  return (
    <main className="auth shell">
      <div className="auth-card">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>
        <h1 className="auth-title">Page not found</h1>
        <p className="auth-sub">
          The page you asked for does not exist or may have moved.
        </p>
        <div className="create-actions" style={{ marginTop: 16 }}>
          <Link className="btn primary" href="/">
            Back to console
          </Link>
        </div>
      </div>
    </main>
  );
}
