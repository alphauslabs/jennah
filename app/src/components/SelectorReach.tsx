"use client";

import {
  BLANKET_SELECTOR,
  describeSelectors,
  selectorNamespaces,
  type PrincipalReach,
  type SelectorNamespace,
} from "@/lib/selectors";
import type { Capabilities } from "@/lib/perms";

// SelectorReach renders what a principal (an API key or a custom role) may
// reach, one line per resource namespace.
//
// It is one component for both surfaces on purpose. The key list and the roles
// table each had their own copy of this render, and the two drifted: keys grew
// agent selectors, roles never grew dataset ones, and a dataset-scoped key read as
// "No agent access" in Settings, i.e. a correctly-scoped credential looked broken.
// Two implementations is how that happened, so there is now one.
//
// Within EACH namespace three states must stay distinguishable, because two of
// them mean opposite things and the third is the platform's default:
//
//   reaches nothing here:   the default-deny state, and a real state clients hit
//   reaches these:          the listed selectors, or every resource for "*"
//   withheld from you:      the caller lacks that namespace's read permission, so
//                           the backend omitted the field entirely
//
// A fourth state is global rather than per namespace: the principal holds reach in
// a namespace this console has no entry for. That is stated too, never rendered as
// absence of reach; dropping an unrecognized field silently is the defect above,
// generalized to every future resource family.

// Subject is whose reach is being described. It only affects hover copy, but the
// distinction is worth keeping: a key opens resources itself, while a role opens
// nothing until someone holds it.
export type Subject = "key" | "role";

export default function SelectorReach({
  reach,
  caps,
  subject,
}: {
  reach: PrincipalReach;
  caps: Capabilities;
  subject: Subject;
}) {
  return (
    <span className="reach-cell">
      {selectorNamespaces().map((ns) => (
        <span className="reach-line" key={ns.id}>
          <span className="reach-ns">{ns.noun}</span>
          <NamespaceReach
            ns={ns}
            selectors={reach[ns.field]}
            visible={caps[ns.readCap]}
            subject={subject}
          />
        </span>
      ))}
      {reach.unpresentedReach && (
        <span
          className="muted"
          title="This console has no display for that resource family. Upgrade the console to see it; the reach itself is in force."
        >
          + reach this console can&apos;t display
        </span>
      )}
    </span>
  );
}

// NamespaceReach is the three-state render for exactly one namespace.
function NamespaceReach({
  ns,
  selectors,
  visible,
  subject,
}: {
  ns: SelectorNamespace;
  selectors: string[];
  visible: boolean;
  subject: Subject;
}) {
  if (!visible) {
    // Withheld, NOT empty: the backend omits the field rather than sending an
    // empty list, so this must never render as "reaches nothing". Naming the
    // permission is what turns an apparent breakage into an answerable question.
    return (
      <span className="muted" title={`Requires the ${ns.readPermission} permission`}>
        Hidden
      </span>
    );
  }
  if (selectors.length === 0) {
    return (
      <span className="muted" title={noAccessHint(ns, subject)}>
        No {ns.noun} access
      </span>
    );
  }
  if (selectors.includes(BLANKET_SELECTOR)) {
    return <span className="tag">All {ns.plural}</span>;
  }
  const shown = selectors.slice(0, 2);
  const extra = selectors.length - shown.length;
  return (
    <span
      className="perm-summary"
      title={`${describeSelectors(selectors, ns)}\n${selectors.join("\n")}`}
    >
      {shown.map((sel) => (
        <span className="tag" key={sel}>
          {sel}
        </span>
      ))}
      {extra > 0 && <span className="muted">+{extra} more</span>}
    </span>
  );
}

function noAccessHint(ns: SelectorNamespace, subject: Subject): string {
  return subject === "key"
    ? `This key cannot reach any ${ns.noun}`
    : `Holders of this role cannot reach any ${ns.noun}`;
}
