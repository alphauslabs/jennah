package approvals

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
)

// resolveApprovers turns the emails on a creation request into approver rows,
// deciding for each whether it is a member (always addressable) or a non-member
// (addressable only via the enterprise's allowlist).
//
// IT RUNS INSIDE THE CREATING TRANSACTION. Membership and the allowlist are both
// mutable, and a resolution taken outside the transaction could be overtaken by a
// membership removal or an allowlist deletion committing between the check and the
// write — mailing someone the enterprise had just stopped being willing to mail.
//
// A single unaddressable email refuses the WHOLE creation: no approval row, no
// message to anybody in the request. A partial creation would leave an approval
// that cannot reach its quorum and would already have mailed some of its approvers
// about a request that is going to be recreated.
func (s *Store) resolveApprovers(ctx context.Context, txn *spanner.ReadWriteTransaction, enterpriseID string, in []ApproverInput) ([]resolvedApprover, error) {
	emails := make([]string, 0, len(in))
	for _, a := range in {
		emails = append(emails, a.Email)
	}

	members, err := readMemberEmails(ctx, txn, enterpriseID, emails)
	if err != nil {
		return nil, err
	}

	out := make([]resolvedApprover, 0, len(in))
	for _, a := range in {
		if userID, ok := members[a.Email]; ok {
			out = append(out, resolvedApprover{email: a.Email, userID: userID, channel: a.Channel})
			continue
		}
		allowed, err := allowlistAdmits(ctx, txn, enterpriseID, a.Email)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, &UnaddressableError{Email: a.Email}
		}
		// External: no linked user id, and its reach is exactly this one approval.
		out = append(out, resolvedApprover{email: a.Email, external: true, channel: a.Channel})
	}
	return out, nil
}

// readMemberEmails maps each of emails that belongs to a LIVE member of the
// enterprise to that member's user id.
//
// It reads Users and Memberships — tables this package does not own — because the
// resolution has to happen inside the creating transaction, and a call into
// authstore could not join it. The query is clamped to the enterprise and bounded
// by its member count, and it reads nothing but the two columns it needs.
func readMemberEmails(ctx context.Context, r rowReader, enterpriseID string, emails []string) (map[string]string, error) {
	if len(emails) == 0 {
		return map[string]string{}, nil
	}
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT LOWER(u.PrimaryEmail) AS Email, u.UserId
		      FROM Memberships m JOIN Users u ON u.UserId = m.UserId
		      WHERE m.EnterpriseId = @ent AND m.DeletedAt IS NULL
		        AND LOWER(u.PrimaryEmail) IN UNNEST(@emails)`,
		Params: map[string]any{"ent": enterpriseID, "emails": emails},
	})
	defer iter.Stop()

	out := make(map[string]string, len(emails))
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var email, userID spanner.NullString
		if err := row.Columns(&email, &userID); err != nil {
			return nil, err
		}
		if email.Valid && userID.Valid {
			out[email.StringVal] = userID.StringVal
		}
	}
}

// allowlistAdmits reports whether a non-member address is one this enterprise has
// admitted, by exact address or by domain. Two point lookups on the unique index,
// not a scan.
func allowlistAdmits(ctx context.Context, r rowReader, enterpriseID, email string) (bool, error) {
	domain := emailDomain(email)
	if domain == "" {
		return false, nil
	}
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT EntryId FROM ApproverAllowlist
		      WHERE EnterpriseId = @ent
		        AND ((Kind = @kEmail AND Value = @email) OR (Kind = @kDomain AND Value = @domain))
		      LIMIT 1`,
		Params: map[string]any{
			"ent": enterpriseID, "kEmail": AllowlistEmail, "kDomain": AllowlistDomain,
			"email": email, "domain": domain,
		},
	})
	defer iter.Stop()
	_, err := iter.Next()
	if err == iterator.Done {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// emailDomain returns the lower-cased domain part of an address, or "" when there
// is not exactly one "@".
func emailDomain(email string) string {
	at := strings.LastIndexByte(email, '@')
	if at < 0 || at == len(email)-1 || strings.Count(email, "@") != 1 {
		return ""
	}
	return strings.ToLower(email[at+1:])
}

// AddAllowlistEntry admits a non-member address or domain.
//
// addedByUserID is REQUIRED and is always a human: the caller layer refuses a
// key-authenticated caller before reaching here, and this check is the second lock
// on the same door. An agent that could widen the set of people the platform will
// mail on its behalf turns the platform into an unbranded phishing channel, so
// "every widening has a human's name on it" is enforced at both layers rather than
// trusted to one.
func (s *Store) AddAllowlistEntry(ctx context.Context, enterpriseID, kind, value, addedByUserID string) (*AllowlistEntry, error) {
	if addedByUserID == "" {
		return nil, fmt.Errorf("approvals: an allowlist entry must record the human who added it")
	}
	norm, err := normalizeAllowlistValue(kind, value)
	if err != nil {
		return nil, err
	}

	entry := &AllowlistEntry{EntryID: newID(), Kind: kind, Value: norm, AddedByUserID: addedByUserID}
	_, err = s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Adding an entry that already exists is an idempotent no-op rather than an
		// error: an admin re-adding an address is asking for a state, not an event.
		existing, err := readAllowlistEntryByValue(ctx, txn, enterpriseID, kind, norm)
		if err != nil {
			return err
		}
		if existing != nil {
			entry = existing
			return nil
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertMap("ApproverAllowlist", map[string]any{
				"EnterpriseId":  enterpriseID,
				"EntryId":       entry.EntryID,
				"Kind":          kind,
				"Value":         norm,
				"AddedByUserId": addedByUserID,
				"CreatedAt":     spanner.CommitTimestamp,
			}),
		})
	})
	if err != nil {
		return nil, err
	}
	glog.Infof("[spanner] ApproverAllowlist.Add ent=%s kind=%s value=%q by=%s", enterpriseID, kind, norm, addedByUserID)
	return entry, nil
}

