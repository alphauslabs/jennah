package services

import (
	"context"
	"errors"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ListPermissions returns the fixed RBAC permission catalog (every grantable
// permission and whether it is management-class). Authenticated but requires no
// catalog permission — the interceptor allowlists it — since the catalog is
// non-sensitive metadata any member (or the console) may read to discover what
// is grantable.
func (s *service) ListPermissions(ctx context.Context, in *authpb.ListPermissionsRequest) (*authpb.ListPermissionsResponse, error) {
	if _, err := s.caller(ctx); err != nil {
		return nil, err
	}
	cat := authz.Catalog()
	out := make([]*authpb.Permission, 0, len(cat))
	for _, p := range cat {
		group, resource, action, _ := authz.Parse(p)
		out = append(out, &authpb.Permission{
			Id:         string(p),
			Group:      group,
			Resource:   resource,
			Action:     action,
			Management: authz.IsManagement(p),
		})
	}
	return &authpb.ListPermissionsResponse{Permissions: out}, nil
}

// CreateRole defines a custom role in the caller's active enterprise. Gated to
// iam.roles:manage by the interceptor; this handler additionally enforces
// anti-escalation — the caller may grant only permissions they themselves hold.
func (s *service) CreateRole(ctx context.Context, in *authpb.CreateRoleRequest) (*authpb.CreateRoleResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkGrantable(ctx, in.GetPermissions()); err != nil {
		return nil, err
	}
	// The selector half of the grant, checked independently of the permission half
	// and independently PER NAMESPACE. An omitted field creates a role with no reach
	// in that namespace — a legitimate role (say, one that only reads members), and
	// the default-deny direction.
	//
	// Each namespace is checked against the caller's reach IN THAT NAMESPACE, so a
	// caller with blanket agent reach and no dataset reach can create a role with
	// agent selectors and no dataset ones, and is refused if they try for both.
	requested := map[authz.Namespace][]string{
		authz.NamespaceAgent:   in.GetAgentSelectors(),
		authz.NamespaceDataset: in.GetDatasetSelectors(),
		authz.NamespaceSubject: in.GetSubjectSelectors(),
	}
	selectors := map[authz.Namespace][]string{}
	for _, ns := range authz.Namespaces() {
		normalized, err := checkGrantableSelectors(ctx, ns, requested[ns])
		if err != nil {
			return nil, err
		}
		if len(normalized) == 0 {
			continue
		}
		// Setting a non-empty set requires that namespace's access:manage, so
		// delegating role administration never implicitly delegates widening reach.
		if err := requireSelectorManage(ctx, ns); err != nil {
			return nil, err
		}
		selectors[ns] = normalized
	}
	role, err := s.appdata.AuthStore.CreateRole(ctx, id.EnterpriseID, in.GetName(), in.GetPermissions(), selectors)
	if err != nil {
		return nil, roleErr("CreateRole", id.EnterpriseID, err)
	}
	glog.Infof("CreateRole: enterprise=%s role=%s name=%q by=%s", id.EnterpriseID, role.RoleID, role.Name, id.UserID)
	return &authpb.CreateRoleResponse{Role: customRoleProto(role, selectorVisibility(ctx))}, nil
}

// UpdateRole applies a partial change to a custom role. Gated to
// iam.roles:manage; anti-escalation applies to any grant set being written.
//
// EVERY FIELD IS OPTIONAL, and each is resolved into a supplied-or-not value for
// the store, which writes only what it is given. Two idioms express "not
// supplied", because the wire has two shapes: the selector fields are
// presence-detectable wrapper messages, while name and permissions are a bare
// string and a bare repeated field whose empty value means unchanged.
//
// The asymmetry is not an accident of taste. name and permissions were once
// written unconditionally, so a request carrying only a new name emptied the
// permission set of a role its holders were relying on, and answered OK.
func (s *service) UpdateRole(ctx context.Context, in *authpb.UpdateRoleRequest) (*authpb.UpdateRoleResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetRoleId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The role_id field is missing.")
	}
	upd := authstore.RoleUpdate{}

	// EXACTLY empty means not supplied. Anything else goes to the store, which
	// trims it and refuses a blank: that way "   " is a caller error rather than a
	// silent no-op, which is the reading whoever typed it would want.
	if name := in.GetName(); name != "" {
		upd.Name = &name
	}

	// Clearing is explicit because an empty repeated field is indistinguishable
	// from an absent one, and the safe reading of that ambiguity is the one that
	// cannot strip a live grant. The two signals disagreeing is an error rather
	// than a precedence rule: whichever were given precedence, half the callers
	// who wrote that request meant the other.
	switch {
	case in.GetClearPermissions() && len(in.GetPermissions()) > 0:
		return nil, status.Error(codes.InvalidArgument,
			"clear_permissions cannot be combined with a non-empty permissions list: they ask for different things.")
	case in.GetClearPermissions():
		empty := []string{}
		upd.Permissions = &empty
	case len(in.GetPermissions()) > 0:
		perms := in.GetPermissions()
		upd.Permissions = &perms
	}

	// Anti-escalation is evaluated against the set about to be WRITTEN, and only
	// then. Checking a set the request never supplied would be checking the
	// caller against a grant they are not making.
	if upd.Permissions != nil {
		if err := checkGrantable(ctx, *upd.Permissions); err != nil {
			return nil, err
		}
	}
	// agent_selectors is a presence-detectable wrapper, so an ABSENT field leaves the
	// stored selectors untouched while a present one replaces them wholesale (an empty
	// list clears them). That distinction is what keeps a client that only renames a
	// role — or one built before selectors existed — from silently revoking its
	// holders' agent access. See design.md decision 9.
	//
	// Presence is tracked PER NAMESPACE by presence of the key in this map, so
	// changing agent reach never disturbs dataset reach and vice versa — and a
	// client built before either namespace existed clears neither.
	present := map[authz.Namespace][]string{}
	if list := in.GetAgentSelectors(); list != nil {
		present[authz.NamespaceAgent] = list.GetSelectors()
	}
	if list := in.GetDatasetSelectors(); list != nil {
		present[authz.NamespaceDataset] = list.GetSelectors()
	}
	if list := in.GetSubjectSelectors(); list != nil {
		present[authz.NamespaceSubject] = list.GetSelectors()
	}
	selectors := map[authz.Namespace][]string{}
	for _, ns := range authz.Namespaces() {
		raw, changing := present[ns]
		if !changing {
			continue
		}
		// Only a CHANGE needs that namespace's access:manage, and the field being
		// present is the change: role administration alone must not widen reach.
		if err := requireSelectorManage(ctx, ns); err != nil {
			return nil, err
		}
		normalized, err := checkGrantableSelectors(ctx, ns, raw)
		if err != nil {
			return nil, err
		}
		selectors[ns] = normalized
	}
	upd.Selectors = selectors
	role, err := s.appdata.AuthStore.UpdateRole(ctx, id.EnterpriseID, in.GetRoleId(), upd)
	if err != nil {
		return nil, roleErr("UpdateRole", id.EnterpriseID, err)
	}
	glog.Infof("UpdateRole: enterprise=%s role=%s by=%s", id.EnterpriseID, role.RoleID, id.UserID)
	return &authpb.UpdateRoleResponse{Role: customRoleProto(role, selectorVisibility(ctx))}, nil
}

// DeleteRole removes a custom role. Gated to iam.roles:manage. It hard-fails
// (FailedPrecondition) when the role is still assigned to any member.
func (s *service) DeleteRole(ctx context.Context, in *authpb.DeleteRoleRequest) (*authpb.DeleteRoleResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetRoleId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The role_id field is missing.")
	}
	if err := s.appdata.AuthStore.DeleteRole(ctx, id.EnterpriseID, in.GetRoleId()); err != nil {
		return nil, roleErr("DeleteRole", id.EnterpriseID, err)
	}
	glog.Infof("DeleteRole: enterprise=%s role=%s by=%s", id.EnterpriseID, in.GetRoleId(), id.UserID)
	return &authpb.DeleteRoleResponse{}, nil
}

