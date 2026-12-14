package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jnh/params"
)

func sampleRole() *authpb.CustomRole {
	return &authpb.CustomRole{
		RoleId:           "r-1",
		Name:             "Support",
		Permissions:      []string{"agent.memory:read", "agent.agents:read"},
		AgentSelectors:   []string{"support.*"},
		DatasetSelectors: []string{"billing.*"},
	}
}

// TestRenameSendsTheExistingPermissions is the regression guard for the hazard
// this whole command shape exists to close.
//
// The platform now leaves an unsupplied permission set alone, but it did not
// always, and a CLI is not deployed in lockstep with a backend: an older one
// writes name and permissions unconditionally, so a request carrying only a new
// name empties the permission set of a role people hold right now and answers 200
// with the emptied role. Sending complete state is correct against every version,
// and it is also what the printed diff is computed against.
func TestRenameSendsTheExistingPermissions(t *testing.T) {
	u := roleEdit{name: "Support EU", nameSet: true}
	in, changes := u.apply(sampleRole())

	want := []string{"agent.agents:read", "agent.memory:read"}
	if !sameStrings(in.GetPermissions(), want) {
		t.Fatalf("permissions = %v, want the role's existing set %v; sending fewer WIPES them", in.GetPermissions(), want)
	}
	if in.GetName() != "Support EU" {
		t.Errorf("name = %q, want the new name", in.GetName())
	}
	if len(changes) != 1 || changes[0].field != "name" {
		t.Errorf("changes = %v, want only the name reported as changing", changes)
	}
}

// TestRenameOmitsBothSelectorFields verifies a rename demands neither
// access:manage. The platform treats a PRESENT selector field as a change, and a
// change in a namespace costs that namespace's access:manage on top of
// iam.roles:manage, so sending them unasked would refuse a caller who holds
// exactly the permission the operation needs.
func TestRenameOmitsBothSelectorFields(t *testing.T) {
	in, _ := roleEdit{name: "x", nameSet: true}.apply(sampleRole())
	if in.GetAgentSelectors() != nil {
		t.Error("a rename sent the agent selector field, which the platform reads as a reach change")
	}
	if in.GetDatasetSelectors() != nil {
		t.Error("a rename sent the dataset selector field, which the platform reads as a reach change")
	}
}

// TestSelectorNamespacesAreIndependent verifies naming one namespace never
// disturbs the other.
func TestSelectorNamespacesAreIndependent(t *testing.T) {
	in, changes := roleEdit{agents: []string{"eu.*"}, agentsSet: true}.apply(sampleRole())
	if in.GetAgentSelectors() == nil || !sameStrings(in.GetAgentSelectors().GetSelectors(), []string{"eu.*"}) {
		t.Fatalf("agent selectors = %v, want the replacement", in.GetAgentSelectors())
	}
	if in.GetDatasetSelectors() != nil {
		t.Error("replacing agent reach sent the dataset field too, which would demand datastore.access:manage")
	}
	if len(changes) != 1 || changes[0].field != "agent reach" {
		t.Errorf("changes = %v, want only agent reach", changes)
	}
}

// TestClearSendsAPresentEmptyList verifies clearing is expressible and is
// distinguishable from silence. An ABSENT list leaves the stored set alone; a
// PRESENT empty one clears it. Those are the platform's two meanings and the CLI
// needs a spelling for each.
func TestClearSendsAPresentEmptyList(t *testing.T) {
	in, changes := roleEdit{clearAgents: true}.apply(sampleRole())
	if in.GetAgentSelectors() == nil {
		t.Fatal("--clear-agents omitted the field, which leaves the stored reach untouched")
	}
	if len(in.GetAgentSelectors().GetSelectors()) != 0 {
		t.Errorf("selectors = %v, want empty", in.GetAgentSelectors().GetSelectors())
	}
	if len(changes) != 1 || changes[0].field != "agent reach" {
		t.Errorf("changes = %v, want the clear reported", changes)
	}
}

// TestRoleEditRefusesTwoWaysToSayOneThing verifies each pair naming one field is
// refused rather than resolved by a precedence rule the caller cannot see.
func TestRoleEditRefusesTwoWaysToSayOneThing(t *testing.T) {
	cases := map[string]roleEdit{
		"replace and add":    {permsSet: true, addPerms: []string{"agent.memory:read"}},
		"replace and remove": {permsSet: true, removePerms: []string{"agent.memory:read"}},
		"agents and clear":   {agentsSet: true, clearAgents: true},
		"datasets and clear": {datasetsSet: true, clearDatasets: true},
	}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			err := u.check()
			if err == nil {
				t.Fatal("want a local refusal")
			}
			var refusal *cliError
			if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags {
				t.Errorf("reason = %v, want %s", err, ReasonConflictingFlags)
			}
		})
	}
}

