package gateway

import (
	"context"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/simplelru"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	gatewayVersionWriteCooldown = 30 * time.Second
	gatewayVersionWriteTimeout  = 5 * time.Second

	AuthTypeOTLP           = "otlp"
	AuthTypeOTLPAnthropic  = "otlp_anthropic"
	AuthTypeOTLPClaudeCode = "otlp_claude_code"
)

type cachedTokenVersion struct {
	version   string
	writtenAt time.Time
}

// OTLPSinkConfig configures passive OTLP telemetry sink defaults.
type OTLPSinkConfig struct {
	// DefaultEnterpriseID is an optional fallback when an OTLP item omits an org
	// attribute under sharedSecret or unauthenticated local dev.
	DefaultEnterpriseID string
	// CountTowardBudgets controls whether passive OTLP telemetry increments
	// inline GatewayBudgetUsage rollups. Defaults to false.
	CountTowardBudgets bool
	// MaxRequestBytes bounds raw and gzip-decompressed OTLP/HTTP request bodies.
	// Defaults to DefaultOTLPMaxRequestBytes (8 MiB).
	MaxRequestBytes int
	// CaptureDataset is an optional operator default Dataset name for opt-in
	// trace, event, and metric capture.
	CaptureDataset string
	// CaptureBodies enables prompt, response, and user-prompt body capture by
	// default. Requires CaptureDataset.
	CaptureBodies bool
	// MetricsTable is the logical table name inside the capture dataset used for
	// OTLP metrics. Defaults to DefaultMetricsTableName ("otel_metrics").
	MetricsTable string
}

// OTLPPlanLookup checks an enterprise's current tier and gateway grace start
// when EnforcePlan is enabled on OTLPReceiver. authstore.Backend satisfies it.
type OTLPPlanLookup interface {
	GatewayPlanLookup
	EntitlementFor(ctx context.Context, enterpriseID string) (authstore.EnterpriseEntitlement, error)
}

type cachedOTLPPlanLookup interface {
	EntitlementForCached(ctx context.Context, enterpriseID string) (authstore.EnterpriseEntitlement, error)
}

// OTLPConfig wires dependencies into OTLPReceiver.
type OTLPConfig struct {
	// Auth authenticates the exporting agentgateway or OTLP client. Nil accepts
	// any caller, for local development only.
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
	// currently paused for an enterprise. When paused, active agentgateway spans
	// (or passive items with CountTowardBudgets enabled) still update
	// GatewayBudgetUsage via Store.RecordBudgetUsage.
	EventMeter extension.GatewayEventMeter
	// EnforcePlan refuses OTLP exports for an enterprise whose plan stopped
	// including the gateway more than entitlements.GatewayGrace ago.
	EnforcePlan bool
	// Plans resolves enterprise tier and grace start when EnforcePlan is true.
	Plans OTLPPlanLookup
	// OTLPSink configures passive OTLP sink defaults.
	OTLPSink OTLPSinkConfig
	Now      func() time.Time
}

// OTLPReceiver implements OTLP TraceService, LogsService, and MetricsService
// ingestion into Jennah's gatewaystore, opt-in dataset capture, and optional S3
// audit sink.
type OTLPReceiver struct {
	coltracepb.UnimplementedTraceServiceServer
	cfg OTLPConfig

	versionMu    sync.Mutex
	seenVersions *simplelru.LRU // GatewayAuthResult -> cachedTokenVersion
}

type otlpLogsServer struct {
	collogspb.UnimplementedLogsServiceServer
	r *OTLPReceiver
}

func (s otlpLogsServer) Export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	return s.r.ExportLogs(ctx, req)
}

type otlpMetricsServer struct {
	colmetricspb.UnimplementedMetricsServiceServer
	r *OTLPReceiver
}

func (s otlpMetricsServer) Export(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	return s.r.ExportMetrics(ctx, req)
}