// ListRoles returns the caller enterprise's custom roles. Gated to iam.roles:read.
func (s *service) ListRoles(ctx context.Context, in *authpb.ListRolesRequest) (*authpb.ListRolesResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	roles, err := s.appdata.AuthStore.ListRoles(ctx, id.EnterpriseID)
	if err != nil {
		return nil, roleErr("ListRoles", id.EnterpriseID, err)
	}
	show := selectorVisibility(ctx)
	out := make([]*authpb.CustomRole, 0, len(roles))
	for _, r := range roles {
		out = append(out, customRoleProto(r, show))
	}
	return &authpb.ListRolesResponse{Roles: out}, nil
}

// GetRole returns one custom role by id, scoped to the caller's enterprise.
// Gated to iam.roles:read.
func (s *service) GetRole(ctx context.Context, in *authpb.GetRoleRequest) (*authpb.GetRoleResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetRoleId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The role_id field is missing.")
	}
	role, err := s.appdata.AuthStore.GetRole(ctx, id.EnterpriseID, in.GetRoleId())
	if err != nil {
		return nil, roleErr("GetRole", id.EnterpriseID, err)
	}
	return &authpb.GetRoleResponse{Role: customRoleProto(role, selectorVisibility(ctx))}, nil
}

// checkGrantable enforces anti-escalation: every requested permission must be a
// concrete catalog permission the caller currently holds. It returns
// InvalidArgument for an unknown/malformed permission and PermissionDenied for a
// known permission the caller lacks. The caller's effective permissions were
// resolved and attached to the context by the authorization interceptor.
func checkGrantable(ctx context.Context, perms []string) error {
	callerPerms, _ := authz.FromContext(ctx)
	req := make(authz.PermissionSet, len(perms))
	for _, str := range perms {
		p := authz.Permission(str)
		if !authz.IsKnown(p) {
			return status.Errorf(codes.InvalidArgument, "Unknown permission %q.", str)
		}
		req.Add(p)
	}
	if !req.IsSubsetOf(callerPerms) {
		missing := req.Except(callerPerms)
		return status.Errorf(codes.PermissionDenied, "You cannot grant permissions you do not hold: %v.", missing)
	}
	return nil
}

