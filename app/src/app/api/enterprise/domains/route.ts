import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { externalOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

function sameOrigin(req: NextRequest): boolean {
  const origin = req.headers.get("origin");
  if (!origin) return true;
  return origin === externalOrigin(req);
}

function failure(e: unknown, error: string) {
  if (e instanceof backend.BackendError) {
    return NextResponse.json(
      { error, reason: e.reason, message: e.serverMessage },
      { status: e.status || 502 },
    );
  }
  return NextResponse.json({ error, reason: "", message: "" }, { status: 502 });
}

export async function GET() {
  const token = await freshAccessToken(await getSession());
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const domains = await backend.listEnterpriseDomains(token);
    return NextResponse.json({ domains });
  } catch (e) {
    return failure(e, "list_domains_failed");
  }
}

export async function POST(req: NextRequest) {
  if (!sameOrigin(req)) {
    return NextResponse.json({ error: "cross_origin" }, { status: 403 });
  }
  const token = await freshAccessToken(await getSession());
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  let domain = "";
  try {
    const body = await req.json();
    domain = String(body?.domain ?? "").trim();
  } catch {
    // handled below
  }
  if (!domain) {
    return NextResponse.json({ error: "missing_domain", message: "Enter a domain name." }, { status: 400 });
  }
  try {
    const created = await backend.addEnterpriseDomain(token, domain);
    return NextResponse.json({ domain: created });
  } catch (e) {
    return failure(e, "add_domain_failed");
  }
}
