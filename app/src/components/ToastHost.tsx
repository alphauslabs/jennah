"use client";

import { useEffect, useRef } from "react";
import { Toast } from "@base-ui/react/toast";
import {
  dismissToast,
  MAX_VISIBLE_TOASTS,
  subscribeToasts,
  type ToastTone,
} from "@/lib/toast";

const AUTO_DISMISS_MS = 3500;

function toneOf(type: string | undefined): ToastTone {
  if (type === "error" || type === "info") return type;
  return "success";
}

function ToastViewportInner() {
  const { toasts, add, close } = Toast.useToastManager();
  const syncedIdsRef = useRef<Set<number>>(new Set());

  useEffect(() => {
    const synced = syncedIdsRef.current;
    const unsub = subscribeToasts((next) => {
      const nextIds = new Set(next.map((t) => t.id));

      for (const id of Array.from(synced)) {
        if (!nextIds.has(id)) {
          synced.delete(id);
          close(String(id));
        }
      }

      for (const item of next) {
        if (synced.has(item.id)) continue;
        synced.add(item.id);
        add({
          id: String(item.id),
          description: item.message,
          type: item.tone,
          priority: item.tone === "error" ? "high" : "low",
          onClose: () => {
            synced.delete(item.id);
            dismissToast(item.id);
          },
        });
      }
    });

    return () => {
      unsub();
      synced.clear();
    };
  }, [add, close]);

  return (
    <Toast.Portal>
      <Toast.Viewport className="toast-host" aria-label="Notifications">
        {toasts.map((t) => {
          const tone = toneOf(t.type);
          return (
            <Toast.Root
              key={t.id}
              toast={t}
              swipeDirection={["right", "down"]}
              className={`toast toast--${tone}`}
            >
              <Toast.Content className="toast-content">
                <Toast.Description className="toast-message" />
                <Toast.Close
                  className="toast-dismiss"
                  aria-label="Dismiss notification"
                >
                  &times;
                </Toast.Close>
              </Toast.Content>
            </Toast.Root>
          );
        })}
      </Toast.Viewport>
    </Toast.Portal>
  );
}

export default function ToastHost() {
  return (
    <Toast.Provider timeout={AUTO_DISMISS_MS} limit={MAX_VISIBLE_TOASTS}>
      <ToastViewportInner />
    </Toast.Provider>
  );
}
