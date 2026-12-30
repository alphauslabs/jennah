"use client";

import { useRef, useState } from "react";
import ConfirmDialog from "@/components/ConfirmDialog";
import {
  diffVocabulary,
  signatureLabel,
  vocabularyStatusOf,
  type EntityClass,
  type MemoryVocabulary as Vocabulary,
  type MemoryVocabularyView,
  type RelationType,
  type VocabularyChange,
} from "@/lib/vocabulary";

// MemoryVocabulary is the console's surface over the entity classes and relation
// types that memory formation classifies against, at one level.
//
// TWO THINGS HERE ARE LOAD-BEARING AND EASY TO UNDO.
//
// 1. Four situations render as "no entity classes" and mean different things:
//    inheriting, inheriting nothing, classification deliberately off, and withheld
//    from the caller. The status block carries that distinction and an empty table
//    cannot, which is why the status is never conditional on there being rows.
//
// 2. A declaration REPLACES. The editor is therefore seeded with the CURRENT
//    declaration in full, and there is deliberately no "add a class" control that
//    posts anything less than the whole document: such a control would replace the
//    vocabulary with one class, and the platform would accept it. The diff before
//    the confirm is the second guard, because a pre-populated form makes an
//    omission deliberate without making it noticed.
export default function MemoryVocabulary({
  initial,
  enterprise,
  scopeId,
  canRead,
  canManage,
}: {
  initial?: MemoryVocabularyView;
  // The enterprise-level view, passed only at a scope and only so "inherits" can
  // NAME what is inherited. A scope's own response carries the inherited classes
  // but does not say where they came from.
  enterprise?: MemoryVocabularyView;
  scopeId?: string;
  canRead: boolean;
  canManage: boolean;
}) {
  const [view, setView] = useState<MemoryVocabularyView | undefined>(initial);
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState<Vocabulary | null>(null);
  const [pending, setPending] = useState<VocabularyChange[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [confirmAction, setConfirmAction] = useState<{
    title: string;
    message: string;
    confirmLabel: string;
    run: () => void;
  } | null>(null);

  const status = vocabularyStatusOf(view, canRead, { scopeId, enterprise });
  const resolved = view?.resolved;
  const declaration = view?.declaration;
  const qs = scopeId ? `?scopeId=${encodeURIComponent(scopeId)}` : "";

  async function reread(): Promise<MemoryVocabularyView | null> {
    const res = await fetch(`/api/memory-vocabulary${qs}`, { cache: "no-store" });
    if (!res.ok) {
      setError(res.status === 404 ? "That scope was not found." : "Could not read the vocabulary.");
      return null;
    }
    return (await res.json()) as MemoryVocabularyView;
  }

  function startEditing() {
    setError(null);
    // Seeded from the DECLARATION, not from what resolves. Seeding from the
    // resolution would turn "this scope inherits" into "this scope declares a copy
    // of the enterprise default" the moment anyone opened the editor.
    setDraft({
      entityClasses: declaration?.entityClasses.map((c) => ({ ...c })) ?? [],
      relationTypes:
        declaration?.relationTypes.map((r) => ({ ...r, signatures: [...r.signatures] })) ?? [],
    });
    setEditing(true);
  }

  // review re-reads before diffing, because a console page can sit open. The
  // platform offers no version or precondition here, so the freshest read is the
  // best available baseline and nothing claims more than that.
  async function review() {
    if (!draft) return;
    setBusy(true);
    setError(null);
    try {
      const latest = await reread();
      if (!latest) return;
      setView(latest);
      setPending(diffVocabulary(latest.declaration, draft));
    } finally {
      setBusy(false);
    }
  }

  async function apply(body: unknown, after: (v: MemoryVocabularyView) => void) {
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(`/api/memory-vocabulary${qs}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      if (!res.ok) {
        const j = (await res.json().catch(() => ({}))) as { message?: string };
        // The platform's own message. The bounds, the name charset and the
        // signature rules are defined there and nowhere else, so its wording is
        // what tells a caller how to fix the declaration.
        setError(j.message || "The platform refused that declaration.");
        return;
      }
      const latest = await reread();
      if (latest) after(latest);
    } finally {
      setBusy(false);
    }
  }

  async function remove() {
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(`/api/memory-vocabulary${qs}`, { method: "DELETE" });
      if (!res.ok) {
        setError("Could not remove the declaration.");
        return;
      }
      const latest = await reread();
      if (latest) setView(latest);
    } finally {
      setBusy(false);
    }
  }

  function promptRemove() {
    setConfirmAction({
      title: "Remove declaration?",
      message: removalPrompt(scopeId, enterprise),
      confirmLabel: "Remove declaration",
      run: () => void remove(),
    });
  }

  const level = scopeId ? `scope ${scopeId}` : "this enterprise";

  return (
    <section className="card">
      <h2>Memory vocabulary (ontology)</h2>
      <p className="muted">
        The ontology memory formation classifies against: the entity classes it may assign and the
        relation types it may draw between them.
      </p>

      <div className="vocab-status">
        <p>
          <strong>{status.headline}</strong>
        </p>
        {status.detail && <p className="muted">{status.detail}</p>}
      </div>

      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}

      {status.state !== "withheld" && !editing && (
        <>
          <VocabularyTables resolved={resolved} />

          {canManage ? (
            <div className="vocab-actions">
              <button className="btn primary" type="button" onClick={startEditing} disabled={busy}>
                {declaration ? "Edit the vocabulary" : "Declare a vocabulary"}
              </button>

              {/* Turning classification OFF and REMOVING the declaration are
                  adjacent controls with opposite outcomes, so each says its
                  outcome rather than its operation. */}
              {status.state !== "off" && (
                <button
                  className="btn danger small"
                  type="button"
                  disabled={busy}
                  onClick={() =>
                    setConfirmAction({
                      title: "Turn classification off?",
                      message:
                        `Turn classification OFF for ${level}?\n\n` +
                        `Entities formed there will be stored untyped. This is NOT the same as ` +
                        `removing the declaration, which would restore inheritance.`,
                      confirmLabel: "Turn classification off",
                      run: () =>
                        void apply({ vocabulary: { entityClasses: [], relationTypes: [] } }, setView),
                    })
                  }
                >
                  Turn classification off
                </button>
              )}

              {/* Offered only where a declaration exists. The platform's removal is
                  idempotent and answers identically either way, so a control shown
                  unconditionally would report a removal that did not happen. */}
              {declaration && (
                <button
                  className="btn danger small"
                  type="button"
                  disabled={busy}
                  onClick={promptRemove}
                >
                  Remove this declaration
                </button>
              )}
            </div>
          ) : (
            <p className="muted">
              Changing the vocabulary requires <code>agent.vocabulary:manage</code>.
            </p>
          )}
        </>
      )}

      {confirmAction && (
        <ConfirmDialog
          title={confirmAction.title}
          message={confirmAction.message}
          confirmLabel={confirmAction.confirmLabel}
          busy={busy}
          onCancel={() => setConfirmAction(null)}
          onConfirm={() => {
            const action = confirmAction;
            setConfirmAction(null);
            action.run();
          }}
        />
      )}

      {editing && draft && (
        <VocabularyEditor
          draft={draft}
          setDraft={setDraft}
          pending={pending}
          busy={busy}
          onReview={review}
          onCancel={() => {
            setEditing(false);
            setDraft(null);
            setPending(null);
          }}
          onConfirm={() =>
            void apply({ vocabulary: draft }, (latest) => {
              setView(latest);
              setEditing(false);
              setDraft(null);
              setPending(null);
            })
          }
        />
      )}
    </section>
  );
}

// removalPrompt names what the level will resolve AFTERWARDS, which is the only
// thing distinguishing this from turning classification off.
function removalPrompt(scopeId: string | undefined, enterprise?: MemoryVocabularyView): string {
  if (!scopeId) {
    return (
      "Remove this enterprise's vocabulary?\n\n" +
      "Every scope that inherits the default will then classify nothing. A scope with its " +
      "own declaration is unaffected."
    );
  }
  const inherited = enterprise?.declaration ?? enterprise?.resolved;
  const names = inherited?.entityClasses.map((c) => c.name) ?? [];
  const after =
    names.length > 0
      ? `it will inherit the enterprise default (${names.join(", ")})`
      : "it will resolve NOTHING, because the enterprise declares no vocabulary either";
  return (
    `Remove this scope's declaration?\n\nAfterwards ${after}.\n\n` +
    "This is NOT the same as turning classification off."
  );
}

function VocabularyTables({ resolved }: { resolved?: Vocabulary }) {
  const classes = resolved?.entityClasses ?? [];
  const relations = resolved?.relationTypes ?? [];
  return (
    <>
      <h3>Entity classes</h3>
      {classes.length === 0 ? (
        <p className="muted">None resolve here, so formed entities are stored untyped.</p>
      ) : (
        <div className="table">
          <div className="table-head vocab-class-cols">
            <span>Class</span>
            <span>Description</span>
          </div>
          {classes.map((c) => (
            <div key={c.name} className="table-row vocab-class-cols">
              <span>
                <code>{c.name}</code>
              </span>
              {/* A description is an INPUT to classification, not documentation, so
                  its absence is reported rather than left as a blank cell. */}
              <span className={c.description ? undefined : "muted"}>
                {c.description || "no description: classified on the name alone"}
              </span>
            </div>
          ))}
        </div>
      )}

      <h3>Relation types</h3>
      {relations.length === 0 ? (
        <p className="muted">
          None declared. Extracted relationships are recorded as the model phrases them.
        </p>
      ) : (
        <div className="table">
          <div className="table-head vocab-relation-cols">
            <span>Relation</span>
            <span>Description</span>
            <span>Expected between</span>
          </div>
          {relations.map((r) => (
            <div key={r.name} className="table-row vocab-relation-cols">
              <span>
                <code>{r.name}</code>
              </span>
              <span className={r.description ? undefined : "muted"}>{r.description || "-"}</span>
              <span className="muted">{signatureLabel(r.signatures) || "any pair"}</span>
            </div>
          ))}
        </div>
      )}
    </>
  );
}

function VocabularyEditor({
  draft,
  setDraft,
  pending,
  busy,
  onReview,
  onCancel,
  onConfirm,
}: {
  draft: Vocabulary;
  setDraft: (v: Vocabulary) => void;
  pending: VocabularyChange[] | null;
  busy: boolean;
  onReview: () => void;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  // Parallel stable keys for draft rows so removing a row does not shift
  // input focus or DOM state onto the next row, while keeping `draft` a plain
  // Vocabulary with no synthetic fields on the wire.
  const nextKey = useRef(draft.entityClasses.length + draft.relationTypes.length + 1);
  const [classKeys, setClassKeys] = useState<number[]>(() =>
    draft.entityClasses.map((_, idx) => idx + 1),
  );
  const [relationKeys, setRelationKeys] = useState<number[]>(() =>
    draft.relationTypes.map((_, idx) => draft.entityClasses.length + idx + 1),
  );

  function setClass(i: number, patch: Partial<EntityClass>) {
    const next = draft.entityClasses.map((c, j) => (i === j ? { ...c, ...patch } : c));
    setDraft({ ...draft, entityClasses: next });
  }
  function setRelation(i: number, patch: Partial<RelationType>) {
    const next = draft.relationTypes.map((r, j) => (i === j ? { ...r, ...patch } : r));
    setDraft({ ...draft, relationTypes: next });
  }

  return (
    <div className="vocab-editor">
      <p className="muted">
        Submitting this form <strong>replaces</strong> the entire vocabulary declaration at this
        level.
      </p>

      <h3>Entity classes</h3>
      {draft.entityClasses.map((c, i) => (
        <div key={classKeys[i] ?? i} className="vocab-row">
          <input
            className="input"
            aria-label="class name"
            value={c.name}
            placeholder="Person"
            onChange={(e) => setClass(i, { name: e.target.value })}
          />
          <input
            className="input"
            aria-label="class description"
            value={c.description}
            placeholder="what this class means"
            onChange={(e) => setClass(i, { description: e.target.value })}
          />
          <button
            className="btn danger small"
            type="button"
            onClick={() => {
              setClassKeys((ks) => ks.filter((_, j) => j !== i));
              setDraft({ ...draft, entityClasses: draft.entityClasses.filter((_, j) => j !== i) });
            }}
          >
            Remove
          </button>
        </div>
      ))}
      <button
        className="btn small"
        type="button"
        onClick={() => {
          setClassKeys((ks) => [...ks, nextKey.current++]);
          setDraft({
            ...draft,
            entityClasses: [...draft.entityClasses, { name: "", description: "" }],
          });
        }}
      >
        Add a class
      </button>

      <h3>Relation types</h3>
      {draft.relationTypes.map((r, i) => (
        <div key={relationKeys[i] ?? i} className="vocab-row">
          <input
            className="input"
            aria-label="relation name"
            value={r.name}
            placeholder="WORKS_AT"
            onChange={(e) => setRelation(i, { name: e.target.value })}
          />
          <input
            className="input"
            aria-label="relation description"
            value={r.description}
            placeholder="what this relation means"
            onChange={(e) => setRelation(i, { description: e.target.value })}
          />
          <button
            className="btn danger small"
            type="button"
            onClick={() => {
              setRelationKeys((ks) => ks.filter((_, j) => j !== i));
              setDraft({ ...draft, relationTypes: draft.relationTypes.filter((_, j) => j !== i) });
            }}
          >
            Remove
          </button>
        </div>
      ))}
      <button
        className="btn small"
        type="button"
        onClick={() => {
          setRelationKeys((ks) => [...ks, nextKey.current++]);
          setDraft({
            ...draft,
            relationTypes: [...draft.relationTypes, { name: "", description: "", signatures: [] }],
          });
        }}
      >
        Add a relation type
      </button>

      <div className="vocab-actions">
        {pending === null ? (
          <button className="btn primary" type="button" onClick={onReview} disabled={busy}>
            Review changes
          </button>
        ) : (
          <>
            <VocabularyDiff changes={pending} />
            <button className="btn primary" type="button" onClick={onConfirm} disabled={busy}>
              Apply
            </button>
          </>
        )}
        <button className="btn small" type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </div>
  );
}

// VocabularyDiff reports a removal AS a removal. An absence from the new state is
// not the same thing to read: the whole point is that a caller sees what the
// submit takes away, not only what it leaves.
function VocabularyDiff({ changes }: { changes: VocabularyChange[] }) {
  if (changes.length === 0) {
    return <p className="muted">No changes to apply.</p>;
  }
  return (
    <div className="vocab-diff">
      <p>
        <strong>This will change:</strong>
      </p>
      <ul>
        {changes.map((c) => (
          <li key={`${c.kind}:${c.name}:${c.op}`} className={`vocab-${c.op}`}>
            {c.op === "added" ? "Add" : c.op === "removed" ? "Remove" : "Change"} {c.kind}{" "}
            <code>{c.name}</code>
            {c.detail ? ` (${c.detail})` : ""}
          </li>
        ))}
      </ul>
    </div>
  );
}
