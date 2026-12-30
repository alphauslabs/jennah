import type { Metadata } from "next";
import DecideApproval from "@/components/DecideApproval";

export const metadata: Metadata = { title: "Review approval" };
export const dynamic = "force-dynamic";

// /approvals/decide is the page an emailed approval link opens.
//
// PUBLIC. No session required, and no session is even consulted. The approver may
// have no jennah account at all; an external approver at another company is an
// ordinary case, not an edge one.
//
// THE SERVER RENDERS NOTHING ABOUT THE APPROVAL, and cannot: the capability token
// lives in the URL FRAGMENT, which browsers never send to a server. This page is a
// shell, and the client component reads the fragment and fetches through the BFF.
// That is the whole delivery design working as intended: a mail scanner, a
// link-rewriting proxy, or a prefetcher that fetches this URL receives exactly this
// shell and changes nothing.
export default function DecideApprovalPage() {
  return (
    <main className="auth shell ap-decide-shell">
      <div className="auth-card ap-decide-card">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>
        <DecideApproval />
      </div>
    </main>
  );
}
