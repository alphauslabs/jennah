// Single-value in-memory TTL cache with in-flight coalescing.
//
// Used for public operator-level discovery metadata (such as GET /v1/locations)
// that carries no tenant data and changes only when the operator updates
// platform configuration. Errors are never cached.
export class TtlCache<T> {
  private readonly ttlMs: number;
  private readonly now: () => number;
  private readonly shouldRetryFollower: (err: unknown) => boolean;
  private entry: { value: T; expiresAt: number } | null = null;
  private inFlight: Promise<T> | null = null;
  private generation = 0;

  constructor(
    ttlMs: number,
    opts?: {
      now?: () => number;
      // Optional predicate for caller-specific leader failures (e.g. a 401 from
      // one caller's expired token). When true, waiting followers retry once
      // with their own loader instead of failing together; for shared backend
      // outages (5xx/timeout) it returns false to avoid a thundering herd.
      shouldRetryFollower?: (err: unknown) => boolean;
    },
  ) {
    this.ttlMs = ttlMs;
    this.now = opts?.now ?? Date.now;
    this.shouldRetryFollower = opts?.shouldRetryFollower ?? (() => false);
  }

  async get(loader: () => Promise<T>): Promise<T> {
    const current = this.entry;
    if (current && this.now() < current.expiresAt) {
      return current.value;
    }

    const existing = this.inFlight;
    if (existing) {
      try {
        return await existing;
      } catch (err) {
        if (!this.shouldRetryFollower(err)) throw err;
        const refreshed = this.entry;
        if (refreshed && this.now() < refreshed.expiresAt) {
          return refreshed.value;
        }
        const replacement = this.inFlight;
        if (replacement && replacement !== existing) {
          try {
            return await replacement;
          } catch (err2) {
            if (!this.shouldRetryFollower(err2)) throw err2;
            const refreshed2 = this.entry;
            if (refreshed2 && this.now() < refreshed2.expiresAt) {
              return refreshed2.value;
            }
          }
        }
      }
    }

    const gen = this.generation;
    const p = loader().then((value) => {
      if (this.generation === gen) {
        this.entry = { value, expiresAt: this.now() + this.ttlMs };
      }
      return value;
    });
    this.inFlight = p;
    try {
      return await p;
    } finally {
      if (this.inFlight === p) {
        this.inFlight = null;
      }
    }
  }

  clear(): void {
    this.generation++;
    this.entry = null;
    this.inFlight = null;
  }
}