// checkGrantableSelectors enforces anti-escalation on the SELECTOR half of a
// grant in namespace ns, independently of the permission half: every requested
// selector must be contained by the caller's own resolved selector set IN THAT
// SAME NAMESPACE, and the blanket selector "*" additionally requires that
// namespace's access:manage permission.
//
// It returns InvalidArgument for a malformed selector or an over-cap set, and
// PermissionDenied for a well-formed selector outside the caller's reach. The
// returned slice is the normalized (sorted, deduplicated) set to store.
//
// Both dimensions are checked separately on purpose: a caller whose permissions
// are a strict subset of their own may still be attempting to widen resource
// reach, and vice versa. Passing one check never excuses the other.
//
// So is the namespace separation: the caller's reach is read with For(ns), never
// unioned across namespaces, so blanket AGENT reach funds no dataset grant and
// blanket DATASET reach funds no agent grant. That is the containment rule the
// two-namespace model would otherwise silently lose.
func checkGrantableSelectors(ctx context.Context, ns authz.Namespace, selectors []string) ([]string, error) {
	req, err := authz.ParseSelectorSet(ns, selectors)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid %s selector: %v.", ns, err)
	}
	if req.IsEmpty() {
		return nil, nil // a grant with no reach in this namespace is always allowed
	}
	callerPerms, _ := authz.FromContext(ctx)
	blanketPerm, known := ns.BlanketPermission()
	if !known {
		// Fail closed: an unrecognized namespace has no permission that could unlock
		// blanket reach over it, so nothing in it is grantable.
		return nil, status.Errorf(codes.InvalidArgument, "Unknown selector namespace %q.", ns)
	}
	if req.IsBlanket() && !callerPerms.Has(blanketPerm) {
		return nil, status.Errorf(codes.PermissionDenied,
			"Granting the %q %s selector requires the %q permission.", authz.BlanketSelector, ns, blanketPerm)
	}
	// Containment applies to EVERY caller, including a holder of access:manage.
	// An earlier version exempted them on the theory that they could grant themselves
	// anything anyway — true of root/admin, whose reach is already blanket, but false
	// of a delegate holding access:manage scoped to a subtree: exempting them would
	// let "support.*" grant "finance.*", which is the escalation this check exists to
	// stop. The permission governs WHETHER you may set selectors and whether you may
	// grant blanket; it never widens WHAT you may hand out.
	callerGrants, ok := authz.SelectorsFromContext(ctx)
	if !ok {
		// Fail closed: no resolved selectors on the context means the authorization
		// interceptor did not run, so nothing can be verified as within reach.
		return nil, status.Errorf(codes.PermissionDenied, "Your %s access could not be verified.", ns)
	}
	callerSels := callerGrants.For(ns)
	if !callerSels.Contains(req) {
		return nil, status.Errorf(codes.PermissionDenied,
			"You cannot grant %s access beyond your own: %v.", ns, req.Except(callerSels))
	}
	return req.Strings(), nil
}

