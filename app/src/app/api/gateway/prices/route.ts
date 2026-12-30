import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { isPriceTerms } from "@/lib/gateway";

// GET /api/gateway/prices[?history=1]
export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    return NextResponse.json(await backend.listGatewayPrices(token, req.nextUrl.searchParams.get("history") === "1"));
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

// PUT /api/gateway/prices  { pattern, terms }
export async function PUT(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let body: { pattern?: unknown; terms?: unknown } | null;
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "invalid_json" }, { status: 400 });
  }
  const pattern = String(body?.pattern ?? "").trim();
  if (!pattern) {
    return NextResponse.json({ error: "pattern_required", message: "Enter a model name or pattern." }, { status: 400 });
  }
  const terms = body?.terms;
  if (!isPriceTerms(terms)) {
    return NextResponse.json({ error: "invalid_terms", message: "Enter every rate of the price." }, { status: 400 });
  }

  try {
    return NextResponse.json({ price: await backend.setGatewayPrice(token, pattern, terms) });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden", message: e.serverMessage }, { status: 403 });
      }
      // 400 is also how the price limit, and a plan without this, are refused.
      if (e.status === 400) {
        return NextResponse.json({ error: "rejected", message: e.serverMessage }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "set_failed" }, { status: 502 });
  }
}

// DELETE /api/gateway/prices?pattern=
export async function DELETE(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const pattern = req.nextUrl.searchParams.get("pattern")?.trim() ?? "";
  if (!pattern) {
    return NextResponse.json({ error: "pattern_required" }, { status: 400 });
  }
  try {
    return NextResponse.json({ deleted: await backend.deleteGatewayPrice(token, pattern) });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "delete_failed" }, { status: 502 });
  }
}
