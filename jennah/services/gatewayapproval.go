package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/golang/glog"
)

const (
	gatewayDeliveryQueue   = 256
	gatewayDeliveryWorkers = 4
	// deliveryMargin is what a batch needs left of its claim on top of sendBudget:
	// the last outcome write and clock skew between nodes.
	deliveryMargin = 30 * time.Second
)

// GatewayApprovals creates the approvals that gateway policies ask for, and sends
// their notifications in the background. It implements gateway.ApprovalRequester.
type GatewayApprovals struct {
	svc    *approvalService
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.RWMutex // guards closed, and sends on queue against its closing
	closed bool
	queue  chan []*approvals.Delivery
}

var _ gateway.ApprovalRequester = (*GatewayApprovals)(nil)

// NewGatewayApprovals starts the delivery workers. Close stops them.
func NewGatewayApprovals(ctx context.Context, appdata *app.Data) *GatewayApprovals {
	return newGatewayApprovals(ctx, appdata, gatewayDeliveryWorkers, gatewayDeliveryQueue)
}

func newGatewayApprovals(ctx context.Context, appdata *app.Data, workers, queue int) *GatewayApprovals {
	ctx, cancel := context.WithCancel(ctx)
	g := &GatewayApprovals{
		svc:    &approvalService{ctx: ctx, appdata: appdata},
		ctx:    ctx,
		cancel: cancel,
		queue:  make(chan []*approvals.Delivery, queue),
	}
	for range workers {
		g.wg.Go(g.deliver)
	}
	return g
}

// Close stops the workers and gives every unsent message to the sweep.
func (g *GatewayApprovals) Close() {
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.queue)
	}
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}

// RequestApproval implements gateway.ApprovalRequester. The caller needs no
// approval permission, because the policy decided to ask.
func (g *GatewayApprovals) RequestApproval(ctx context.Context, req gateway.ApprovalRequest) (*approvals.Approval, error) {
	st := g.svc.appdata.ApprovalStore
	if st == nil || len(req.Terms.Approvers) == 0 {
		return nil, gateway.ErrApprovalNotConfigured
	}
	ctx = g.withEntitlements(ctx, req.Caller)

	payload, err := gatewayPayload(req)
	if err != nil {
		return nil, err
	}
	in := approvals.CreateInput{
		RequestKey:          gatewayRequestKey(req.Digest, req.PreviousID),
		GatewayActionDigest: req.Digest,
		Kind:                approvals.KindApproval,
		Title:               "Approve tool call: " + req.Tool,
		Summary: fmt.Sprintf("Gateway policy %q holds this tool call until it is approved. "+
			"The payload is the exact call that the gateway received. Approving it lets that call run once.", req.PolicyID),
		PayloadJSON: payload,
		Quorum:      req.Terms.Quorum,
		TTL:         req.Terms.TTL,
		OnExpire:    approvals.OnExpireExpire,
	}
	for _, email := range req.Terms.Approvers {
		in.Approvers = append(in.Approvers, approvals.ApproverInput{Email: email, Channel: approvals.ChannelEmail})
	}
	setCreator(ctx, req.Caller, &in)
	if err := g.svc.checkApprovalCeilings(ctx, req.Caller.EnterpriseID, len(in.Approvers)); err != nil {
		return nil, err
	}

	res, err := st.Create(ctx, in)
	switch {
	case errors.Is(err, approvals.ErrRequestKeyConflict):
		// A concurrent request for the same call wrote its arguments another way,
		// such as 1.0 for 1.
		latest, err := st.LatestByGatewayAction(ctx, req.Caller.EnterpriseID, req.Digest)
		if err != nil {
			return nil, err
		}
		if latest == nil {
			return nil, approvals.ErrRequestKeyConflict
		}
		return latest.Approval, nil
	case errors.Is(err, approvals.ErrApproverNotAddressable), errors.Is(err, approvals.ErrExternalApproversNotEntitled):
		return nil, fmt.Errorf("%w: %w", gateway.ErrApprovalNotConfigured, err)
	case err != nil:
		return nil, err
	}
	// A repeated request has no tokens, so it notifies nobody again.
	g.enqueue(createdClaims(res.Approval, res.Tokens))
	return res.Approval, nil
}

// withEntitlements attaches the caller's plan, which the gateway's listener does
// not resolve. Without it every limit counts as absent.
func (g *GatewayApprovals) withEntitlements(ctx context.Context, id *authctx.Identity) context.Context {
	tier, trialEndsAt := entitlements.Tier(id.Tier), id.TrialEndsAt
	if g.svc.appdata.Unmetered {
		tier, trialEndsAt = entitlements.TierEnterprise, time.Time{}
	}
	st, _ := entitlements.NewState(tier, trialEndsAt)
	return entitlements.With(ctx, &st)
}

// gatewayRequestKey is the same on every replica that saw the same previous
// approval, so the store keeps only one of their requests.
func gatewayRequestKey(digest, previousID string) string {
	sum := sha256.Sum256([]byte(digest + "\n" + previousID))
	return approvals.GatewayRequestKeyPrefix + hex.EncodeToString(sum[:])
}

func gatewayPayload(req gateway.ApprovalRequest) (string, error) {
	type gatewayAction struct {
		Host      string          `json:"host"`
		Path      string          `json:"path"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(map[string]gatewayAction{
		"gateway_action": {Host: req.Host, Path: req.Path, Tool: req.Tool, Arguments: req.Arguments},
	})
	return string(bytes.TrimSpace(b.Bytes())), err
}

// enqueue hands claimed messages to a worker, or to the sweep when none has room.
func (g *GatewayApprovals) enqueue(claims []*approvals.Delivery) {
	if len(claims) == 0 {
		return
	}
	g.mu.RLock()
	queued := false
	if !g.closed {
		select {
		case g.queue <- claims:
			queued = true
		default:
		}
	}
	g.mu.RUnlock()
	if !queued {
		g.svc.releaseClaims(g.ctx, claims)
	}
}

func (g *GatewayApprovals) deliver() {
	for claims := range g.queue {
		// A batch that waited too long would still be sending when its claim ends
		// and the sweep takes the same messages.
		if g.ctx.Err() != nil || time.Until(claims[0].ClaimedUntil) < sendBudget+deliveryMargin {
			g.svc.releaseClaims(g.ctx, claims)
			continue
		}
		if n := g.svc.sendClaims(g.ctx, claims); n < len(claims) {
			glog.Warningf("gateway approvals: sent %d of %d notification(s) for approval=%s", n, len(claims), claims[0].ApprovalID)
		}
	}
}
