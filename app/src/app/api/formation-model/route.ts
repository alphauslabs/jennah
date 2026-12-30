import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// The enterprise's own formation model (add-byo-formation-model).
//
//   POST   /api/formation-model  { action: "prepare", provider }   issue setup values
//   POST   /api/formation-model  { action: "check" }               check the set model, save nothing
//   PUT    /api/formation-model  { provider, roleArn, region, ... } probe, then save
//
// A Claude API key (provider "anthropic", field apiKey) PASSES THROUGH: it is read
// from the request body, handed to the platform, and kept nowhere. This route logs
// nothing, and no response it sends carries the key; the platform returns only
// the key's last four characters.
//   DELETE /api/formation-model                                     remove
//
// Authorization is the backend's: the caller's live root or admin role, with no
// permission that confers it. Every failure forwards the backend's status, its
// ErrorInfo reason and its message, because a failed probe's message names the
// step that failed (access, model, answer) and the provider's own words about the
// enterprise's own account, which is the whole point of showing it.

async function token() {
  return freshAccessToken(await getSession());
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

function provider(v: unknown): backend.FormationProvider | null {
  return v === "bedrock" || v === "vertex" || v === "anthropic" || v === "openai_compatible" ? v : null;
}

export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const tok = await token();
  if (!tok) return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  const body = await req.json().catch(() => ({}));
  if (body?.action === "check") {
    try {
      return NextResponse.json(await backend.checkFormationModel(tok));
    } catch (e) {
      return failure(e, "check_failed");
    }
  }
  const p = provider(body?.provider);
  if (body?.action !== "prepare" || !p) {
    return NextResponse.json({ error: "invalid_request" }, { status: 400 });
  }
  try {
    return NextResponse.json(await backend.prepareFormationModel(tok, p));
  } catch (e) {
    return failure(e, "prepare_failed");
  }
}

export async function PUT(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const tok = await token();
  if (!tok) return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  const body = await req.json().catch(() => ({}));
  const p = provider(body?.provider);
  const str = (k: string) => String(body?.[k] ?? "").trim();
  const maxOutputTokens = Number(body?.maxOutputTokens ?? 0);
  if (
    !p ||
    !str("model") ||
    !Number.isInteger(maxOutputTokens) ||
    maxOutputTokens < 0 ||
    (p === "openai_compatible" && !str("baseUrl"))
  ) {
    return NextResponse.json({ error: "invalid_request" }, { status: 400 });
  }
  try {
    const model = await backend.setFormationModel(tok, {
      provider: p,
      roleArn: str("roleArn"),
      region: str("region"),
      project: str("project"),
      location: str("location"),
      baseUrl: str("baseUrl"),
      inferenceGeo: str("inferenceGeo"),
      apiKey: str("apiKey"),
      model: str("model"),
      thinkingLevel: str("thinkingLevel"),
      maxOutputTokens,
    });
    return NextResponse.json({ model });
  } catch (e) {
    return failure(e, "set_failed");
  }
}

export async function DELETE(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const tok = await token();
  if (!tok) return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  try {
    return NextResponse.json({ removed: await backend.removeFormationModel(tok) });
  } catch (e) {
    return failure(e, "remove_failed");
  }
}
