"use client";

import type { ReactNode } from "react";
import { AlertDialog } from "@base-ui/react/alert-dialog";
import CopyBlock from "@/components/CopyBlock";

// SecretDialog shows a value the platform returns exactly once (an API key secret,
// an invite link) in a modal, so it cannot be missed wherever the page is scrolled
// and cannot be lost by navigating on without acknowledging it.
//
// Built on Base UI AlertDialog with every implicit close reason canceled:
// the ONLY way out is the explicit button, because closing by accident discards
// a secret that cannot be shown again.
export default function SecretDialog({
  title,
  secret,
  wrap = false,
  onClose,
  children,
}: {
  title: string;
  secret: string;
  wrap?: boolean;
  onClose: () => void;
  // Optional context shown between the warning and the secret.
  children?: ReactNode;
}) {
  return (
    <AlertDialog.Root
      open
      onOpenChange={(nextOpen, eventDetails) => {
        if (!nextOpen) {
          // Never dismiss on Escape or outside press; only the explicit button closes SecretDialog.
          eventDetails.cancel();
        }
      }}
    >
      <AlertDialog.Portal>
        <AlertDialog.Backdrop className="dialog-backdrop" />
        <AlertDialog.Viewport className="dialog-viewport">
          <AlertDialog.Popup className="secret-dialog">
            <AlertDialog.Title render={<h2 />}>{title}</AlertDialog.Title>
            <AlertDialog.Description render={<p className="secret-dialog-warn" />}>
              Copy it now. It won&apos;t be shown again.
            </AlertDialog.Description>
            {children}
            <CopyBlock code={secret} wrap={wrap} />
            <div className="secret-dialog-actions">
              <button className="btn primary" type="button" onClick={onClose}>
                Done, I&apos;ve copied it
              </button>
            </div>
          </AlertDialog.Popup>
        </AlertDialog.Viewport>
      </AlertDialog.Portal>
    </AlertDialog.Root>
  );
}
