"use client";

import { AlertDialog } from "@base-ui/react/alert-dialog";

// ConfirmDialog replaces native window.confirm() for irreversible or high-impact
// actions across the console. Built on Base UI AlertDialog so outside clicks
// cannot accidentally dismiss a destructive confirmation, focus stays trapped,
// and Escape closes cleanly when not busy.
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
  const paragraphs = message.split(/\n\n+/).filter(Boolean);

  return (
    <AlertDialog.Root
      open
      onOpenChange={(nextOpen, eventDetails) => {
        if (nextOpen) return;
        if (busy) {
          eventDetails.cancel();
          return;
        }
        onCancel();
      }}
    >
      <AlertDialog.Portal>
        <AlertDialog.Backdrop className="dialog-backdrop" />
        <AlertDialog.Viewport className="dialog-viewport">
          <AlertDialog.Popup className="secret-dialog confirm-dialog">
            <AlertDialog.Title render={<h2 />}>{title}</AlertDialog.Title>
            <AlertDialog.Description render={<div className="confirm-dialog-body" />}>
              {paragraphs.map((p, i) => (
                <p key={i}>{p}</p>
              ))}
            </AlertDialog.Description>
            <div className="secret-dialog-actions">
              <AlertDialog.Close className="btn" disabled={busy}>
                {cancelLabel}
              </AlertDialog.Close>
              <button
                className={danger ? "btn danger" : "btn primary"}
                type="button"
                onClick={onConfirm}
                disabled={busy}
              >
                {busy ? "Working…" : confirmLabel}
              </button>
            </div>
          </AlertDialog.Popup>
        </AlertDialog.Viewport>
      </AlertDialog.Portal>
    </AlertDialog.Root>
  );
}
