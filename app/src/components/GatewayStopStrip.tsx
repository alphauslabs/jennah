import Link from "next/link";
import type { Entitlement } from "@/lib/backend";
import { fmtDate } from "@/lib/format";
import { gatewayStop } from "@/lib/gateway";

// GatewayStopStrip warns, on every page, that the agent gateway stops (or has
// stopped) because the plan no longer includes it. WhoAmI sets the date only on
// a server that enforces plans and for an enterprise with gateway tokens, so a
// self-hosted console never shows it.
export default function GatewayStopStrip({ entitlement, now }: { entitlement: Entitlement; now: number }) {
  const stop = gatewayStop(entitlement.gatewayStopsAt, now);
  if (!stop) return null;
  return (
    <div className="trial-strip" role="status">
      {stop.state === "grace" ? (
        <>
          <span className="trial-strip-title">The agent gateway stops on {fmtDate(stop.at)}.</span>
          <span className="trial-strip-body">
            Your plan no longer includes the agent gateway. Move to a plan that includes it to keep your gateways
            running.
          </span>
        </>
      ) : (
        <>
          <span className="trial-strip-title">The agent gateway has stopped.</span>
          <span className="trial-strip-body">
            Your gateways&apos; requests are refused because your plan no longer includes the agent gateway. Move
            to a plan that includes it to restore them. The gateways need no change.
          </span>
        </>
      )}
      <Link className="trial-strip-cta" href="/billing">
        Choose a plan
      </Link>
    </div>
  );
}
