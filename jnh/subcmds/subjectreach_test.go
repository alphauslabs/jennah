package subcmds

import (
	"strings"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

// Subject reach is a third selector namespace, granted and reported beside the
// other two. These pin the places where "a third namespace" is not mechanical.

// TestKeyReachNothingCountsEveryNamespace verifies the "reaches nothing" warning
// is a claim about ALL namespaces.
//
// The warning tells its reader to revoke the key and mint another, so making it on
// a key that has subject reach and nothing else would send someone to destroy a
// credential that works. The check ANDed two namespaces before subject scopes
// existed, and a two-namespace check is exactly wrong once there are three.
func TestKeyReachNothingCountsEveryNamespace(t *testing.T) {
	resetPresentation(t)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)

	// Reach in the subject namespace alone: functional, so no warning.
	out := captureStdout(t, func() {
		printKeyReach(mustKeyRequest(t, nil, nil, []string{"acme.user.*"}, now))
	})
	if strings.Contains(out, "reaches NOTHING") {
		t.Errorf("reach report = %q, want no such claim for a key with subject reach", out)
	}
	if !strings.Contains(out, "acme.user.*") {
		t.Errorf("reach report = %q, want the subject reach it granted", out)
	}

	// No reach anywhere: the warning stands, and names every flag that fixes it.
	out = captureStdout(t, func() {
		printKeyReach(mustKeyRequest(t, nil, nil, nil, now))
	})
	if !strings.Contains(out, "reaches NOTHING") {
		t.Errorf("reach report = %q, want the warning when no namespace was granted", out)
	}
	for _, want := range []string{"--agents", "--datasets", "--subjects"} {
		if !strings.Contains(out, want) {
			t.Errorf("reach report = %q, want it to name %q as a way to give the key reach", out, want)
		}
	}
}

// TestKeyReachReportsEveryNamespace verifies the mint's reach report covers the
// third namespace, so an omitted --subjects is visible as "none" at the moment the
// key is created rather than as a refusal later.
func TestKeyReachReportsEveryNamespace(t *testing.T) {
	resetPresentation(t)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	out := captureStdout(t, func() {
		printKeyReach(mustKeyRequest(t, []string{"support.*"}, nil, nil, now))
	})
	for _, want := range []string{"Agents", "Datasets", "Subjects"} {
		if !strings.Contains(out, want) {
			t.Errorf("reach report = %q, want a %s line", out, want)
		}
	}
	// The two it was not given read as none, not as blank.
	if strings.Count(out, "none") < 2 {
		t.Errorf("reach report = %q, want the ungranted namespaces to read as none", out)
	}
}

func mustKeyRequest(t *testing.T, agents, datasets, subjects []string, now time.Time) *authpb.CreateApiKeyRequest {
	t.Helper()
	in, err := buildCreateAPIKeyRequest("test", nil, agents, datasets, subjects, "", "", now)
	if err != nil {
		t.Fatalf("buildCreateAPIKeyRequest: %v", err)
	}
	return in
}

// TestRoleUpdateSendsOnlyTheNamedNamespace verifies an update naming one
// namespace's reach omits the other two.
//
// Omission is what leaves a stored selector set alone, and it is also what keeps
// the write from demanding a management permission in a namespace the caller never
// touched: changing subject reach costs agent.subjects:manage, and a caller who
// only did that must not additionally need agent.access:manage.
func TestRoleUpdateSendsOnlyTheNamedNamespace(t *testing.T) {
	cur := &authpb.CustomRole{
		RoleId:           "r-1",
		Name:             "support",
		Permissions:      []string{"agent.memory:read"},
		AgentSelectors:   []string{"support.*"},
		DatasetSelectors: []string{"acme.prod"},
	}

	in, changes := roleEdit{subjects: []string{"acme.user.*"}, subjectsSet: true}.apply(cur)
	if in.GetSubjectSelectors() == nil {
		t.Fatal("subject selectors absent, want the named namespace sent")
	}
	if got := in.GetSubjectSelectors().GetSelectors(); len(got) != 1 || got[0] != "acme.user.*" {
		t.Errorf("subject selectors = %v, want the requested set", got)
	}
	if in.GetAgentSelectors() != nil || in.GetDatasetSelectors() != nil {
		t.Error("an unnamed selector set was sent; want it omitted so the stored set is left alone")
	}
	// Name and permissions are always sent, at their current values: the platform
	// writes both unconditionally, so omitting either empties it.
	if in.GetName() != "support" || len(in.GetPermissions()) != 1 {
		t.Errorf("name/permissions = %q/%v, want the current values carried explicitly", in.GetName(), in.GetPermissions())
	}
	if !changeNamed(changes, "subject reach") {
		t.Errorf("changes = %v, want subject reach listed for confirmation", changes)
	}

	// A rename touches no namespace, so all three are omitted.
	in, _ = roleEdit{name: "support-eu", nameSet: true}.apply(cur)
	if in.GetAgentSelectors() != nil || in.GetDatasetSelectors() != nil || in.GetSubjectSelectors() != nil {
		t.Error("a rename sent a selector set; want every namespace left alone")
	}
}

// TestRoleUpdateClearSubjectsIsDistinctFromSilence verifies "reach no subject
// scope" is expressible and is not the same as not mentioning it, and that naming
// both spellings at once is refused rather than resolved by precedence.
func TestRoleUpdateClearSubjectsIsDistinctFromSilence(t *testing.T) {
	cur := &authpb.CustomRole{RoleId: "r-1", Name: "support", SubjectSelectors: []string{"acme.user.*"}}

	in, changes := roleEdit{clearSubjects: true}.apply(cur)
	if in.GetSubjectSelectors() == nil {
		t.Fatal("--clear-subjects sent no subject selector field, so the stored set would be left alone")
	}
	if got := in.GetSubjectSelectors().GetSelectors(); len(got) != 0 {
		t.Errorf("subject selectors = %v, want an explicitly empty set", got)
	}
	if !changeNamed(changes, "subject reach") {
		t.Errorf("changes = %v, want the clearing listed for confirmation", changes)
	}

	if err := (roleEdit{subjects: []string{"acme.user.*"}, subjectsSet: true, clearSubjects: true}).check(); err == nil {
		t.Error("want --subjects with --clear-subjects refused locally")
	}
}

func changeNamed(changes []roleChange, field string) bool {
	for _, c := range changes {
		if c.field == field {
			return true
		}
	}
	return false
}

// TestGrantHelpStatesPerNamespaceContainment verifies both grant surfaces say that
// containment and the management permission are PER NAMESPACE.
//
// Without it, a caller with blanket agent reach who is refused a subject selector
// reads their refusal as a bug rather than as the boundary the independent
// namespaces exist to draw.
func TestGrantHelpStatesPerNamespaceContainment(t *testing.T) {
	for name, help := range map[string]string{
		"jnh keys create":       keyCreateCmd().Long,
		"jnh team roles create": roleCreateCmd().Long,
	} {
		if !strings.Contains(help, "--subjects") {
			t.Errorf("%s help does not offer --subjects", name)
		}
		if !strings.Contains(help, "agent.subjects:manage") && !strings.Contains(help, "INDEPENDENT") {
			t.Errorf("%s help does not say the namespaces are independent", name)
		}
	}
}
