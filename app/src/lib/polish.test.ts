import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  clearToasts,
  dismissToast,
  getToasts,
  MAX_VISIBLE_TOASTS,
  showToast,
  subscribeToasts,
  type ToastItem,
} from "./toast";
import {
  isEditableTarget,
  searchEscapeAction,
  shouldTriggerSearchShortcut,
} from "./shortcuts";

const CSS = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const LAYOUT = readFileSync(new URL("../app/layout.tsx", import.meta.url), "utf8");
const FRAME = readFileSync(new URL("../components/ConsoleFrame.tsx", import.meta.url), "utf8");
const CONFIRM_DIALOG = readFileSync(
  new URL("../components/ConfirmDialog.tsx", import.meta.url),
  "utf8",
);
const SECRET_DIALOG = readFileSync(
  new URL("../components/SecretDialog.tsx", import.meta.url),
  "utf8",
);
const TOAST_HOST = readFileSync(
  new URL("../components/ToastHost.tsx", import.meta.url),
  "utf8",
);
const SETTINGS_PAGE = readFileSync(
  new URL("../app/(console)/settings/page.tsx", import.meta.url),
  "utf8",
);
const API_KEYS = readFileSync(
  new URL("../components/ApiKeys.tsx", import.meta.url),
  "utf8",
);

test("toast store adds, trims, caps, dismisses, and clears notifications", () => {
  clearToasts();
  assert.equal(getToasts().length, 0);

  // Blank or whitespace-only messages are ignored.
  assert.equal(showToast("   "), 0);
  assert.equal(getToasts().length, 0);

  const id1 = showToast("  Policy created  ");
  assert.ok(id1 > 0);
  assert.equal(getToasts().length, 1);
  assert.equal(getToasts()[0].message, "Policy created");
  assert.equal(getToasts()[0].tone, "success");

  const id2 = showToast("Copied ID", "info");
  const id3 = showToast("Saved", "success");
  const id4 = showToast("Something failed", "error");

  const current = getToasts();
  assert.equal(current.length, MAX_VISIBLE_TOASTS);
  assert.deepEqual(
    current.map((t) => t.id),
    [id2, id3, id4],
  );
  assert.equal(current[2].tone, "error");

  dismissToast(id3);
  assert.deepEqual(
    getToasts().map((t) => t.id),
    [id2, id4],
  );

  // Dismissing an unknown id is a no-op.
  dismissToast(999999);
  assert.equal(getToasts().length, 2);

  clearToasts();
  assert.equal(getToasts().length, 0);
});

test("subscribeToasts delivers current snapshot and stops notifying after unsubscribe", () => {
  clearToasts();
  const snapshots: number[] = [];
  const unsub = subscribeToasts((items: readonly ToastItem[]) => {
    snapshots.push(items.length);
  });
  assert.deepEqual(snapshots, [0]);

  showToast("First");
  showToast("Second");
  assert.deepEqual(snapshots, [0, 1, 2]);

  unsub();
  showToast("Third");
  assert.deepEqual(snapshots, [0, 1, 2]);
  clearToasts();
});

test("isEditableTarget identifies inputs, textareas, selects, and contenteditable elements", () => {
  assert.equal(isEditableTarget({ tagName: "INPUT" }), true);
  assert.equal(isEditableTarget({ tagName: "textarea" }), true);
  assert.equal(isEditableTarget({ tagName: "SELECT" }), true);
  assert.equal(isEditableTarget({ tagName: "DIV", isContentEditable: true }), true);
  assert.equal(isEditableTarget({ tagName: "DIV", isContentEditable: false }), false);
  assert.equal(isEditableTarget({ tagName: "BUTTON" }), false);
  assert.equal(isEditableTarget(null), false);
});

