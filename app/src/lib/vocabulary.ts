// The memory vocabulary as the console models it: the shapes, the
// presence-preserving normalizer, and the state a level is in.
//
// Pure on purpose. `backend.ts` holds the fetch layer and cannot be unit-tested
// (the test runner strips types rather than compiling, and BackendError uses
// constructor parameter properties), while the logic worth testing here is all
// about which of several states a response means. That logic belongs on this side
// of the line.

// pick reads a field under either the protojson camelCase spelling or the proto
// snake_case one, so a response from either marshaler normalizes the same way.
function pick<T>(o: Record<string, unknown>, camel: string, snake: string, fallback: T): T {
  const v = o[camel] ?? o[snake];
  return (v ?? fallback) as T;
}

// One entity class: a kind of thing memory formation may classify an entity as.
//
// The description is NOT documentation. It is supplied to the extraction model
// beside the name and is the primary signal separating classes whose names do not
// speak for themselves, so any rendering that drops it hides the part that decides
// the result.
export type EntityClass = {
  name: string;
  description: string;
};

// One (source, target) pair a relation type is expected to hold between.
// ADVISORY: the platform validates nothing against it.
export type RelationSignature = {
  sourceClass: string;
  targetClass: string;
};

export type RelationType = {
  name: string;
  description: string;
  signatures: RelationSignature[];
};

export type MemoryVocabulary = {
  entityClasses: EntityClass[];
  relationTypes: RelationType[];
};

// MemoryVocabularyView is a read of one level, and BOTH fields are independently
// optional because their PRESENCE is the answer.
//
//   declaration undefined          -> this level declares nothing
//   declaration present, 0 classes -> declared EMPTY: classification off here
//   resolved    undefined          -> nothing classifies here
//
// Defaulting either to an empty object would collapse "declares nothing" into
// "declares nothing useful", which are opposite states: the first inherits and the
// second turns classification off. Nothing in this module may substitute {} for a
// missing field.
export type MemoryVocabularyView = {
  declaration?: MemoryVocabulary;
  resolved?: MemoryVocabulary;
};

function normalizeEntityClass(v: unknown): EntityClass {
  const o = (v ?? {}) as Record<string, unknown>;
  return {
    name: String(pick(o, "name", "name", "")),
    description: String(pick(o, "description", "description", "")),
  };
}

function normalizeRelationType(v: unknown): RelationType {
  const o = (v ?? {}) as Record<string, unknown>;
  const sigs = pick<unknown[]>(o, "signatures", "signatures", []);
  return {
    name: String(pick(o, "name", "name", "")),
    description: String(pick(o, "description", "description", "")),
    signatures: sigs.map((s) => {
      const so = (s ?? {}) as Record<string, unknown>;
      return {
        sourceClass: String(pick(so, "sourceClass", "source_class", "")),
        targetClass: String(pick(so, "targetClass", "target_class", "")),
      };
    }),
  };
}

// normalizeVocabulary maps a PRESENT vocabulary message. The caller decides
// presence; this never invents one.
export function normalizeVocabulary(v: unknown): MemoryVocabulary {
  const o = (v ?? {}) as Record<string, unknown>;
  return {
    entityClasses: pick<unknown[]>(o, "entityClasses", "entity_classes", []).map(normalizeEntityClass),
    relationTypes: pick<unknown[]>(o, "relationTypes", "relation_types", []).map(normalizeRelationType),
  };
}

// vocabularyViewFrom maps a GetMemoryVocabulary response, PRESERVING the presence
// of each half.
//
// Exported because presence is the whole contract of this surface and deserves to
// be testable on its own: every rendering downstream branches on which of the two
// fields is there. Presence is tested explicitly rather than by truthiness,
// because a declared-EMPTY vocabulary arrives as an object carrying no classes,
// and every shorter idiom (`j.declaration ? ... : undefined`, `?? {}`) either
// drops it or invents one. Those are precisely the two ways to collapse states
// that mean opposite things.
export function vocabularyViewFrom(j: unknown): MemoryVocabularyView {
  const o = ((j ?? {}) as Record<string, unknown>) ?? {};
  const view: MemoryVocabularyView = {};
  if (o.declaration != null) view.declaration = normalizeVocabulary(o.declaration);
  if (o.resolved != null) view.resolved = normalizeVocabulary(o.resolved);
  return view;
}


