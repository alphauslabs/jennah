package subcmds

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

// TestActiveAndMemberships verifies the active enterprise and the membership
// list are read off the response, and that a response carrying no identity
// yields empties rather than panicking.
func TestActiveAndMemberships(t *testing.T) {
	resp := &authpb.WhoAmIResponse{Identity: &authpb.Identity{
		ActiveEnterpriseId: "ent-a",
		Memberships: []*authpb.Membership{
			{EnterpriseId: "ent-a", Role: authpb.Role_ROLE_ROOT},
			{EnterpriseId: "ent-b", Role: authpb.Role_ROLE_MEMBER},
		},
	}}
	active, ms := activeAndMemberships(resp)
	if active != "ent-a" {
		t.Fatalf("active = %q, want ent-a", active)
	}
	if len(ms) != 2 || ms[0].GetEnterpriseId() != "ent-a" || ms[0].GetRole() != authpb.Role_ROLE_ROOT ||
		ms[1].GetEnterpriseId() != "ent-b" || ms[1].GetRole() != authpb.Role_ROLE_MEMBER {
		t.Fatalf("memberships = %+v, unexpected", ms)
	}

	if active, ms := activeAndMemberships(&authpb.WhoAmIResponse{}); active != "" || len(ms) != 0 {
		t.Fatalf("empty resp: active=%q ms=%+v, want empty", active, ms)
	}
	if active, ms := activeAndMemberships(nil); active != "" || len(ms) != 0 {
		t.Fatalf("nil resp: active=%q ms=%+v, want empty", active, ms)
	}
}

// TestWhoAmIDecodesBothFieldSpellings pins the tolerance that used to live in a
// hand-written parser: the CLI accepts a WhoAmI response whether its fields are
// spelled in camelCase (what the gateway's default protojson emits) or
// snake_case (what a differently-configured marshaler would).
//
// The hand-written parser is gone, so this asserts the property at the layer
// that now provides it — protojson decoding — rather than deleting the coverage
// along with the code. Losing it would be a silent regression for any deployment
// whose marshaler is configured differently from the one we happen to run.
func TestWhoAmIDecodesBothFieldSpellings(t *testing.T) {
	for name, body := range map[string]string{
		"camelCase":  `{"identity":{"activeEnterpriseId":"ent-a","memberships":[{"enterpriseId":"ent-a","role":"ROLE_ROOT"}]}}`,
		"snake_case": `{"identity":{"active_enterprise_id":"ent-a","memberships":[{"enterprise_id":"ent-a","role":"ROLE_ROOT"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var resp authpb.WhoAmIResponse
			if err := protojsonUnmarshal.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			active, ms := activeAndMemberships(&resp)
			if active != "ent-a" {
				t.Errorf("active = %q, want ent-a", active)
			}
			if len(ms) != 1 || ms[0].GetRole() != authpb.Role_ROLE_ROOT {
				t.Errorf("memberships = %+v, want one ROOT membership", ms)
			}
		})
	}
}

// TestWhoAmIToleratesUnknownFields verifies a response from a backend newer than
// this CLI's vendored messages decodes rather than failing outright — the
// DiscardUnknown property the transport depends on.
func TestWhoAmIToleratesUnknownFields(t *testing.T) {
	var resp authpb.WhoAmIResponse
	body := `{"identity":{"activeEnterpriseId":"ent-a"},"someFutureBlock":{"x":1}}`
	if err := protojsonUnmarshal.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("an unknown field was rejected: %v", err)
	}
	if resp.GetIdentity().GetActiveEnterpriseId() != "ent-a" {
		t.Error("the known field was lost")
	}
}

func TestRoleLabel(t *testing.T) {
	cases := map[authpb.Role]string{
		authpb.Role_ROLE_ROOT:        "owner",
		authpb.Role_ROLE_ADMIN:       "admin",
		authpb.Role_ROLE_MEMBER:      "member",
		authpb.Role_ROLE_UNSPECIFIED: "ROLE_UNSPECIFIED", // unknown passes through as its enum name
	}
	for in, want := range cases {
		if got := roleLabel(in); got != want {
			t.Errorf("roleLabel(%v) = %q, want %q", in, got, want)
		}
	}
}

// customRoleWhoAmI is a caller holding custom role r-1 in the active enterprise
// and custom role r-9 in another one, as WhoAmI reports it: role unset, the id
// on custom_role_id.
func customRoleWhoAmI() *authpb.WhoAmIResponse {
	return &authpb.WhoAmIResponse{Identity: &authpb.Identity{
		UserId:             "u-1",
		ActiveEnterpriseId: "ent-a",
		Memberships: []*authpb.Membership{
			{EnterpriseId: "ent-a", CustomRoleId: "r-1"},
			{EnterpriseId: "ent-b", CustomRoleId: "r-9"},
		},
	}}
}

// TestActiveRoleLabelNamesACustomRole verifies whoami's ROLE never reads as "no
// role" for a custom-role holder: the name when resolved, the marked id when not.
func TestActiveRoleLabelNamesACustomRole(t *testing.T) {
	resp := customRoleWhoAmI()
	if got := activeRoleLabel(resp, map[string]string{"r-1": "Default"}); got != "Default" {
		t.Errorf("label = %q, want the resolved role name", got)
	}
	if got := activeRoleLabel(resp, nil); got != "role:r-1" {
		t.Errorf("label = %q, want the role id marked as an id", got)
	}
}

// TestMembershipViewResolvesOnlyTheActiveEnterprise verifies names are applied
// to the active row alone. Role ids are per enterprise, so a name read from the
// active enterprise's catalog says nothing about an id held elsewhere, even an
// identical one.
func TestMembershipViewResolvesOnlyTheActiveEnterprise(t *testing.T) {
	v := membershipView("ent-a", map[string]string{"r-1": "Default", "r-9": "Wrong"})
	var role func(*authpb.Membership) string
	for _, c := range v.cols {
		if c.name == "role" {
			role = c.value
		}
	}
	ms := customRoleWhoAmI().GetIdentity().GetMemberships()
	if got := role(ms[0]); got != "Default" {
		t.Errorf("active row = %q, want the resolved name", got)
	}
	if got := role(ms[1]); got != "role:r-9" {
		t.Errorf("other row = %q, want the marked id", got)
	}
	if got := role(&authpb.Membership{EnterpriseId: "ent-a", Role: authpb.Role_ROLE_ADMIN}); got != "admin" {
		t.Errorf("built-in row = %q, want admin", got)
	}
}

// TestResolveActiveRoleNameReadsOnlyWhenShown verifies the role listing is read
// only when the active role is custom AND the output renders the role: a
// built-in needs no lookup, plain -o json and -o ndjson print the raw response,
// -o name prints only the id, and a --fields projection without role has no
// ROLE column.
func TestResolveActiveRoleNameReadsOnlyWhenShown(t *testing.T) {
	resetPresentation(t)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"roles":[{"roleId":"r-1","name":"Default"}]}`)
	}))
	defer srv.Close()
	ctx, cl, creds := context.Background(), newClient(srv.URL), testSession(srv.URL)

	builtin := []*authpb.Membership{{EnterpriseId: "ent-a", Role: authpb.Role_ROLE_MEMBER}, {EnterpriseId: "ent-b", CustomRoleId: "r-9"}}
	if names, err := resolveActiveRoleName(ctx, cl, creds, "ent-a", builtin); err != nil || names != nil || calls != 0 {
		t.Fatalf("built-in active role: names=%v err=%v calls=%d, want no lookup", names, err, calls)
	}

	custom := customRoleWhoAmI().GetIdentity().GetMemberships()
	for _, p := range []presentation{
		{format: FormatJSON},
		{format: FormatNDJSON},
		{format: FormatName},
		{format: FormatTable, fields: []string{"email"}},
		{format: FormatNDJSON, fields: []string{"userId", "email"}},
	} {
		pres = p
		if names, err := resolveActiveRoleName(ctx, cl, creds, "ent-a", custom); err != nil || names != nil || calls != 0 {
			t.Fatalf("%+v: names=%v err=%v calls=%d, want no lookup", p, names, err, calls)
		}
	}

	for _, p := range []presentation{
		{format: FormatTable},
		{format: FormatTable, fields: []string{"email", "role"}},
		{format: FormatNDJSON, fields: []string{"role"}},
		{format: FormatJSON, fields: []string{"ROLE"}},
	} {
		pres = p
		calls = 0
		names, err := resolveActiveRoleName(ctx, cl, creds, "ent-a", custom)
		if err != nil || names["r-1"] != "Default" || calls != 1 {
			t.Errorf("%+v: names=%v err=%v calls=%d, want r-1 resolved in one read", p, names, err, calls)
		}
	}
}