var (
	_ coltracepb.TraceServiceServer = (*OTLPReceiver)(nil)
	_ OTLPExporter                  = (*OTLPReceiver)(nil)
)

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
	if cfg.OTLPSink.MaxRequestBytes <= 0 {
		cfg.OTLPSink.MaxRequestBytes = DefaultOTLPMaxRequestBytes
	}
	cfg.OTLPSink.DefaultEnterpriseID = strings.TrimSpace(cfg.OTLPSink.DefaultEnterpriseID)
	cfg.OTLPSink.CaptureDataset = strings.TrimSpace(cfg.OTLPSink.CaptureDataset)
	cfg.OTLPSink.MetricsTable = strings.TrimSpace(cfg.OTLPSink.MetricsTable)
	if cfg.OTLPSink.MetricsTable == "" {
		cfg.OTLPSink.MetricsTable = DefaultMetricsTableName
	}
	if cfg.OTLPSink.CaptureBodies && cfg.OTLPSink.CaptureDataset == "" {
		cfg.OTLPSink.CaptureBodies = false
	}
	return &OTLPReceiver{
		cfg:          cfg,
		seenVersions: newGatewayTokenLRU(),
	}
}

// LogsServiceServer returns a collogspb.LogsServiceServer backed by r.
func (r *OTLPReceiver) LogsServiceServer() collogspb.LogsServiceServer {
	return otlpLogsServer{r: r}
}

// MetricsServiceServer returns a colmetricspb.MetricsServiceServer backed by r.
func (r *OTLPReceiver) MetricsServiceServer() colmetricspb.MetricsServiceServer {
	return otlpMetricsServer{r: r}
}

func (r *OTLPReceiver) checkPlan(ctx context.Context, enterpriseID string) error {
	if !r.cfg.EnforcePlan || r.cfg.Plans == nil || enterpriseID == "" {
		return nil
	}
	var (
		ent authstore.EnterpriseEntitlement
		err error
	)
	if cached, ok := r.cfg.Plans.(cachedOTLPPlanLookup); ok {
		ent, err = cached.EntitlementForCached(ctx, enterpriseID)
	} else {
		ent, err = r.cfg.Plans.EntitlementFor(ctx, enterpriseID)
	}
	if err != nil {
		glog.Errorf("gateway otlp: entitlement lookup failed for enterprise %s: %v", enterpriseID, err)
		return status.Error(codes.Unavailable, "gateway plan store is temporarily unavailable")
	}
	st, _ := entitlements.NewState(ent.Tier, ent.TrialEndsAt)
	if st.Ent().GatewayGovernance {
		return nil
	}
	start, err := r.cfg.Plans.GatewayGraceStart(ctx, enterpriseID)
	if err != nil {
		glog.Errorf("gateway otlp: grace start lookup failed for enterprise %s: %v", enterpriseID, err)
		return status.Error(codes.Unavailable, "gateway plan store is temporarily unavailable")
	}
	if entitlements.GatewayStopped(st, start, r.cfg.Now()) {
		return status.Error(codes.PermissionDenied, "This enterprise's plan no longer includes the agent gateway. Move to a plan that includes it to restore the gateway.")
	}
	return nil
}

type otlpPlanMemo struct {
	r    *OTLPReceiver
	seen map[string]error
}

func newOTLPPlanMemo(r *OTLPReceiver) *otlpPlanMemo {
	return &otlpPlanMemo{r: r, seen: make(map[string]error)}
}

func (m *otlpPlanMemo) check(ctx context.Context, enterpriseID string) error {
	if !m.r.cfg.EnforcePlan || m.r.cfg.Plans == nil || enterpriseID == "" {
		return nil
	}
	if err, ok := m.seen[enterpriseID]; ok {
		return err
	}
	err := m.r.checkPlan(ctx, enterpriseID)
	m.seen[enterpriseID] = err
	return err
}

