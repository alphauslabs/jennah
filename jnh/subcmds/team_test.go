package subcmds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jnh/params"
)

// TestAssignedRoleLabelPrefersTheName verifies the three ways a member's role is
// reported. Member.role is ROLE_UNSPECIFIED exactly when a custom role is held,
// so the custom id decides first, and an unresolved id is MARKED as an id rather
// than printed bare: a caller must be able to tell a name from an id without
// knowing what this enterprise's role names look like.
func TestAssignedRoleLabelPrefersTheName(t *testing.T) {
	names := map[string]string{"r-1": "Support"}

	custom := &authpb.Member{CustomRoleId: "r-1"}
	if got := assignedRoleLabel(custom.GetRole(), custom.GetCustomRoleId(), names); got != "Support" {
		t.Errorf("label = %q, want the resolved role name", got)
	}
	if got := assignedRoleLabel(custom.GetRole(), custom.GetCustomRoleId(), nil); got != "role:r-1" {
		t.Errorf("label = %q, want the id marked as an id when it cannot be resolved", got)
	}
	builtin := &authpb.Member{Role: authpb.Role_ROLE_ADMIN}
	if got := assignedRoleLabel(builtin.GetRole(), builtin.GetCustomRoleId(), names); got != "admin" {
		t.Errorf("label = %q, want the built-in role's name", got)
	}
}

// TestResolveRoleNamesSkipsTheCallWhenUnneeded verifies the extra read happens
// only when a member actually holds a custom role, which is the uncommon case.
func TestResolveRoleNamesSkipsTheCallWhenUnneeded(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"roles":[{"roleId":"r-1","name":"Support"}]}`)
	}))
	defer srv.Close()

	members := []*authpb.Member{{UserId: "u-1", Role: authpb.Role_ROLE_ADMIN}}
	names, err := resolveRoleNames(context.Background(), newClient(srv.URL), testSession(srv.URL), members)
	if err != nil {
		t.Fatalf("resolveRoleNames: %v", err)
	}
	if calls != 0 {
		t.Errorf("made %d role reads for a listing with no custom roles, want 0", calls)
	}
	if names != nil {
		t.Errorf("names = %v, want nil when nothing needed resolving", names)
	}

	members = append(members, &authpb.Member{UserId: "u-2", CustomRoleId: "r-1"})
	names, err = resolveRoleNames(context.Background(), newClient(srv.URL), testSession(srv.URL), members)
	if err != nil {
		t.Fatalf("resolveRoleNames: %v", err)
	}
	if calls != 1 {
		t.Errorf("made %d role reads, want exactly 1 for the whole listing", calls)
	}
	if names["r-1"] != "Support" {
		t.Errorf("names = %v, want r-1 resolved", names)
	}
}

// TestResolveRoleNamesFailureIsRecoverable verifies a denial on the role read is
// returned rather than swallowed, so the caller can degrade AND say so.
// iam.members:read without iam.roles:read is a combination the catalog allows, so
// it must still produce a member listing.
func TestResolveRoleNamesFailureIsRecoverable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"caller lacks the iam.roles:read permission"}`)
	}))
	defer srv.Close()

	members := []*authpb.Member{{UserId: "u-2", CustomRoleId: "r-1"}}
	names, err := resolveRoleNames(context.Background(), newClient(srv.URL), testSession(srv.URL), members)
	if err == nil {
		t.Fatal("want the denial reported so the listing can say names were unresolved")
	}
	if names != nil {
		t.Errorf("names = %v, want nothing resolved", names)
	}
	// The row still identifies the role, which is the whole point of degrading.
	if got := assignedRoleLabel(members[0].GetRole(), members[0].GetCustomRoleId(), names); !strings.Contains(got, "r-1") {
		t.Errorf("label = %q, want the role id to survive the failed resolution", got)
	}
}

