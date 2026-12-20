import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  isLoginProviderEnabled,
  parseBoolFlag,
  resolveLoginProviders,
} from "./authproviders";

test("parseBoolFlag respects defaults and explicit true/false strings", () => {
  assert.equal(parseBoolFlag(undefined, true), true);
  assert.equal(parseBoolFlag("", true), true);
  assert.equal(parseBoolFlag("   ", false), false);
  assert.equal(parseBoolFlag("false", true), false);
  assert.equal(parseBoolFlag("0", true), false);
  assert.equal(parseBoolFlag("no", true), false);
  assert.equal(parseBoolFlag("FALSE", true), false);
  assert.equal(parseBoolFlag("true", false), true);
  assert.equal(parseBoolFlag("1", false), true);
  assert.equal(parseBoolFlag("yes", false), true);
  assert.equal(parseBoolFlag("unrecognized", true), true);
  assert.equal(parseBoolFlag("unrecognized", false), false);
});

test("resolveLoginProviders enables Google and GitHub by default and Microsoft/OIDC only when opted in", () => {
  const defaults = resolveLoginProviders({});
  assert.deepEqual(defaults, {
    googleEnabled: true,
    githubEnabled: true,
    microsoftEnabled: false,
    oidcEnabled: false,
    oidcLabel: "SSO (OIDC)",
  });
  assert.equal(isLoginProviderEnabled(defaults, "google"), true);
  assert.equal(isLoginProviderEnabled(defaults, "github"), true);
  assert.equal(isLoginProviderEnabled(defaults, "microsoft"), false);
  assert.equal(isLoginProviderEnabled(defaults, "oidc"), false);
  assert.equal(isLoginProviderEnabled(defaults, "other"), false);
});

test("resolveLoginProviders enables Microsoft when MICROSOFT_ENABLED is true", () => {
  const cfg = resolveLoginProviders({ MICROSOFT_ENABLED: "true" });
  assert.equal(cfg.microsoftEnabled, true);
  assert.equal(isLoginProviderEnabled(cfg, "microsoft"), true);
});

test("resolveLoginProviders hides Google and GitHub when disabled for OIDC-only deployments", () => {
  const dexOnly = resolveLoginProviders({
    GOOGLE_ENABLED: "false",
    GITHUB_ENABLED: "0",
    OIDC_ENABLED: "true",
    OIDC_LABEL: "  Local SSO (Dex)  ",
  });
  assert.deepEqual(dexOnly, {
    googleEnabled: false,
    githubEnabled: false,
    microsoftEnabled: false,
    oidcEnabled: true,
    oidcLabel: "Local SSO (Dex)",
  });
  assert.equal(isLoginProviderEnabled(dexOnly, "google"), false);
  assert.equal(isLoginProviderEnabled(dexOnly, "github"), false);
  assert.equal(isLoginProviderEnabled(dexOnly, "microsoft"), false);
  assert.equal(isLoginProviderEnabled(dexOnly, "oidc"), true);
});

test("ProviderButtons, login page, and login route wire googleEnabled, githubEnabled, and microsoftEnabled", () => {
  const buttons = readFileSync(new URL("../components/ProviderButtons.tsx", import.meta.url), "utf8");
  const page = readFileSync(new URL("../app/login/page.tsx", import.meta.url), "utf8");
  const route = readFileSync(new URL("../app/api/auth/login/route.ts", import.meta.url), "utf8");

  assert.match(buttons, /googleEnabled\s*\?\s*link\("google"/);
  assert.match(buttons, /githubEnabled\s*\?\s*link\("github"/);
  assert.match(buttons, /microsoftEnabled\s*\?\s*link\("microsoft"/);
  assert.match(page, /googleEnabled=\{cfg\.googleEnabled\}/);
  assert.match(page, /githubEnabled=\{cfg\.githubEnabled\}/);
  assert.match(page, /microsoftEnabled=\{cfg\.microsoftEnabled\}/);
  assert.match(page, /provider_disabled/);
  assert.match(route, /isLoginProviderEnabled\(cfg,\s*provider\)/);
  assert.match(route, /error=provider_disabled/);
});
