// The gRPC-to-HTTP seam. Run with `npm test`.
//
// The status table is checked against grpc-gateway's own table, copied here from
// the vendored runtime/errors.go (github.com/grpc-ecosystem/grpc-gateway/v2,
// HTTPStatusFromCode). If the gateway ever changed a mapping, the console's pages
// would have been reading the new status through REST; this test is where that
// divergence would have to be decided rather than inherited silently.

import test from "node:test";
import assert from "node:assert/strict";
import { BinaryWriter } from "@bufbuild/protobuf/wire";
import { errorInfoReason, httpStatusFromCode, retryDelaySeconds } from "./grpcstatus";

const GATEWAY: Record<string, [number, number]> = {
  OK: [0, 200],
  Canceled: [1, 499],
  Unknown: [2, 500],
  InvalidArgument: [3, 400],
  DeadlineExceeded: [4, 504],
  NotFound: [5, 404],
  AlreadyExists: [6, 409],
  PermissionDenied: [7, 403],
  ResourceExhausted: [8, 429],
  FailedPrecondition: [9, 400],
  Aborted: [10, 409],
  OutOfRange: [11, 400],
  Unimplemented: [12, 501],
  Internal: [13, 500],
  Unavailable: [14, 503],
  DataLoss: [15, 500],
  Unauthenticated: [16, 401],
};

test("every gRPC code maps to the gateway's HTTP status", () => {
  for (const [name, [code, status]] of Object.entries(GATEWAY)) {
    assert.equal(httpStatusFromCode(code), status, name);
  }
  // The gateway's default branch, for a code it does not know.
  assert.equal(httpStatusFromCode(99), 500);
});

function errorInfo(reason: string, domain = "jennah.alphaus.cloud"): Uint8Array {
  const w = new BinaryWriter();
  // Domain first on purpose: the reader must find `reason` wherever it sits.
  w.tag(2, 2).string(domain);
  w.tag(1, 2).string(reason);
  // A metadata map entry (field 3), which the reader has to skip.
  w.tag(3, 2).fork().tag(1, 2).string("k").tag(2, 2).string("v").join();
  return w.finish();
}

test("the ErrorInfo reason is read from the status details", () => {
  const details = [
    { type: "google.rpc.BadRequest", value: new Uint8Array([10, 0]) },
    { type: "google.rpc.ErrorInfo", value: errorInfo("TRIAL_EXPIRED") },
  ];
  assert.equal(errorInfoReason(details), "TRIAL_EXPIRED");
});

test("no ErrorInfo, or one that will not decode, yields no reason", () => {
  assert.equal(errorInfoReason([]), "");
  assert.equal(errorInfoReason([{ type: "google.rpc.BadRequest", value: new Uint8Array() }]), "");
  assert.equal(errorInfoReason([{ type: "google.rpc.ErrorInfo", value: new Uint8Array([10, 99]) }]), "");
  assert.equal(errorInfoReason([{ desc: {}, value: {} }]), "");
});

function retryInfo(seconds: number, nanos: number): Uint8Array {
  const w = new BinaryWriter();
  w.tag(1, 2).fork();
  if (seconds) w.tag(1, 0).int64(seconds);
  if (nanos) w.tag(2, 0).int32(nanos);
  w.join();
  return w.finish();
}

test("the RetryInfo delay is read and rounded up to whole seconds", () => {
  const details = [
    { type: "google.rpc.ErrorInfo", value: errorInfo("QUERY_RATE_LIMITED") },
    { type: "google.rpc.RetryInfo", value: retryInfo(0, 200_000_000) },
  ];
  assert.equal(retryDelaySeconds(details), 1);
  assert.equal(retryDelaySeconds([{ type: "google.rpc.RetryInfo", value: retryInfo(3, 0) }]), 3);
});

test("no RetryInfo yields no delay", () => {
  assert.equal(retryDelaySeconds([]), 0);
  assert.equal(retryDelaySeconds([{ type: "google.rpc.ErrorInfo", value: errorInfo("X") }]), 0);
});