// TestBuildChangeRoleRequestRefusesAmbiguity verifies the two flags naming one
// slot are never both honoured, and that neither is not a silent no-op.
func TestBuildChangeRoleRequestRefusesAmbiguity(t *testing.T) {
	if _, err := buildChangeRoleRequest("admin", "r-1"); err == nil {
		t.Error("want a refusal when both --role and --custom-role are given")
	}
	if _, err := buildChangeRoleRequest("", ""); err == nil {
		t.Error("want an error when neither is given")
	}

	in, err := buildChangeRoleRequest("", "r-1")
	if err != nil {
		t.Fatalf("custom role: %v", err)
	}
	if in.GetCustomRoleId() != "r-1" || in.GetRole() != authpb.Role_ROLE_UNSPECIFIED {
		t.Errorf("request = %v, want only the custom role set", in)
	}

	in, err = buildChangeRoleRequest("admin", "")
	if err != nil {
		t.Fatalf("built-in role: %v", err)
	}
	if in.GetRole() != authpb.Role_ROLE_ADMIN || in.GetCustomRoleId() != "" {
		t.Errorf("request = %v, want only the built-in role set", in)
	}
}

// TestParseAssignableRoleRefusesRoot verifies owner is refused with the RULE
// rather than passed through to be rejected as an enum value: there is exactly
// one root and it moves by transfer.
func TestParseAssignableRoleRefusesRoot(t *testing.T) {
	for _, name := range []string{"owner", "root", "ROOT"} {
		_, err := parseAssignableRole(name, "--role")
		if err == nil {
			t.Fatalf("parseAssignableRole(%q) = no error, want a refusal", name)
		}
		if !strings.Contains(err.Error(), "transfer") {
			t.Errorf("error = %q, want it to explain that root moves by transfer", err)
		}
	}
	if _, err := parseAssignableRole("viewer", "--role"); err == nil {
		t.Error("want an error for a role that does not exist")
	}
	for name, want := range map[string]authpb.Role{
		"member": authpb.Role_ROLE_MEMBER,
		"ADMIN":  authpb.Role_ROLE_ADMIN,
	} {
		got, err := parseAssignableRole(name, "--role")
		if err != nil || got != want {
			t.Errorf("parseAssignableRole(%q) = %v, %v; want %v", name, got, err, want)
		}
	}
}

// TestConfirmRemovalNamesTheAct verifies the two removals are worded apart. Under
// `go test` stdin is not a terminal, so both paths refuse, and the refusal text
// is where the distinction shows.
func TestConfirmRemovalNamesTheAct(t *testing.T) {
	err := confirmRemoval("u-1", "u-1")
	if err == nil {
		t.Fatal("want a refusal when stdin cannot answer")
	}
	if !strings.Contains(err.Error(), "leave the enterprise") {
		t.Errorf("error = %q, want self-removal to read as leaving", err)
	}
	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonConfirmationRequired {
		t.Errorf("reason = %v, want %s", err, ReasonConfirmationRequired)
	}

	err = confirmRemoval("u-2", "u-1")
	if err == nil || !strings.Contains(err.Error(), `remove member "u-2"`) {
		t.Errorf("error = %v, want removing someone else to name them", err)
	}
}

// TestTeamAPIKeyRefusalFollowsPermissionClass verifies the local refusal tracks
// the permission's CLASS rather than the verb: `invites` is a read and IS
// refused (gated on the management-class iam.members:invite), while `list` and
// `roles` are reads on data-plane permissions and are not.
//
// `remove` is the important negative: its authorization is dynamic (self-removal
// needs no permission), so pre-judging it would refuse a call the platform would
// have allowed.
func TestTeamAPIKeyRefusalFollowsPermissionClass(t *testing.T) {
	resetPresentation(t)
	// An unreachable endpoint: a command that gets past the local guard fails on
	// transport, which is how the test tells "refused locally" from "sent".
	params.APIKey = "jennah_sk_test"
	params.Endpoint = "http://127.0.0.1:1"
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })

	refused := map[string]bool{
		"invites":       true,
		"invite":        true,
		"revoke-invite": true,
		"set-role":      true,
		"transfer-root": true,
		"list":          false,
		"roles":         false,
		"remove":        false,
		"accept":        false,
	}
	args := map[string][]string{
		"invite":        {"a@b.com"},
		"revoke-invite": {"inv-1"},
		"set-role":      {"u-1", "--role", "member"},
		"transfer-root": {"u-2", "--yes"},
		"remove":        {"u-1", "--yes"},
		"accept":        {"tok"},
	}

	for name, wantRefusal := range refused {
		t.Run(name, func(t *testing.T) {
			cmd := TeamCmd()
			cmd.SetArgs(append([]string{name}, args[name]...))
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			if err == nil {
				t.Fatal("want an error (nothing here can reach the endpoint)")
			}
			var refusal *cliError
			isKeyRefusal := errors.As(err, &refusal) && refusal.Reason() == ReasonManagementByKey
			if isKeyRefusal != wantRefusal {
				t.Fatalf("management-by-key refusal = %v, want %v (err: %v)", isKeyRefusal, wantRefusal, err)
			}
		})
	}
}