test("shouldTriggerSearchShortcut only fires on bare '/' outside inputs and dialogs", () => {
  const base = {
    key: "/",
    metaKey: false,
    ctrlKey: false,
    altKey: false,
    defaultPrevented: false,
    target: { tagName: "BODY" },
  };
  assert.equal(shouldTriggerSearchShortcut(base, false), true);
  assert.equal(shouldTriggerSearchShortcut(base, true), false);
  assert.equal(shouldTriggerSearchShortcut({ ...base, key: "k" }, false), false);
  assert.equal(shouldTriggerSearchShortcut({ ...base, metaKey: true }, false), false);
  assert.equal(shouldTriggerSearchShortcut({ ...base, ctrlKey: true }, false), false);
  assert.equal(shouldTriggerSearchShortcut({ ...base, altKey: true }, false), false);
  assert.equal(shouldTriggerSearchShortcut({ ...base, defaultPrevented: true }, false), false);
  assert.equal(
    shouldTriggerSearchShortcut({ ...base, target: { tagName: "INPUT" } }, false),
    false,
  );
  assert.equal(
    shouldTriggerSearchShortcut(
      { ...base, target: { tagName: "DIV", isContentEditable: true } },
      false,
    ),
    false,
  );
});

test("searchEscapeAction clears non-empty input and blurs empty input", () => {
  assert.equal(searchEscapeAction("abc"), "clear");
  assert.equal(searchEscapeAction(" "), "clear");
  assert.equal(searchEscapeAction(""), "blur");
});

test("ConfirmDialog and SecretDialog use Base UI AlertDialog with dismissal guards", () => {
  assert.match(CONFIRM_DIALOG, /@base-ui\/react\/alert-dialog/);
  assert.match(CONFIRM_DIALOG, /<AlertDialog\.Root\b/);
  assert.match(CONFIRM_DIALOG, /eventDetails\.cancel\(\)/);

  assert.match(SECRET_DIALOG, /@base-ui\/react\/alert-dialog/);
  assert.match(SECRET_DIALOG, /<AlertDialog\.Root\b/);
  assert.match(SECRET_DIALOG, /eventDetails\.cancel\(\)/);
});

test("ToastHost, SearchShortcut, and InlineCopy are wired into the console shell and pages", () => {
  assert.match(LAYOUT, /<ToastHost\s*\/>/);
  assert.match(TOAST_HOST, /@base-ui\/react\/toast/);
  assert.match(TOAST_HOST, /<Toast\.Provider\b/);
  assert.match(TOAST_HOST, /<Toast\.Viewport\b/);
  assert.match(TOAST_HOST, /<Toast\.Root\b/);
  assert.match(TOAST_HOST, /swipeDirection=/);
  assert.doesNotMatch(TOAST_HOST, /if\s*\(toasts\.length === 0\)\s*return null/);
  assert.match(FRAME, /<SearchShortcut\s*\/>/);
  assert.match(SETTINGS_PAGE, /<InlineCopy\b/);
  assert.match(API_KEYS, /<InlineCopy\b/);
});

test("globals.css defines micro-interactions, dialog animations, and reduced-motion overrides", () => {
  assert.match(CSS, /\.btn:hover:not\(:disabled\)/);
  assert.match(CSS, /\.input:hover:not\(:disabled\):not\(:focus\):not\(\[readonly\]\)/);
  assert.doesNotMatch(CSS, /\.input:hover[^\n]*:read-only/);
  assert.match(CSS, /\.table-row:hover/);
  assert.match(CSS, /\.secret-dialog-actions[\s\S]*?gap:\s*8px/);
  assert.match(CSS, /@keyframes dialog-in/);
  assert.match(CSS, /\.gw-users-drawer\[data-ending-style\]/);
  assert.match(CSS, /\.toast\[data-ending-style\]/);
  assert.match(CSS, /\.ui-checkbox\[data-checked\]/);
  assert.match(CSS, /\.ui-switch\[data-checked\]/);
  assert.match(CSS, /\.key-scopes-panel\[data-ending-style\]/);
  assert.match(CSS, /@media \(prefers-reduced-motion: reduce\)/);
});
