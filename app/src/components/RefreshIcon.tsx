// RefreshIcon is the two-arc reload glyph carried by every "Refresh" button in the
// console. Drawn inline on a 24-unit grid and scaled by the stylesheet, matching the
// menu's icons: inline rather than an icon package because a handful of glyphs don't
// justify a dependency, `stroke="currentColor"` so it takes the button's colour
// (including the :disabled fade) without a second set of rules, and aria-hidden
// because the button's own label is already the accessible name.
export default function RefreshIcon() {
  return (
    <svg
      className="btn-icon"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.75"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M3 12a9 9 0 0 1 15.5-6.2L21 8" />
      <path d="M21 3v5h-5" />
      <path d="M21 12a9 9 0 0 1-15.5 6.2L3 16" />
      <path d="M8 16H3v5" />
    </svg>
  );
}
