// Page sizes offered on the keyset-paged listings (agents, subjects, datasets, and
// approvals). The chosen size rides in the `size` query parameter, so the server
// render reads the first page at that size, "Load more" continues at the same size,
// and a reload or a shared link keeps it. 200 is the ceiling the BFF routes clamp to.
export const PAGE_SIZES = [25, 50, 100, 200] as const;
export const DEFAULT_PAGE_SIZE = PAGE_SIZES[0];

// parsePageSize accepts only an offered size; anything else (absent, garbage, a
// hand-typed 7) falls back to the default rather than reaching the platform.
export function parsePageSize(raw: string | string[] | undefined): number {
  const n = Number(Array.isArray(raw) ? raw[0] : raw);
  return (PAGE_SIZES as readonly number[]).includes(n) ? n : DEFAULT_PAGE_SIZE;
}
