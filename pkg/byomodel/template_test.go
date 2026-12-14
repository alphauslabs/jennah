package byomodel

import (
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestLaunchStackURL(t *testing.T) {
	if got := LaunchStackURL("", "arn:aws:iam::1:role/b", "X"); got != "" {
		t.Errorf("no template: %q, want empty", got)
	}
	const tmpl = "https://jennah-byo.s3.amazonaws.com/bedrock-role-v1.yaml"
	got := LaunchStackURL(tmpl, "arn:aws:iam::999999999999:role/jennah-byo-broker", "EXTID+/=")
	frag := strings.SplitN(got, "#/stacks/quickcreate?", 2)
	if len(frag) != 2 || !strings.HasPrefix(got, "https://console.aws.amazon.com/cloudformation/home") {
		t.Fatalf("link %q is not a quick-create link", got)
	}
	q, err := url.ParseQuery(frag[1])
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("templateURL") != tmpl || q.Get("param_ExternalId") != "EXTID+/=" ||
		q.Get("param_PrincipalArn") != "arn:aws:iam::999999999999:role/jennah-byo-broker" || q.Get("stackName") == "" {
		t.Errorf("parameters %v", q)
	}
}

// The link fills exactly the parameters the template declares, so a renamed
// parameter cannot leave the form half filled.
func TestLaunchStackURLMatchesTheTemplate(t *testing.T) {
	b, err := os.ReadFile("../../deploy/byo/bedrock-role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"ExternalId:", "PrincipalArn:"} {
		if !strings.Contains(string(b), "\n  "+p) {
			t.Errorf("the template declares no %s parameter", strings.TrimSuffix(p, ":"))
		}
	}
}
