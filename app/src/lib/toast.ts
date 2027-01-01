// Lightweight client-side toast notification store. Pure TypeScript so it can
// be exercised directly in Node tests and called from any client component
// without wiring a React Context tree through server layouts.

export type ToastTone = "success" | "info" | "error";

export interface ToastItem {
  id: number;
  message: string;
  tone: ToastTone;
}

type Listener = (items: readonly ToastItem[]) => void;

export const MAX_VISIBLE_TOASTS = 3;

let nextId = 1;
let items: ToastItem[] = [];
const listeners = new Set<Listener>();

function emit() {
  const snapshot = items.slice();
  for (const l of listeners) l(snapshot);
}

export function showToast(message: string, tone: ToastTone = "success"): number {
  const trimmed = message.trim();
  if (!trimmed) return 0;
  const id = nextId++;
  items = [...items, { id, message: trimmed, tone }].slice(-MAX_VISIBLE_TOASTS);
  emit();
  return id;
}

export function dismissToast(id: number): void {
  const next = items.filter((t) => t.id !== id);
  if (next.length === items.length) return;
  items = next;
  emit();
}

export function getToasts(): readonly ToastItem[] {
  return items;
}

export function subscribeToasts(listener: Listener): () => void {
  listeners.add(listener);
  listener(items.slice());
  return () => {
    listeners.delete(listener);
  };
}

export function clearToasts(): void {
  if (items.length === 0) return;
  items = [];
  emit();
}
