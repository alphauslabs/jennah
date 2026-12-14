package services

import (
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The console renders a summary as markdown, but the rendered digest covers the
// summary's source. That is truthful only because rendering hides no source text,
// so the source is what the approver was shown. The digest must therefore hash the
// summary exactly as written: never rendered, stripped of markup, or otherwise
// normalized first.
func TestRenderedDigestCoversMarkdownSource(t *testing.T) {
	describe := func(summary string) *approvalpb.DescribeApprovalByTokenResponse {
		return &approvalpb.DescribeApprovalByTokenResponse{
			ApprovalId: "apr-1", EnterpriseName: "Acme", Title: "Refund order 1234", Summary: summary,
			ApproverEmail: "dana@acme.example", ExpiresAt: &timestamppb.Timestamp{Seconds: 1786611600},
			Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING, RequiredApprovals: 1, Decidable: true,
		}
	}

	md := "# Refund\n\nCustomer **Acme** wants `$1,200`.\n\n- order 1234\n- [ticket](https://support.example/t/9)\n\n<!-- note -->"
	// sha256 over the length-prefixed fields with the summary as written, computed
	// independently of renderedDigest.
	const golden = "666b1da6bb615ef2767e5191fb6017d2e13d1b8445b3bd2ef39093f82e9670e2"
	if got := renderedDigest(describe(md)); got != golden {
		t.Errorf("markdown summary rendered digest = %s, want %s", got, golden)
	}

	// Both show the word "urgent"; only the source differs.
	if renderedDigest(describe("**urgent**")) == renderedDigest(describe("urgent")) {
		t.Error("**urgent** and urgent share a rendered digest; the digest must cover the source")
	}
}
