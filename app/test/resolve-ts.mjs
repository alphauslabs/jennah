// A module resolve hook for `npm test`.
//
// Node runs the app's TypeScript directly (it strips the types itself, which the
// test script asks for with --experimental-strip-types; unflagged from node 22.18
// but still required below it, and accepted either way, so the one script works on
// both), but it does not implement the BUNDLER'S resolution: the app's modules import each other
// without a file extension (`import { PERMISSIONS } from "./perms"`), which is what
// Next resolves and node does not. This hook supplies exactly that one rule and
// nothing else, so a test can import the real module rather than a copy of it.
//
// Deliberately not a test framework, and deliberately not a build step: the app has
// neither, and the value of these tests is not worth a second toolchain to keep in
// step with the first.
export async function resolve(specifier, context, next) {
  const relative = specifier.startsWith("./") || specifier.startsWith("../");
  if (relative && !/\.[cm]?[jt]sx?$/.test(specifier)) {
    try {
      return await next(`${specifier}.ts`, context);
    } catch {
      // Not a .ts module after all; fall through to the default resolution so the
      // real error is the one node reports.
    }
  }
  return next(specifier, context);
}
