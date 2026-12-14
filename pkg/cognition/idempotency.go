package cognition

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Counts are the row counts a commit reported, as formation needs them for the
// receipt. A small mirror of the store's own receipt rather than a use of it, so
// this package keeps no store dependency.
type Counts struct {
	ExecutionLogRows   int64
	VectorRows         int64
	GraphNodeRows      int64
	GraphEdgeRows      int64
	EdgeSupersessions  int64
	ChunkSupersessions int64
}

// IdempotencyRecord is the formation-key record a formation asks its commit to
// carry, in the commit's OWN transaction.
//
// Why it travels beside the commit request rather than inside it: the record must
// land if and only if the commit lands, and there is deliberately no wire field for
// a formation key on a commit, so a caller cannot claim keys or record receipts for
// formations that never ran.
type IdempotencyRecord struct {
	// Key is the caller's formation key, or empty when the formation carries none:
	// the record then still renders the receipt, and there is no key to claim.
	Key         string
	Fingerprint string
	// Render produces the bytes to store, called by the commit path INSIDE its
	// transaction once the counts are final. It receives the counts because those do
	// not exist until then, and it must NOT write a commit timestamp: that value
	// does not exist until the transaction commits, and it is recovered from the
	// record's own commit-timestamp column on replay.
	Render func(Counts) ([]byte, error)
}

// Fingerprint is the hash of a formation request behind its key.
//
// It is what separates two outcomes a key collision cannot otherwise tell apart:
// an identical resend, which is answered with the original receipt, and a key
// REUSED on a different conversation, which is refused. Without it, a client that
// recycles one key across calls is quietly told its second conversation was formed
// when nothing was formed at all.
//
// Computed over the request as the caller sent it, before any scrubbing or
// rendering, so it is a pure function of what the caller asked for. Deterministic
// proto marshalling is not guaranteed across builds, so the fields are hashed
// explicitly rather than by marshalling the message.
func Fingerprint(in *agentpb.FormMemoryRequest) string {
	h := sha256.New()
	write := func(s string) { fmt.Fprintf(h, "%d:%s", len(s), s) }
	for _, t := range in.GetTurns() {
		fmt.Fprintf(h, "r%d:", int32(t.GetRole()))
		write(t.GetContent())
		for _, tr := range t.GetTools() {
			write(tr.GetToolUsed())
			write(tr.GetToolInput())
			write(tr.GetToolOutput())
		}
	}
	// The observation instant is part of the request's identity
	// (fix-date-blind-reconcile). Two calls with the same turns but different
	// instants describe memory valid from different times and would form differently,
	// so the second is a key REUSE and must be refused rather than answered with the
	// first one's receipt.
	//
	// NOTHING IS WRITTEN WHEN THE INSTANT IS ABSENT, and that is deliberate rather
	// than an omission. An undated request must hash EXACTLY as it did before this
	// field existed, or every formation key stored before this change would stop
	// matching its own resend and be refused as a reuse: a caller retrying across the
	// deploy would be told its conversation was already formed under a different
	// request, which is the precise failure the fingerprint exists to prevent.
	//
	// It costs no ambiguity, because the dated branch always writes a NON-EMPTY
	// marker. A request naming the epoch writes "obs:0.000000000:" and so still
	// hashes differently from one naming no instant at all.
	if ts := in.GetObservedAt(); ts != nil && ts.CheckValid() == nil {
		fmt.Fprintf(h, "obs:%d.%09d:", ts.GetSeconds(), ts.GetNanos())
	}
	return hex.EncodeToString(h.Sum(nil))
}

// recordFor builds the idempotency record for a formation, closing over the
// receipt built so far.
//
// The receipt handed in is complete APART FROM the counts and the commit
// timestamp: the candidates and their decisions, the redactions, and the cap are
// all known before the commit. The closure fills in the counts at the only moment
// they exist, and leaves the timestamp alone.
func recordFor(key, fingerprint string, receipt *agentpb.FormMemoryResponse) *IdempotencyRecord {
	return &IdempotencyRecord{
		Key:         key,
		Fingerprint: fingerprint,
		Render: func(c Counts) ([]byte, error) {
			// A COPY, so filling in counts for the stored blob cannot mutate the
			// receipt the caller is about to be handed. They agree today; a shared
			// pointer would make them agree by accident rather than by construction.
			stored := proto.Clone(receipt).(*agentpb.FormMemoryResponse)
			applyCounts(stored, c)
			// The commit timestamp is deliberately absent: it does not exist yet, and
			// the replay path stamps it from the record's own column. Writing a
			// timestamp here would store one that describes nothing.
			stored.CommitTimestamp = nil
			return proto.Marshal(stored)
		},
	}
}

func applyCounts(r *agentpb.FormMemoryResponse, c Counts) {
	r.ExecutionLogRows = c.ExecutionLogRows
	r.VectorRows = c.VectorRows
	r.GraphNodeRows = c.GraphNodeRows
	r.GraphEdgeRows = c.GraphEdgeRows
	r.EdgeSupersessions = c.EdgeSupersessions
	r.ChunkSupersessions = c.ChunkSupersessions
}

// DecodeReceipt reassembles a stored formation receipt.
//
// The commit timestamp comes from the record's own column rather than the blob,
// because it did not exist when the blob was rendered.
//
// The result is the ORIGINAL formation's receipt, unmarked and in full. Nothing
// distinguishes it from the response that first call returned, deliberately: a
// resend asks whether the intent was carried out, and the receipt for the
// formation that carried it out is the honest answer. The same reasoning governs
// DataService.CommitData's replay, and one rule across the platform is worth more
// than a flag nobody could act on.
func DecodeReceipt(blob []byte, commitTimestamp time.Time) (*agentpb.FormMemoryResponse, error) {
	var out agentpb.FormMemoryResponse
	if err := proto.Unmarshal(blob, &out); err != nil {
		return nil, fmt.Errorf("cognition: stored formation receipt is unreadable: %w", err)
	}
	out.CommitTimestamp = timestamppb.New(commitTimestamp)
	return &out, nil
}
