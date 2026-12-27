package gateway

import (
	"context"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/simplelru"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

const (
	gatewayVersionWriteCooldown = 30 * time.Second
	gatewayVersionWriteTimeout  = 5 * time.Second
)

type cachedTokenVersion struct {
	version   string
	writtenAt time.Time
}

// OTLPConfig wires dependencies into OTLPReceiver.
type OTLPConfig struct {
	// Auth authenticates the exporting agentgateway. Nil accepts any caller, for
	// local development only.
	Auth               *GatewayAuthenticator
	Store              gatewaystore.Backend
	Prices             *PriceSource // nil uses the prices in Store, then the built-in table
	Capturer           *DatasetCapturer
	S3Sink             *S3AuditSink
	OnUsageUpdated     func(enterpriseID string)
	TelemetryGap       *TelemetryGapTracker
	EventRetentionDays int
	// EventRetentionDaysFor optionally resolves a per-enterprise audit event
	// retention window in days. When nil or returning <= 0, EventRetentionDays
	// is used.
	EventRetentionDaysFor func(ctx context.Context, enterpriseID string) int
	// EventMeter reports whether storing new GatewayEvents audit rows is
	// currently paused for an enterprise. When paused, OTLPReceiver still
	// updates GatewayBudgetUsage via Store.RecordBudgetUsage.
	EventMeter extension.GatewayEventMeter
	Now        func() time.Time
}

// OTLPReceiver implements opentelemetry.proto.collector.trace.v1.TraceServiceServer
// to ingest agentgateway LLM and MCP spans directly into Jennah's gatewaystore,
// budget usage rollups, opt-in dataset capture, and optional S3 audit sink.
type OTLPReceiver struct {
	coltracepb.UnimplementedTraceServiceServer
	cfg OTLPConfig

	versionMu    sync.Mutex
	seenVersions *simplelru.LRU // GatewayAuthResult -> cachedTokenVersion
}

var _ coltracepb.TraceServiceServer = (*OTLPReceiver)(nil)

// NewOTLPReceiver constructs an OTLPReceiver from cfg.
func NewOTLPReceiver(cfg OTLPConfig) *OTLPReceiver {
	if cfg.EventRetentionDays <= 0 {
		cfg.EventRetentionDays = gatewaystore.DefaultEventRetentionDays
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Prices == nil {
		cfg.Prices = NewPriceSource(PriceSourceConfig{Store: cfg.Store, Now: cfg.Now})
	}
	if cfg.Auth == nil {
		cfg.Auth = NewGatewayAuthenticator(GatewayAuthConfig{})
	}
	return &OTLPReceiver{
		cfg:          cfg,
		seenVersions: newGatewayTokenLRU(),
	}
}

func (r *OTLPReceiver) retentionDays(ctx context.Context, enterpriseID string) int {
	if r.cfg.EventRetentionDaysFor != nil && enterpriseID != "" {
		if days := r.cfg.EventRetentionDaysFor(ctx, enterpriseID); days > 0 {
			return days
		}
	}
	return r.cfg.EventRetentionDays
}

// Export processes an OTLP ExportTraceServiceRequest batch from agentgateway
// (or an upstream OpenTelemetry Collector).
func (r *OTLPReceiver) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	gw, err := r.cfg.Auth.Authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if r.cfg.Store == nil {
		return &coltracepb.ExportTraceServiceResponse{}, nil
	}

	var rejected, mismatched int64
	updatedEnts := map[string]struct{}{}

	for _, rs := range req.GetResourceSpans() {
		resAttrs := attrsToMap(rs.GetResource().GetAttributes())
		if gw.EnterpriseID != "" && gw.TokenID != "" {
			if ver := gatewaystore.NormalizeGatewayVersion(firstString(resAttrs, "service.version")); ver != "" {
				r.recordVersion(gw, ver)
			}
		}
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				ev, captureBodies, promptText, respText, ok := r.parseSpan(ctx, resAttrs, sp)
				if !ok {
					continue
				}
				if gw.EnterpriseID != "" && ev.EnterpriseID != gw.EnterpriseID {
					mismatched++
					continue
				}
				ev.GatewayTokenID = gw.TokenID
				llmSpan := isLLMSpan(ev)
				if err := r.price(ctx, &ev, requestedModels(resAttrs, sp)); err != nil {
					glog.Warningf("gateway otlp: price lookup failed for enterprise %s trace=%s span=%s: %v",
						ev.EnterpriseID, ev.TraceID, ev.SpanID, err)
					if llmSpan && r.cfg.TelemetryGap != nil {
						r.cfg.TelemetryGap.RecordOTLPPersistError(ev.EnterpriseID, ev.GatewayTokenID)
					}
					rejected++
					continue
				}
				if r.cfg.EventMeter != nil && r.cfg.EventMeter.AuditPaused(ctx, ev.EnterpriseID) {
					if err := r.cfg.Store.RecordBudgetUsage(ctx, ev); err != nil {
						glog.Warningf("gateway otlp: RecordBudgetUsage failed for enterprise %s trace=%s span=%s: %v",
							ev.EnterpriseID, ev.TraceID, ev.SpanID, err)
						if llmSpan && r.cfg.TelemetryGap != nil {
							r.cfg.TelemetryGap.RecordOTLPPersistError(ev.EnterpriseID, ev.GatewayTokenID)
						}
						rejected++
						continue
					}
					if llmSpan && r.cfg.TelemetryGap != nil {
						r.cfg.TelemetryGap.RecordIngestedLLMSpan(ev.EnterpriseID, ev.GatewayTokenID, false)
					}
					updatedEnts[ev.EnterpriseID] = struct{}{}
					if r.cfg.S3Sink != nil {
						r.cfg.S3Sink.Enqueue(ev)
					}
					if ev.CaptureDataset != "" && r.cfg.Capturer != nil {
						r.cfg.Capturer.Capture(ctx, ev, captureBodies, promptText, respText)
					}
					continue
				}
				inserted, err := r.cfg.Store.RecordEvent(ctx, ev, true)
				if err != nil {
					glog.Warningf("gateway otlp: RecordEvent failed for enterprise %s trace=%s span=%s: %v",
						ev.EnterpriseID, ev.TraceID, ev.SpanID, err)
					if llmSpan && r.cfg.TelemetryGap != nil {
						r.cfg.TelemetryGap.RecordOTLPPersistError(ev.EnterpriseID, ev.GatewayTokenID)
					}
					rejected++
					continue
				}
				if !inserted {
					// Duplicate OTLP retry: already recorded and counted.
					if llmSpan && r.cfg.TelemetryGap != nil {
						r.cfg.TelemetryGap.RecordIngestedLLMSpan(ev.EnterpriseID, ev.GatewayTokenID, true)
					}
					continue
				}
				if llmSpan && r.cfg.TelemetryGap != nil {
					r.cfg.TelemetryGap.RecordIngestedLLMSpan(ev.EnterpriseID, ev.GatewayTokenID, false)
				}
				updatedEnts[ev.EnterpriseID] = struct{}{}
				if r.cfg.S3Sink != nil {
					r.cfg.S3Sink.Enqueue(ev)
				}
				if ev.CaptureDataset != "" && r.cfg.Capturer != nil {
					r.cfg.Capturer.Capture(ctx, ev, captureBodies, promptText, respText)
				}
			}
		}
	}

	if r.cfg.OnUsageUpdated != nil {
		for entID := range updatedEnts {
			r.cfg.OnUsageUpdated(entID)
		}
	}

	resp := &coltracepb.ExportTraceServiceResponse{}
	var problems []string
	if mismatched > 0 {
		glog.Warningf("gateway otlp: rejected %d spans naming another enterprise from gateway token %s of enterprise %s",
			mismatched, gw.TokenID, gw.EnterpriseID)
		problems = append(problems, "one or more spans do not belong to this gateway's enterprise")
	}
	if rejected > 0 {
		problems = append(problems, "one or more spans failed to persist in gatewaystore")
	}
	if len(problems) > 0 {
		resp.PartialSuccess = &coltracepb.ExportTracePartialSuccess{
			RejectedSpans: rejected + mismatched,
			ErrorMessage:  strings.Join(problems, "; "),
		}
	}
	return resp, nil
}

