package authstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

const (
	// DomainStatusPending indicates a domain registered and awaiting DNS TXT proof.
	DomainStatusPending = "pending"
	// DomainStatusVerified indicates a domain verified via DNS TXT proof.
	DomainStatusVerified = "verified"

	// MaxEnterpriseDomains caps total domain rows (pending plus verified) per enterprise.
	MaxEnterpriseDomains = 20

	domainTXTHostPrefix  = "_jennah-verify."
	domainTXTValuePrefix = "jennah-site-verification="
)

var (
	// ErrDomainInvalid is returned when a domain string fails normalization or DNS syntax validation.
	ErrDomainInvalid = errors.New("invalid email domain")
	// ErrDomainConsumer is returned when a public or consumer webmail domain is submitted.
	ErrDomainConsumer = errors.New("consumer email domains cannot be verified for team join")
	// ErrDomainAlreadyExists is returned when the enterprise already registered the domain.
	ErrDomainAlreadyExists = errors.New("domain is already registered for this enterprise")
	// ErrDomainNotFound is returned when a domain ID does not exist in the enterprise.
	ErrDomainNotFound = errors.New("enterprise domain not found")
	// ErrDomainLimitReached is returned when an enterprise hits MaxEnterpriseDomains.
	ErrDomainLimitReached = errors.New("enterprise domain limit reached")
	// ErrDomainNotJoinable is returned when an enterprise is ineligible for domain self-join.
	ErrDomainNotJoinable = errors.New("enterprise is not eligible for domain join")
	// ErrPreviouslyRemovedMember is returned when a tombstoned former member tries to self-join.
	ErrPreviouslyRemovedMember = errors.New("previously removed or departed member must be invited to rejoin")
)

var consumerEmailDomains = map[string]bool{
	"gmail.com":      true,
	"googlemail.com": true,
	"outlook.com":    true,
	"hotmail.com":    true,
	"live.com":       true,
	"yahoo.com":      true,
	"icloud.com":     true,
	"proton.me":      true,
	"protonmail.com": true,
}

var domainLabelRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var allDigitsRE = regexp.MustCompile(`^[0-9]+$`)

// EnterpriseDomain represents a row in EnterpriseDomains.
type EnterpriseDomain struct {
	DomainID          string
	EnterpriseID      string
	Domain            string
	Status            string
	VerificationToken string
	CreatedByUserID   string
	VerifiedAt        time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// JoinableEnterprise represents an enterprise eligible for explicit domain self-join.
type JoinableEnterprise struct {
	EnterpriseID string
	Name         string
	Domain       string
}

// NormalizeDomain trims, lowercases, strips a trailing dot, validates DNS syntax,
// and rejects known consumer webmail domains.
func NormalizeDomain(raw string) (string, error) {
	d := strings.TrimSpace(strings.ToLower(raw))
	d = strings.TrimSuffix(d, ".")
	if d == "" || len(d) > 253 {
		return "", ErrDomainInvalid
	}
	if strings.Contains(d, " ") || strings.Contains(d, "@") || strings.Contains(d, "/") || strings.Contains(d, ":") {
		return "", ErrDomainInvalid
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "", ErrDomainInvalid
	}
	for _, lbl := range labels {
		if !domainLabelRE.MatchString(lbl) {
			return "", ErrDomainInvalid
		}
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 || allDigitsRE.MatchString(tld) {
		return "", ErrDomainInvalid
	}
	if consumerEmailDomains[d] {
		return "", ErrDomainConsumer
	}
	return d, nil
}

// ComputeVerifiedDomain returns the lowercased provider-asserted organization domain
// for a sign-in, or empty string when the identity is not eligible.
// V1 supports Google Workspace only (provider == "google", email_verified == true,
// non-empty hd, and email domain matching hd).
func ComputeVerifiedDomain(provider string, emailVerified bool, email, hostedDomain string) string {
	if strings.ToLower(strings.TrimSpace(provider)) != "google" || !emailVerified {
		return ""
	}
	hd := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostedDomain)), ".")
	if hd == "" {
		return ""
	}
	parts := strings.Split(strings.ToLower(strings.TrimSpace(email)), "@")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	emailDomain := strings.TrimSuffix(parts[1], ".")
	if emailDomain != hd {
		return ""
	}
	return hd
}

// NewDomainVerificationToken returns a cryptographically random hex token.
func NewDomainVerificationToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// DomainTXTHost returns the DNS TXT hostname for verifying domain ownership.
func DomainTXTHost(domain string) string {
	return domainTXTHostPrefix + domain
}

// DomainTXTValue returns the exact DNS TXT record value expected for token.
func DomainTXTValue(token string) string {
	return domainTXTValuePrefix + token
}

func nullableDomainString(d string) spanner.NullString {
	if d == "" {
		return spanner.NullString{}
	}
	return spanner.NullString{StringVal: d, Valid: true}
}