func (r *OTLPReceiver) resolveAttribution(gw GatewayAuthResult, attrs map[string]*commonpb.AnyValue) (orgID string, passive bool, mismatch bool, skip bool) {
	explicitOrg := firstString(attrs, HeaderOrgID, "jennah.org_id", "org_id")
	hasGatewayProvenance := firstString(attrs, HeaderOrgID) != "" || firstString(attrs, HeaderAuthType) != ""
	if explicitOrg != "" {
		if gw.EnterpriseID != "" && explicitOrg != gw.EnterpriseID {
			return "", false, true, false
		}
		return explicitOrg, !hasGatewayProvenance, false, false
	}
	if strings.EqualFold(firstString(attrs, "service.name"), "agentgateway") {
		// Governed agentgateway spans always carry x-jennah-org-id; spans from
		// agentgateway without an org attribute are internal child or health-check
		// spans and must not be ingested as passive OTLP sink events.
		return "", false, false, true
	}
	if gw.EnterpriseID != "" {
		return gw.EnterpriseID, true, false, false
	}
	if r.cfg.OTLPSink.DefaultEnterpriseID != "" {
		return r.cfg.OTLPSink.DefaultEnterpriseID, true, false, false
	}
	return "", false, false, true
}

func (r *OTLPReceiver) resolveCapture(ctx context.Context, attrs map[string]*commonpb.AnyValue) (dataset string, captureBodies bool) {
	dataset = firstString(attrs, "jennah.capture_dataset", HeaderCaptureDataset, "capture_dataset")
	attrBodies, hasAttrBodies := firstBoolOK(attrs, "jennah.capture_bodies", HeaderCaptureBodies, "capture_bodies")
	if hasAttrBodies {
		captureBodies = attrBodies
	}

	var mdHeaderDS string
	var mdHeaderBodies bool
	var hasHeaderBodies bool
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get(HeaderCaptureDataset); len(vals) > 0 {
			mdHeaderDS = strings.TrimSpace(vals[0])
		}
		if vals := md.Get(HeaderCaptureBodies); len(vals) > 0 {
			if b, err := strconv.ParseBool(strings.TrimSpace(vals[0])); err == nil {
				mdHeaderBodies = b
				hasHeaderBodies = true
			}
		}
	}

	if dataset == "" {
		dataset = mdHeaderDS
	}
	if dataset == "" {
		dataset = r.cfg.OTLPSink.CaptureDataset
	}
	if !hasAttrBodies {
		if hasHeaderBodies {
			captureBodies = mdHeaderBodies
		} else {
			captureBodies = r.cfg.OTLPSink.CaptureBodies
		}
	}
	if dataset == "" {
		captureBodies = false
	}
	return dataset, captureBodies
}

func mergeAttrs(resAttrs map[string]*commonpb.AnyValue, itemKVs []*commonpb.KeyValue) map[string]*commonpb.AnyValue {
	attrs := make(map[string]*commonpb.AnyValue, len(resAttrs)+len(itemKVs))
	for k, v := range resAttrs {
		attrs[k] = v
	}
	for _, kv := range itemKVs {
		attrs[kv.GetKey()] = kv.GetValue()
	}
	return attrs
}

func isPassiveTraceRelevant(sp *tracepb.Span, attrs map[string]*commonpb.AnyValue, ev gatewaystore.Event) bool {
	if isLLMSpan(ev) || ev.MCPTool != "" || ev.MCPMethod != "" {
		return true
	}
	name := sp.GetName()
	if strings.HasPrefix(name, "anthropic.") || strings.HasPrefix(name, "claude_code.") || strings.HasPrefix(name, "gen_ai.") {
		return true
	}
	return firstString(attrs, "gen_ai.system", "gen_ai.provider.name", "gen_ai.operation.name") != ""
}