// VocabularyState is which of the distinguishable situations a level is in.
//
// Four of them render as "no entity classes" and they mean different things, so
// the console names them in words rather than leaving a reader to infer from an
// empty table. `withheld` is the fifth and never reaches the platform: the read
// capability gates the fetch.
//
//   withheld   the caller may not read this level's vocabulary
//   declared   this level declares a vocabulary, and it is what resolves
//   inherited  this level declares nothing and resolves the enterprise default
//   off        this level declares an EMPTY vocabulary: classification is off
//   none       this level declares nothing and nothing resolves anywhere
//
// `off` and `none` are the pair most easily conflated and the most consequential
// to conflate: the first is a deliberate choice to stop classifying one scope, the
// second is an enterprise that never configured the feature.
export type VocabularyState = "withheld" | "declared" | "inherited" | "off" | "none";

// vocabularyStateOf classifies a read. `canRead` is the caller's capability, and
// is separate from the response because a withheld level has no response at all.
export function vocabularyStateOf(
  view: MemoryVocabularyView | undefined,
  canRead: boolean,
): VocabularyState {
  if (!canRead || view === undefined) return "withheld";
  if (view.declaration !== undefined) {
    // Emptiness is defined by ENTITY CLASSES ALONE, matching the platform: a
    // declaration carrying only relation types constrains nothing and resolves to
    // nothing, so calling it "declared" here would describe a level as
    // classifying when the platform has already decided it does not.
    return view.declaration.entityClasses.length === 0 ? "off" : "declared";
  }
  return view.resolved !== undefined ? "inherited" : "none";
}

// vocabularyIsEmpty reports whether a vocabulary is the EMPTY one. Entity classes
// alone, for the reason above.
export function vocabularyIsEmpty(v: MemoryVocabulary): boolean {
  return v.entityClasses.length === 0;
}

// VocabularyChange is one difference a declaration would make, for the review a
// caller sees before a replacing write is applied.
export type VocabularyChange = {
  op: "added" | "removed" | "changed";
  kind: "class" | "relation";
  name: string;
  detail?: string;
};

// diffVocabulary reports what declaring `next` would change at a level that
// currently declares `current`.
//
// It diffs against the DECLARATION, never against what resolves. At a scope
// declaring its first override the resolution is the enterprise's vocabulary, and
// diffing against that would report every inherited class as dropped when the
// scope had no declaration to drop from.
//
// An absent current declaration means everything in `next` is an addition.
export function diffVocabulary(
  current: MemoryVocabulary | undefined,
  next: MemoryVocabulary,
): VocabularyChange[] {
  const out: VocabularyChange[] = [];

  const curClasses = new Map((current?.entityClasses ?? []).map((c) => [c.name, c]));
  for (const c of next.entityClasses) {
    const prev = curClasses.get(c.name);
    if (!prev) out.push({ op: "added", kind: "class", name: c.name });
    else if (prev.description !== c.description) {
      out.push({ op: "changed", kind: "class", name: c.name, detail: "description changed" });
    }
    curClasses.delete(c.name);
  }
  for (const name of [...curClasses.keys()].sort()) {
    out.push({ op: "removed", kind: "class", name });
  }

  const curRelations = new Map((current?.relationTypes ?? []).map((r) => [r.name, r]));
  for (const r of next.relationTypes) {
    const prev = curRelations.get(r.name);
    if (!prev) {
      out.push({ op: "added", kind: "relation", name: r.name });
    } else {
      const what: string[] = [];
      if (prev.description !== r.description) what.push("description changed");
      if (signatureLabel(prev.signatures) !== signatureLabel(r.signatures)) {
        what.push("signatures changed");
      }
      if (what.length > 0) {
        out.push({ op: "changed", kind: "relation", name: r.name, detail: what.join(", ") });
      }
    }
    curRelations.delete(r.name);
  }
  for (const name of [...curRelations.keys()].sort()) {
    out.push({ op: "removed", kind: "relation", name });
  }

  return out;
}

