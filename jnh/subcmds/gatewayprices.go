package subcmds

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

const gatewayPricesPath = "/v1/gateway/prices"

// maxGatewayPriceUSD is the platform's limit, checked here too because a higher
// value is nearly always a rate in the wrong unit.
const maxGatewayPriceUSD = 1000

func (c *apiClient) listGatewayPrices(ctx context.Context, accessToken string, history bool, out *gatewaypb.ListGatewayPricesResponse) (int, error) {
	q := url.Values{}
	if history {
		q.Set("includeHistory", "true")
	}
	return c.authedProto(ctx, http.MethodGet, withQuery(gatewayPricesPath, q), accessToken, nil, out)
}

func (c *apiClient) setGatewayPrice(ctx context.Context, accessToken string, in *gatewaypb.SetGatewayPriceRequest, out *gatewaypb.SetGatewayPriceResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPut, gatewayPricesPath, accessToken, in, out)
}

func (c *apiClient) deleteGatewayPrice(ctx context.Context, accessToken, pattern string, out *gatewaypb.DeleteGatewayPriceResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, deleteGatewayPricePath(pattern), accessToken, nil, out)
}

func (c *apiClient) resolveGatewayPrice(ctx context.Context, accessToken, model string, out *gatewaypb.ResolveGatewayPriceResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery(gatewayPricesPath+":resolve", url.Values{"model": {model}}), accessToken, nil, out)
}

func deleteGatewayPricePath(pattern string) string {
	return withQuery(gatewayPricesPath, url.Values{"pattern": {pattern}})
}

func gatewayPricesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "prices",
		Short: "Manage the enterprise's own model prices",
		Long: `Manage the enterprise's own model prices.

USD budgets and usage take a model's price from here first, then from the
server's configuration, then from the built-in list prices. Add a price for a
model that has none, or for a rate you negotiated. Changes apply to usage
recorded from then on.`,
	}
	cmd.AddCommand(
		gatewayPricesListCmd(),
		gatewayPricesSetCmd(),
		gatewayPricesDeleteCmd(),
		gatewayPricesCheckCmd(),
		gatewayPricesHistoryCmd(),
	)
	return cmd
}

func gatewayPricesListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the enterprise's own model prices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out, err := fetchGatewayPrices(cmd.Context(), false)
			if err != nil {
				return err
			}
			return printListing(gatewayPriceView, out.GetPrices(), out, listNotes{
				empty:  "No prices set. Models use the server's prices (see one with: jnh gateway prices check <model>).",
				footer: "USD per 1M tokens.",
			})
		},
	}
}

func gatewayPricesHistoryCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "history",
		Short: "List the newest 100 changes to the enterprise's model prices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out, err := fetchGatewayPrices(cmd.Context(), true)
			if err != nil {
				return err
			}
			out.Prices = nil
			return printListing(gatewayPriceChangeView, out.GetHistory(), out, listNotes{
				empty:  "No price changes recorded.",
				footer: "USD per 1M tokens, as input / output.",
			})
		},
	}
}

func fetchGatewayPrices(ctx context.Context, history bool) (*gatewaypb.ListGatewayPricesResponse, error) {
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}
	var out gatewaypb.ListGatewayPricesResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.listGatewayPrices(ctx, tok, history, &out)
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