// isClaudePlatformWrapperSpan reports whether sp is a Claude Platform
// server-side parent span whose token usage is already accounted for by child
// anthropic.model_request, anthropic.compaction, or
// anthropic.session.outcome_evaluation spans.
//
// Claude Platform repeats aggregate tokens on wrapper spans while placing
// full-content prompt and response bodies only on those wrapper spans.
// Wrapper spans with zero tokens and a non-allow outcome (for example, HTTP
// 429 or 5xx failures that never spawned a model request) are kept so
// pre-model errors remain auditable. SDK-only spans (service.name !=
// "claude-platform" or SPAN_KIND_CLIENT) are never treated as wrappers.
func isClaudePlatformWrapperSpan(sp *tracepb.Span, attrs map[string]*commonpb.AnyValue, ev gatewaystore.Event) bool {
	if !strings.EqualFold(firstString(attrs, "service.name"), "claude-platform") {
		return false
	}
	if sp.GetKind() == tracepb.Span_SPAN_KIND_CLIENT {
		return false
	}
	switch sp.GetName() {
	case "anthropic.messages.create", "anthropic.chat.completions.create", "anthropic.session.turn":
	default:
		return false
	}
	hasTokens := ev.InputTokens > 0 || ev.OutputTokens > 0 || ev.CachedTokens > 0 || ev.CacheWriteTokens > 0
	if !hasTokens && ev.Outcome != gatewaystore.OutcomeAllow {
		return false
	}
	return true
}

func passiveTraceAuthType(spanName string, attrs map[string]*commonpb.AnyValue) string {
	svc := strings.ToLower(firstString(attrs, "service.name"))
	if strings.HasPrefix(spanName, "anthropic.") || svc == "claude-platform" {
		return AuthTypeOTLPAnthropic
	}
	if strings.HasPrefix(spanName, "claude_code.") || svc == "claude-code" || svc == "claude-code-desktop" {
		return AuthTypeOTLPClaudeCode
	}
	return AuthTypeOTLP
}

func (r *OTLPReceiver) retentionDays(ctx context.Context, enterpriseID string) int {
	if r.cfg.EventRetentionDaysFor != nil && enterpriseID != "" {
		if days := r.cfg.EventRetentionDaysFor(ctx, enterpriseID); days > 0 {
			return days
		}
	}
	return r.cfg.EventRetentionDays
}

// Export implements coltracepb.TraceServiceServer by delegating to ExportTraces.
func (r *OTLPReceiver) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	return r.ExportTraces(ctx, req)
}

