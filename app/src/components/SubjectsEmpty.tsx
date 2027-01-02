import Link from "next/link";
import type { EmptyListingKind } from "@/lib/reach";

// SubjectsEmpty is the subject list's empty view, and like the dataset one it is a
// designed view rather than a fallback.
//
// Subject reach is DEFAULT-DENY and, unlike agent reach, nothing was ever
// backfilled with it: the namespace came into being empty on every existing role and
// key, deliberately, so that no principal gained reach over a person's memory at
// deploy time. So an empty list here is the expected first view for everyone except
// root and admin, and it will stay that way for as long as an enterprise delegates
// carefully.
//
// It renders THREE distinct states, because the platform returns the same empty
// listing for reasons with opposite next steps (the listing is filtered to the
// caller's reach in each row's own namespace, so it cannot distinguish them itself):
//
//   no-reach   the caller reaches no subject scope, so the emptiness says nothing
//              about whether the enterprise holds any. Next step: a selector grant.
//   none-exist the caller reaches every subject scope and saw none, so the
//              enterprise genuinely holds none. Next step: create one.
//   either     reach is unknown (a custom role, whose selectors are stored per
//              enterprise and readable only with agent.subjects:read), so both are
//              live possibilities and both are presented.
//
// See lib/reach.emptyListingKind for how the state is decided.
export default function SubjectsEmpty({
  kind,
  canCreate,
  canManageAccess,
}: {
  kind: EmptyListingKind;
  // canCreate is agent.agents:create, the same permission that creates an agent
  // workspace: the scope lifecycle carries one set of permissions for both kinds.
  // Note it does NOT imply reach in the subject namespace, and creating a subject
  // scope requires a selector already covering the id you ask for.
  canCreate: boolean;
  // canManageAccess is agent.subjects:manage, the permission that grants subject
  // reach. When the caller holds it, the next step is something they can do
  // themselves rather than something to ask for.
  canManageAccess: boolean;
}) {
  return (
    <div className="ds-empty">
      <h3 className="ds-empty-title">{title(kind)}</h3>

      <p className="ds-empty-lead">
        Subjects represent shared entities across agents (such as users, accounts,
        or teams). Memory stored under a subject persists independently of individual
        agents, allowing authorized agents to share context.
      </p>

      {(kind === "no-reach" || kind === "either") && (
        <>
          <p className="muted">
            <strong>Subject access is configured in its own namespace.</strong> Reach
            over subject scopes is granted separately from agent reach and is not implied
            by agent permissions.
          </p>
          <p className="muted">
            Selectors can match an exact subject ID (<code>acme.user.4821</code>), a prefix
            (<code>acme.user.*</code>), or all subjects (<code>*</code>), attached to a
            custom role or to an API key.
          </p>
          {canManageAccess ? (
            <p className="muted">
              You have <code>agent.subjects:manage</code> permissions. You can configure
              subject access on the <Link href="/team?tab=roles">Team</Link> page by editing custom
              roles.
            </p>
          ) : (
            <p className="muted">
              To request access, ask an enterprise administrator to assign a role with
              subject reach on the <Link href="/team?tab=roles">Team</Link> page.
            </p>
          )}
        </>
      )}

      {kind === "no-reach" && (
        <p className="muted">
          This list displays subjects your account has permission to access.
        </p>
      )}

      {kind === "none-exist" && (
        <p className="muted">
          No subjects have been created in this enterprise yet.{" "}
          {canCreate ? (
            <>Create one using New subject above.</>
          ) : (
            <>
              Creating one needs <code>agent.agents:create</code>.
            </>
          )}
        </p>
      )}

      {kind === "either" && (
        <p className="muted">
          No accessible subjects were found.{" "}
          {canCreate ? (
            <>
              You can create one using New subject above, if a subject selector you hold already covers
              the ID you choose.
            </>
          ) : (
            <>
              Creating one needs <code>agent.agents:create</code>, which you do not
              hold.
            </>
          )}
        </p>
      )}

      <p className="muted ds-empty-foot">
        Memory is managed via the{" "}
        <a
          href="https://getjennah.alphaus.cloud/docs/"
          target="_blank"
          rel="noreferrer"
        >
          documentation
        </a>{" "}
        and the <code>jnh</code> CLI. The console provides inspection and deletion.
      </p>
    </div>
  );
}

function title(kind: EmptyListingKind): string {
  switch (kind) {
    case "no-reach":
      return "You don't reach any subject yet";
    case "none-exist":
      return "No subjects in this enterprise";
    default:
      return "No subjects to show";
  }
}