// TestRemovingAnAbsentPermissionIsANoOp verifies the incremental flags describe a
// STATE, not a transaction. Refusing would make a re-run of a corrected command
// fail on the half that already succeeded.
func TestRemovingAnAbsentPermissionIsANoOp(t *testing.T) {
	u := roleEdit{
		addPerms:    []string{"datastore.data:read"},
		removePerms: []string{"billing.plan:read"}, // the role does not hold it
	}
	in, changes := u.apply(sampleRole())
	want := []string{"agent.agents:read", "agent.memory:read", "datastore.data:read"}
	if !sameStrings(in.GetPermissions(), want) {
		t.Fatalf("permissions = %v, want %v", in.GetPermissions(), want)
	}
	if len(changes) != 1 || changes[0].field != "permissions" {
		t.Errorf("changes = %v, want the permission change reported", changes)
	}
}

// TestRemovingTheLastPermissionAsksToClear verifies the CLI says what it means
// when its computed set comes out empty.
//
// The platform reads an empty `permissions` list as UNCHANGED: a repeated field
// cannot signal absent-versus-empty, and the safe reading of that ambiguity is
// the one that cannot strip a live grant. Without the explicit flag, removing a
// role's last permission would print a change and produce none.
func TestRemovingTheLastPermissionAsksToClear(t *testing.T) {
	u := roleEdit{removePerms: []string{"agent.memory:read", "agent.agents:read"}}
	in, changes := u.apply(sampleRole())

	if len(in.GetPermissions()) != 0 {
		t.Fatalf("permissions = %v, want empty", in.GetPermissions())
	}
	if !in.GetClearPermissions() {
		t.Error("the computed set is empty and clear_permissions is false, so the platform would leave the grants in place")
	}
	if len(changes) != 1 || changes[0].field != "permissions" {
		t.Errorf("changes = %v, want the emptying reported", changes)
	}

	// A set that still holds something must NOT carry the flag: the platform
	// refuses the two together, since they ask for different things.
	in, _ = roleEdit{permissions: []string{"agent.memory:read"}, permsSet: true}.apply(sampleRole())
	if in.GetClearPermissions() {
		t.Error("clear_permissions was set alongside a non-empty list, which the platform refuses")
	}
}

// TestAnEmptyEditReportsNoChanges verifies the caller is told nothing would
// happen, rather than sending a request whose only effect is to move updatedAt.
func TestAnEmptyEditReportsNoChanges(t *testing.T) {
	if _, changes := (roleEdit{}).apply(sampleRole()); len(changes) != 0 {
		t.Errorf("changes = %v, want none", changes)
	}
	// Naming the values the role already holds is equally no change.
	u := roleEdit{name: "Support", nameSet: true, permissions: []string{"agent.memory:read", "agent.agents:read"}, permsSet: true}
	if _, changes := u.apply(sampleRole()); len(changes) != 0 {
		t.Errorf("changes = %v, want none when every named value already holds", changes)
	}
}

// TestRolePermissionValidationAllowsManagementClass verifies the two validators
// differ exactly where the authorization model does: no API key may ever hold a
// management-class permission, while a custom role is how an enterprise delegates
// administration without handing out admin.
func TestRolePermissionValidationAllowsManagementClass(t *testing.T) {
	catalog := []*authpb.Permission{
		{Id: "agent.memory:read"},
		{Id: "iam.members:manage", Management: true},
	}

	if err := validateRolePermissions([]string{"iam.members:manage"}, catalog); err != nil {
		t.Errorf("a role was refused a management-class permission: %v", err)
	}
	if err := validateScopes([]string{"iam.members:manage"}, catalog); err == nil {
		t.Error("a key was allowed a management-class permission")
	}

	// Both report every unknown at once: a caller fixing a command line wants the
	// whole list, and the saved round trip is why the check exists.
	err := validateRolePermissions([]string{"nope.one:read", "agent.memory:read", "nope.two:read"}, catalog)
	if err == nil {
		t.Fatal("want a refusal for unknown permissions")
	}
	for _, want := range []string{"nope.one:read", "nope.two:read"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}

	// An empty catalog is treated as no catalog, so a backend that returns
	// nothing cannot make every role edit impossible.
	if err := validateRolePermissions([]string{"whatever"}, nil); err != nil {
		t.Errorf("empty catalog refused: %v", err)
	}
}

// TestRoleAPIKeyRefusalFollowsPermissionClass verifies the writes refuse locally
// under a key and the reads do not. iam.roles:manage is management-class and can
// appear in no key's scope; iam.roles:read is data-plane and may.
func TestRoleAPIKeyRefusalFollowsPermissionClass(t *testing.T) {
	resetPresentation(t)
	// An unreachable endpoint: a command that gets past the local guard fails on
	// transport, which is how the test tells "refused locally" from "sent".
	params.APIKey = "jennah_sk_test"
	params.Endpoint = "http://127.0.0.1:1"
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })

	cases := []struct {
		name        string
		args        []string
		wantRefusal bool
	}{
		{"create", []string{"roles", "create", "--name", "X", "--yes"}, true},
		{"update", []string{"roles", "update", "r-1", "--name", "Y", "--yes"}, true},
		{"delete", []string{"roles", "delete", "r-1", "--yes"}, true},
		{"get", []string{"roles", "get", "r-1"}, false},
		{"list", []string{"roles"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := TeamCmd()
			cmd.SetArgs(tc.args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			if err == nil {
				t.Fatal("want an error (nothing here can reach the endpoint)")
			}
			var refusal *cliError
			got := errors.As(err, &refusal) && refusal.Reason() == ReasonManagementByKey
			if got != tc.wantRefusal {
				t.Fatalf("management-by-key refusal = %v, want %v (err: %v)", got, tc.wantRefusal, err)
			}
		})
	}
}