// ExportTraces processes an OTLP ExportTraceServiceRequest batch from
// agentgateway, Claude Platform, Claude Code, or an OpenTelemetry Collector.
func (r *OTLPReceiver) ExportTraces(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	gw, err := r.cfg.Auth.Authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if gw.EnterpriseID != "" {
		if err := r.checkPlan(ctx, gw.EnterpriseID); err != nil {
			return nil, err
		}
	}
	if r.cfg.Store == nil {
		return &coltracepb.ExportTraceServiceResponse{}, nil
	}

	type pendingTrace struct {
		ev               gatewaystore.Event
		incrementBudgets bool
		feedGap          bool
		captureBodies    bool
		promptText       string
		respText         string
	}
	var rejected, mismatched, planDenied, accepted int64
	var lastPlanErr error
	updatedEnts := map[string]struct{}{}
	plans := newOTLPPlanMemo(r)
	var pausedPending []pendingTrace
	var auditPending []pendingTrace

	for _, rs := range req.GetResourceSpans() {
		resAttrs := attrsToMap(rs.GetResource().GetAttributes())
		if gw.EnterpriseID != "" && gw.TokenID != "" && r.cfg.Store != nil {
			if ver := gatewaystore.NormalizeGatewayVersion(firstString(resAttrs, "service.version")); ver != "" {
				r.recordVersion(gw, ver)
			}
		}
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				if sp.GetName() == "anthropic.test" {
					continue
				}
				attrs := mergeAttrs(resAttrs, sp.GetAttributes())
				orgID, passive, mismatch, skip := r.resolveAttribution(gw, attrs)
				if mismatch {
					mismatched++
					continue
				}
				if skip {
					continue
				}
				if gw.EnterpriseID == "" {
					if err := plans.check(ctx, orgID); err != nil {
						if status.Code(err) == codes.PermissionDenied {
							planDenied++
							lastPlanErr = err
						} else {
							rejected++
						}
						continue
					}
				}

				ev, captureBodies, promptText, respText := r.buildSpanEvent(ctx, orgID, passive, attrs, sp)
				if passive && !isPassiveTraceRelevant(sp, attrs, ev) {
					continue
				}
				ev.GatewayTokenID = gw.TokenID
				if passive && isClaudePlatformWrapperSpan(sp, attrs, ev) {
					accepted++
					if ev.CaptureDataset != "" && r.cfg.Capturer != nil {
						if err := r.price(ctx, &ev, requestedModels(resAttrs, sp)); err != nil {
							glog.Warningf("gateway otlp: price lookup failed for captured wrapper span enterprise %s trace=%s span=%s: %v",
								ev.EnterpriseID, ev.TraceID, ev.SpanID, err)
						} else {
							r.cfg.Capturer.Capture(ctx, ev, captureBodies, promptText, respText)
						}
					}
					continue
				}
				accepted++
				llmSpan := isLLMSpan(ev)
				incrementBudgets := !passive || r.cfg.OTLPSink.CountTowardBudgets
				feedGap := !passive && llmSpan && r.cfg.TelemetryGap != nil

				if err := r.price(ctx, &ev, requestedModels(resAttrs, sp)); err != nil {
					glog.Warningf("gateway otlp: price lookup failed for enterprise %s trace=%s span=%s: %v",
						ev.EnterpriseID, ev.TraceID, ev.SpanID, err)
					if feedGap {
						r.cfg.TelemetryGap.RecordOTLPPersistError(ev.EnterpriseID, ev.GatewayTokenID)
					}
					rejected++
					continue
				}
				item := pendingTrace{
					ev:               ev,
					incrementBudgets: incrementBudgets,
					feedGap:          feedGap,
					captureBodies:    captureBodies,
					promptText:       promptText,
					respText:         respText,
				}
				if r.cfg.EventMeter != nil && r.cfg.EventMeter.AuditPaused(ctx, ev.EnterpriseID) {
					if incrementBudgets {
						pausedPending = append(pausedPending, item)
						continue
					}
					if feedGap {
						r.cfg.TelemetryGap.RecordIngestedLLMSpan(ev.EnterpriseID, ev.GatewayTokenID, false)
					}
					if r.cfg.S3Sink != nil {
						r.cfg.S3Sink.Enqueue(ev)
					}
					if ev.CaptureDataset != "" && r.cfg.Capturer != nil {
						r.cfg.Capturer.Capture(ctx, ev, captureBodies, promptText, respText)
					}
					continue
				}
				auditPending = append(auditPending, item)
			}
		}
	}

	finishTrace := func(it pendingTrace) {
		if it.feedGap {
			r.cfg.TelemetryGap.RecordIngestedLLMSpan(it.ev.EnterpriseID, it.ev.GatewayTokenID, false)
		}
		if it.incrementBudgets {
			updatedEnts[it.ev.EnterpriseID] = struct{}{}
		}
		if r.cfg.S3Sink != nil {
			r.cfg.S3Sink.Enqueue(it.ev)
		}
		if it.ev.CaptureDataset != "" && r.cfg.Capturer != nil {
			r.cfg.Capturer.Capture(ctx, it.ev, it.captureBodies, it.promptText, it.respText)
		}
	}

	if len(pausedPending) > 0 {
		if br, ok := r.cfg.Store.(gatewaystore.BatchRecorder); ok {
			entOrder := make([]string, 0, 1)
			groups := make(map[string][]pendingTrace)
			for _, it := range pausedPending {
				if _, seen := groups[it.ev.EnterpriseID]; !seen {
					entOrder = append(entOrder, it.ev.EnterpriseID)
				}
				groups[it.ev.EnterpriseID] = append(groups[it.ev.EnterpriseID], it)
			}
			for _, entID := range entOrder {
				group := groups[entID]
				evs := make([]gatewaystore.Event, len(group))
				for i, it := range group {
					evs[i] = it.ev
				}
				if err := br.RecordBudgetUsageBatch(ctx, evs); err != nil {
					glog.Warningf("gateway otlp: RecordBudgetUsageBatch failed for enterprise %s (%d spans): %v",
						entID, len(group), err)
					for _, it := range group {
						if it.feedGap {
							r.cfg.TelemetryGap.RecordOTLPPersistError(it.ev.EnterpriseID, it.ev.GatewayTokenID)
						}
					}
					rejected += int64(len(group))
					continue
				}
				for _, it := range group {
					finishTrace(it)
				}
			}
		} else {
			for _, it := range pausedPending {
				if err := r.cfg.Store.RecordBudgetUsage(ctx, it.ev); err != nil {
					glog.Warningf("gateway otlp: RecordBudgetUsage failed for enterprise %s trace=%s span=%s: %v",
						it.ev.EnterpriseID, it.ev.TraceID, it.ev.SpanID, err)
					if it.feedGap {
						r.cfg.TelemetryGap.RecordOTLPPersistError(it.ev.EnterpriseID, it.ev.GatewayTokenID)
					}
					rejected++
					continue
				}
				finishTrace(it)
			}
		}
	}

	if len(auditPending) > 0 {
		if br, ok := r.cfg.Store.(gatewaystore.BatchRecorder); ok {
			entOrder := make([]string, 0, 1)
			groups := make(map[string][]pendingTrace)
			for _, it := range auditPending {
				if _, seen := groups[it.ev.EnterpriseID]; !seen {
					entOrder = append(entOrder, it.ev.EnterpriseID)
				}
				groups[it.ev.EnterpriseID] = append(groups[it.ev.EnterpriseID], it)
			}
			for _, entID := range entOrder {
				group := groups[entID]
				batch := make([]gatewaystore.BatchEvent, len(group))
				for i, it := range group {
					batch[i] = gatewaystore.BatchEvent{
						Event:            it.ev,
						IncrementBudgets: it.incrementBudgets,
					}
				}
				inserted, err := br.RecordEventsBatch(ctx, batch)
				if err != nil {
					glog.Warningf("gateway otlp: RecordEventsBatch failed for enterprise %s (%d spans): %v",
						entID, len(group), err)
					for _, it := range group {
						if it.feedGap {
							r.cfg.TelemetryGap.RecordOTLPPersistError(it.ev.EnterpriseID, it.ev.GatewayTokenID)
						}
					}
					rejected += int64(len(group))
					continue
				}
				for i, it := range group {
					if i >= len(inserted) || !inserted[i] {
						// Duplicate OTLP retry: already recorded and counted.
						if it.feedGap {
							r.cfg.TelemetryGap.RecordIngestedLLMSpan(it.ev.EnterpriseID, it.ev.GatewayTokenID, true)
						}
						continue
					}
					finishTrace(it)
				}
			}
		} else {
			for _, it := range auditPending {
				inserted, err := r.cfg.Store.RecordEvent(ctx, it.ev, it.incrementBudgets)
				if err != nil {
					glog.Warningf("gateway otlp: RecordEvent failed for enterprise %s trace=%s span=%s: %v",
						it.ev.EnterpriseID, it.ev.TraceID, it.ev.SpanID, err)
					if it.feedGap {
						r.cfg.TelemetryGap.RecordOTLPPersistError(it.ev.EnterpriseID, it.ev.GatewayTokenID)
					}
					rejected++
					continue
				}
				if !inserted {
					// Duplicate OTLP retry: already recorded and counted.
					if it.feedGap {
						r.cfg.TelemetryGap.RecordIngestedLLMSpan(it.ev.EnterpriseID, it.ev.GatewayTokenID, true)
					}
					continue
				}
				finishTrace(it)
			}
		}
	}

	if planDenied > 0 && accepted == 0 && mismatched == 0 && rejected == 0 && lastPlanErr != nil {
		return nil, lastPlanErr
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
	if planDenied > 0 {
		problems = append(problems, "one or more spans belong to an enterprise whose plan no longer includes the agent gateway")
	}
	if rejected > 0 {
		problems = append(problems, "one or more spans failed to persist in gatewaystore")
	}
	if len(problems) > 0 {
		resp.PartialSuccess = &coltracepb.ExportTracePartialSuccess{
			RejectedSpans: rejected + mismatched + planDenied,
			ErrorMessage:  strings.Join(problems, "; "),
		}
	}
	return resp, nil
}

