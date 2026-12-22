import test from "node:test";
import assert from "node:assert/strict";
import {
  SIDEBAR_COOKIE_MAX_AGE,
  SIDEBAR_COOKIE_NAME,
  parseSidebarCollapsed,
  serializeSidebarCookie,
} from "./sidebar";

test("parseSidebarCollapsed treats only '1' as collapsed", () => {
  assert.equal(parseSidebarCollapsed("1"), true);
  assert.equal(parseSidebarCollapsed("0"), false);
  assert.equal(parseSidebarCollapsed(""), false);
  assert.equal(parseSidebarCollapsed(undefined), false);
  assert.equal(parseSidebarCollapsed("true"), false);
});

test("serializeSidebarCookie encodes state, max-age, SameSite, and optional Secure", () => {
  assert.equal(
    serializeSidebarCookie(true, false),
    `${SIDEBAR_COOKIE_NAME}=1; Path=/; Max-Age=${SIDEBAR_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeSidebarCookie(false, true),
    `${SIDEBAR_COOKIE_NAME}=0; Path=/; Max-Age=${SIDEBAR_COOKIE_MAX_AGE}; SameSite=Lax; Secure`,
  );
});
