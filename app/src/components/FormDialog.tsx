"use client";

import { useEffect, useId, useRef, type MouseEvent, type ReactNode } from "react";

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

// FormDialog wraps create/edit forms in a native modal <dialog> (matching
// SecretDialog and ConfirmDialog) so the browser handles top-layer stacking,
// inert background, focus trapping, and Escape dismissal without a UI library.
export default function FormDialog({
  title,
  subtitle,
  size = "default",
  busy = false,
  onClose,
  children,
}: {
  title: string;
  subtitle?: string;
  size?: "default" | "wide";
  busy?: boolean;
  onClose: () => void;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const unmounting = useRef(false);
  const pointerDownOnBackdrop = useRef(false);
  const titleId = useId();
  const subtitleId = useId();

  useEffect(() => {
    unmounting.current = false;
    const d = ref.current;
    if (!d) return;
    if (!d.open) {
      d.showModal();
      const target =
        d.querySelector<HTMLElement>("[data-autofocus]:not(:disabled)") ??
        d.querySelector<HTMLElement>(
          "form input:not([type=hidden]):not([readonly]):not(:disabled), form select:not(:disabled), form textarea:not(:disabled)",
        );
      target?.focus();
    }
    return () => {
      unmounting.current = true;
      d.close();
    };
  }, []);

  return (
    <dialog
      ref={ref}
      className={size === "wide" ? "secret-dialog form-dialog form-dialog--wide" : "secret-dialog form-dialog"}
      aria-labelledby={titleId}
      aria-describedby={subtitle ? subtitleId : undefined}
      onCancel={(e) => {
        e.preventDefault();
        if (!busy) onClose();
      }}
      onClose={() => {
        const d = ref.current;
        if (unmounting.current || !d || !d.isConnected || d.open) return;
        if (busy) {
          d.showModal();
          return;
        }
        onClose();
      }}
      onPointerDown={(e) => {
        pointerDownOnBackdrop.current = Boolean(ref.current && isBackdropPoint(e, ref.current));
      }}
      onClick={(e) => {
        const startedOnBackdrop = pointerDownOnBackdrop.current;
        pointerDownOnBackdrop.current = false;
        if (busy || !startedOnBackdrop || !ref.current) return;
        if (isBackdropPoint(e, ref.current)) onClose();
      }}
    >
      <div className="form-dialog-head">
        <div>
          <h2 id={titleId}>{title}</h2>
          {subtitle && (
            <p id={subtitleId} className="muted form-dialog-sub">
              {subtitle}
            </p>
          )}
        </div>
        <button
          type="button"
          className="form-dialog-close"
          aria-label="Close dialog"
          disabled={busy}
          onClick={onClose}
        >
          &times;
        </button>
      </div>
      {children}
    </dialog>
  );
}
