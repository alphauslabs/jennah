"use client";

import { useRef, type ReactNode } from "react";
import { Dialog } from "@base-ui/react/dialog";

// FormDialog wraps create/edit forms in a Base UI modal Dialog so focus
// trapping, inert background, scroll locking, Escape dismissal, and outside
// pointer-drag guards are handled consistently across browsers.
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
  const popupRef = useRef<HTMLDivElement>(null);

  return (
    <Dialog.Root
      open
      disablePointerDismissal={busy}
      onOpenChange={(nextOpen, eventDetails) => {
        if (nextOpen) return;
        if (busy) {
          eventDetails.cancel();
          return;
        }
        onClose();
      }}
    >
      <Dialog.Portal>
        <Dialog.Backdrop className="dialog-backdrop" />
        <Dialog.Viewport className="dialog-viewport">
          <Dialog.Popup
            ref={popupRef}
            className={
              size === "wide"
                ? "secret-dialog form-dialog form-dialog--wide"
                : "secret-dialog form-dialog"
            }
            initialFocus={() => {
              const popup = popupRef.current;
              if (!popup) return true;
              return (
                popup.querySelector<HTMLElement>("[data-autofocus]:not(:disabled)") ??
                popup.querySelector<HTMLElement>(
                  "form input:not([type=hidden]):not([readonly]):not(:disabled), form select:not(:disabled), form textarea:not(:disabled)",
                ) ??
                true
              );
            }}
          >
            <div className="form-dialog-head">
              <div>
                <Dialog.Title render={<h2 />}>{title}</Dialog.Title>
                {subtitle && (
                  <Dialog.Description render={<p className="muted form-dialog-sub" />}>
                    {subtitle}
                  </Dialog.Description>
                )}
              </div>
              <Dialog.Close
                className="form-dialog-close"
                aria-label="Close dialog"
                disabled={busy}
              >
                &times;
              </Dialog.Close>
            </div>
            {children}
          </Dialog.Popup>
        </Dialog.Viewport>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
