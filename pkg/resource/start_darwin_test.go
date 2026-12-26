package resource

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestStartAsAnotherUser: a command has the groups of its user and none of tend's,
// and tend has its own again after it. As root only.
func TestStartAsAnotherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("switching to another user needs root")
	}
	before, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wheels := filepath.Join(dir, "wheels")
	if err := os.WriteFile(wheels, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(wheels, 0, 0); err != nil {
		t.Fatal(err)
	}
	c := &Ctx{Context: context.Background()}
	// It fails to start, or starts: tend has its own groups again either way.
	for name, want := range map[string]string{"sh": "no\n", "/no/such/program": ""} {
		out, err := c.Output(Command{Name: name, Args: []string{"-c", "cat " + wheels + " 2>/dev/null || echo no"}, User: "nobody"})
		if out != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q, %v", name, out, err)
		}
		if after, err := os.Getgroups(); err != nil || !slices.Equal(after, before) {
			t.Errorf("tend's groups: %v, %v; want %v", after, err, before)
		}
	}
}
