package gatewaystore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"cloud.google.com/go/spanner"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

const (
	// MaxPricesPerEnterprise bounds how many prices one enterprise can hold,
	// because the gateway reads all of them to price a request.
	MaxPricesPerEnterprise = 500
	// MaxPriceMicrosPer1M bounds one rate, at 1,000 USD per 1M tokens, so that a
	// rate entered in the wrong unit is refused and costs cannot overflow.
	MaxPriceMicrosPer1M = 1_000_000_000
	// MaxPriceChangesPageSize bounds ListPriceChanges.
	MaxPriceChangesPageSize = 100

	maxPricePatternLength = 256
)

// PriceTerms holds one price's micro-USD rates per 1,000,000 tokens. It is
// comparable, and its JSON form is what the price history stores.
type PriceTerms struct {
	InputMicrosPer1M  int64 `json:"input"`
	OutputMicrosPer1M int64 `json:"output"`
	// CachedInputMicrosPer1M is zero when cached tokens cost the input rate.
	CachedInputMicrosPer1M int64 `json:"cachedInput,omitempty"`
	// CacheWriteInputMicrosPer1M is zero when cache-write tokens cost the input rate.
	CacheWriteInputMicrosPer1M int64 `json:"cacheWriteInput,omitempty"`

	// LongAboveInputTokens is zero when long prompts cost the rates above.
	// Otherwise the Long rates replace them for every token of a request whose
	// input is longer.
	LongAboveInputTokens           int64 `json:"longAboveInputTokens,omitempty"`
	LongInputMicrosPer1M           int64 `json:"longInput,omitempty"`
	LongOutputMicrosPer1M          int64 `json:"longOutput,omitempty"`
	LongCachedInputMicrosPer1M     int64 `json:"longCachedInput,omitempty"`
	LongCacheWriteInputMicrosPer1M int64 `json:"longCacheWriteInput,omitempty"`
}

