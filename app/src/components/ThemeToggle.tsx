"use client";

import { useEffect, useState } from "react";
import {
  nextThemePreference,
  parseThemePreference,
  serializeThemeCookie,
  type ThemePreference,
} from "@/lib/theme";
import Tooltip from "@/components/Tooltip";

const OPTIONS: readonly { value: ThemePreference; label: string; title: string }[] = [
  { value: "light", label: "Light", title: "Light theme" },
  { value: "dark", label: "Dark", title: "Dark theme" },
  { value: "system", label: "Auto", title: "Follow system theme" },
];

function labelFor(pref: ThemePreference): string {
  if (pref === "light") return "Light";
  if (pref === "dark") return "Dark";
  return "System";
}

export default function ThemeToggle({ initialTheme }: { initialTheme: ThemePreference }) {
  const [theme, setTheme] = useState<ThemePreference>(initialTheme);

  // Keep button highlight aligned with <html data-theme> across client router
  // cache restores and external theme changes (e.g. CommandPalette).
  useEffect(() => {
    const sync = () => {
      setTheme(parseThemePreference(document.documentElement.dataset.theme));
    };
    sync();
    window.addEventListener("jennah:theme-change", sync);
    return () => window.removeEventListener("jennah:theme-change", sync);
  }, []);

  function select(next: ThemePreference) {
    setTheme(next);
    document.documentElement.dataset.theme = next;
    document.cookie = serializeThemeCookie(next, window.location.protocol === "https:");
  }

  const next = nextThemePreference(theme);
  const cycleLabel = `Theme: ${labelFor(theme)}. Switch to ${labelFor(next)}`;

  return (
    <div className="theme-control">
      <div className="theme-switch" role="group" aria-label="Color theme">
        {OPTIONS.map((opt) => (
          <Tooltip key={opt.value} content={opt.title} side="top">
            <button
              type="button"
              className={theme === opt.value ? "theme-opt is-active" : "theme-opt"}
              aria-pressed={theme === opt.value}
              aria-label={opt.title}
              onClick={() => select(opt.value)}
            >
              <ThemeGlyph of={opt.value} />
              <span>{opt.label}</span>
            </button>
          </Tooltip>
        ))}
      </div>
      <Tooltip content={cycleLabel} side="right">
        <button
          type="button"
          className="btn small theme-cycle-btn"
          aria-label={cycleLabel}
          onClick={() => select(next)}
        >
          <ThemeGlyph of={theme} />
        </button>
      </Tooltip>
    </div>
  );
}

function ThemeGlyph({ of }: { of: ThemePreference }) {
  return (
    <svg
      className="theme-icon"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.75"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      {of === "light" ? (
        <>
          <circle cx="12" cy="12" r="4" />
          <path d="M12 2v2" />
          <path d="M12 20v2" />
          <path d="M4.93 4.93l1.41 1.41" />
          <path d="M17.66 17.66l1.41 1.41" />
          <path d="M2 12h2" />
          <path d="M20 12h2" />
          <path d="M6.34 17.66l-1.41 1.41" />
          <path d="M19.07 4.93l-1.41 1.41" />
        </>
      ) : of === "dark" ? (
        <path d="M21 12.79A9 9 0 1 1 11.21 3a7 7 0 0 0 9.79 9.79Z" />
      ) : (
        <>
          <rect x="3" y="4" width="18" height="12" rx="2" />
          <path d="M8 20h8" />
          <path d="M12 16v4" />
        </>
      )}
    </svg>
  );
}