// requireSelectorManage refuses a selector CHANGE in namespace ns to a caller who
// lacks that namespace's access:manage permission. Role administration
// (iam.roles:manage) deliberately does not include widening resource access, so an
// enterprise can delegate role editing while keeping reach centralized — and can
// centralize agent reach and dataset reach with DIFFERENT administrators, since
// the two permissions are independent. An unchanged selector set is not a change
// and needs no extra permission.
func requireSelectorManage(ctx context.Context, ns authz.Namespace) error {
	managePerm, known := ns.BlanketPermission()
	if !known {
		return status.Errorf(codes.InvalidArgument, "Unknown selector namespace %q.", ns)
	}
	callerPerms, _ := authz.FromContext(ctx)
	if !callerPerms.Has(managePerm) {
		return status.Errorf(codes.PermissionDenied,
			"Changing a role's %s selectors requires the %q permission.", ns, managePerm)
	}
	return nil
}

// checkAssignableBuiltin enforces anti-escalation when assigning or inviting a
// built-in role (admin/member): the caller may grant it only if they hold every
// permission it confers, so a delegate holding just iam.members:manage /
// iam.members:invite cannot promote anyone to the full-catalog admin role. It
// mirrors the subset check on the custom-role assignment path. root is never
// reachable here (roleString rejects ROLE_ROOT). A non-built-in role string is a
// no-op (the custom path does its own check).
func checkAssignableBuiltin(ctx context.Context, role string) error {
	grant, ok := authz.Expand(role)
	if !ok {
		return nil
	}
	callerPerms, _ := authz.FromContext(ctx)
	if !grant.IsSubsetOf(callerPerms) {
		return status.Errorf(codes.PermissionDenied, "You cannot assign the %q role, which grants permissions you do not hold: %v.", role, grant.Except(callerPerms))
	}
	return nil
}

// validateKeyScopes validates an API key's requested scope set against the
// caller's effective permissions. An empty request returns nil (the key gets the
// member-equivalent default at resolution). Each scope must be a concrete catalog
// permission (else InvalidArgument), must not be management-class (a key can
// never manage keys/members/roles/enterprise; InvalidArgument), and must be one
// the caller holds (anti-escalation; PermissionDenied).
func validateKeyScopes(ctx context.Context, scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	callerPerms, _ := authz.FromContext(ctx)
	for _, str := range scopes {
		p := authz.Permission(str)
		if !authz.IsKnown(p) {
			return nil, status.Errorf(codes.InvalidArgument, "Unknown permission %q.", str)
		}
		if authz.IsManagement(p) {
			return nil, status.Errorf(codes.InvalidArgument, "An API key cannot be granted the management permission %q.", str)
		}
		if !callerPerms.Has(p) {
			return nil, status.Errorf(codes.PermissionDenied, "You cannot grant a permission you do not hold: %q.", str)
		}
	}
	return scopes, nil
}

