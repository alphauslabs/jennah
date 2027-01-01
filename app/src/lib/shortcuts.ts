export interface TargetLike {
  tagName?: string;
  isContentEditable?: boolean;
}

export interface ShortcutEventLike {
  key: string;
  metaKey: boolean;
  ctrlKey: boolean;
  altKey: boolean;
  defaultPrevented?: boolean;
  target: unknown;
}

const EDITABLE_TAGS = new Set(["INPUT", "TEXTAREA", "SELECT"]);

export const OPEN_DIALOG_SELECTOR =
  'dialog[open], [role="dialog"][aria-modal="true"], [role="alertdialog"][aria-modal="true"], [role="dialog"][data-open], [role="alertdialog"][data-open]';

export function isEditableTarget(target: unknown): boolean {
  if (!target || typeof target !== "object") return false;
  const t = target as TargetLike;
  if (t.isContentEditable) return true;
  if (typeof t.tagName === "string" && EDITABLE_TAGS.has(t.tagName.toUpperCase())) {
    return true;
  }
  return false;
}

export function shouldTriggerSearchShortcut(
  event: ShortcutEventLike,
  hasOpenDialog: boolean,
): boolean {
  if (event.defaultPrevented) return false;
  if (hasOpenDialog) return false;
  if (event.key !== "/") return false;
  if (event.metaKey || event.ctrlKey || event.altKey) return false;
  if (isEditableTarget(event.target)) return false;
  return true;
}

export function searchEscapeAction(value: string): "clear" | "blur" {
  return value.length > 0 ? "clear" : "blur";
}
