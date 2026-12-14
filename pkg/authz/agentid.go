package authz

// MaxAgentIDLen bounds a caller-chosen agent id, matching the
// AgentDirectory.AgentInstanceId / AgentInstances.AgentInstanceId column width.
const MaxAgentIDLen = 128

// IsValidAgentID reports whether id is an acceptable caller-chosen
// agent_instance_id: `^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`, at most MaxAgentIDLen
// characters.
//
// This validation is load-bearing for authorization, not cosmetic. '.' is the
// agent-selector hierarchy separator, so an id permitted to carry a selector
// metacharacter — an id literally named "support.*" — could be crafted to collide
// with a pattern and widen access. The charset also excludes '/' (which would
// make the id unreachable through the HTTP gateway, where agent_instance_id binds
// as a single path segment), uppercase (so matching needs no case folding), and
// whitespace.
//
// The set of interior characters is exactly the selector grammar's: [a-z0-9._-].
// The first and last characters exclude '.', '_' and '-' so an id can neither
// start nor end on a separator, which keeps every subtree prefix unambiguous.
// IsValidResourceID is IsValidAgentID under the name that reflects what it
// actually bounds: the shape shared by every selector-addressable resource id.
// A DatasetId (add-app-datastore) must satisfy it for the same three reasons an
// agent id must — '.' is the selector separator, '/' would break the single REST
// path segment the id binds as, and lowercase-only keeps matching case-exact.
// Dataset ids reuse this validator rather than declaring a second one, so the two
// selector namespaces can never drift on what an id may contain.
func IsValidResourceID(id string) bool { return IsValidAgentID(id) }

func IsValidAgentID(id string) bool {
	if id == "" || len(id) > MaxAgentIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		edge := i == 0 || i == len(id)-1
		switch {
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case !edge && (c == '.' || c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}