// TestConfirmRoleDeleteRefusesWithoutATerminal verifies the guard holds, and that
// the prompt says what makes this deletion different: it is refused while anyone
// holds the role, and recreating makes a different role.
func TestConfirmRoleDeleteRefusesWithoutATerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"role":{"roleId":"r-1","name":"Support"}}`)
	}))
	defer srv.Close()

	var err error
	out := captureStderr(t, func() {
		err = confirmRoleDelete(context.Background(), newClient(srv.URL), testSession(srv.URL), "r-1")
	})
	if err == nil {
		t.Fatal("want a refusal: the test's stdin is not a terminal")
	}
	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonConfirmationRequired {
		t.Fatalf("reason = %v, want %s", err, ReasonConfirmationRequired)
	}
	// The id is a UUID nobody recognises, so the prompt resolves the name too.
	for _, want := range []string{`"Support"`, "refused while anyone still holds it", "DIFFERENT role"} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt = %q, want it to contain %q", out, want)
		}
	}
}

// TestRoleDeleteErrorPointsAtTheHolders verifies the in-use refusal is treated as
// the expected outcome it is, with the next command named.
func TestRoleDeleteErrorPointsAtTheHolders(t *testing.T) {
	in := &apiError{status: http.StatusBadRequest, message: "The role is assigned to one or more members; reassign them before deleting it."}
	var got *apiError
	if !errors.As(roleDeleteError(in), &got) {
		t.Fatal("want the server rejection preserved")
	}
	if !strings.Contains(got.hint, "jnh team list") {
		t.Errorf("hint = %q, want it to name the command that shows who holds the role", got.hint)
	}

	// An unrelated failure is passed through untouched: a hint that generalised
	// this surface's meaning to every rejection would be a guess.
	other := &apiError{status: http.StatusNotFound, message: "The role was not found."}
	if err := roleDeleteError(other); err != error(other) || other.hint != "" {
		t.Errorf("an unrelated rejection was annotated: hint = %q", other.hint)
	}
}

// TestRoleRoutes pins each call to its published path and verb. An update sent as
// POST to the collection would create a second role instead of changing one.
func TestRoleRoutes(t *testing.T) {
	type call struct{ method, path string }
	var seen []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, call{r.Method, r.URL.Path})
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl, ctx := newClient(srv.URL), context.Background()

	if _, err := cl.createRole(ctx, "at", &authpb.CreateRoleRequest{}, &authpb.CreateRoleResponse{}); err != nil {
		t.Fatalf("createRole: %v", err)
	}
	if _, err := cl.getRole(ctx, "at", "r 1", &authpb.GetRoleResponse{}); err != nil {
		t.Fatalf("getRole: %v", err)
	}
	if _, err := cl.updateRole(ctx, "at", "r 1", &authpb.UpdateRoleRequest{}, &authpb.UpdateRoleResponse{}); err != nil {
		t.Fatalf("updateRole: %v", err)
	}
	if _, err := cl.deleteRole(ctx, "at", "r 1", &authpb.DeleteRoleResponse{}); err != nil {
		t.Fatalf("deleteRole: %v", err)
	}

	want := []call{
		{http.MethodPost, "/v1/roles"},
		{http.MethodGet, "/v1/roles/r 1"},
		{http.MethodPatch, "/v1/roles/r 1"},
		{http.MethodDelete, "/v1/roles/r 1"},
	}
	for i, w := range want {
		if seen[i] != w {
			t.Errorf("call[%d] = %v, want %v", i, seen[i], w)
		}
	}
}

// TestTeamRolesBothRunsAndParents verifies the compatibility choice holds:
// `jnh team roles` is still the listing it shipped as, and its children route.
func TestTeamRolesBothRunsAndParents(t *testing.T) {
	var roles *cobraCommandShim
	for _, c := range TeamCmd().Commands() {
		if c.Name() == "roles" {
			roles = &cobraCommandShim{hasRun: c.RunE != nil}
			for _, sub := range c.Commands() {
				roles.children = append(roles.children, sub.Name())
			}
		}
	}
	if roles == nil {
		t.Fatal("no `roles` command under `jnh team`")
	}
	if !roles.hasRun {
		t.Error("`jnh team roles` no longer lists; that breaks the command as shipped in jnh-v0.13.0")
	}
	want := map[string]bool{"get": true, "create": true, "update": true, "delete": true}
	for _, name := range roles.children {
		delete(want, name)
		if name == "list" {
			t.Error("a `list` alias was added; two spellings of one listing is one too many")
		}
	}
	if len(want) > 0 {
		t.Errorf("missing role subcommands: %v", want)
	}
}

type cobraCommandShim struct {
	hasRun   bool
	children []string
}
