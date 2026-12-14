package subcmds

import (
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// An uncounted scope must never render as 0: its volume is unknown, and a zero
// would read as empty. Nor must a server that sent no volume.
func TestVolumeLabel(t *testing.T) {
	cases := []struct {
		in   *agentpb.ScopeVolume
		want string
	}{
		{nil, "-"},
		{&agentpb.ScopeVolume{Counted: false}, "uncounted"},
		{&agentpb.ScopeVolume{Counted: true, ChunkCount: 0}, "0"},
		{&agentpb.ScopeVolume{Counted: true, ChunkCount: 42}, "42"},
	}
	for _, c := range cases {
		if got := volumeLabel(c.in); got != c.want {
			t.Errorf("volumeLabel(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}