// Price is one enterprise's own price for a model name or '*' pattern.
type Price struct {
	EnterpriseID string
	Pattern      string
	Terms        PriceTerms
	UpdatedBy    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// PriceChange is one recorded change of an enterprise price. Before is nil when
// the price was created, and After is nil when it was deleted.
type PriceChange struct {
	EnterpriseID string
	ChangeID     string
	Pattern      string
	Before       *PriceTerms
	After        *PriceTerms
	ChangedBy    string
	ChangedAt    time.Time
}

// NormalizePricePattern returns pattern as it is stored and matched.
func NormalizePricePattern(pattern string) string {
	return strings.ToLower(strings.TrimSpace(pattern))
}

// ValidatePrice checks a price whose pattern is already normalized.
func ValidatePrice(p Price) error {
	if strings.TrimSpace(p.EnterpriseID) == "" {
		return fmt.Errorf("%w: enterprise_id is required", ErrInvalidRule)
	}
	if p.Pattern == "" {
		return fmt.Errorf("%w: pattern is required", ErrInvalidRule)
	}
	if len(p.Pattern) > maxPricePatternLength {
		return fmt.Errorf("%w: pattern must be at most %d bytes", ErrInvalidRule, maxPricePatternLength)
	}
	if !strings.ContainsFunc(p.Pattern, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return fmt.Errorf("%w: pattern must contain a letter or digit, because it would otherwise replace every price", ErrInvalidRule)
	}
	t := p.Terms
	for _, r := range []struct {
		name string
		rate int64
	}{
		{"input", t.InputMicrosPer1M},
		{"output", t.OutputMicrosPer1M},
		{"cached input", t.CachedInputMicrosPer1M},
		{"cache-write input", t.CacheWriteInputMicrosPer1M},
		{"long-prompt input", t.LongInputMicrosPer1M},
		{"long-prompt output", t.LongOutputMicrosPer1M},
		{"long-prompt cached input", t.LongCachedInputMicrosPer1M},
		{"long-prompt cache-write input", t.LongCacheWriteInputMicrosPer1M},
	} {
		if r.rate < 0 || r.rate > MaxPriceMicrosPer1M {
			return fmt.Errorf("%w: %s rate must be between 0 and %d micro-USD per 1M tokens", ErrInvalidRule, r.name, MaxPriceMicrosPer1M)
		}
	}
	if t.LongAboveInputTokens < 0 {
		return fmt.Errorf("%w: the long-prompt threshold must not be negative", ErrInvalidRule)
	}
	if t.LongAboveInputTokens == 0 && (t.LongInputMicrosPer1M != 0 || t.LongOutputMicrosPer1M != 0 || t.LongCachedInputMicrosPer1M != 0 || t.LongCacheWriteInputMicrosPer1M != 0) {
		return fmt.Errorf("%w: long-prompt rates need a threshold", ErrInvalidRule)
	}
	return nil
}

// NormalizePriceChangesLimit clamps limit into [1, MaxPriceChangesPageSize].
func NormalizePriceChangesLimit(limit int) int {
	if limit <= 0 || limit > MaxPriceChangesPageSize {
		return MaxPriceChangesPageSize
	}
	return limit
}

// EncodePriceTerms returns the stored form of terms, invalid when terms is nil.
func EncodePriceTerms(terms *PriceTerms) (encoded string, valid bool) {
	if terms == nil {
		return "", false
	}
	b, _ := json.Marshal(terms) // A struct of integers always encodes.
	return string(b), true
}

// DecodePriceTerms parses the stored form written by EncodePriceTerms.
func DecodePriceTerms(encoded string, valid bool) (*PriceTerms, error) {
	if !valid {
		return nil, nil
	}
	var t PriceTerms
	if err := json.Unmarshal([]byte(encoded), &t); err != nil {
		return nil, fmt.Errorf("decode price terms: %w", err)
	}
	return &t, nil
}

var priceColumns = []string{
	"Pattern", "InputMicros", "OutputMicros", "CachedInputMicros", "CacheWriteInputMicros",
	"LongAboveInputTokens", "LongInputMicros", "LongOutputMicros", "LongCachedInputMicros", "LongCacheWriteInputMicros",
	"UpdatedBy", "CreatedAt", "UpdatedAt",
}

func scanPrice(row *spanner.Row, enterpriseID string) (Price, error) {
	p := Price{EnterpriseID: enterpriseID}
	var by spanner.NullString
	var cacheWrite, longCacheWrite spanner.NullInt64
	t := &p.Terms
	if err := row.Columns(
		&p.Pattern, &t.InputMicrosPer1M, &t.OutputMicrosPer1M, &t.CachedInputMicrosPer1M, &cacheWrite,
		&t.LongAboveInputTokens, &t.LongInputMicrosPer1M, &t.LongOutputMicrosPer1M, &t.LongCachedInputMicrosPer1M, &longCacheWrite,
		&by, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return Price{}, err
	}
	t.CacheWriteInputMicrosPer1M = cacheWrite.Int64
	t.LongCacheWriteInputMicrosPer1M = longCacheWrite.Int64
	p.UpdatedBy = by.StringVal
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	return p, nil
}

// ListPrices returns the enterprise's prices ordered by pattern using a strong read.
func (s *Store) ListPrices(ctx context.Context, enterpriseID string) ([]Price, error) {
	return s.listPrices(ctx, s.readTxn(readStrong), enterpriseID)
}

// ListPricesHot returns the enterprise's prices ordered by pattern using
// bounded staleness when configured.
func (s *Store) ListPricesHot(ctx context.Context, enterpriseID string) ([]Price, error) {
	return s.listPrices(ctx, s.readTxn(readWeak), enterpriseID)
}

func (s *Store) listPrices(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string) ([]Price, error) {
	var out []Price
	err := ro.Read(ctx, "GatewayPrices", spanner.Key{enterpriseID}.AsPrefix(), priceColumns).
		Do(func(row *spanner.Row) error {
			p, err := scanPrice(row, enterpriseID)
			if err != nil {
				return err
			}
			out = append(out, p)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("gatewaystore: list prices: %w", err)
	}
	return out, nil
}

// SetPrice creates or replaces one price and records the change. Setting the
// rates a price already has changes and records nothing.
func (s *Store) SetPrice(ctx context.Context, p Price) (Price, error) {
	p.Pattern = NormalizePricePattern(p.Pattern)
	if err := ValidatePrice(p); err != nil {
		return Price{}, err
	}
	var saved Price
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		now := s.now()
		saved = p
		saved.CreatedAt, saved.UpdatedAt = now, now

		var before *PriceTerms
		row, err := tx.ReadRow(ctx, "GatewayPrices", spanner.Key{p.EnterpriseID, p.Pattern}, priceColumns)
		switch {
		case err == nil:
			existing, err := scanPrice(row, p.EnterpriseID)
			if err != nil {
				return err
			}
			if existing.Terms == p.Terms {
				saved = existing
				return nil
			}
			before = &existing.Terms
			saved.CreatedAt = existing.CreatedAt
		case spanner.ErrCode(err) == codes.NotFound:
			var n int64
			iter := tx.Query(ctx, spanner.Statement{
				SQL:    `SELECT COUNT(*) FROM GatewayPrices WHERE EnterpriseId = @ent`,
				Params: map[string]any{"ent": p.EnterpriseID},
			})
			if err := iter.Do(func(row *spanner.Row) error { return row.Columns(&n) }); err != nil {
				return err
			}
			if n >= MaxPricesPerEnterprise {
				return ErrPriceLimit
			}
		default:
			return err
		}

		t := p.Terms
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdate("GatewayPrices", append([]string{"EnterpriseId"}, priceColumns...), []any{
				p.EnterpriseID, p.Pattern, t.InputMicrosPer1M, t.OutputMicrosPer1M, t.CachedInputMicrosPer1M, t.CacheWriteInputMicrosPer1M,
				t.LongAboveInputTokens, t.LongInputMicrosPer1M, t.LongOutputMicrosPer1M, t.LongCachedInputMicrosPer1M, t.LongCacheWriteInputMicrosPer1M,
				nullString(p.UpdatedBy), saved.CreatedAt, saved.UpdatedAt,
			}),
			priceChangeMutation(p.EnterpriseID, p.Pattern, before, &t, p.UpdatedBy, now),
		})
	})
	if err != nil {
		return Price{}, fmt.Errorf("gatewaystore: set price: %w", err)
	}
	return saved, nil
}

