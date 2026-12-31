"use client";

import { useEffect, useId, useRef, type ReactNode } from "react";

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
  const titleId = useId();
  const subtitleId = useId();

  useEffect(() => {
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
    return () => d.close();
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
      onClick={(e) => {
        if (busy || e.target !== ref.current) return;
        if (e.clientX === 0 && e.clientY === 0) return;
        const rect = ref.current.getBoundingClientRect();
        const outside =
          e.clientX < rect.left ||
          e.clientX > rect.right ||
          e.clientY < rect.top ||
          e.clientY > rect.bottom;
        if (outside) onClose();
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
