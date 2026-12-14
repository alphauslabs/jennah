package authstore

import (
	"context"
	"errors"
	"testing"

	"github.com/alphauslabs/jennah/pkg/authz"
)

// TestValidateRoleNameRejectsBlank covers the rule directly.
//
// Spanner's NOT NULL on Roles.Name does not exclude "", and nothing above the
// store checked it, so a blank name was storable from both write paths. The
// second one then failed as a duplicate of a name nobody typed, because names
// are unique within an enterprise.
func TestValidateRoleNameRejectsBlank(t *testing.T) {
	for _, blank := range []string{"", " ", "\t", "\n", "   \t\n "} {
		if _, err := validateRoleName(blank); !errors.Is(err, ErrRoleNameBlank) {
			t.Errorf("validateRoleName(%q) = %v, want ErrRoleNameBlank", blank, err)
		}
	}
}

// TestValidateRoleNameTrims verifies the name is normalized rather than merely
// checked. Two roles differing only in surrounding whitespace would render
// identically in every listing, and the uniqueness index is the right place to
// stop that, which it can only do if the stored form is trimmed.
func TestValidateRoleNameTrims(t *testing.T) {
	got, err := validateRoleName("  Support  ")
	if err != nil {
		t.Fatalf("validateRoleName: %v", err)
	}
	if got != "Support" {
		t.Errorf("stored name = %q, want it trimmed", got)
	}
}

// TestBlankNameIsRefusedBeforeAnyWrite verifies both write paths refuse a blank
// name before they reach Spanner at all.
//
// On the update path a blank name is only reachable when the caller SUPPLIES one:
// an unsupplied name means unchanged. Supplying whitespace is therefore a caller
// error rather than a silent no-op, which is the reading whoever typed it wants.
//
// The zero-value Store is the proof: it has no client, so any code path that got
// as far as opening a transaction would panic rather than return. A clean error
// means the request was rejected on its way in.
func TestBlankNameIsRefusedBeforeAnyWrite(t *testing.T) {
	var s Store // deliberately unusable
	ctx := context.Background()

	if _, err := s.CreateRole(ctx, "ent-1", "   ", []string{string(authz.AgentMemoryRead)}, nil); !errors.Is(err, ErrRoleNameBlank) {
		t.Errorf("CreateRole(blank) = %v, want ErrRoleNameBlank", err)
	}
	blank := " \t "
	if _, err := s.UpdateRole(ctx, "ent-1", "role-1", RoleUpdate{Name: &blank}); !errors.Is(err, ErrRoleNameBlank) {
		t.Errorf("UpdateRole(blank) = %v, want ErrRoleNameBlank", err)
	}
}
