import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { ossExtensions } from "./oss";

test("ossExtensions exposes empty default slots", () => {
  assert.deepEqual(ossExtensions.banners, []);
  assert.deepEqual(ossExtensions.navItems, []);
  assert.deepEqual(ossExtensions.loginProviders, []);
  assert.equal(ossExtensions.billingHref, undefined);
  assert.equal(ossExtensions.gatewayDisabledCard, undefined);
});

test("core OSS console files contain no direct proprietary UI imports or links", () => {
  const coreFiles = [
    "../components/AppShell.tsx",
    "../app/login/page.tsx",
    "../components/FormationModel.tsx",
    "../components/Datasets.tsx",
  ];
  const forbidden = [
    "TrialBanner",
    "RippleSignIn",
    "BindMarketplace",
    "OverageCap",
    "GuardrailEvents",
    'href="/billing"',
    'href="/managed-agents"',
  ];
  for (const rel of coreFiles) {
    const src = readFileSync(new URL(rel, import.meta.url), "utf8");
    for (const token of forbidden) {
      assert.ok(
        !src.includes(token),
        `${rel} must not reference ${token} directly; use @/extensions instead`,
      );
    }
  }
});