// canReadSelectors reports whether the caller may see a role's or key's agent
// selectors. agent.access:read is the permission for it; a holder of
// agent.access:manage necessarily qualifies too, since they can set the value and
// would otherwise write a field back they cannot read.
func canReadSelectors(ctx context.Context, ns authz.Namespace) bool {
	readPerm, known := ns.ReadPermission()
	if !known {
		return false // fail closed on an unrecognized namespace
	}
	managePerm, _ := ns.BlanketPermission()
	perms, _ := authz.FromContext(ctx)
	// Per namespace, deliberately: agent.access:read reveals agent selectors and
	// nothing else, so an agent-access administrator cannot enumerate an
	// enterprise's dataset topology through a role listing.
	return perms.Has(readPerm) || perms.Has(managePerm)
}

// selectorVisibility resolves, once per response, which namespaces' selectors the
// caller may see.
func selectorVisibility(ctx context.Context) map[authz.Namespace]bool {
	out := make(map[authz.Namespace]bool, len(authz.Namespaces()))
	for _, ns := range authz.Namespaces() {
		out[ns] = canReadSelectors(ctx, ns)
	}
	return out
}

// customRoleProto maps a stored custom role to its proto form. show gates each
// namespace's selector field independently (see canReadSelectors); when false the
// field is omitted rather than empty, so "you may not see this" never looks like
// "no access".
func customRoleProto(r *authstore.Role, show map[authz.Namespace]bool) *authpb.CustomRole {
	p := &authpb.CustomRole{
		RoleId:       r.RoleID,
		EnterpriseId: r.EnterpriseID,
		Name:         r.Name,
		Permissions:  r.Permissions,
	}
	if show[authz.NamespaceAgent] {
		p.AgentSelectors = r.AgentSelectors
	}
	if show[authz.NamespaceDataset] {
		p.DatasetSelectors = r.DatasetSelectors
	}
	if show[authz.NamespaceSubject] {
		p.SubjectSelectors = r.SubjectSelectors
	}
	if !r.CreatedAt.IsZero() {
		p.CreatedAt = timestamppb.New(r.CreatedAt)
	}
	if !r.UpdatedAt.IsZero() {
		p.UpdatedAt = timestamppb.New(r.UpdatedAt)
	}
	return p
}

// roleErr maps a role-store error to a gRPC status.
func roleErr(op, enterpriseID string, err error) error {
	switch {
	case errors.Is(err, authstore.ErrRoleNotFound):
		return status.Error(codes.NotFound, "The role was not found.")
	case errors.Is(err, authstore.ErrRoleNameReserved):
		return status.Error(codes.InvalidArgument, "That name is reserved for a built-in role.")
	case errors.Is(err, authstore.ErrRoleNameBlank):
		return status.Error(codes.InvalidArgument, "A role needs a name: it is how anyone assigning it will recognize it.")
	case errors.Is(err, authstore.ErrRoleNameTaken):
		return status.Error(codes.AlreadyExists, "A role with that name already exists.")
	case errors.Is(err, authstore.ErrRoleInUse):
		return status.Error(codes.FailedPrecondition, "The role is assigned to one or more members; reassign them before deleting it.")
	case errors.Is(err, authstore.ErrInvalidPermission):
		return status.Error(codes.InvalidArgument, "A requested permission is not in the catalog.")
	default:
		glog.Errorf("%s: enterprise=%s: %v", op, enterpriseID, err)
		return status.Error(codes.Internal, "The role operation failed.")
	}
}
