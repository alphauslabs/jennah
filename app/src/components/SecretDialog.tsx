"use client";

import { useEffect, useId, useRef, type ReactNode } from "react";
import CopyBlock from "@/components/CopyBlock";

// SecretDialog shows a value the platform returns exactly once (an API key secret,
// an invite link) in a modal, so it cannot be missed wherever the page is scrolled
// and cannot be lost by navigating on without acknowledging it.
//
// Built on the native <dialog> with showModal(): the browser puts it in the top
// layer, makes the page behind it inert, and moves focus into it, so there is no
// focus trap or portal to maintain here.
//
// The ONLY way out is the explicit button. Escape is swallowed and a backdrop click
// does nothing, because closing by accident discards a secret that cannot be shown
// again.
//
// Rendered only while there is a secret to show: mount opens it, onClose (the
// caller clearing its state) unmounts it.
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
  const ref = useRef<HTMLDialogElement>(null);
  const unmounting = useRef(false);
  const titleId = useId();

  useEffect(() => {
    unmounting.current = false;
    const d = ref.current;
    if (!d) return;
    // Guarded: StrictMode runs this effect twice, and showModal() throws on a
    // dialog that is already open.
    if (!d.open) d.showModal();
    return () => {
      unmounting.current = true;
      d.close();
    };
  }, []);

  return (
    <dialog
      ref={ref}
      className="secret-dialog"
      aria-labelledby={titleId}
      onCancel={(e) => e.preventDefault()}
      onClose={() => {
        // Chrome 120+ CloseWatcher can force-close a modal dialog on rapid
        // double-Escape despite preventDefault() on cancel. Re-open while
        // mounted so a one-time secret is never silently discarded.
        const d = ref.current;
        if (unmounting.current || !d || !d.isConnected || d.open) return;
        d.showModal();
      }}
    >
      <h2 id={titleId}>{title}</h2>
      <p className="secret-dialog-warn">
        Copy it now. It won&apos;t be shown again.
      </p>
      {children}
      <CopyBlock code={secret} wrap={wrap} />
      <div className="secret-dialog-actions">
        <button className="btn primary" type="button" onClick={onClose}>
          Done, I&apos;ve copied it
        </button>
      </div>
    </dialog>
  );
}
