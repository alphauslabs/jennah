"use client";

import { usePathname, useRouter, useSearchParams } from "next/navigation";
import { PAGE_SIZES } from "@/lib/paging";
import Select from "@/components/Select";

const PAGE_SIZE_OPTIONS = PAGE_SIZES.map((n) => ({ value: String(n), label: String(n) }));

// PageSize is the rows-per-page selector on a keyset-paged listing. Changing it
// rewrites the `size` query parameter, which re-runs the server read from the first
// page: a keyset walk cannot be resized midway, so the listing restarts rather than
// mixing page sizes. The listing component is keyed on the size by its page, so its
// loaded rows and continuation token reset with it.
export default function PageSize({ value }: { value: number }) {
  const router = useRouter();
  const pathname = usePathname();
  const params = useSearchParams();

  return (
    <div className="page-size muted">
      <span>Per page</span>
      <Select
        size="small"
        aria-label="Rows per page"
        value={String(value)}
        options={PAGE_SIZE_OPTIONS}
        onChange={(nextVal) => {
          const next = new URLSearchParams(params.toString());
          next.set("size", nextVal);
          router.replace(`${pathname}?${next.toString()}`, { scroll: false });
        }}
      />
    </div>
  );
}
