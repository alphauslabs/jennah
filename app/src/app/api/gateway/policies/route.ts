import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { normalizeQuorum, parseCommaPatterns } from "@/lib/gateway";

export async function GET() {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const res = await backend.listGatewayPolicies(token);
    return NextResponse.json(res);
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

  const policyId = String(body.policyId ?? "").trim();
  const effect = String(body.effect ?? "").trim().toLowerCase();
  if (!policyId) {
    return NextResponse.json({ error: "policy_id_required" }, { status: 400 });
  }
  if (effect !== "allow" && effect !== "deny") {
    return NextResponse.json({ error: "invalid_effect" }, { status: 400 });
  }

  const toList = (v: unknown): string[] =>
    Array.isArray(v)
      ? v.map((x) => String(x).trim()).filter(Boolean)
      : typeof v === "string"
        ? parseCommaPatterns(v)
        : [];

  const rawPriority = body.priority === undefined || body.priority === null || body.priority === ""
    ? 100
    : Number(body.priority);
  const rawTtl = Number(body.approvalTtlSeconds ?? 0);

  try {
    const policy = await backend.upsertGatewayPolicy(token, {
      policyId,
      priority: Number.isFinite(rawPriority) ? Math.trunc(rawPriority) : 100,
      enabled: body.enabled !== false,
      effect,
      description: String(body.description ?? "").trim(),
      roles: toList(body.roles),
      keyIds: toList(body.keyIds),
      models: toList(body.models),
      mcpTools: toList(body.mcpTools),
      paths: toList(body.paths),
      requireApproval: body.requireApproval === true,
      approvers: toList(body.approvers),
      approvalQuorum: normalizeQuorum(body.approvalQuorum),
      approvalTtlSeconds: Number.isFinite(rawTtl) && rawTtl >= 0 ? Math.trunc(rawTtl) : 0,
      captureDataset: String(body.captureDataset ?? "").trim(),
      captureBodies: body.captureBodies === true,
    });
    return NextResponse.json({ policy });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        // A plan that does not allow approvers outside the enterprise says so here.
        return NextResponse.json({ error: "forbidden", message: e.serverMessage }, { status: 403 });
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

  const policyId = req.nextUrl.searchParams.get("policyId")?.trim() ?? "";
  if (!policyId) {
    return NextResponse.json({ error: "policy_id_required" }, { status: 400 });
  }

  try {
    const deleted = await backend.deleteGatewayPolicy(token, policyId);
    return NextResponse.json({ deleted });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "delete_failed" }, { status: 502 });
  }
}
