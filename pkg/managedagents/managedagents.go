// Package managedagents describes the agents Jennah runs for an enterprise
// (rebuild-mcp-surface, design D6): what each does, the datasets it keeps and how
// they are named, how to read its current state, and what its events mean. The
// MCP surface serves these to models so a question about a managed agent is
// answered from its datasets with the ordinary dataset tools, with no tool per
// agent.
//
// Each manifest's content belongs to the agent's own repository, which owns its
// datasets' shape; it is copied here, versioned with the platform. The console's
// catalog (app/src/lib/catalog.ts) keeps its own entries for now, and a test
// checks every catalog id has a manifest here.
package managedagents

import (
	"regexp"
	"sort"
)

// Manifest is one managed agent's description.
type Manifest struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Summary    string   `json:"summary"`
	Repository string   `json:"repository"`
	Docs       string   `json:"docs"`
	Datasets   []string `json:"datasets" jsonschema:"how its datasets are named, with placeholders"`
	// ReadState says how to read the agent's current state with the dataset
	// tools.
	ReadState string `json:"readState"`
	// Events explains each event kind it writes, by kind.
	Events map[string]string `json:"events,omitempty"`
	// Notes are anything else a reader needs, in order.
	Notes []string `json:"notes,omitempty"`

	// install matches one of its dataset ids and yields the install's key.
	install func(datasetID string) (key string, ok bool)
}

// Install names one installation of a managed agent the caller can read.
type Install struct {
	Key      string   `json:"key" jsonschema:"what identifies this installation, such as msp/payer"`
	Datasets []string `json:"datasets"`
}

// All returns every manifest, by id.
func All() []Manifest {
	out := []Manifest{guardrail}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns one manifest by id.
func Get(id string) (Manifest, bool) {
	for _, m := range All() {
		if m.ID == id {
			return m, true
		}
	}
	return Manifest{}, false
}

// Installs groups the dataset ids a caller reads into a manifest's
// installations.
func (m Manifest) Installs(datasetIDs []string) []Install {
	by := map[string]*Install{}
	var keys []string
	for _, id := range datasetIDs {
		key, ok := m.install(id)
		if !ok {
			continue
		}
		if by[key] == nil {
			by[key] = &Install{Key: key}
			keys = append(keys, key)
		}
		by[key].Datasets = append(by[key].Datasets, id)
	}
	sort.Strings(keys)
	out := make([]Install, 0, len(keys))
	for _, k := range keys {
		sort.Strings(by[k].Datasets)
		out = append(out, *by[k])
	}
	return out
}

const guardrailRepo = "https://github.com/alphauslabs/aws-spend-guardrail"

// guardrailDataset is the guardrail's per-payer-org dataset id, as its schema
// package names it: guardrail.<msp>.<payer>.config|inbox. The shared
// guardrail.prices dataset is not an installation.
var guardrailDataset = regexp.MustCompile(`^guardrail\.([a-z0-9]([a-z0-9_-]*[a-z0-9])?)\.([0-9]{12})\.(config|inbox)$`)

var guardrail = Manifest{
	ID:   "aws-spend-guardrail",
	Name: "AWS Spend Guardrail",
	Summary: "Freezes new AWS spend per account or OU when it reaches a ceiling, by attaching a service control policy, " +
		"without stopping or deleting anything running; optionally cuts off Amazon Bedrock and AgentCore access when AI spend passes a cap. " +
		"It runs in each payer (management) account; its config, events, and loosening approvals are kept in Jennah.",
	Repository: guardrailRepo,
	Docs:       guardrailRepo + "/tree/main/docs",
	Datasets: []string{
		"guardrail.<msp>.<payer>.config: table config_versions, one row per published config version (version, document, note, published_at)",
		"guardrail.<msp>.<payer>.inbox: table events, one row per thing the guard did (event_id, occurred_at, kind, scope, config_version, guard_version, detail)",
		"guardrail.prices: the enterprise's shared AI price table, read by every guard",
	},
	ReadState: "The guard's current state is the detail of the newest `heartbeat` event in the payer org's inbox: " +
		"query_rows on guardrail.<msp>.<payer>.inbox, table events, where kind=heartbeat, orderBy occurred_at:desc, limit 1. " +
		"With state_layout 1 its detail lists every scope in force (target, mode, ceiling_usd, threshold_pct, actual_usd as AWS Budgets last reported it, and frozen with since and how for a frozen scope), " +
		"the pending loosening with its approval_id, excluded and unprotected accounts, and, with the AI guard on, ai.cutoffs and whether ai.trail is stalled. " +
		"A heartbeat is written daily and whenever that state changes. A heartbeat older than 26 hours means the guard has stopped reporting.",
	Events: map[string]string{
		"heartbeat":                   "The guard's state (see readState); reason daily or change.",
		"freeze":                      "A scope's freeze policy was attached; detail has actual_usd, ceiling_usd, threshold_pct, and how (budget_action or guard_attach).",
		"would_freeze":                "A dry-run scope reached its threshold; nothing was attached.",
		"lift":                        "A freeze was lifted; detail has the reason (such as a raised ceiling, a new period, or the stack deleted) and how.",
		"freeze_carried":              "The guard re-attached a freeze that AWS detached when a budget changed.",
		"config_applied":              "A config version was applied in full.",
		"config_partially_applied":    "Only the tightening parts of a loosening version were applied.",
		"config_rejected":             "A published config version was invalid and not applied.",
		"loosening_raised":            "A loosening version is waiting for approval; detail has approval_id and the reason given.",
		"loosening_approved":          "Its approval was approved; it applies after the loosening delay.",
		"loosening_rejected":          "Its approval was rejected; the stricter config stays.",
		"loosening_expired":           "Nobody answered in time; the stricter config stays.",
		"loosening_cancelled":         "A newer version superseded it.",
		"guard_installed":             "A new install's first run; outcome resumed, fresh, or not_done.",
		"drift":                       "A recorded freeze and the policy actually attached disagree.",
		"unprotected_account":         "An active account no scope covers or excludes.",
		"stale_scope":                 "A scope names an account not in the organization.",
		"alert_recipient_subscribed":  "The guard subscribed a config alert recipient.",
		"alert_recipient_removed":     "The guard unsubscribed a recipient no longer in the config.",
		"alert_recipient_unconfirmed": "A recipient hasn't confirmed its subscription.",
		"cutoff":                      "The AI guard cut off an account's Bedrock and AgentCore access.",
		"would_cutoff":                "Dry run: the AI guard would have cut off an account.",
		"cutoff_lifted":               "An AI cutoff was lifted.",
		"trail_stalled":               "The AI guard can't read new CloudTrail files.",
		"trail_resumed":               "The AI guard reads the trail again.",
		"usage_summary":               "One account and model's AI usage for an hour.",
		"prices_applied":              "The guard started using a shared price version.",
	},
	Notes: []string{
		"A loosening (a raised ceiling, a removed scope, a changed alert recipient) applies only after a person approves it; its approval_id opens with get_approval.",
		"Spend from AWS Budgets lags actual cost by hours.",
	},
	install: func(id string) (string, bool) {
		m := guardrailDataset.FindStringSubmatch(id)
		if m == nil || m[1] == "prices" {
			return "", false
		}
		return m[1] + "/" + m[3], true
	},
}