func gatewayPricesSetCmd() *cobra.Command {
	var (
		input, output, cached, cacheWrite                 float64
		longAbove                                         int64
		longInput, longOutput, longCached, longCacheWrite float64
	)
	cmd := &cobra.Command{
		Use:   "set <model-or-pattern>",
		Short: "Create or replace the price of a model, in USD per 1M tokens",
		Long: `Create or replace the price of a model, in USD per 1M tokens.

An exact name also covers the dated versions of that model. In a pattern, '*'
matches any characters. An exact name wins over a pattern, and a longer pattern
wins over a shorter one. This replaces every rate of an existing price, so give
all of them.`,
		Example: `  jnh gateway prices set gpt-6.2-sol --input-usd 1.80 --output-usd 14.40 --cached-input-usd 0.18
  jnh gateway prices set claude-sonnet-4-6 --input-usd 3.00 --output-usd 15.00 --cached-input-usd 0.30 --cache-write-input-usd 3.75
  jnh gateway prices set 'our-vllm-*' --input-usd 0 --output-usd 0
  jnh gateway prices set gemini-4-neon --input-usd 2 --output-usd 12 --long-above 200000 --long-input-usd 4 --long-output-usd 18`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pattern := strings.TrimSpace(args[0])
			if pattern == "" {
				return errors.New("a model name or pattern is required")
			}
			changed := cmd.Flags().Changed
			if !changed("input-usd") || !changed("output-usd") {
				return errors.New("--input-usd and --output-usd are required (0 means free)")
			}
			// The platform reads a cache rate of 0 as "the input rate", not as free.
			for _, f := range []struct {
				name         string
				cached, full float64
			}{
				{"cached-input-usd", cached, input},
				{"cache-write-input-usd", cacheWrite, input},
				{"long-cached-input-usd", longCached, longInput},
				{"long-cache-write-input-usd", longCacheWrite, longInput},
			} {
				if changed(f.name) && f.cached == 0 && f.full != 0 {
					return fmt.Errorf("--%s cannot be 0: leave it out to charge the input rate", f.name)
				}
			}
			terms := &gatewaypb.GatewayPriceTerms{}
			var err error
			if terms.Rates, err = gatewayPriceRates("", input, output, cached, cacheWrite); err != nil {
				return err
			}
			if changed("long-above") || changed("long-input-usd") || changed("long-output-usd") || changed("long-cached-input-usd") || changed("long-cache-write-input-usd") {
				if longAbove <= 0 || !changed("long-input-usd") || !changed("long-output-usd") {
					return errors.New("a long-prompt price needs --long-above (more than 0), --long-input-usd, and --long-output-usd")
				}
				terms.LongContextAboveTokens = longAbove
				if terms.LongContextRates, err = gatewayPriceRates("long-", longInput, longOutput, longCached, longCacheWrite); err != nil {
					return err
				}
			}
			req := &gatewaypb.SetGatewayPriceRequest{Pattern: pattern, Terms: terms}
			if params.DryRun {
				return printDryRun(http.MethodPut, gatewayPricesPath, req)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.SetGatewayPriceResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.setGatewayPrice(ctx, tok, req, &out)
			}); err != nil {
				return err
			}
			return printRecord(gatewayPriceView, out.GetPrice(), &out)
		},
	}
	f := cmd.Flags()
	f.Float64Var(&input, "input-usd", 0, "USD per 1M input tokens (required, 0 for free)")
	f.Float64Var(&output, "output-usd", 0, "USD per 1M output tokens (required, 0 for free)")
	f.Float64Var(&cached, "cached-input-usd", 0, "USD per 1M input tokens read from a prompt cache (default: the input rate)")
	f.Float64Var(&cacheWrite, "cache-write-input-usd", 0, "USD per 1M input tokens written to a prompt cache, standard 5-minute TTL when spans do not split TTLs (default: the input rate)")
	f.Int64Var(&longAbove, "long-above", 0, "use the --long-* rates for requests with more input tokens than this")
	f.Float64Var(&longInput, "long-input-usd", 0, "USD per 1M input tokens of a long prompt")
	f.Float64Var(&longOutput, "long-output-usd", 0, "USD per 1M output tokens of a long prompt")
	f.Float64Var(&longCached, "long-cached-input-usd", 0, "USD per 1M cached input tokens of a long prompt (default: the long input rate)")
	f.Float64Var(&longCacheWrite, "long-cache-write-input-usd", 0, "USD per 1M cache-write input tokens of a long prompt, standard 5-minute TTL (default: the long input rate)")
	return cmd
}

