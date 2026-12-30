import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

export async function GET() {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const budgets = await backend.listGatewayBudgets(token);
    return NextResponse.json({ budgets });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

export async function PUT(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let body: Record<string, unknown> = {};
  try {
    body = (await req.json()) as Record<string, unknown>;
  } catch {
    return NextResponse.json({ error: "invalid_json" }, { status: 400 });
  }

  const budgetId = String(body.budgetId ?? "").trim();
  const scopeKind = String(body.scopeKind ?? "").trim().toLowerCase();
  const period = String(body.period ?? "").trim().toLowerCase();
  if (!budgetId) {
    return NextResponse.json({ error: "budget_id_required" }, { status: 400 });
  }
  if (scopeKind !== "enterprise" && scopeKind !== "api_key") {
    return NextResponse.json({ error: "invalid_scope" }, { status: 400 });
  }
  if (period !== "daily" && period !== "monthly") {
    return NextResponse.json({ error: "invalid_period" }, { status: 400 });
  }

  try {
    const budget = await backend.upsertGatewayBudget(token, {
      budgetId,
      scopeKind,
      scopeId: String(body.scopeId ?? "").trim(),
      period,
      maxTokens: Number(body.maxTokens ?? 0) || 0,
      maxUsdMicros: Number(body.maxUsdMicros ?? 0) || 0,
      enabled: body.enabled !== false,
    });
    return NextResponse.json({ budget });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) return NextResponse.json({ error: "forbidden" }, { status: 403 });
      if (e.status === 409) {
        return NextResponse.json({ error: "conflict", message: e.serverMessage }, { status: 409 });
      }
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid", message: e.serverMessage }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "upsert_failed" }, { status: 502 });
  }
}

export async function DELETE(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const budgetId = req.nextUrl.searchParams.get("budgetId")?.trim() ?? "";
  if (!budgetId) {
    return NextResponse.json({ error: "budget_id_required" }, { status: 400 });
  }

  try {
    const deleted = await backend.deleteGatewayBudget(token, budgetId);
    return NextResponse.json({ deleted });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "delete_failed" }, { status: 502 });
  }
}
