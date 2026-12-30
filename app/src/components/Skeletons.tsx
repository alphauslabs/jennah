// Presentational loading placeholders shown while a Suspense-streamed data
// section resolves. These are server components (no interactivity): the page
// shell and static headers render immediately, and Next streams the real
// section in to replace the skeleton once its backend data arrives. Kept
// deterministic (fixed widths) so SSR and the streamed swap never mismatch.

// TableSkeleton mimics the console's `.table` layout: the real (static) column
// headers plus a few shimmer rows standing in for values still loading.
export function TableSkeleton({
  headers,
  rows = 3,
  colClass = "",
}: {
  headers: string[];
  rows?: number;
  colClass?: string;
}) {
  const cols = headers.length;
  return (
    <div className="table" role="status" aria-busy="true">
      <div className={`table-head ${colClass}`.trim()} aria-hidden="true">
        {headers.map((h) => (
          <span key={h}>{h}</span>
        ))}
      </div>
      {Array.from({ length: rows }).map((_, r) => (
        <div className={`table-row ${colClass}`.trim()} key={r} aria-hidden="true">
          {Array.from({ length: cols }).map((_, c) => (
            <span key={c}>
              {/* Vary widths a little so rows don't look mechanically uniform. */}
              <span
                className="skel-bar"
                style={{ maxWidth: `${52 + ((r + c) % 3) * 16}%` }}
              />
            </span>
          ))}
        </div>
      ))}
      <span className="sr-only">Loading…</span>
    </div>
  );
}

// LinesSkeleton is a small stack of shimmer lines for non-tabular sections
// (e.g. a note or a short list) that are still loading.
export function LinesSkeleton({ lines = 2 }: { lines?: number }) {
  return (
    <div role="status" aria-busy="true">
      {Array.from({ length: lines }).map((_, i) => (
        <span
          key={i}
          aria-hidden="true"
          className="skel-bar skel-line"
          style={{ maxWidth: `${70 - i * 12}%` }}
        />
      ))}
      <span className="sr-only">Loading…</span>
    </div>
  );
}
