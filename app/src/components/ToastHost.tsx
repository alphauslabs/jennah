"use client";

import { useEffect, useRef, useState } from "react";
import { dismissToast, subscribeToasts, type ToastItem } from "@/lib/toast";

const AUTO_DISMISS_MS = 3500;

export default function ToastHost() {
  const [toasts, setToasts] = useState<readonly ToastItem[]>([]);
  const toastsRef = useRef<readonly ToastItem[]>([]);
  const timers = useRef<Map<number, ReturnType<typeof setTimeout>>>(new Map());
  const hovered = useRef(false);
  const focused = useRef(false);

  const isPaused = () => hovered.current || focused.current;

  function schedulePending(items: readonly ToastItem[]) {
    if (isPaused()) return;
    const timerMap = timers.current;
    for (const t of items) {
      if (!timerMap.has(t.id)) {
        timerMap.set(
          t.id,
          setTimeout(() => {
            timerMap.delete(t.id);
            dismissToast(t.id);
          }, AUTO_DISMISS_MS),
        );
      }
    }
  }

  function clearTimers() {
    for (const handle of timers.current.values()) clearTimeout(handle);
    timers.current.clear();
  }

  useEffect(() => {
    const timerMap = timers.current;
    const unsub = subscribeToasts((next) => {
      toastsRef.current = next;
      setToasts(next);
      const liveIds = new Set(next.map((t) => t.id));
      for (const [id, handle] of timerMap) {
        if (!liveIds.has(id)) {
          clearTimeout(handle);
          timerMap.delete(id);
        }
      }
      if (next.length === 0) {
        hovered.current = false;
        focused.current = false;
        return;
      }
      schedulePending(next);
    });
    return () => {
      unsub();
      clearTimers();
    };
  }, []);

  if (toasts.length === 0) return null;

  return (
    <div
      className="toast-host"
      aria-live="polite"
      aria-atomic="false"
      onMouseEnter={() => {
        hovered.current = true;
        clearTimers();
      }}
      onMouseLeave={() => {
        hovered.current = false;
        schedulePending(toastsRef.current);
      }}
      onFocusCapture={() => {
        focused.current = true;
        clearTimers();
      }}
      onBlurCapture={(e) => {
        if (e.currentTarget.contains(e.relatedTarget as Node | null)) return;
        focused.current = false;
        schedulePending(toastsRef.current);
      }}
    >
      {toasts.map((t) => (
        <div
          key={t.id}
          className={`toast toast--${t.tone}`}
          role={t.tone === "error" ? "alert" : "status"}
        >
          <span>{t.message}</span>
          <button
            type="button"
            className="toast-dismiss"
            aria-label="Dismiss notification"
            onClick={() => dismissToast(t.id)}
          >
            &times;
          </button>
        </div>
      ))}
    </div>
  );
}