func gatewayPriceRates(prefix string, input, output, cached, cacheWrite float64) (*gatewaypb.GatewayPriceRates, error) {
	var micros [4]int64
	for i, r := range []struct {
		flag string
		usd  float64
	}{{"input-usd", input}, {"output-usd", output}, {"cached-input-usd", cached}, {"cache-write-input-usd", cacheWrite}} {
		// Written so that NaN fails too.
		if !(r.usd >= 0 && r.usd <= maxGatewayPriceUSD) {
			return nil, fmt.Errorf("--%s%s must be between 0 and %d USD per 1M tokens", prefix, r.flag, maxGatewayPriceUSD)
		}
		micros[i] = int64(math.Round(r.usd * 1_000_000))
		if micros[i] == 0 && r.usd > 0 {
			return nil, fmt.Errorf("--%s%s is below the smallest rate, 0.000001 USD per 1M tokens", prefix, r.flag)
		}
	}
	return &gatewaypb.GatewayPriceRates{
		InputMicrosPerMillion:           &micros[0],
		OutputMicrosPerMillion:          &micros[1],
		CachedInputMicrosPerMillion:     micros[2],
		CacheWriteInputMicrosPerMillion: micros[3],
	}, nil
}

func gatewayPricesDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <model-or-pattern>",
		Short: "Delete one of the enterprise's prices, so the server's price applies again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pattern := strings.TrimSpace(args[0])
			if pattern == "" {
				return errors.New("a model name or pattern is required")
			}
			if params.DryRun {
				return printDryRun(http.MethodDelete, deleteGatewayPricePath(pattern), nil)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.DeleteGatewayPriceResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.deleteGatewayPrice(ctx, tok, pattern, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if out.GetDeleted() {
					fmt.Fprintf(stdout, "Deleted the price of %s.\n", pattern)
				} else {
					fmt.Fprintf(stdout, "The enterprise has no price for %s.\n", pattern)
				}
			})
		},
	}
}

func gatewayPricesCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check <model>",
		Short: "Show which price a model gets, and where it comes from",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			model := strings.TrimSpace(args[0])
			if model == "" {
				return errors.New("a model name is required")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.ResolveGatewayPriceResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.resolveGatewayPrice(ctx, tok, model, &out)
			}); err != nil {
				return err
			}
			if !out.GetPriced() && pres.format == FormatTable && !pres.projecting() {
				fmt.Fprintf(stdout, "%s has no price. Set one with: jnh gateway prices set %s --input-usd <usd> --output-usd <usd>\n", model, model)
				return nil
			}
			return printRecord(gatewayPriceResolutionView, &out, &out)
		},
	}
}

// formatGatewayRate prints a micro-USD rate exactly, with at least two decimals.
func formatGatewayRate(micros int64) string {
	s := strings.TrimRight(strconv.FormatFloat(float64(micros)/1_000_000, 'f', 6, 64), "0")
	if dot := strings.IndexByte(s, '.'); len(s)-dot < 3 {
		s += strings.Repeat("0", 3-(len(s)-dot))
	}
	return "$" + s
}

func formatGatewayCachedRate(r *gatewaypb.GatewayPriceRates) string {
	if c := r.GetCachedInputMicrosPerMillion(); c > 0 {
		return formatGatewayRate(c)
	}
	return formatGatewayRate(r.GetInputMicrosPerMillion())
}

func formatGatewayCacheWriteRate(r *gatewaypb.GatewayPriceRates) string {
	if c := r.GetCacheWriteInputMicrosPerMillion(); c > 0 {
		return formatGatewayRate(c)
	}
	return formatGatewayRate(r.GetInputMicrosPerMillion())
}

func formatGatewayTerms(t *gatewaypb.GatewayPriceTerms) string {
	if t == nil {
		return "-"
	}
	s := formatGatewayRate(t.GetRates().GetInputMicrosPerMillion()) + " / " + formatGatewayRate(t.GetRates().GetOutputMicrosPerMillion())
	if long := formatGatewayLongTerms(t); long != "-" {
		s += " (" + long + ")"
	}
	return s
}

func formatGatewayLongTerms(t *gatewaypb.GatewayPriceTerms) string {
	l := t.GetLongContextRates()
	if l == nil {
		return "-"
	}
	return fmt.Sprintf("%s / %s above %d", formatGatewayRate(l.GetInputMicrosPerMillion()), formatGatewayRate(l.GetOutputMicrosPerMillion()), t.GetLongContextAboveTokens())
}

