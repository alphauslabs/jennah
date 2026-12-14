// Registers the extensionless-import resolve hook (see resolve-ts.mjs) in the
// loader thread. Passed to node with --import so it is in place before any test file
// is loaded, and inherited by the child process the test runner spawns per file.
import { register } from "node:module";

register("./resolve-ts.mjs", import.meta.url);
