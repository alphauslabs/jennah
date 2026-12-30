"use client";

import { useId, useState } from "react";
import {
  toggleChoice,
  answerProblem,
  answerLabels,
  answerSummary,
  type Question,
} from "@/lib/approvals";

export type QuestionDecision =
  | { decision: "DECISION_VALUE_ANSWER"; answer: { choiceIds: string[]; text: string } }
  | { decision: "DECISION_VALUE_REJECT" };

// QuestionForm answers one question: its choices as one-of or any-of controls, a
// text box where the question accepts words, and declining as a separate act.
//
// It offers NO approve or reject control. A question is answered or declined, and
// the platform refuses an approval on it anyway; showing the button would only
// produce a refusal.
//
// LIKE AN APPROVAL, SENDING IS A TWO-STEP ACT. Choosing and typing set an intent;
// the confirmation shows exactly what is about to be recorded, and only that
// second click sends it. An answer cannot be changed once recorded.
//
// The selection is checked against the question before anything is sent, so the
// person is told what to fix rather than shown a refusal. The platform checks
// again against the question it stored, and is the authority.
export default function QuestionForm({
  question,
  busy,
  onSubmit,
  compact = false,
}: {
  question: Question;
  busy: boolean;
  onSubmit: (d: QuestionDecision) => void;
  // compact is the inbox rendering: smaller buttons, no field label above text.
  compact?: boolean;
}) {
  const id = useId();
  const [selected, setSelected] = useState<string[]>([]);
  const [text, setText] = useState("");
  const [confirm, setConfirm] = useState<"answer" | "decline" | null>(null);
  const [problem, setProblem] = useState<string | null>(null);
  const small = compact ? " small" : "";
  const locked = busy || confirm !== null;

  function review() {
    const p = answerProblem(question, selected, text);
    setProblem(p);
    if (!p) setConfirm("answer");
  }

  const summary = answerSummary({ choiceLabels: answerLabels(question, selected), text: text.trim() });

  return (
    <div className="qa-form">
      {question.choices.length > 0 && (
        <fieldset className="qa-choices" disabled={locked}>
          <legend className="field-label">
            {question.multiSelect ? "Choose one or more" : "Choose one"}
          </legend>
          {question.choices.map((c) => (
            <label key={c.id} className="qa-choice">
              <input
                type={question.multiSelect ? "checkbox" : "radio"}
                name={`${id}-choice`}
                value={c.id}
                checked={selected.includes(c.id)}
                onChange={() => {
                  setSelected(toggleChoice(question, selected, c.id));
                  setProblem(null);
                }}
              />
              <span>
                <span className="qa-choice-label">{c.label}</span>
                {c.description && <span className="qa-choice-desc">{c.description}</span>}
              </span>
            </label>
          ))}
        </fieldset>
      )}

      {question.allowFreeText && (
        <div className="stack">
          {!compact && (
            <label className="field-label" htmlFor={`${id}-text`}>
              {question.choices.length > 0 ? "Anything to add (optional)" : "Your answer"}
            </label>
          )}
          <textarea
            id={`${id}-text`}
            className="input"
            rows={compact ? 2 : 4}
            value={text}
            disabled={locked}
            onChange={(e) => {
              setText(e.target.value);
              setProblem(null);
            }}
            placeholder={question.choices.length > 0 ? "Add a note in your own words" : "Answer in your own words"}
          />
        </div>
      )}

      {problem && <p className="auth-error" role="alert">{problem}</p>}

      {confirm === null ? (
        <div className="create-actions">
          <button className={`btn primary${small}`} type="button" onClick={review} disabled={busy}>
            Answer
          </button>
          <button
            className={`btn${small}`}
            type="button"
            onClick={() => {
              setProblem(null);
              setConfirm("decline");
            }}
            disabled={busy}
          >
            Decline to answer
          </button>
        </div>
      ) : (
        <div className="ap-confirm">
          <p className="auth-sub">
            {confirm === "answer" ? (
              <>
                Send this answer? <strong>{summary}</strong>. It cannot be changed afterwards.
              </>
            ) : (
              "Decline to answer this question? This cannot be undone."
            )}
          </p>
          <div className="create-actions">
            <button
              className={`btn ${confirm === "answer" ? "primary" : "danger"}${small}`}
              type="button"
              disabled={busy}
              onClick={() =>
                onSubmit(
                  confirm === "answer"
                    ? { decision: "DECISION_VALUE_ANSWER", answer: { choiceIds: selected, text: text.trim() } }
                    : { decision: "DECISION_VALUE_REJECT" },
                )
              }
            >
              {busy ? "Recording…" : confirm === "answer" ? "Yes, send answer" : "Yes, decline"}
            </button>
            <button className={`btn${small}`} type="button" onClick={() => setConfirm(null)} disabled={busy}>
              Go back
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