// signatureLabel renders a relation type's signatures as one comparable string,
// also used as the cell the console shows.
export function signatureLabel(sigs: RelationSignature[]): string {
  return sigs.map((s) => `${s.sourceClass} > ${s.targetClass}`).join(", ");
}

// classNames lists a vocabulary's entity class names, for a sentence that has to
// name what a scope inherits rather than merely say that it does.
export function classNames(v: MemoryVocabulary): string[] {
  return v.entityClasses.map((c) => c.name);
}

// VocabularyStatus is what the console says about a level, in words.
//
// The prose lives here rather than in the component because it IS the feature:
// four of these situations render as "no entity classes", and which one a reader
// is looking at is carried by this sentence and nothing else. A test can assert
// four different sentences; it cannot assert that a table looked right.
export type VocabularyStatus = {
  state: VocabularyState;
  // headline says what this level does. One sentence, always present.
  headline: string;
  // detail adds the consequence where the headline alone would leave a reader
  // guessing. Absent where the headline is the whole answer.
  detail?: string;
};

// vocabularyStatusOf phrases a level's state.
//
// `enterprise` is the enterprise-level view, needed only at a scope and only to
// NAME what is inherited: a scope's own response carries the inherited classes in
// `resolved` but does not say where they came from.
export function vocabularyStatusOf(
  view: MemoryVocabularyView | undefined,
  canRead: boolean,
  opts: { scopeId?: string; enterprise?: MemoryVocabularyView } = {},
): VocabularyStatus {
  const state = vocabularyStateOf(view, canRead);
  const atScope = opts.scopeId !== undefined;

  switch (state) {
    case "withheld":
      return {
        state,
        headline: "You do not have permission to read the memory vocabulary.",
        detail: "Reading it requires agent.vocabulary:read.",
      };

    case "declared": {
      const n = view!.declaration!.entityClasses.length;
      return {
        state,
        headline: atScope
          ? `This scope declares its own vocabulary of ${plural(n, "entity class", "entity classes")}.`
          : `This enterprise declares a vocabulary of ${plural(n, "entity class", "entity classes")}.`,
        detail: atScope
          ? "It replaces the enterprise default for this scope, rather than adding to it."
          : "It is the default for every scope that declares none of its own.",
      };
    }

    case "inherited": {
      const inheritedFrom = opts.enterprise?.declaration ?? opts.enterprise?.resolved;
      const named = inheritedFrom ? classNames(inheritedFrom) : [];
      return {
        state,
        headline: "This scope declares nothing and inherits the enterprise default.",
        detail:
          named.length > 0
            ? `It classifies against ${named.join(", ")}.`
            : "Memory formed here is classified against the enterprise's vocabulary.",
      };
    }

    case "off":
      return {
        state,
        headline: atScope
          ? "Classification is turned off for this scope."
          : "Classification is turned off for this enterprise.",
        detail:
          "It declares an empty vocabulary, which is not the same as declaring none: " +
          "entities formed here are stored untyped, and nothing is inherited.",
      };

    case "none":
      return {
        state,
        headline: atScope
          ? "Nothing classifies memory formed for this scope."
          : "This enterprise declares no vocabulary.",
        detail: atScope
          ? "This scope declares none, and neither does the enterprise, so entities are stored untyped."
          : "No scope inherits a default, so entities are stored untyped unless a scope declares its own.",
      };
  }
}

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}
