import Link from "next/link";
import type { EmptyDatasetKind } from "@/lib/datastore";

// DatasetsEmpty is the dataset list's empty view, and it is a designed view rather
// than a fallback.
//
// Dataset access is DEFAULT-DENY: a member holds datastore.data:read and
// datastore.datasets:read and still reaches no dataset until someone grants a
// selector. So this is the most-viewed screen in the feature and the first thing a
// new member sees. A generic "nothing to show" here produces one support ticket per
// new member, which is the whole reason this component exists.
//
// It renders THREE distinct states, because the platform returns the same empty
// listing for reasons with different next steps (the listing is filtered to the
// caller's reach, so it cannot distinguish them itself):
//
//   no-reach   the caller reaches no dataset, so the emptiness says nothing about
//              whether the enterprise has any. Next step: a selector grant.
//   none-exist the caller reaches every dataset and saw none, so the enterprise
//              genuinely has none. Next step: create one.
//   either     reach is unknown (a custom role, whose selectors are stored per
//              enterprise and readable only with datastore.access:read), so both
//              are live possibilities and both are presented.
//
// See lib/datastore.emptyDatasetKind for how the state is decided.
export default function DatasetsEmpty({
  kind,
  canCreate,
  canManageAccess,
}: {
  kind: EmptyDatasetKind;
  // canCreate is datastore.datasets:create. Note it does NOT imply reach: creating a
  // dataset grants you that one dataset, and nothing retroactively.
  canCreate: boolean;
  // canManageAccess is datastore.access:manage, the permission that grants a
  // selector. When the caller holds it, the next step is something they can do
  // themselves rather than something to ask for.
  canManageAccess: boolean;
}) {
  return (
    <div className="ds-empty">
      <h3 className="ds-empty-title">{title(kind)}</h3>

      <p className="ds-empty-lead">
        A dataset is your own set of tables, with typed columns and optional vector
        columns, stored beside your agents&apos; memory and queried relationally and
        semantically in one place.
      </p>

      {(kind === "no-reach" || kind === "either") && (
        <>
          <p className="muted">
            <strong>Access is granted per dataset.</strong> Datastore permissions
            control which operations you can perform, while dataset selectors
            control which datasets you can access. By default, no dataset access is granted.
          </p>
          <p className="muted">
            A selector is an exact dataset id (<code>acme.prod</code>), a subtree (
            <code>acme.*</code>), or the blanket <code>*</code>, attached to a custom
            role or to an API key.
          </p>
          {canManageAccess ? (
            <p className="muted">
              You hold <code>datastore.access:manage</code>, so you can grant this
              yourself: edit a custom role on{" "}
              <Link href="/team?tab=roles">Team</Link> and set its dataset access.
            </p>
          ) : (
            <p className="muted">
              Ask an owner or an admin of this enterprise. Granting reach needs{" "}
              <code>datastore.access:manage</code>, which the built-in member role
              does not carry. They assign you a custom role carrying dataset
              selectors, on the Team page.
            </p>
          )}
        </>
      )}

      {kind === "no-reach" && (
        <p className="muted">
          This list is filtered to datasets you have reach to access.
        </p>
      )}

      {kind === "none-exist" && (
        <p className="muted">
          No datasets have been created in this enterprise yet.{" "}
          {canCreate ? (
            <>Create one using New dataset above.</>
          ) : (
            <>
              Creating one needs <code>datastore.datasets:create</code>.
            </>
          )}
        </p>
      )}

      {kind === "either" && (
        <p className="muted">
          Alternatively, no datasets have been created in this enterprise yet.{" "}
          {canCreate ? (
            <>
              You can create one using New dataset above, which also grants you reach to exactly that
              dataset.
            </>
          ) : (
            <>
              Creating one needs <code>datastore.datasets:create</code>, which you do
              not hold.
            </>
          )}
        </p>
      )}

      <p className="muted ds-empty-foot">
        Tables and rows are declared and written from code. See the{" "}
        <a
          href="https://getjennah.alphaus.cloud/docs/"
          target="_blank"
          rel="noreferrer"
        >
          documentation
        </a>{" "}
        and the <code>jnh</code> CLI. The console reads them.
      </p>
    </div>
  );
}

function title(kind: EmptyDatasetKind): string {
  switch (kind) {
    case "no-reach":
      return "You don't reach any dataset yet";
    case "none-exist":
      return "No datasets in this enterprise yet";
    default:
      return "No datasets to show";
  }
}
