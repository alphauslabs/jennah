// The translation between the platform's gRPC answers and the HTTP answers the
// console was built against.
//
// The console reached the platform through the REST gateway until it moved onto
// the SDK, and its pages branch on the HTTP status (403 for a missing permission,
// 404 for a scope out of reach, 501 for an operator a region does not implement,
// and so on). The gateway derived each of those from a gRPC code with its own
// fixed table. Reproducing that table here, rather than rewriting every branch in
// gRPC terms, is what lets the transport change underneath the pages without any
// page reading an answer differently.
//
// Pure, with no server-only import, so the test runner can load it.

import { BinaryReader, WireType } from "@bufbuild/protobuf/wire";

// httpStatusFromCode is grpc-gateway v2's runtime.HTTPStatusFromCode, value for
// value. The gateway's default error handler is the one the proxy runs (it
// installs none of its own), so these are exactly the statuses a page saw.
export function httpStatusFromCode(code: number): number {
  switch (code) {
    case 0: // OK
      return 200;
    case 1: // Canceled
      return 499;
    case 2: // Unknown
      return 500;
    case 3: // InvalidArgument
      return 400;
    case 4: // DeadlineExceeded
      return 504;
    case 5: // NotFound
      return 404;
    case 6: // AlreadyExists
      return 409;
    case 7: // PermissionDenied
      return 403;
    case 16: // Unauthenticated
      return 401;
    case 8: // ResourceExhausted
      return 429;
    case 9: // FailedPrecondition: deliberately not 412, as in the gateway
      return 400;
    case 10: // Aborted
      return 409;
    case 11: // OutOfRange
      return 400;
    case 12: // Unimplemented
      return 501;
    case 13: // Internal
      return 500;
    case 14: // Unavailable
      return 503;
    case 15: // DataLoss
      return 500;
    default:
      return 500;
  }
}

// A status detail as the SDK hands it back from a gRPC answer: the detail's
// fully-qualified type name and its serialized bytes.
export interface WireDetail {
  type: string;
  value: Uint8Array;
}

// errorInfoReason returns the `reason` of the first google.rpc.ErrorInfo among a
// status's details, or "". This is the same ErrorInfo the gateway rendered into
// its JSON error body, where the console used to read it.
//
// Decoded by hand because ErrorInfo's `reason` is field 1, a string, and pulling
// in the googleapis descriptors to read one string would be a dependency for
// nothing. Other fields are skipped by wire type, so a later ErrorInfo field the
// console does not know cannot break the read.
export function errorInfoReason(details: readonly unknown[]): string {
  for (const d of details) {
    const w = d as Partial<WireDetail>;
    if (w?.type !== "google.rpc.ErrorInfo" || !(w.value instanceof Uint8Array)) continue;
    try {
      const r = new BinaryReader(w.value);
      while (r.pos < r.len) {
        const [field, wireType] = r.tag();
        if (field === 1 && wireType === WireType.LengthDelimited) return r.string();
        r.skip(wireType);
      }
    } catch {
      // A detail that will not decode carries no reason we can trust.
    }
    return "";
  }
  return "";
}

// retryDelaySeconds returns the retry delay of the first google.rpc.RetryInfo
// among a status's details, rounded up to whole seconds, or 0 when there is none.
// The platform attaches one to a query refused by the per-second rate limit
// (add-free-tier), so the console can say when to try again.
//
// Decoded by hand for the same reason as errorInfoReason: RetryInfo is field 1, a
// google.protobuf.Duration message, whose seconds (field 1) and nanos (field 2) are
// varints.
export function retryDelaySeconds(details: readonly unknown[]): number {
  for (const d of details) {
    const w = d as Partial<WireDetail>;
    if (w?.type !== "google.rpc.RetryInfo" || !(w.value instanceof Uint8Array)) continue;
    try {
      const r = new BinaryReader(w.value);
      while (r.pos < r.len) {
        const [field, wireType] = r.tag();
        if (field === 1 && wireType === WireType.LengthDelimited) {
          const dur = new BinaryReader(r.bytes());
          let seconds = 0;
          let nanos = 0;
          while (dur.pos < dur.len) {
            const [f, t] = dur.tag();
            if (f === 1 && t === WireType.Varint) seconds = Number(dur.int64());
            else if (f === 2 && t === WireType.Varint) nanos = dur.int32();
            else dur.skip(t);
          }
          return Math.max(0, Math.ceil(seconds + nanos / 1e9));
        }
        r.skip(wireType);
      }
    } catch {
      // A detail that will not decode carries no delay we can trust.
    }
    return 0;
  }
  return 0;
}
