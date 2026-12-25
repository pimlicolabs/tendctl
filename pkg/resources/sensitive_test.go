package resources

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// The files that a resource writes or edits are hidden when a part of it is
// sensitive: each type names them.
func TestHiddenFiles(t *testing.T) {
	layout, err := supervisorPaths()
	if err != nil {
		t.Skip(err)
	}
	c := &resource.Ctx{Context: context.Background(), DataDir: t.TempDir()}
	for _, tc := range []struct {
		typ  *resource.Type
		spec map[string]any
		want string
	}{
		{File, map[string]any{"path": "/x/f", "content": "a"}, "/x/f"},
		{FileLine, map[string]any{"path": "/x/f", "line": "a"}, "/x/f"},
		{FileBlock, map[string]any{"path": "/x/f", "content": "a"}, "/x/f"},
		{FileReplace, map[string]any{"path": "/x/f", "regexp": "a", "replacement": "b"}, "/x/f"},
		{SupervisorProgram, map[string]any{"name": "p", "command": "/bin/x"}, layout.program("p")},
		{HostsEntry, map[string]any{"address": "10.0.0.1", "names": []string{"x"}}, hostsPath},
	} {
		raw, err := json.Marshal(tc.spec)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := tc.typ.Decode(raw)
		if err != nil {
			t.Errorf("%s: %v", tc.typ.Name, err)
			continue
		}
		if got := tc.typ.HiddenFiles(c, spec); !slices.Contains(got, tc.want) {
			t.Errorf("%s hides %q, want %s", tc.typ.Name, got, tc.want)
		}
	}
}
