package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/golang/glog"
	"github.com/google/uuid"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ExportLogs processes an OTLP ExportLogsServiceRequest batch (primarily Claude
// Code structured events such as api_request, api_error, api_refusal,
// tool_result, tool_decision, user_prompt, assistant_response, and raw body
// events).
func (r *OTLPReceiver) ExportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	gw, err := r.cfg.Auth.Authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if gw.EnterpriseID != "" {
		if err := r.checkPlan(ctx, gw.EnterpriseID); err != nil {
			return nil, err
		}
	}
	if r.cfg.Store == nil && r.cfg.Capturer == nil && r.cfg.S3Sink == nil {
		return &collogspb.ExportLogsServiceResponse{}, nil
	}

	type pendingLog struct {
		ev            gatewaystore.Event
		captureBodies bool
		promptText    string
		respText      string
	}
	var rejected, mismatched, planDenied, accepted int64
	var lastPlanErr error
	updatedEnts := map[string]struct{}{}
	plans := newOTLPPlanMemo(r)
	incrementBudgets := r.cfg.OTLPSink.CountTowardBudgets
	var pausedPending []pendingLog
	var auditPending []pendingLog

	for _, rl := range req.GetResourceLogs() {
		resAttrs := attrsToMap(rl.GetResource().GetAttributes())
		if gw.EnterpriseID != "" && gw.TokenID != "" && r.cfg.Store != nil {
			if ver := gatewaystore.NormalizeGatewayVersion(firstString(resAttrs, "service.version")); ver != "" {
				r.recordVersion(gw, ver)
			}
		}
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				attrs := mergeAttrs(resAttrs, lr.GetAttributes())
				orgID, _, mismatch, skip := r.resolveAttribution(gw, attrs)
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

				ev, recordAudit, captureBodies, promptText, respText := r.buildLogEvent(ctx, orgID, attrs, lr)
				ev.GatewayTokenID = gw.TokenID
				accepted++

				if !recordAudit || r.cfg.Store == nil {
					if r.cfg.S3Sink != nil {
						r.cfg.S3Sink.Enqueue(ev)
					}
					if ev.CaptureDataset != "" && r.cfg.Capturer != nil {
						r.cfg.Capturer.Capture(ctx, ev, captureBodies, promptText, respText)
					}
					continue
				}

				if err := r.price(ctx, &ev, nil); err != nil {
					glog.Warningf("gateway otlp logs: price lookup failed for enterprise %s trace=%s span=%s: %v",
						ev.EnterpriseID, ev.TraceID, ev.SpanID, err)
					rejected++
					continue
				}

				item := pendingLog{
					ev:            ev,
					captureBodies: captureBodies,
					promptText:    promptText,
					respText:      respText,
				}
				if r.cfg.EventMeter != nil && r.cfg.EventMeter.AuditPaused(ctx, ev.EnterpriseID) {
					if incrementBudgets {
						pausedPending = append(pausedPending, item)
						continue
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

	finishLog := func(it pendingLog) {
		if incrementBudgets {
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
			groups := make(map[string][]pendingLog)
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
					glog.Warningf("gateway otlp logs: RecordBudgetUsageBatch failed for enterprise %s (%d records): %v",
						entID, len(group), err)
					rejected += int64(len(group))
					continue
				}
				for _, it := range group {
					finishLog(it)
				}
			}
		} else {
			for _, it := range pausedPending {
				if err := r.cfg.Store.RecordBudgetUsage(ctx, it.ev); err != nil {
					glog.Warningf("gateway otlp logs: RecordBudgetUsage failed for enterprise %s trace=%s span=%s: %v",
						it.ev.EnterpriseID, it.ev.TraceID, it.ev.SpanID, err)
					rejected++
					continue
				}
				finishLog(it)
			}
		}
	}

	if len(auditPending) > 0 {
		if br, ok := r.cfg.Store.(gatewaystore.BatchRecorder); ok {
			entOrder := make([]string, 0, 1)
			groups := make(map[string][]pendingLog)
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
						IncrementBudgets: incrementBudgets,
					}
				}
				inserted, err := br.RecordEventsBatch(ctx, batch)
				if err != nil {
					glog.Warningf("gateway otlp logs: RecordEventsBatch failed for enterprise %s (%d records): %v",
						entID, len(group), err)
					rejected += int64(len(group))
					continue
				}
				for i, it := range group {
					if i >= len(inserted) || !inserted[i] {
						continue
					}
					finishLog(it)
				}
			}
		} else {
			for _, it := range auditPending {
				inserted, err := r.cfg.Store.RecordEvent(ctx, it.ev, incrementBudgets)
				if err != nil {
					glog.Warningf("gateway otlp logs: RecordEvent failed for enterprise %s trace=%s span=%s: %v",
						it.ev.EnterpriseID, it.ev.TraceID, it.ev.SpanID, err)
					rejected++
					continue
				}
				if !inserted {
					continue
				}
				finishLog(it)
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

	resp := &collogspb.ExportLogsServiceResponse{}
	var problems []string
	if mismatched > 0 {
		glog.Warningf("gateway otlp logs: rejected %d log records naming another enterprise from gateway token %s of enterprise %s",
			mismatched, gw.TokenID, gw.EnterpriseID)
		problems = append(problems, "one or more log records do not belong to this gateway's enterprise")
	}
	if planDenied > 0 {
		problems = append(problems, "one or more log records belong to an enterprise whose plan no longer includes the agent gateway")
	}
	if rejected > 0 {
		problems = append(problems, "one or more log records failed to persist in gatewaystore")
	}
	if len(problems) > 0 {
		resp.PartialSuccess = &collogspb.ExportLogsPartialSuccess{
			RejectedLogRecords: rejected + mismatched + planDenied,
			ErrorMessage:       strings.Join(problems, "; "),
		}
	}
	return resp, nil
}

func (r *OTLPReceiver) buildLogEvent(ctx context.Context, orgID string, attrs map[string]*commonpb.AnyValue, lr *logspb.LogRecord) (ev gatewaystore.Event, recordAudit bool, captureBodies bool, promptText, respText string) {
	rawEvent := firstString(attrs, "event.name")
	if rawEvent == "" {
		rawEvent = strings.TrimSpace(lr.GetEventName())
	}
	if rawEvent == "" && lr.GetBody() != nil {
		rawEvent = strings.TrimSpace(lr.GetBody().GetStringValue())
	}
	normEvent := strings.TrimPrefix(strings.ToLower(rawEvent), "claude_code.")

	tsNano := lr.GetTimeUnixNano()
	if tsNano == 0 {
		tsNano = lr.GetObservedTimeUnixNano()
	}
	occurredAt := r.cfg.Now().UTC()
	if tsNano > 0 {
		occurredAt = time.Unix(0, int64(tsNano)).UTC()
	} else if iso := firstString(attrs, "event.timestamp"); iso != "" {
		if t, err := time.Parse(time.RFC3339Nano, iso); err == nil {
			occurredAt = t.UTC()
		}
	}

	traceID, spanID := deterministicLogIDs(normEvent, attrs, tsNano)
	actorID := firstString(attrs,
		HeaderActorID,
		"jennah.actor_id",
		"actor_id",
		"user.email",
		"user.account_uuid",
		"user.id",
		"enduser.id",
		"gen_ai.agent.name",
		"gen_ai.agent.id",
		"anthropic.workspace.id",
		"anthropic.organization.id",
		"service.name",
	)
	model := firstString(attrs, "model", "gen_ai.response.model", "gen_ai.request.model", HeaderModel)
	mcpTool := firstString(attrs, "tool_name", "mcp_tool.name", "mcp.tool.name", HeaderMCPTool)
	latencyMS := int32(firstInt64(attrs, "duration_ms"))
	captureDataset, captureBodies := r.resolveCapture(ctx, attrs)

	authType := AuthTypeOTLPClaudeCode
	if !strings.HasPrefix(strings.ToLower(rawEvent), "claude_code.") {
		svc := strings.ToLower(firstString(attrs, "service.name"))
		if svc != "claude-code" && svc != "claude-code-desktop" && !isKnownClaudeCodeEvent(normEvent) {
			authType = AuthTypeOTLP
		}
	}

	outcome := gatewaystore.OutcomeAllow
	reason := ""
	var httpStatus int32
	var inputTok, outputTok, cachedTok, cacheWriteTok int64

	switch normEvent {
	case "api_request":
		recordAudit = true
		inputTok = firstInt64(attrs, "input_tokens", "gen_ai.usage.input_tokens")
		outputTok = firstInt64(attrs, "output_tokens", "gen_ai.usage.output_tokens")
		cachedTok = firstInt64(attrs, "cache_read_tokens", "gen_ai.usage.cache_read.input_tokens")
		cacheWriteTok = firstInt64(attrs, "cache_creation_tokens", "gen_ai.usage.cache_creation.input_tokens")
		httpStatus = int32(firstInt64(attrs, "status_code", "http.response.status_code"))
		if httpStatus == 0 {
			httpStatus = 200
		}
	case "api_error":
		recordAudit = true
		outcome = gatewaystore.OutcomeError
		httpStatus = int32(firstInt64(attrs, "status_code", "http.response.status_code"))
		reason = firstString(attrs, "error", "error.type")
	case "api_refusal":
		recordAudit = true
		outcome = gatewaystore.OutcomeDeny
		reason = firstString(attrs, "reason", "error")
		if reason == "" {
			reason = "api_refusal"
		}
	case "tool_result":
		recordAudit = true
		if ok, has := firstBoolOK(attrs, "success"); has && !ok {
			outcome = gatewaystore.OutcomeError
			reason = firstString(attrs, "error")
		}
	case "tool_decision":
		decision := strings.ToLower(firstString(attrs, "decision"))
		if decision == "reject" || decision == "denied" || decision == "deny" {
			recordAudit = true
			outcome = gatewaystore.OutcomeDeny
			reason = firstString(attrs, "source")
			if reason == "" {
				reason = "tool_rejected"
			}
		} else {
			// Accepted tool_decision events are followed by tool_result, so skip
			// GatewayEvents/GatewayUsageDaily to avoid double-counting.
			recordAudit = false
		}
	case "user_prompt":
		recordAudit = false
		promptText = firstString(attrs, "prompt", "gen_ai.prompt", "content")
	case "assistant_response":
		recordAudit = false
		respText = firstString(attrs, "response", "gen_ai.completion", "content")
	case "api_request_body":
		recordAudit = false
		promptText = firstString(attrs, "body")
	case "api_response_body":
		recordAudit = false
		respText = firstString(attrs, "body")
	default:
		// Lifecycle events (session, hook, skill, plugin, compaction, etc.)
		// route only to opt-in capture and optional S3 export.
		recordAudit = false
	}

	ev = gatewaystore.Event{
		EnterpriseID:     orgID,
		EventID:          uuid.NewString(),
		OccurredAt:       occurredAt,
		TraceID:          traceID,
		SpanID:           spanID,
		ActorID:          actorID,
		AuthType:         authType,
		KeyID:            firstString(attrs, HeaderKeyID, "jennah.key_id", "key_id"),
		Role:             firstString(attrs, HeaderRole, "jennah.role", "role"),
		Model:            model,
		MCPTool:          mcpTool,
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
	return ev, recordAudit, captureBodies, promptText, respText
}

func isKnownClaudeCodeEvent(normEvent string) bool {
	switch normEvent {
	case "api_request", "api_error", "api_refusal", "tool_result", "tool_decision",
		"user_prompt", "assistant_response", "api_request_body", "api_response_body",
		"skill_activated":
		return true
	default:
		return false
	}
}

func deterministicLogIDs(normEvent string, attrs map[string]*commonpb.AnyValue, tsNano uint64) (traceID, spanID string) {
	reqID := firstString(attrs, "request_id", "anthropic.request.id")
	attempt := firstString(attrs, "attempt")
	var key string
	if reqID != "" {
		key = "claude_code:" + normEvent + ":" + reqID + ":" + attempt
	} else {
		sessionID := firstString(attrs, "session.id")
		seq := firstString(attrs, "event.sequence")
		toolUseID := firstString(attrs, "tool_use_id")
		key = "claude_code:" + normEvent + ":" + sessionID + ":" + seq + ":" + strconv.FormatUint(tsNano, 10) + ":" + toolUseID
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16]), hex.EncodeToString(sum[16:24])
}
