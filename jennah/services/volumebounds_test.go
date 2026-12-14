package services

import (
	"errors"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The remedy depends on the shape: naming fewer scopes helps only when no single
// scope is over the budget on its own, and filters are never offered, since the
// estimate ignores them.
func TestScanBudgetMessageRemedy(t *testing.T) {
	sum := agentstore.Admission{Total: 6, Budget: 5, PerScope: []agentstore.ScopeEstimate{
		{ScopeID: "a", Counted: true, Rows: 4}, {ScopeID: "b", Counted: true, Rows: 2},
	}}
	msg := scanBudgetMessage(sum)
	if !strings.Contains(msg, `query "a" on its own`) || !strings.Contains(msg, "name fewer scopes") {
		t.Errorf("sum-over message lacks the narrowing remedy: %s", msg)
	}
	alone := agentstore.Admission{Total: 9, Budget: 5, PerScope: []agentstore.ScopeEstimate{
		{ScopeID: "big", Counted: true, Rows: 9},
	}}
	msg = scanBudgetMessage(alone)
	if !strings.Contains(msg, `Scope "big" alone exceeds the budget`) || strings.Contains(msg, "on its own") {
		t.Errorf("single-scope-over message offers a remedy that cannot work: %s", msg)
	}
}

func TestVolumeRefusalCodes(t *testing.T) {
	st, ok := scopeVolumeStatus(&agentstore.ScopeVolumeError{ScopeID: "s", Count: 3, Adding: 2, Max: 4})
	if !ok || status.Code(st) != codes.ResourceExhausted || !strings.Contains(status.Convert(st).Message(), `Scope "s" holds 3`) {
		t.Errorf("ceiling refusal: ok=%v %v", ok, st)
	}
	st, ok = scanBudgetStatus(&agentstore.ScanBudgetError{Admission: agentstore.Admission{Total: 2, Budget: 1,
		PerScope: []agentstore.ScopeEstimate{{ScopeID: "a", Rows: 2}}}})
	if !ok || status.Code(st) != codes.InvalidArgument {
		t.Errorf("budget refusal: ok=%v %v", ok, st)
	}
	if _, ok := scanBudgetStatus(errors.New("unrelated")); ok {
		t.Error("an unrelated error was mapped as a budget refusal")
	}
}

// A volume refusal raised inside a formation (the ceiling on its commit, or the
// scan budget on a recall) passes through with its own message rather than being
// flattened into Internal, even though cognition wraps it. Recognition is by the
// ErrorInfo reason, so a bare status with the same code is NOT passed through.
func TestFormationErrorPassesVolumeRefusalsThrough(t *testing.T) {
	ceiling, _ := scopeVolumeStatus(&agentstore.ScopeVolumeError{ScopeID: "s", Count: 3, Adding: 2, Max: 4})
	budget, _ := scanBudgetStatus(&agentstore.ScanBudgetError{Admission: agentstore.Admission{Total: 9, Budget: 5,
		PerScope: []agentstore.ScopeEstimate{{ScopeID: "s", Counted: true, Rows: 9}}}})
	for _, c := range []struct {
		name  string
		inner error
		code  codes.Code
		lead  string
	}{
		{"ceiling on the commit", ceiling, codes.ResourceExhausted, `Scope "s" holds 3`},
		{"budget on a recall", budget, codes.InvalidArgument, "This query would scan about 9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := formationError(errors.Join(errors.New("cognition: recall for candidate m1"), c.inner), "", 0, 0)
			if status.Code(got) != c.code {
				t.Fatalf("code = %v, want %v", status.Code(got), c.code)
			}
			if m := status.Convert(got).Message(); strings.Contains(m, "cognition:") || !strings.HasPrefix(m, c.lead) {
				t.Errorf("message leaked the wrap chain or lost its own: %q", m)
			}
		})
	}
	bare := errors.Join(errors.New("cognition: commit"), status.Error(codes.ResourceExhausted, "something else"))
	if got := formationError(bare, "", 0, 0); status.Code(got) != codes.Internal {
		t.Errorf("a bare ResourceExhausted with no volume reason was passed through: %v", got)
	}
}

// Both refusals carry the ErrorInfo a client keys on, naming the scope, its count
// and the limit.
func TestVolumeRefusalsCarryErrorInfo(t *testing.T) {
	st, _ := scanBudgetStatus(&agentstore.ScanBudgetError{Admission: agentstore.Admission{Total: 9, Budget: 5,
		PerScope: []agentstore.ScopeEstimate{{ScopeID: "big", Counted: true, Rows: 9}}}})
	var info *errdetails.ErrorInfo
	for _, d := range status.Convert(st).Details() {
		if i, ok := d.(*errdetails.ErrorInfo); ok {
			info = i
		}
	}
	if info == nil || info.GetReason() != entitlements.ReasonScanBudgetExceeded || info.GetDomain() != entitlements.Domain {
		t.Fatalf("budget refusal ErrorInfo = %v", info)
	}
	md := info.GetMetadata()
	if md[entitlements.MetadataScope] != "big" || md[entitlements.MetadataCount] != "9" || md[entitlements.MetadataLimit] != "5" {
		t.Errorf("metadata = %v", md)
	}
}