func (r *OTLPReceiver) recordVersion(gw GatewayAuthResult, version string) {
	if gw.Kind == gatewaystore.TokenKindOTLP {
		return
	}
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
	attrs := mergeAttrs(resAttrs, sp.GetAttributes())
	orgID := firstString(attrs, HeaderOrgID, "jennah.org_id", "org_id")
	if orgID == "" {
		return gatewaystore.Event{}, false, "", "", false
	}
	passive := firstString(attrs, HeaderOrgID) == "" && firstString(attrs, HeaderAuthType) == ""
	ev, captureBodies, promptText, respText := r.buildSpanEvent(ctx, orgID, passive, attrs, sp)
	return ev, captureBodies, promptText, respText, true
}

func (r *OTLPReceiver) buildSpanEvent(ctx context.Context, orgID string, passive bool, attrs map[string]*commonpb.AnyValue, sp *tracepb.Span) (gatewaystore.Event, bool, string, string) {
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
	mcpTool := firstString(attrs,
		"mcp.tool.name",
		HeaderMCPTool,
		"jennah.mcp_tool",
		"mcp_tool",
		"gen_ai.tool.name",
		"anthropic.tool.name",
		"tool_name",
	)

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
		"cache_read_tokens",
	)
	cacheWriteTok := firstInt64(attrs,
		"gen_ai.usage.cache_creation.input_tokens",
		"gen_ai.usage.cache_write.input_tokens",
		"anthropic.usage.cache_creation_input_tokens",
		"cache_creation_tokens",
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

	captureDataset, captureBodies := r.resolveCapture(ctx, attrs)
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

	authType := firstString(attrs, HeaderAuthType, "jennah.auth_type", "auth_type")
	if authType == "" && passive {
		authType = passiveTraceAuthType(sp.GetName(), attrs)
	}
	actorID := firstString(attrs,
		HeaderActorID,
		"jennah.actor_id",
		"actor_id",
		"user.email",
		"user.account_uuid",
		"user.id",
		"enduser.id",
	)
	if actorID == "" && passive {
		actorID = firstString(attrs,
			"gen_ai.agent.name",
			"gen_ai.agent.id",
			"anthropic.workspace.id",
			"anthropic.organization.id",
			"service.name",
		)
	}

	ev := gatewaystore.Event{
		EnterpriseID:     orgID,
		EventID:          uuid.NewString(),
		OccurredAt:       occurredAt,
		TraceID:          hex.EncodeToString(sp.GetTraceId()),
		SpanID:           hex.EncodeToString(sp.GetSpanId()),
		ActorID:          actorID,
		AuthType:         authType,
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
		CaptureDataset:   captureDataset,
		ExpiresAt:        occurredAt.Add(time.Duration(r.retentionDays(ctx, orgID)) * 24 * time.Hour),
	}
	return ev, captureBodies, promptText, respText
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
	b, _ := firstBoolOK(attrs, keys...)
	return b
}

func firstBoolOK(attrs map[string]*commonpb.AnyValue, keys ...string) (bool, bool) {
	for _, k := range keys {
		v, ok := attrs[k]
		if !ok || v == nil {
			continue
		}
		switch val := v.Value.(type) {
		case *commonpb.AnyValue_BoolValue:
			return val.BoolValue, true
		case *commonpb.AnyValue_StringValue:
			if b, err := strconv.ParseBool(strings.TrimSpace(val.StringValue)); err == nil {
				return b, true
			}
		}
	}
	return false, false
}