func gatewayTermsColumns[T proto.Message](terms func(T) *gatewaypb.GatewayPriceTerms) []column[T] {
	return []column[T]{
		{name: "input", header: "INPUT", value: func(v T) string { return formatGatewayRate(terms(v).GetRates().GetInputMicrosPerMillion()) }},
		{name: "cachedInput", header: "CACHED INPUT", value: func(v T) string { return formatGatewayCachedRate(terms(v).GetRates()) }},
		{name: "cacheWrite", header: "CACHE WRITE", value: func(v T) string { return formatGatewayCacheWriteRate(terms(v).GetRates()) }},
		{name: "output", header: "OUTPUT", value: func(v T) string { return formatGatewayRate(terms(v).GetRates().GetOutputMicrosPerMillion()) }},
		{name: "longPrompts", header: "LONG PROMPTS", value: func(v T) string { return formatGatewayLongTerms(terms(v)) }},
	}
}

var gatewayPriceView = view[*gatewaypb.GatewayPrice]{
	id: "pattern",
	cols: append(append([]column[*gatewaypb.GatewayPrice]{
		{name: "pattern", header: "MODEL", value: func(p *gatewaypb.GatewayPrice) string { return p.GetPattern() }},
	}, gatewayTermsColumns(func(p *gatewaypb.GatewayPrice) *gatewaypb.GatewayPriceTerms { return p.GetTerms() })...),
		column[*gatewaypb.GatewayPrice]{name: "updatedBy", header: "UPDATED BY", value: func(p *gatewaypb.GatewayPrice) string { return p.GetUpdatedBy() }},
		column[*gatewaypb.GatewayPrice]{name: "updatedAt", header: "UPDATED", value: func(p *gatewaypb.GatewayPrice) string { return formatTimestamp(p.GetUpdatedAt()) }},
	),
}

var gatewayPriceChangeView = view[*gatewaypb.GatewayPriceChange]{
	id: "changeId",
	cols: []column[*gatewaypb.GatewayPriceChange]{
		{name: "changedAt", header: "CHANGED", value: func(c *gatewaypb.GatewayPriceChange) string { return formatTimestamp(c.GetChangedAt()) }},
		{name: "pattern", header: "MODEL", value: func(c *gatewaypb.GatewayPriceChange) string { return c.GetPattern() }},
		{name: "before", header: "BEFORE", value: func(c *gatewaypb.GatewayPriceChange) string { return formatGatewayTerms(c.GetBefore()) }},
		{name: "after", header: "AFTER", value: func(c *gatewaypb.GatewayPriceChange) string { return formatGatewayTerms(c.GetAfter()) }},
		{name: "changedBy", header: "CHANGED BY", value: func(c *gatewaypb.GatewayPriceChange) string { return c.GetChangedBy() }},
		{name: "changeId", header: "CHANGE ID", value: func(c *gatewaypb.GatewayPriceChange) string { return c.GetChangeId() }},
	},
}

var gatewayPriceResolutionView = view[*gatewaypb.ResolveGatewayPriceResponse]{
	cols: append(append([]column[*gatewaypb.ResolveGatewayPriceResponse]{
		{name: "source", header: "SOURCE", value: func(r *gatewaypb.ResolveGatewayPriceResponse) string {
			switch r.GetSource() {
			case gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE:
				return "enterprise"
			case gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER:
				return "server configuration"
			case gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_BUILT_IN:
				return "built-in list price"
			}
			return "none"
		}},
		{name: "pattern", header: "MATCHED", value: func(r *gatewaypb.ResolveGatewayPriceResponse) string { return r.GetPattern() }},
	}, gatewayTermsColumns(func(r *gatewaypb.ResolveGatewayPriceResponse) *gatewaypb.GatewayPriceTerms { return r.GetTerms() })...),
		column[*gatewaypb.ResolveGatewayPriceResponse]{name: "serverPrice", header: "SERVER PRICE", value: func(r *gatewaypb.ResolveGatewayPriceResponse) string {
			return formatGatewayTerms(r.GetServerTerms())
		}},
	),
}
