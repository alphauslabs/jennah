// sortMapKeys puts a response's JSON map keys in the order the REST gateway
// rendered them.
//
// Go's protojson (what the gateway used) writes every map, and every
// google.protobuf.Struct, with its keys sorted. Over gRPC the SDK receives maps in
// wire order, which Go's binary encoder does not fix, so two reads of the same
// row could list its columns in different orders. The console renders some maps
// by iterating them (columns a schema did not predict, tags, a node's
// properties, an approval's payload), so without this a view could reorder
// itself between two identical answers.
//
// Only maps and Structs are sorted. A message's own fields keep the order toJson
// gives them, since that is an order no view iterates and the gateway's was
// field-number order anyway.
//
// Pure, with no server-only import, so the test runner can load it.

import type { DescField, DescMessage } from "@bufbuild/protobuf";

type Json = unknown;

const STRUCTURAL = new Set(["google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue"]);

function sortedObject(o: Record<string, Json>, value: (v: Json) => Json): Record<string, Json> {
  const out: Record<string, Json> = {};
  for (const k of Object.keys(o).sort()) out[k] = value(o[k]);
  return out;
}

// A Struct, Value or ListValue is arbitrary JSON: every object in it is a map.
function sortDeep(v: Json): Json {
  if (Array.isArray(v)) return v.map(sortDeep);
  if (v !== null && typeof v === "object") return sortedObject(v as Record<string, Json>, sortDeep);
  return v;
}

function sortMessage(desc: DescMessage, v: Json): Json {
  if (STRUCTURAL.has(desc.typeName)) return sortDeep(v);
  if (v === null || typeof v !== "object" || Array.isArray(v)) return v;
  const o = v as Record<string, Json>;
  for (const f of desc.fields) {
    const key = f.jsonName in o ? f.jsonName : f.name in o ? f.name : undefined;
    if (key !== undefined) o[key] = sortField(f, o[key]);
  }
  return o;
}

function sortField(f: DescField, v: Json): Json {
  switch (f.fieldKind) {
    case "map": {
      if (v === null || typeof v !== "object" || Array.isArray(v)) return v;
      const message = f.mapKind === "message" ? f.message : undefined;
      return sortedObject(v as Record<string, Json>, (x) => (message ? sortMessage(message, x) : x));
    }
    case "list":
      return f.listKind === "message" && Array.isArray(v) ? v.map((x) => sortMessage(f.message, x)) : v;
    case "message":
      return sortMessage(f.message, v);
    default:
      return v;
  }
}

export function sortMapKeys(desc: DescMessage, json: Json): Json {
  return sortMessage(desc, json);
}

// enumName returns a proto enum value as its JSON name, or `fallback` when the
// value is not a name. The SDK renders a value it does not know (one the
// platform added after this console's SDK was cut) as its NUMBER, and pages
// that format enum names with string methods would throw on it: an older SDK
// rendered PROVIDER_RIPPLE as 3 and the settings page crashed on
// `provider.replace`. A name survives untouched; anything else becomes the
// fallback, so a new value degrades to "unknown" instead of an error page.
export function enumName(v: unknown, fallback: string): string {
  return typeof v === "string" && v !== "" ? v : fallback;
}