// DeletePrice deletes one price and records the change. It returns false when
// the enterprise has no price for pattern.
func (s *Store) DeletePrice(ctx context.Context, enterpriseID, pattern, deletedBy string) (bool, error) {
	pattern = NormalizePricePattern(pattern)
	var deleted bool
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		deleted = false
		row, err := tx.ReadRow(ctx, "GatewayPrices", spanner.Key{enterpriseID, pattern}, priceColumns)
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		existing, err := scanPrice(row, enterpriseID)
		if err != nil {
			return err
		}
		deleted = true
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.Delete("GatewayPrices", spanner.Key{enterpriseID, pattern}),
			priceChangeMutation(enterpriseID, pattern, &existing.Terms, nil, deletedBy, s.now()),
		})
	})
	if err != nil {
		return false, fmt.Errorf("gatewaystore: delete price: %w", err)
	}
	return deleted, nil
}

func priceChangeMutation(enterpriseID, pattern string, before, after *PriceTerms, by string, at time.Time) *spanner.Mutation {
	b, bok := EncodePriceTerms(before)
	a, aok := EncodePriceTerms(after)
	return spanner.InsertMap("GatewayPriceChanges", map[string]any{
		"EnterpriseId": enterpriseID,
		"ChangedAt":    at,
		"ChangeId":     uuid.NewString(),
		"Pattern":      pattern,
		"BeforeTerms":  spanner.NullString{StringVal: b, Valid: bok},
		"AfterTerms":   spanner.NullString{StringVal: a, Valid: aok},
		"ChangedBy":    nullString(by),
	})
}

// ListPriceChanges returns the enterprise's newest price changes first.
func (s *Store) ListPriceChanges(ctx context.Context, enterpriseID string, limit int) ([]PriceChange, error) {
	iter := s.client.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT ChangeId, Pattern, BeforeTerms, AfterTerms, ChangedBy, ChangedAt
		      FROM GatewayPriceChanges
		      WHERE EnterpriseId = @ent
		      ORDER BY ChangedAt DESC, ChangeId DESC
		      LIMIT @lim`,
		Params: map[string]any{"ent": enterpriseID, "lim": int64(NormalizePriceChangesLimit(limit))},
	})
	defer iter.Stop()
	var out []PriceChange
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("gatewaystore: list price changes: %w", err)
		}
		c := PriceChange{EnterpriseID: enterpriseID}
		var before, after, by spanner.NullString
		if err := row.Columns(&c.ChangeID, &c.Pattern, &before, &after, &by, &c.ChangedAt); err != nil {
			return nil, fmt.Errorf("gatewaystore: scan price change: %w", err)
		}
		if c.Before, err = DecodePriceTerms(before.StringVal, before.Valid); err != nil {
			return nil, fmt.Errorf("gatewaystore: %w", err)
		}
		if c.After, err = DecodePriceTerms(after.StringVal, after.Valid); err != nil {
			return nil, fmt.Errorf("gatewaystore: %w", err)
		}
		c.ChangedBy = by.StringVal
		c.ChangedAt = c.ChangedAt.UTC()
		out = append(out, c)
	}
}