// normalizeAllowlistValue lower-cases and validates an entry value. A domain is
// stored bare ("example.com"), so a caller pasting "@example.com" is corrected
// rather than silently storing an entry that can never match.
func normalizeAllowlistValue(kind, value string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	switch kind {
	case AllowlistEmail:
		if emailDomain(v) == "" {
			return "", fmt.Errorf("approvals: %q is not a valid email address", value)
		}
		return v, nil
	case AllowlistDomain:
		v = strings.TrimPrefix(v, "@")
		if v == "" || strings.Contains(v, "@") || !strings.Contains(v, ".") {
			return "", fmt.Errorf("approvals: %q is not a valid domain", value)
		}
		return v, nil
	default:
		return "", fmt.Errorf("approvals: unrecognized allowlist kind %q", kind)
	}
}

func readAllowlistEntryByValue(ctx context.Context, r rowReader, enterpriseID, kind, value string) (*AllowlistEntry, error) {
	iter := r.Query(ctx, spanner.Statement{
		SQL: `SELECT EntryId, Kind, Value, AddedByUserId, CreatedAt FROM ApproverAllowlist
		      WHERE EnterpriseId = @ent AND Kind = @kind AND Value = @value`,
		Params: map[string]any{"ent": enterpriseID, "kind": kind, "value": value},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scanAllowlistEntry(row)
}

func scanAllowlistEntry(row *spanner.Row) (*AllowlistEntry, error) {
	var (
		e         AllowlistEntry
		createdAt spanner.NullTime
	)
	if err := row.Columns(&e.EntryID, &e.Kind, &e.Value, &e.AddedByUserID, &createdAt); err != nil {
		return nil, err
	}
	e.CreatedAt = nullTime(createdAt)
	return &e, nil
}

// RemoveAllowlistEntry withdraws an entry.
//
// It narrows FUTURE addressing only. Approvals already created keep their
// approvers and their live tokens: a person part-way through deciding is not made
// undecidable by an administrative edit, and an approval left with an approver who
// can no longer be reached would silently fail closed at its deadline.
func (s *Store) RemoveAllowlistEntry(ctx context.Context, enterpriseID, entryID string) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		iter := txn.Query(ctx, spanner.Statement{
			SQL:    `SELECT EntryId FROM ApproverAllowlist WHERE EnterpriseId = @ent AND EntryId = @id`,
			Params: map[string]any{"ent": enterpriseID, "id": entryID},
		})
		defer iter.Stop()
		if _, err := iter.Next(); err != nil {
			if err == iterator.Done {
				return ErrNotFound
			}
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.Delete("ApproverAllowlist", spanner.Key{enterpriseID, entryID}),
		})
	})
	if err != nil {
		return err
	}
	glog.Infof("[spanner] ApproverAllowlist.Remove ent=%s entry=%s", enterpriseID, entryID)
	return nil
}

// ListAllowlist returns the enterprise's entries with keyset pagination on EntryId.
//
// Members are NOT in this list and need no entry — they are addressable by virtue
// of membership. A console rendering this must say so, or an admin will add every
// colleague and widen the set of addressable non-members for no reason.
func (s *Store) ListAllowlist(ctx context.Context, enterpriseID string, pageSize int32, pageToken string) ([]*AllowlistEntry, string, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}
	after := ""
	if pageToken != "" {
		raw, err := decodeCursor(pageToken)
		if err != nil {
			return nil, "", err
		}
		after = raw
	}

	txn := s.snapshot()
	defer txn.Close()
	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT EntryId, Kind, Value, AddedByUserId, CreatedAt FROM ApproverAllowlist
		      WHERE EnterpriseId = @ent AND EntryId > @after
		      ORDER BY EntryId
		      LIMIT @lim`,
		Params: map[string]any{"ent": enterpriseID, "after": after, "lim": limit + 1},
	})
	defer iter.Stop()

	var (
		out     []*AllowlistEntry
		scanned int64
		lastID  string
	)
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, "", err
		}
		scanned++
		if scanned > limit {
			break
		}
		e, err := scanAllowlistEntry(row)
		if err != nil {
			return nil, "", err
		}
		lastID = e.EntryID
		out = append(out, e)
	}
	next := ""
	if scanned > limit {
		next = encodeCursor(lastID)
	}
	return out, next, nil
}

// IsAddressable reports whether one email could be named as an approver today,
// and whether it would be recorded as external. Used by the console and by
// validation paths that want the answer without attempting a creation.
func (s *Store) IsAddressable(ctx context.Context, enterpriseID, email string) (addressable, external bool, err error) {
	e := strings.ToLower(strings.TrimSpace(email))
	txn := s.snapshot()
	defer txn.Close()

	members, err := readMemberEmails(ctx, txn, enterpriseID, []string{e})
	if err != nil {
		return false, false, err
	}
	if _, ok := members[e]; ok {
		return true, false, nil
	}
	ok, err := allowlistAdmits(ctx, txn, enterpriseID, e)
	if err != nil {
		return false, false, err
	}
	return ok, ok, nil
}