// TestTeamRoutes pins each call to its published path and verb. A setRole sent to
// the plain member path would be a removal.
func TestTeamRoutes(t *testing.T) {
	type call struct{ method, path string }
	var seen []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, call{r.Method, r.URL.Path})
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl, ctx := newClient(srv.URL), context.Background()

	if _, err := cl.listMembers(ctx, "at", nil, &authpb.ListMembersResponse{}); err != nil {
		t.Fatalf("listMembers: %v", err)
	}
	if _, err := cl.listRoles(ctx, "at", nil, &authpb.ListRolesResponse{}); err != nil {
		t.Fatalf("listRoles: %v", err)
	}
	if _, err := cl.listInvitations(ctx, "at", nil, &authpb.ListInvitationsResponse{}); err != nil {
		t.Fatalf("listInvitations: %v", err)
	}
	if _, err := cl.inviteMember(ctx, "at", &authpb.InviteMemberRequest{}, &authpb.InviteMemberResponse{}); err != nil {
		t.Fatalf("inviteMember: %v", err)
	}
	if _, err := cl.revokeInvitation(ctx, "at", "inv 1", &authpb.RevokeInvitationResponse{}); err != nil {
		t.Fatalf("revokeInvitation: %v", err)
	}
	if _, err := cl.acceptInvitation(ctx, "at", &authpb.AcceptInvitationRequest{}, &authpb.AcceptInvitationResponse{}); err != nil {
		t.Fatalf("acceptInvitation: %v", err)
	}
	if _, err := cl.changeMemberRole(ctx, "at", "u 1", &authpb.ChangeMemberRoleRequest{}, &authpb.ChangeMemberRoleResponse{}); err != nil {
		t.Fatalf("changeMemberRole: %v", err)
	}
	if _, err := cl.removeMember(ctx, "at", "u 1", &authpb.RemoveMemberResponse{}); err != nil {
		t.Fatalf("removeMember: %v", err)
	}
	if _, err := cl.transferRoot(ctx, "at", &authpb.TransferRootRequest{NewRootUserId: "u-2"}, &authpb.TransferRootResponse{}); err != nil {
		t.Fatalf("transferRoot: %v", err)
	}

	want := []call{
		{http.MethodGet, "/v1/members"},
		{http.MethodGet, "/v1/roles"},
		{http.MethodGet, "/v1/invitations"},
		{http.MethodPost, "/v1/invitations"},
		{http.MethodPost, "/v1/invitations/inv 1:revoke"},
		{http.MethodPost, "/v1/invitations:accept"},
		{http.MethodPost, "/v1/members/u 1:setRole"},
		{http.MethodDelete, "/v1/members/u 1"},
		{http.MethodPost, "/v1/org:transferRoot"},
	}
	for i, w := range want {
		if seen[i] != w {
			t.Errorf("call[%d] = %v, want %v", i, seen[i], w)
		}
	}
}

