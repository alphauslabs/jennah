"use client";

import { useEffect } from "react";
import { shouldTriggerSearchShortcut } from "@/lib/shortcuts";

const SEARCH_SELECTOR = 'input[type="search"]:not(:disabled), input[data-search-input]:not(:disabled)';
const OPEN_DIALOG_SELECTOR =
  'dialog[open], [role="dialog"][aria-modal="true"], [role="alertdialog"][aria-modal="true"], [role="dialog"][data-open], [role="alertdialog"][data-open]';

function findVisibleSearchInput(): HTMLInputElement | null {
  const root = document.querySelector("main") ?? document;
  const inputs = root.querySelectorAll<HTMLInputElement>(SEARCH_SELECTOR);
  for (const input of inputs) {
    if (input.getClientRects().length > 0) {
      return input;
    }
  }
  return null;
}

export default function SearchShortcut() {
  useEffect(() => {
    function onKeyDown(e: KeyboardEvent) {
      const hasOpenDialog = Boolean(document.querySelector(OPEN_DIALOG_SELECTOR));
      if (!shouldTriggerSearchShortcut(e, hasOpenDialog)) return;
      const input = findVisibleSearchInput();
      if (!input) return;
      e.preventDefault();
      input.focus();
      input.select();
    }
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);

  return null;
}
