// Structural guards for RemoteGateways.tsx, read from source because the node
// type-stripping test runner does not resolve React .tsx components.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const SRC = readFileSync(new URL("./RemoteGateways.tsx", import.meta.url), "utf8");
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
const CSS = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

test("RemoteGateways hides revoked tokens by default with a toggle to show them", () => {
  assert.match(CODE, /const\s+\[showRevoked,\s*setShowRevoked\]\s*=\s*useState\(false\);/);
  assert.match(CODE, /const\s+revokedCount\s*=\s*tokens\.length\s*-\s*active;/);
  assert.match(CODE, /const\s+visibleTokens\s*=\s*visibleGatewayTokens\(tokens,\s*showRevoked\);/);
  assert.match(CODE, /visibleTokens\.map\(/);
  assert.doesNotMatch(CODE, /tokens\.map\(\(t\)\s*=>/);
});

test("RemoteGateways renders the revoked toggle bar, empty-active message, and CSS rule", () => {
  assert.match(CODE, /revokedCount\s*>\s*0\s*&&\s*\(\s*<div\s+className="gw-list-bar">/);
  assert.match(CODE, /aria-pressed=\{showRevoked\}/);
  assert.match(CODE, /onClick=\{\(\)\s*=>\s*setShowRevoked\(\(s\)\s*=>\s*!s\)\}/);
  assert.match(CODE, /\{showRevoked\s*\?\s*"Hide"\s*:\s*"Show"\}\s+revoked\s+\(\{revokedCount\}\)/);
  assert.match(CODE, /visibleTokens\.length\s*===\s*0\s*\?\s*\(\s*<p\s+className="muted">/);
  assert.match(
    CSS,
    /\.gw-list-bar\s*\{[^}]*display:\s*flex;[^}]*justify-content:\s*flex-end;[^}]*align-items:\s*center;[^}]*margin-bottom:\s*10px;/,
  );
});

test("RemoteGateways renders GatewayTopology above the guide and token table", () => {
  assert.match(CODE, /import\s+GatewayTopology\s+from\s+"@\/components\/GatewayTopology";/);
  const topoIdx = CODE.indexOf("<GatewayTopology");
  const guideIdx = CODE.indexOf("showRemoteGatewayGuide(tokens, loadFailed)");
  assert.ok(topoIdx > 0, "GatewayTopology must be rendered");
  assert.ok(guideIdx > topoIdx, "GatewayTopology must render before setup guide");
});

test("RemoteGateways shows the Version column only when at least one inline gateway reports a version", () => {
  assert.match(CODE, /const\s+hasVersion\s*=\s*visibleTokens\.some\(\(t\)\s*=>\s*t\.kind\s*!==\s*"otlp"\s*&&\s*Boolean\(t\.lastSeenVersion\)\);/);
  assert.match(CODE, /\{hasVersion\s*&&\s*<th>Version<\/th>\}/);
  assert.match(CODE, /t\.kind\s*!==\s*"otlp"\s*&&\s*t\.lastSeenVersion\s*\?\s*<code>\{formatGatewayVersion\(t\.lastSeenVersion\)\}<\/code>\s*:\s*""/);
});
