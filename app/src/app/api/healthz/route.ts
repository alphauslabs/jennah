import { NextResponse } from "next/server";

export const dynamic = "force-dynamic";

// GET /api/healthz
// Lightweight liveness/readiness probe for Cloud Run, Kubernetes, and Docker
// Compose. Performs no session decryption or backend RPCs.
export function GET() {
  return NextResponse.json(
    { ok: true },
    { headers: { "Cache-Control": "no-store" } },
  );
}
