import { sanitizeRefreshTarget } from "@/lib/authcore";
import RefreshBounce from "@/components/RefreshBounce";

export const dynamic = "force-dynamic";

export default async function RefreshPage({
  searchParams,
}: {
  searchParams: Promise<{ to?: string }>;
}) {
  const { to: rawTo } = await searchParams;
  return <RefreshBounce to={sanitizeRefreshTarget(rawTo, "/")} />;
}
