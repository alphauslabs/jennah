// Guards on the Claude API formation model in the console
// (add-byo-anthropic-formation-model): the API key passes through the BFF to the
// platform and is kept, logged and rendered nowhere.
//
// A route handler imports `next/server` and the backend client imports
// `server-only`, neither of which resolves under plain node, so these read the
// source, in the same spirit as the approvals route tests. The properties are
// structural: where the key may flow, and where it may not.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const strip = (s: string) => s.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
const ROUTE = strip(readFileSync(new URL("./route.ts", import.meta.url), "utf8"));
const BACKEND = strip(readFileSync(new URL("../../../lib/backend.ts", import.meta.url), "utf8"));
const FORM = strip(readFileSync(new URL("../../../components/FormationModel.tsx", import.meta.url), "utf8"));

function body(src: string, start: string): string {
  const from = src.indexOf(start);
  assert.ok(from >= 0, `${start} not found`);
  const rest = src.slice(from);
  return rest.slice(0, rest.indexOf("\n}\n"));
}

test("the route accepts the anthropic provider and passes the key and geography through", () => {
  assert.match(ROUTE, /v === "anthropic"/);
  assert.match(ROUTE, /apiKey: str\("apiKey"\)/);
  assert.match(ROUTE, /inferenceGeo: str\("inferenceGeo"\)/);
});

test("the route logs nothing and answers with the platform's model, never the request", () => {
  assert.doesNotMatch(ROUTE, /console\./, "the formation-model route writes to the console");
  const put = body(ROUTE, "export async function PUT");
  // The success answer is the model the platform returned; nothing echoes the body.
  assert.match(put, /return NextResponse\.json\(\{ model \}\)/);
  assert.doesNotMatch(put, /NextResponse\.json\([^)]*body/);
});

test("the backend client sends a key only when one was entered", () => {
  const ab = body(BACKEND, "export function anthropicBody");
  assert.match(ab, /if \(m\.apiKey\) out\.apiKey = m\.apiKey;/);
  assert.match(body(BACKEND, "export async function setFormationModel"), /model\.anthropic = anthropicBody\(m\)/);
});

test("nothing read back from the platform can carry a key", () => {
  const norm = body(BACKEND, "function normalizeFormationModel");
  assert.match(norm, /apiKeyHint: a \? pick\(a, "apiKeyHint", "api_key_hint", ""\)/);
  assert.doesNotMatch(norm, /"apiKey"|"api_key"/, "the read path reads a key field");
  const iface = body(BACKEND, "export interface FormationModel {");
  assert.doesNotMatch(iface, /\bapiKey:/, "the read model has a key field");
});

test("the form's key field is masked, never pre-filled, and cleared after every save", () => {
  assert.match(FORM, /type="password" value=\{form\.apiKey\}/);
  assert.match(FORM, /autoComplete="off"/);
  assert.match(FORM, /apiKey: "",\n\s+thinkingLevel: current\?\.thinkingLevel/, "the key starts filled from something");
  const save = body(FORM, "  async function save(");
  assert.match(save, /finally \{\s*\n\s*setForm\(\(f\) => \(\{ \.\.\.f, apiKey: "" \}\)\);/, "the key is not cleared in finally");
  assert.doesNotMatch(FORM, /console\./);
});

test("the key is optional only while a Claude API key is stored", () => {
  assert.match(FORM, /const keyStored = current\?\.provider === "anthropic" && current\.apiKeyHint !== "";/);
  assert.match(FORM, /required=\{!keyStored\}/);
});

test("vertex stays out of the provider choice", () => {
  const choice = FORM.slice(FORM.indexOf('role="radiogroup"'), FORM.indexOf("1. Grant access"));
  assert.match(choice, /\["bedrock", "Amazon Bedrock"/);
  assert.match(choice, /\["anthropic", "Claude API"/);
  assert.doesNotMatch(choice, /"vertex"\s*,\s*"/);
});

test("with no model set, no provider reads as chosen", () => {
  assert.match(FORM, /useState<FormationProvider \| null>\(current\?\.provider \?\? null\)/,
    "the provider choice starts on a provider when none is set");
  assert.match(FORM, /\{current \? "Provider" : "Use your own model on"\}/, "the choice has no label saying it is a setup choice");
  // The setup steps appear only once a provider is picked.
  assert.match(FORM, /\{provider !== null && \(\s*<div>\s*<h3[^>]*>1\. Grant access/);
  assert.match(FORM, /checked=\{provider === p\}[\s\S]{0,120}autoComplete="off"/, "a browser may restore a radio on reload");
});

test("the settings page remounts the section when the stored model changes", () => {
  const PAGE = strip(readFileSync(new URL("../../(console)/settings/page.tsx", import.meta.url), "utf8"));
  assert.match(PAGE, /<FormationModel key=\{modelKey\}/);
  assert.match(PAGE, /view\.model \? `\$\{view\.model\.provider\}:\$\{view\.model\.updateTime\}` : "none"/);
});

test("the section stays busy until the re-read after a save or remove lands", () => {
  assert.match(FORM, /const \[refreshing, startRefresh\] = useTransition\(\);/);
  assert.match(FORM, /const working = busy !== "" \|\| refreshing;/);
  // Both refreshes run as the transition, never as a bare router.refresh().
  assert.equal((FORM.match(/startRefresh\(\(\) => router\.refresh\(\)\)/g) ?? []).length, 2);
  assert.doesNotMatch(FORM.replace(/startRefresh\(\(\) => router\.refresh\(\)\)/g, ""), /router\.refresh\(\)/);
  // No control is enabled by `busy` alone, which clears before the re-read lands.
  assert.doesNotMatch(FORM, /disabled=\{busy !== ""\}/);
  assert.match(FORM, /"Saved\. Updating…"/);
  assert.match(FORM, /"Removed\. Updating…"/);
});

test("the route and backend client support openai_compatible with write-only keys", () => {
  assert.match(ROUTE, /v === "openai_compatible"/);
  assert.match(ROUTE, /baseUrl: str\("baseUrl"\)/);
  const ob = body(BACKEND, "export function openAICompatibleBody");
  assert.match(ob, /if \(m\.apiKey\) out\.apiKey = m\.apiKey;/);
  assert.match(body(BACKEND, "export async function setFormationModel"), /model\.openaiCompatible = openAICompatibleBody\(m\)/);
  const choice = FORM.slice(FORM.indexOf('role="radiogroup"'), FORM.indexOf("1. Grant access"));
  assert.match(choice, /\["openai_compatible", "OpenAI-compatible"/);
});
