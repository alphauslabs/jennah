import { LinesSkeleton } from "@/components/Skeletons";

export default function Loading() {
  return (
    <main className="shell">
      <section className="card">
        <LinesSkeleton lines={3} />
      </section>
    </main>
  );
}