// TestWalkMembersReportsAnEarlyStop verifies a bounded listing comes back with
// the continuation token that marks it incomplete, and an exhausted one does not.
func TestWalkMembersReportsAnEarlyStop(t *testing.T) {
	pages := []string{
		`{"members":[{"userId":"u-1"},{"userId":"u-2"}],"nextPageToken":"p2"}`,
		`{"members":[{"userId":"u-3"}]}`,
	}
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n < len(pages) {
			fmt.Fprint(w, pages[n])
		}
		n++
	}))
	defer srv.Close()

	got, token, err := walkMembers(context.Background(), newClient(srv.URL), testSession(srv.URL), 100, 0)
	if err != nil {
		t.Fatalf("walkMembers: %v", err)
	}
	if len(got) != 3 || token != "" {
		t.Fatalf("exhaustive walk = %d members, token %q; want 3 and empty", len(got), token)
	}

	n = 0
	got, token, err = walkMembers(context.Background(), newClient(srv.URL), testSession(srv.URL), 100, 2)
	if err != nil {
		t.Fatalf("bounded walk: %v", err)
	}
	if len(got) != 2 || token == "" {
		t.Fatalf("bounded walk = %d members, token %q; want 2 and a token marking it incomplete", len(got), token)
	}
}

// TestPrintOneTimeInviteShowsTheTokenOnce verifies the invite token is printed
// with the same claim a one-time key secret carries, and that the receipt teaches
// the invitee's next step.
func TestPrintOneTimeInviteShowsTheTokenOnce(t *testing.T) {
	out := captureStdout(t, func() {
		printOneTimeInvite(&authpb.InviteMemberResponse{
			Token: "jennah_inv_abc",
			Invitation: &authpb.Invitation{
				InvitationId: "inv-1",
				Email:        "someone@example.com",
				Role:         authpb.Role_ROLE_MEMBER,
			},
		})
	})

	for _, want := range []string{
		"jennah_inv_abc",
		"shown exactly once",
		"jnh team accept jennah_inv_abc",
		"someone@example.com",
		"member",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to contain %q", out, want)
		}
	}
}

// TestInvitationListingCarriesNoToken verifies the pending listing publishes no
// field that could hold a token: the platform returns none, and a column that
// looked like one would teach a caller to look in the wrong place.
func TestInvitationListingCarriesNoToken(t *testing.T) {
	for _, c := range invitationView.cols {
		if strings.Contains(strings.ToLower(c.name), "token") {
			t.Errorf("the invitation listing publishes a %q column", c.name)
		}
	}
}

func TestTeamHelpReflectsCLIRoleManagement(t *testing.T) {
	for _, tc := range []struct {
		name string
		long string
	}{
		{"team", TeamCmd().Long},
		{"team set-role", teamSetRoleCmd().Long},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.long, "jnh team roles create|update|delete") {
				t.Errorf("%s help missing CLI role management reference:\n%s", tc.name, tc.long)
			}
			if strings.Contains(strings.ToLower(tc.long), "defined in the console") {
				t.Errorf("%s help still claims roles are defined in the console:\n%s", tc.name, tc.long)
			}
		})
	}
}