// TestResolveActiveRoleNameFailureDegrades verifies a denied role read is
// reported, not fatal, and the ROLE still carries the id.
func TestResolveActiveRoleNameFailureDegrades(t *testing.T) {
	resetPresentation(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"caller lacks the iam.roles:read permission"}`)
	}))
	defer srv.Close()

	resp := customRoleWhoAmI()
	active, ms := activeAndMemberships(resp)
	names, err := resolveActiveRoleName(context.Background(), newClient(srv.URL), testSession(srv.URL), active, ms)
	if err == nil {
		t.Fatal("want the denial reported so the command can say the name was unresolved")
	}
	if got := activeRoleLabel(resp, names); got != "role:r-1" {
		t.Errorf("label = %q, want the marked id to survive the failed read", got)
	}
}

// TestWhoamiStreamCarriesTheResolvedRole verifies a --fields projection goes
// through the view, so -o ndjson --fields role reports the role's name, not the
// unset enum. Plain -o ndjson is the raw response and is not covered here.
func TestWhoamiStreamCarriesTheResolvedRole(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatNDJSON, fields: []string{"role"}}
	resp := customRoleWhoAmI()
	out := captureStdout(t, func() {
		if err := printRecord(whoamiView(map[string]string{"r-1": "Default"}), resp, resp); err != nil {
			t.Fatalf("printRecord: %v", err)
		}
	})
	if !strings.Contains(out, `"role":"Default"`) || strings.Contains(out, "ROLE_UNSPECIFIED") {
		t.Errorf("ndjson = %q, want role Default", out)
	}
}