func (r *OTLPReceiver) recordVersion(gw GatewayAuthResult, version string) {
	now := r.cfg.Now()
	r.versionMu.Lock()
	if v, ok := r.seenVersions.Get(gw); ok {
		prev := v.(cachedTokenVersion)
		if prev.version == version || now.Sub(prev.writtenAt) < gatewayVersionWriteCooldown {
			r.versionMu.Unlock()
			return
		}
	}
	entry := cachedTokenVersion{version: version, writtenAt: now}
	r.seenVersions.Add(gw, entry)
	r.versionMu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), gatewayVersionWriteTimeout)
		defer cancel()
		if err := r.cfg.Store.SetTokenVersion(ctx, gw.EnterpriseID, gw.TokenID, version); err != nil {
			glog.Warningf("gateway otlp: record version %q for token %s failed: %v", version, gw.TokenID, err)
			r.versionMu.Lock()
			if cur, ok := r.seenVersions.Peek(gw); ok && cur.(cachedTokenVersion) == entry {
				r.seenVersions.Remove(gw)
			}
			r.versionMu.Unlock()
		}
	}()
}

func isLLMSpan(ev gatewaystore.Event) bool {
	return ev.Model != "" || ev.InputTokens > 0 || ev.OutputTokens > 0 || ev.CachedTokens > 0 || ev.CacheWriteTokens > 0
}