func TestTeamTransferRoot(t *testing.T) {
	t.Run("no -y shorthand exists", func(t *testing.T) {
		if f := teamTransferRootCmd().Flags().ShorthandLookup("y"); f != nil {
			t.Fatalf("transfer-root unexpectedly exposes -y shorthand (%s)", f.Name)
		}
	})

	t.Run("scripted transfer with --yes renders both sides", func(t *testing.T) {
		var gotMethod, gotPath string
		var gotReq authpb.TransferRootRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.Path
			b, _ := io.ReadAll(r.Body)
			_ = protojsonUnmarshal.Unmarshal(b, &gotReq)
			writeProto(w, &authpb.TransferRootResponse{
				NewRoot:      &authpb.Member{UserId: "u-2", Email: "new@example.com", Role: authpb.Role_ROLE_ROOT},
				PreviousRoot: &authpb.Member{UserId: "u-1", Email: "old@example.com", Role: authpb.Role_ROLE_ADMIN},
			})
		}))
		defer srv.Close()

		resetPresentation(t)
		saveTestSession(t, srv.URL)
		var err error
		out := captureStdout(t, func() {
			cmd := TeamCmd()
			cmd.SetArgs([]string{"transfer-root", "u-2", "--yes"})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		if err != nil {
			t.Fatalf("transfer-root: %v", err)
		}
		if gotMethod != http.MethodPost || gotPath != "/v1/org:transferRoot" {
			t.Fatalf("got %s %s, want POST /v1/org:transferRoot", gotMethod, gotPath)
		}
		if gotReq.GetNewRootUserId() != "u-2" {
			t.Errorf("newRootUserId = %q, want u-2", gotReq.GetNewRootUserId())
		}
		for _, want := range []string{"new@example.com", "u-2", "owner", "old@example.com", "u-1", "admin"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}

		resetPresentation(t)
		pres = presentation{format: FormatJSON}
		saveTestSession(t, srv.URL)
		out = captureStdout(t, func() {
			cmd := TeamCmd()
			cmd.SetArgs([]string{"transfer-root", "u-2", "--yes"})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		if err != nil {
			t.Fatalf("transfer-root json: %v", err)
		}
		for _, want := range []string{`"newRoot"`, `"previousRoot"`, `"ROLE_ROOT"`, `"ROLE_ADMIN"`} {
			if !strings.Contains(out, want) {
				t.Errorf("json missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("non-terminal without --yes looks up member, warns, and refuses", func(t *testing.T) {
		var transfers int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/members" {
				writeProto(w, &authpb.ListMembersResponse{
					Members: []*authpb.Member{
						{UserId: "u-2", Email: "alice@example.com", Role: authpb.Role_ROLE_ADMIN},
					},
				})
				return
			}
			transfers++
			writeProto(w, &authpb.TransferRootResponse{})
		}))
		defer srv.Close()

		resetPresentation(t)
		saveTestSession(t, srv.URL)
		var err error
		errOut := captureStderr(t, func() {
			cmd := TeamCmd()
			cmd.SetArgs([]string{"transfer-root", "u-2"})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConfirmationRequired {
			t.Fatalf("err = %v, want %s", err, ReasonConfirmationRequired)
		}
		if transfers != 0 {
			t.Fatal("transfer was sent without confirmation")
		}
		for _, want := range []string{"alice@example.com", "admin", "become an admin", "Only the new owner can reverse"} {
			if !strings.Contains(errOut, want) {
				t.Errorf("stderr missing %q:\n%s", want, errOut)
			}
		}
	})

	t.Run("missing member and lookup failure fail closed", func(t *testing.T) {
		srvMissing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeProto(w, &authpb.ListMembersResponse{
				Members: []*authpb.Member{{UserId: "u-9", Email: "other@example.com", Role: authpb.Role_ROLE_MEMBER}},
			})
		}))
		defer srvMissing.Close()

		resetPresentation(t)
		saveTestSession(t, srvMissing.URL)
		cmd := TeamCmd()
		cmd.SetArgs([]string{"transfer-root", "u-2"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "no member with user id") {
			t.Fatalf("missing member err = %v, want not-found refusal", err)
		}

		srvDenied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"caller lacks iam.members:read"}`)
		}))
		defer srvDenied.Close()

		resetPresentation(t)
		saveTestSession(t, srvDenied.URL)
		cmd = TeamCmd()
		cmd.SetArgs([]string{"transfer-root", "u-2"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "pass --yes") {
			t.Fatalf("denied lookup err = %v, want fail-closed error mentioning --yes", err)
		}
	})

	t.Run("dry-run skips lookup and prints POST without sending", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeProto(w, &authpb.TransferRootResponse{})
		}))
		defer srv.Close()

		resetPresentation(t)
		savedDry := params.DryRun
		params.DryRun = true
		t.Cleanup(func() { params.DryRun = savedDry })
		saveTestSession(t, srv.URL)
		var err error
		out := captureStdout(t, func() {
			cmd := TeamCmd()
			cmd.SetArgs([]string{"transfer-root", "u-2"})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		if !errors.Is(err, ErrDryRun) {
			t.Fatalf("err = %v, want ErrDryRun", err)
		}
		if calls != 0 {
			t.Fatalf("calls = %d, want 0 under dry-run", calls)
		}
		if !strings.Contains(out, "POST /v1/org:transferRoot") {
			t.Errorf("dry-run output = %q", out)
		}
	})
}