// AddEnterpriseDomain registers a pending email domain for enterpriseID.
func (s *Store) AddEnterpriseDomain(ctx context.Context, enterpriseID, rawDomain, createdByUserID string) (*EnterpriseDomain, error) {
	domain, err := NormalizeDomain(rawDomain)
	if err != nil {
		return nil, err
	}
	tok, err := NewDomainVerificationToken()
	if err != nil {
		return nil, err
	}

	var out EnterpriseDomain
	err = s.readWriteTxn(ctx, "AddEnterpriseDomain", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = EnterpriseDomain{}

		dupIter := txn.ReadUsingIndex(ctx, "EnterpriseDomains", "EnterpriseDomainsByEnterpriseDomain",
			spanner.Key{enterpriseID, domain}, []string{"DomainId"})
		dupFound := false
		if derr := dupIter.Do(func(_ *spanner.Row) error {
			dupFound = true
			return nil
		}); derr != nil {
			return derr
		}
		if dupFound {
			return ErrDomainAlreadyExists
		}

		cnt, cerr := countInTxn(ctx, txn, spanner.Statement{
			SQL:    `SELECT COUNT(*) FROM EnterpriseDomains WHERE EnterpriseId = @ent`,
			Params: map[string]any{"ent": enterpriseID},
		})
		if cerr != nil {
			return cerr
		}
		if cnt >= MaxEnterpriseDomains {
			return ErrDomainLimitReached
		}

		id := newID()
		if werr := txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertMap("EnterpriseDomains", map[string]any{
				"DomainId":          id,
				"EnterpriseId":      enterpriseID,
				"Domain":            domain,
				"Status":            DomainStatusPending,
				"VerificationToken": tok,
				"CreatedByUserId":   createdByUserID,
				"CreatedAt":         spanner.CommitTimestamp,
				"UpdatedAt":         spanner.CommitTimestamp,
			}),
		}); werr != nil {
			return werr
		}
		out = EnterpriseDomain{
			DomainID:          id,
			EnterpriseID:      enterpriseID,
			Domain:            domain,
			Status:            DomainStatusPending,
			VerificationToken: tok,
			CreatedByUserID:   createdByUserID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetEnterpriseDomain returns a single domain belonging to enterpriseID.
func (s *Store) GetEnterpriseDomain(ctx context.Context, enterpriseID, domainID string) (*EnterpriseDomain, error) {
	row, err := s.sc.Single().ReadRow(ctx, "EnterpriseDomains", spanner.Key{domainID},
		[]string{"DomainId", "EnterpriseId", "Domain", "Status", "VerificationToken", "CreatedByUserId", "VerifiedAt", "CreatedAt", "UpdatedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, ErrDomainNotFound
	}
	if err != nil {
		return nil, err
	}
	d, err := scanEnterpriseDomain(row)
	if err != nil {
		return nil, err
	}
	if d.EnterpriseID != enterpriseID {
		return nil, ErrDomainNotFound
	}
	return d, nil
}

// MarkEnterpriseDomainVerified transitions a pending domain to verified.
func (s *Store) MarkEnterpriseDomainVerified(ctx context.Context, enterpriseID, domainID string) (*EnterpriseDomain, error) {
	var out *EnterpriseDomain
	err := s.readWriteTxn(ctx, "MarkEnterpriseDomainVerified", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, rerr := txn.ReadRow(ctx, "EnterpriseDomains", spanner.Key{domainID},
			[]string{"DomainId", "EnterpriseId", "Domain", "Status", "VerificationToken", "CreatedByUserId", "VerifiedAt", "CreatedAt", "UpdatedAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrDomainNotFound
		}
		if rerr != nil {
			return rerr
		}
		d, serr := scanEnterpriseDomain(row)
		if serr != nil {
			return serr
		}
		if d.EnterpriseID != enterpriseID {
			return ErrDomainNotFound
		}
		if d.Status == DomainStatusVerified {
			out = d
			return nil
		}
		now := time.Now().UTC()
		if werr := txn.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("EnterpriseDomains", map[string]any{
				"DomainId":   domainID,
				"Status":     DomainStatusVerified,
				"VerifiedAt": now,
				"UpdatedAt":  spanner.CommitTimestamp,
			}),
		}); werr != nil {
			return werr
		}
		d.Status = DomainStatusVerified
		d.VerifiedAt = now
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Reload commit timestamp for verified_at/updated_at best-effort.
	if reloaded, rerr := s.GetEnterpriseDomain(ctx, enterpriseID, domainID); rerr == nil {
		return reloaded, nil
	}
	return out, nil
}

// ListEnterpriseDomains returns all domains registered by enterpriseID.
func (s *Store) ListEnterpriseDomains(ctx context.Context, enterpriseID string) ([]*EnterpriseDomain, error) {
	stmt := spanner.Statement{
		SQL: `SELECT DomainId, EnterpriseId, Domain, Status, VerificationToken, CreatedByUserId, VerifiedAt, CreatedAt, UpdatedAt
		      FROM EnterpriseDomains
		      WHERE EnterpriseId = @ent
		      ORDER BY CreatedAt ASC, Domain ASC`,
		Params: map[string]any{"ent": enterpriseID},
	}
	iter := s.sc.Single().Query(ctx, stmt)
	defer iter.Stop()

	var out []*EnterpriseDomain
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		d, err := scanEnterpriseDomain(row)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// RemoveEnterpriseDomain deletes a domain row belonging to enterpriseID.
func (s *Store) RemoveEnterpriseDomain(ctx context.Context, enterpriseID, domainID string) error {
	return s.readWriteTxn(ctx, "RemoveEnterpriseDomain", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		row, err := txn.ReadRow(ctx, "EnterpriseDomains", spanner.Key{domainID}, []string{"EnterpriseId"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrDomainNotFound
		}
		if err != nil {
			return err
		}
		var ent string
		if err := row.Column(0, &ent); err != nil {
			return err
		}
		if ent != enterpriseID {
			return ErrDomainNotFound
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.Delete("EnterpriseDomains", spanner.Key{domainID}),
		})
	})
}

// ListJoinableEnterprises returns live, paid-tier enterprises whose verified domain
// matches one of the caller's VerifiedDomain values and where the caller has no
// Memberships row (neither live nor tombstoned).
func (s *Store) ListJoinableEnterprises(ctx context.Context, userID string, now time.Time) ([]*JoinableEnterprise, error) {
	ro := s.sc.ReadOnlyTransaction()
	defer ro.Close()

	// 1. Caller's distinct non-empty verified domains.
	domSet := map[string]bool{}
	idIter := ro.Query(ctx, spanner.Statement{
		SQL:    `SELECT VerifiedDomain FROM UserIdentities WHERE UserId = @uid AND VerifiedDomain IS NOT NULL AND VerifiedDomain != ''`,
		Params: map[string]any{"uid": userID},
	})
	if err := idIter.Do(func(r *spanner.Row) error {
		var vd string
		if err := r.Column(0, &vd); err != nil {
			return err
		}
		if vd != "" {
			domSet[vd] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(domSet) == 0 {
		return nil, nil
	}
	domains := make([]string, 0, len(domSet))
	for d := range domSet {
		domains = append(domains, d)
	}
	sort.Strings(domains)

	// 2. Exclude every enterprise where the user has ANY membership row (live OR tombstoned).
	excluded := map[string]bool{}
	mIter := ro.Read(ctx, "Memberships",
		spanner.KeyRange{Start: spanner.Key{userID}, End: spanner.Key{userID}, Kind: spanner.ClosedClosed},
		[]string{"EnterpriseId"})
	if err := mIter.Do(func(r *spanner.Row) error {
		var ent string
		if err := r.Column(0, &ent); err != nil {
			return err
		}
		excluded[ent] = true
		return nil
	}); err != nil {
		return nil, err
	}

	// 3. Find verified EnterpriseDomains rows matching caller's domains.
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, Domain
		      FROM EnterpriseDomains
		      WHERE Domain IN UNNEST(@domains) AND Status = @verified
		      ORDER BY Domain ASC, EnterpriseId ASC`,
		Params: map[string]any{
			"domains":  domains,
			"verified": DomainStatusVerified,
		},
	}
	dIter := ro.Query(ctx, stmt)
	defer dIter.Stop()

	type candidate struct {
		entID  string
		domain string
	}
	var cands []candidate
	seenEnt := map[string]bool{}
	for {
		row, err := dIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var entID, dom string
		if err := row.Columns(&entID, &dom); err != nil {
			return nil, err
		}
		if excluded[entID] || seenEnt[entID] {
			continue
		}
		seenEnt[entID] = true
		cands = append(cands, candidate{entID: entID, domain: dom})
	}
	if len(cands) == 0 {
		return nil, nil
	}

	// 4. Filter by enterprise liveness and live effective DomainJoin capability.
	var out []*JoinableEnterprise
	for _, c := range cands {
		row, err := ro.ReadRow(ctx, "Enterprises", spanner.Key{c.entID},
			[]string{"Name", "Tier", "TrialEndsAt", "DeletedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		var (
			name      spanner.NullString
			tier      spanner.NullString
			trialEnds spanner.NullTime
			deletedAt spanner.NullTime
		)
		if err := row.Columns(&name, &tier, &trialEnds, &deletedAt); err != nil {
			return nil, err
		}
		if deletedAt.Valid {
			continue
		}
		est, _ := entitlements.NewState(tierOrTrial(tier.StringVal), trialEnds.Time)
		if !est.Active(now) || !est.Ent().DomainJoin {
			continue
		}
		out = append(out, &JoinableEnterprise{
			EnterpriseID: c.entID,
			Name:         name.StringVal,
			Domain:       c.domain,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].EnterpriseID < out[j].EnterpriseID
	})
	return out, nil
}

// JoinEnterpriseByDomain adds userID to enterpriseID as built-in role "member" after
// re-validating verified domain, absence of any live or tombstoned membership, live
// enterprise liveness, target DomainJoin capability, and seat ceiling in one txn.
func (s *Store) JoinEnterpriseByDomain(ctx context.Context, userID, enterpriseID string, now time.Time) (string, error) {
	err := s.readWriteTxn(ctx, "JoinEnterpriseByDomain", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// 1. Caller's verified domains.
		domSet := map[string]bool{}
		idIter := txn.Query(ctx, spanner.Statement{
			SQL:    `SELECT VerifiedDomain FROM UserIdentities WHERE UserId = @uid AND VerifiedDomain IS NOT NULL AND VerifiedDomain != ''`,
			Params: map[string]any{"uid": userID},
		})
		if err := idIter.Do(func(r *spanner.Row) error {
			var vd string
			if err := r.Column(0, &vd); err != nil {
				return err
			}
			if vd != "" {
				domSet[vd] = true
			}
			return nil
		}); err != nil {
			return err
		}
		if len(domSet) == 0 {
			return ErrDomainNotJoinable
		}

		// 2. Check existing membership row (including tombstoned rows).
		mRow, err := txn.ReadRow(ctx, "Memberships", spanner.Key{userID, enterpriseID}, []string{"DeletedAt"})
		switch {
		case spanner.ErrCode(err) == codes.NotFound:
			// eligible
		case err != nil:
			return err
		default:
			var deletedAt spanner.NullTime
			if err := mRow.Column(0, &deletedAt); err != nil {
				return err
			}
			if deletedAt.Valid {
				return ErrPreviouslyRemovedMember
			}
			return ErrAlreadyMember
		}

		// 3. Verify target enterprise is live and currently grants DomainJoin.
		eRow, err := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
			[]string{"Tier", "TrialEndsAt", "DeletedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			return ErrDomainNotJoinable
		}
		if err != nil {
			return err
		}
		var (
			tier      spanner.NullString
			trialEnds spanner.NullTime
			deletedAt spanner.NullTime
		)
		if err := eRow.Columns(&tier, &trialEnds, &deletedAt); err != nil {
			return err
		}
		if deletedAt.Valid {
			return ErrDomainNotJoinable
		}
		est, _ := entitlements.NewState(tierOrTrial(tier.StringVal), trialEnds.Time)
		if !est.Active(now) || !est.Ent().DomainJoin {
			return ErrDomainNotJoinable
		}

		// 4. Verify target enterprise has a verified domain matching one of caller's domains.
		domains := make([]string, 0, len(domSet))
		for d := range domSet {
			domains = append(domains, d)
		}
		dStmt := spanner.Statement{
			SQL: `SELECT DomainId
			      FROM EnterpriseDomains
			      WHERE EnterpriseId = @ent AND Domain IN UNNEST(@domains) AND Status = @verified
			      LIMIT 1`,
			Params: map[string]any{
				"ent":      enterpriseID,
				"domains":  domains,
				"verified": DomainStatusVerified,
			},
		}
		dIter := txn.Query(ctx, dStmt)
		defer dIter.Stop()
		if _, err := dIter.Next(); err == iterator.Done {
			return ErrDomainNotJoinable
		} else if err != nil {
			return err
		}

		// 5. Enforce seat ceiling inside the same transaction.
		if err := checkSeatInTxn(ctx, txn, enterpriseID); err != nil {
			return err
		}

		// 6. Grant built-in member role.
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertMap("Memberships", map[string]any{
				"UserId":       userID,
				"EnterpriseId": enterpriseID,
				"Role":         RoleMember,
				"CreatedAt":    spanner.CommitTimestamp,
				"UpdatedAt":    spanner.CommitTimestamp,
			}),
		})
	})
	if err != nil {
		return "", err
	}
	return RoleMember, nil
}

func scanEnterpriseDomain(row *spanner.Row) (*EnterpriseDomain, error) {
	var (
		d          EnterpriseDomain
		verifiedAt spanner.NullTime
	)
	if err := row.Columns(
		&d.DomainID, &d.EnterpriseID, &d.Domain, &d.Status,
		&d.VerificationToken, &d.CreatedByUserID, &verifiedAt,
		&d.CreatedAt, &d.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if verifiedAt.Valid {
		d.VerifiedAt = verifiedAt.Time
	}
	return &d, nil
}
