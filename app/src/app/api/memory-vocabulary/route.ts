import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { namedScopeRefusal } from "@/lib/memoryscopes";
import type { MemoryVocabulary } from "@/lib/vocabulary";

// GET    /api/memory-vocabulary[?scopeId=...]  → { declaration?, resolved? }
// PUT    /api/memory-vocabulary[?scopeId=...]  → declare, REPLACING what is there
// DELETE /api/memory-vocabulary[?scopeId=...]  → remove the declaration
//
// BFF-only: the browser calls these, and the access token stays server-side.
//
// ONE route carrying three verbs and an optional scopeId, mirroring the platform's
// own. The level is the presence or absence of the scope id, so there is exactly
// one place that decides it and no second encoding of the same fact.
//
// The reads are gated on agent.vocabulary:read and the writes on
// agent.vocabulary:manage, which is management-class. A scope-level call
// additionally requires selector reach over that scope; the platform answers a
// caller without reach the same way it answers a scope that does not exist, and
// this route must preserve that (see relayBackendError).

// scopeOf reads the level from the query string. An absent or blank scopeId means
// the ENTERPRISE level, which is the platform's own encoding.
function scopeOf(req: NextRequest): string | undefined {
  const raw = req.nextUrl.searchParams.get("scopeId");
  const id = (raw ?? "").trim();
  return id === "" ? undefined : id;
}

// relayBackendError maps the platform's refusal onto the answer this route gives
// the browser.
//
// WHEN A SCOPE IS NAMED, 403 AND 404 COLLAPSE, via the same helper every other
// scope-addressing route uses. The rule there is "every verb addressing a named
// scope must use this, not just the read", because an oracle closed on GET and
// left open on DELETE is not closed, and because for a SUBJECT scope the
// identifier is a person.
//
// The platform is believed to collapse these itself on this surface: a reach
// refusal is issued as ReachRefusal, which is NOT FOUND, and 403 comes from the
// permission check that runs before the scope is resolved. Collapsing again here
// is therefore probably redundant. It is done anyway, because the cost of being
// wrong is an existence oracle over people's identifiers, and the cost of being
// redundant is that a caller who lacks the permission reads "not found" instead.
// This route gates on the capability before offering anything, so that caller is
// not one its own flow produces.
//
// AT THE ENTERPRISE LEVEL nothing is named, so a 403 discloses nothing about any
// scope and is relayed as itself.
function relayBackendError(e: unknown, fallback: string, scopeId?: string): NextResponse {
  if (e instanceof backend.BackendError) {
    if (scopeId !== undefined) {
      const collapsed = namedScopeRefusal(e.status);
      if (collapsed) {
        return NextResponse.json({ error: collapsed.error }, { status: collapsed.status });
      }
    } else if (e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    if (e.status === 400) {
      // The platform's own validation message: the bounds, the name charset and
      // the signature rules are defined there and nowhere else, so its wording is
      // what the caller needs to fix the declaration.
      return NextResponse.json({ error: "invalid", message: e.serverMessage || e.message }, { status: 400 });
    }
  }
  return NextResponse.json({ error: fallback }, { status: 502 });
}

export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const scopeId = scopeOf(req);
    const view = await backend.getMemoryVocabulary(token, scopeId);
    // Serialized as-is: `declaration` and `resolved` are each present or absent,
    // and that presence is the answer. Filling either in here would collapse
    // states that mean opposite things.
    return NextResponse.json(view);
  } catch (e) {
    return relayBackendError(e, "read_failed", scopeOf(req));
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

  let vocabulary: MemoryVocabulary;
  try {
    const body = await req.json();
    const v = body?.vocabulary;
    if (v === undefined || v === null) {
      // REQUIRED even when empty. An empty vocabulary turns classification off;
      // an absent one is a client that forgot the field, and the platform refuses
      // it rather than guessing between the two. Refused here as well, so a
      // malformed request never reaches the surface it could destroy.
      return NextResponse.json({ error: "vocabulary_required" }, { status: 400 });
    }
    vocabulary = {
      entityClasses: Array.isArray(v.entityClasses) ? v.entityClasses : [],
      relationTypes: Array.isArray(v.relationTypes) ? v.relationTypes : [],
    };
  } catch {
    return NextResponse.json({ error: "bad_request" }, { status: 400 });
  }

  try {
    const declared = await backend.declareMemoryVocabulary(token, vocabulary, scopeOf(req));
    return NextResponse.json({ vocabulary: declared });
  } catch (e) {
    return relayBackendError(e, "declare_failed", scopeOf(req));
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
  try {
    await backend.removeMemoryVocabulary(token, scopeOf(req));
    return NextResponse.json({ removed: true });
  } catch (e) {
    return relayBackendError(e, "remove_failed", scopeOf(req));
  }
}