// price sets ev's cost and pricing status. When the provider answers under a
// name that has no price, it uses the price of the model that was requested,
// which is the one ext_authz checked.
func (r *OTLPReceiver) price(ctx context.Context, ev *gatewaystore.Event, requested []string) error {
	ev.USDMicros, ev.PricingStatus = 0, gatewaystore.PricingNotApplicable
	if !chargeable(ev.Model, ev.InputTokens, ev.OutputTokens, ev.CachedTokens, ev.CacheWriteTokens) {
		return nil
	}
	prices, err := r.cfg.Prices.For(ctx, ev.EnterpriseID)
	if err != nil {
		return err
	}
	for _, model := range append([]string{ev.Model}, requested...) {
		ev.USDMicros, ev.PricingStatus = prices.ComputeWithCacheWrite(model, ev.InputTokens, ev.OutputTokens, ev.CachedTokens, ev.CacheWriteTokens)
		if ev.PricingStatus == gatewaystore.PricingPriced {
			return nil
		}
	}
	ev.PricingStatus = gatewaystore.PricingUnpriced
	return nil
}

// requestedModels returns the names under which a span's model was requested.
func requestedModels(resAttrs map[string]*commonpb.AnyValue, sp *tracepb.Span) []string {
	spanAttrs := attrsToMap(sp.GetAttributes())
	var out []string
	for _, key := range []string{"gen_ai.request.model", HeaderModel} {
		for _, attrs := range []map[string]*commonpb.AnyValue{spanAttrs, resAttrs} {
			if m := firstString(attrs, key); m != "" {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

// parseSpan reads one span into an event. The caller prices it.
func (r *OTLPReceiver) parseSpan(ctx context.Context, resAttrs map[string]*commonpb.AnyValue, sp *tracepb.Span) (gatewaystore.Event, bool, string, string, bool) {
	attrs := make(map[string]*commonpb.AnyValue, len(resAttrs)+len(sp.GetAttributes()))
	for k, v := range resAttrs {
		attrs[k] = v
	}
	for _, kv := range sp.GetAttributes() {
		attrs[kv.GetKey()] = kv.GetValue()
	}

	orgID := firstString(attrs, HeaderOrgID, "jennah.org_id", "org_id")
	if orgID == "" {
		return gatewaystore.Event{}, false, "", "", false
	}

	occurredAt := r.cfg.Now().UTC()
	if sp.GetStartTimeUnixNano() > 0 {
		occurredAt = time.Unix(0, int64(sp.GetStartTimeUnixNano())).UTC()
	}
	var latencyMS int32
	if sp.GetEndTimeUnixNano() > sp.GetStartTimeUnixNano() && sp.GetStartTimeUnixNano() > 0 {
		latencyMS = int32((sp.GetEndTimeUnixNano() - sp.GetStartTimeUnixNano()) / uint64(time.Millisecond))
	}

	model := firstString(attrs,
		"gen_ai.response.model",
		"gen_ai.request.model",
		HeaderModel,
		"jennah.model",
		"model",
	)
	mcpMethod := firstString(attrs, "mcp.method.name", "mcp.method")
	mcpTool := firstString(attrs, "mcp.tool.name", HeaderMCPTool, "jennah.mcp_tool", "mcp_tool")

	inputTok := firstInt64(attrs,
		"gen_ai.usage.input_tokens",
		"gen_ai.usage.prompt_tokens",
		"llm.usage.prompt_tokens",
	)
	outputTok := firstInt64(attrs,
		"gen_ai.usage.output_tokens",
		"gen_ai.usage.completion_tokens",
		"llm.usage.completion_tokens",
	)
	cachedTok := firstInt64(attrs,
		"gen_ai.usage.cache_read.input_tokens",
		"gen_ai.usage.cached_tokens",
		"gen_ai.usage.input_tokens.cached",
	)
	cacheWriteTok := firstInt64(attrs,
		"gen_ai.usage.cache_creation.input_tokens",
		"gen_ai.usage.cache_write.input_tokens",
		"anthropic.usage.cache_creation_input_tokens",
	)

	httpStatus := int32(firstInt64(attrs, "http.response.status_code", "http.status_code"))
	outcome := gatewaystore.OutcomeAllow
	reason := ""
	if httpStatus == 401 || httpStatus == 403 || httpStatus == 429 {
		outcome = gatewaystore.OutcomeDeny
	} else if httpStatus >= 500 || sp.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		outcome = gatewaystore.OutcomeError
		reason = sp.GetStatus().GetMessage()
	}

	captureBodies := firstBool(attrs, "x-jennah-capture-bodies", "jennah.capture_bodies", "capture_bodies")
	promptText := firstString(attrs, "gen_ai.prompt", "gen_ai.input.messages")
	respText := firstString(attrs, "gen_ai.completion", "gen_ai.output.messages")
	if promptText == "" || respText == "" {
		for _, ev := range sp.GetEvents() {
			evAttrs := attrsToMap(ev.GetAttributes())
			switch ev.GetName() {
			case "gen_ai.content.prompt", "gen_ai.user.message":
				if promptText == "" {
					promptText = firstString(evAttrs, "gen_ai.prompt", "content", "gen_ai.content")
				}
			case "gen_ai.content.completion", "gen_ai.choice":
				if respText == "" {
					respText = firstString(evAttrs, "gen_ai.completion", "content", "gen_ai.content")
				}
			}
		}
	}

	ev := gatewaystore.Event{
		EnterpriseID:     orgID,
		EventID:          uuid.NewString(),
		OccurredAt:       occurredAt,
		TraceID:          hex.EncodeToString(sp.GetTraceId()),
		SpanID:           hex.EncodeToString(sp.GetSpanId()),
		ActorID:          firstString(attrs, HeaderActorID, "jennah.actor_id", "actor_id"),
		AuthType:         firstString(attrs, HeaderAuthType, "jennah.auth_type", "auth_type"),
		KeyID:            firstString(attrs, HeaderKeyID, "jennah.key_id", "key_id"),
		Role:             firstString(attrs, HeaderRole, "jennah.role", "role"),
		Method:           firstString(attrs, "http.request.method", "http.method"),
		Path:             firstString(attrs, "url.path", "http.target", "http.route"),
		Model:            model,
		MCPMethod:        mcpMethod,
		MCPTool:          mcpTool,
		PolicyID:         firstString(attrs, HeaderPolicyID, "jennah.policy_id", "policy_id"),
		Outcome:          outcome,
		Reason:           reason,
		HTTPStatus:       httpStatus,
		LatencyMS:        latencyMS,
		InputTokens:      inputTok,
		OutputTokens:     outputTok,
		CachedTokens:     cachedTok,
		CacheWriteTokens: cacheWriteTok,
		CaptureDataset:   firstString(attrs, HeaderCaptureDataset, "jennah.capture_dataset", "capture_dataset"),
		ExpiresAt:        occurredAt.Add(time.Duration(r.retentionDays(ctx, orgID)) * 24 * time.Hour),
	}
	return ev, captureBodies, promptText, respText, true
}

func attrsToMap(kvs []*commonpb.KeyValue) map[string]*commonpb.AnyValue {
	m := make(map[string]*commonpb.AnyValue, len(kvs))
	for _, kv := range kvs {
		m[kv.GetKey()] = kv.GetValue()
	}
	return m
}

func firstString(attrs map[string]*commonpb.AnyValue, keys ...string) string {
	for _, k := range keys {
		v, ok := attrs[k]
		if !ok || v == nil {
			continue
		}
		switch val := v.Value.(type) {
		case *commonpb.AnyValue_StringValue:
			if s := strings.TrimSpace(val.StringValue); s != "" {
				return s
			}
		case *commonpb.AnyValue_IntValue:
			return strconv.FormatInt(val.IntValue, 10)
		}
	}
	return ""
}

func firstInt64(attrs map[string]*commonpb.AnyValue, keys ...string) int64 {
	for _, k := range keys {
		v, ok := attrs[k]
		if !ok || v == nil {
			continue
		}
		switch val := v.Value.(type) {
		case *commonpb.AnyValue_IntValue:
			return val.IntValue
		case *commonpb.AnyValue_DoubleValue:
			return int64(val.DoubleValue)
		case *commonpb.AnyValue_StringValue:
			if n, err := strconv.ParseInt(strings.TrimSpace(val.StringValue), 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

func firstBool(attrs map[string]*commonpb.AnyValue, keys ...string) bool {
	for _, k := range keys {
		v, ok := attrs[k]
		if !ok || v == nil {
			continue
		}
		switch val := v.Value.(type) {
		case *commonpb.AnyValue_BoolValue:
			return val.BoolValue
		case *commonpb.AnyValue_StringValue:
			if b, err := strconv.ParseBool(strings.TrimSpace(val.StringValue)); err == nil {
				return b
			}
		}
	}
	return false
}
