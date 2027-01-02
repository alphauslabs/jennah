import { LinesSkeleton } from "@/components/Skeletons";

// Content-only route transition skeleton rendered inside the persistent
// `(console)/layout.tsx` main column so the sidebar never flickers or unmounts.
export default function ConsoleLoading() {
  return (
    <div aria-busy="true">
      <header className="page-head">
        <span className="skel-bar skel-heading" aria-hidden="true" />
        <span className="skel-bar skel-subtitle" aria-hidden="true" />
      </header>
      <section className="card">
        <LinesSkeleton lines={4} />
      </section>
    </div>
  );
}
