// Structural guards for AgentGateway.tsx, read from source because the node
// type-stripping test runner does not resolve React .tsx components.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const SRC = readFileSync(new URL("./AgentGateway.tsx", import.meta.url), "utf8");
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

test("Top callers renders directly above Top models using usage.byKey", () => {
  const callersGate = CODE.indexOf("usage && usage.byKey.length > 0");
  const callersHeading = CODE.indexOf("<h2>Top callers ({range})</h2>");
  const modelsGate = CODE.indexOf("usage && usage.byModel.length > 0");
  const modelsHeading = CODE.indexOf("<h2>Top models ({range})</h2>");

  assert.ok(callersGate > 0, "Top callers must be gated on usage && usage.byKey.length > 0");
  assert.ok(callersHeading > callersGate, "Top callers heading must be inside its gate");
  assert.ok(modelsGate > callersHeading, "Top callers must render before Top models");
  assert.ok(modelsHeading > modelsGate, "Top models heading must be inside its gate");

  const section = CODE.slice(callersGate, modelsGate);
  assert.match(section, /usage\.byKey\.slice\(0,\s*10\)/);
  assert.match(section, /callerLabel\(\{\s*keyId:\s*k\.keyId,\s*actorId:\s*"",\s*authType:\s*"api_key"\s*\},\s*apiKeys\)/);
  assert.match(section, /revoked/);
  assert.match(section, /<th>Caller<\/th>/);
  assert.match(section, /<th>Requests<\/th>/);
  assert.match(section, /<th>Input tokens<\/th>/);
  assert.match(section, /<th>Output tokens<\/th>/);
  assert.match(section, /<th>Estimated USD<\/th>/);
  assert.match(section, /k\.hasUnpriced/);
  assert.match(section, /unpriced/);
});
