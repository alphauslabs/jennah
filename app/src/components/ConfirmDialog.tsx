"use client";

import { useEffect, useId, useRef, type MouseEvent } from "react";

function isBackdropPoint(e: MouseEvent<HTMLDialogElement>, d: HTMLDialogElement): boolean {
  if (e.target !== d) return false;
  if (e.clientX === 0 && e.clientY === 0) return false;
  const rect = d.getBoundingClientRect();
  return (
    e.clientX < rect.left ||
    e.clientX > rect.right ||
    e.clientY < rect.top ||
    e.clientY > rect.bottom
  );
}

// ConfirmDialog replaces native window.confirm() for irreversible or high-impact
// actions across the console. Built on native <dialog> with showModal() — matching
// SecretDialog — so the browser puts it in the top layer, makes the page behind it
// inert, and manages focus trapping without a third-party dependency.
export default function ConfirmDialog({
  title,
  message,
  confirmLabel = "Confirm",
  cancelLabel = "Cancel",
  danger = true,
  busy = false,
  onConfirm,
  onCancel,
}: {
  title: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
  danger?: boolean;
  busy?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const unmounting = useRef(false);
  const pointerDownOnBackdrop = useRef(false);
  const titleId = useId();
  const bodyId = useId();

  useEffect(() => {
    unmounting.current = false;
    const d = ref.current;
    if (!d) return;
    if (!d.open) d.showModal();
    return () => {
      unmounting.current = true;
      d.close();
    };
  }, []);

  const paragraphs = message.split(/\n\n+/).filter(Boolean);

  return (
    <dialog
      ref={ref}
      className="secret-dialog confirm-dialog"
      aria-labelledby={titleId}
      aria-describedby={bodyId}
      onCancel={(e) => {
        e.preventDefault();
        if (!busy) onCancel();
      }}
      onClose={() => {
        const d = ref.current;
        if (unmounting.current || !d || !d.isConnected || d.open) return;
        if (busy) {
          d.showModal();
          return;
        }
        onCancel();
      }}
      onPointerDown={(e) => {
        pointerDownOnBackdrop.current = Boolean(ref.current && isBackdropPoint(e, ref.current));
      }}
      onClick={(e) => {
        const startedOnBackdrop = pointerDownOnBackdrop.current;
        pointerDownOnBackdrop.current = false;
        if (busy || !startedOnBackdrop || !ref.current) return;
        if (isBackdropPoint(e, ref.current)) onCancel();
      }}
    >
      <h2 id={titleId}>{title}</h2>
      <div id={bodyId} className="confirm-dialog-body">
        {paragraphs.map((p, i) => (
          <p key={i}>{p}</p>
        ))}
      </div>
      <div className="secret-dialog-actions">
        <button className="btn" type="button" onClick={onCancel} disabled={busy}>
          {cancelLabel}
        </button>
        <button
          className={danger ? "btn danger" : "btn primary"}
          type="button"
          onClick={onConfirm}
          disabled={busy}
        >
          {busy ? "Working…" : confirmLabel}
        </button>
      </div>
    </dialog>
  );
}
