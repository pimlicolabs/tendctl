package resources

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestMain gives the tests a temporary directory by the path that no link is on,
// as they compare the paths that resources record: a Mac's is reached through
// one. What a link on the way does has tests of its own.
func TestMain(m *testing.M) {
	dir, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		panic(err)
	}
	os.Setenv("TMPDIR", dir)
	os.Exit(m.Run())
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// converged checks that Read equals Desired, as the plan compares them.
func converged(t *testing.T, typ *resource.Type, c *resource.Ctx, spec any) {
	t.Helper()
	live, ok, err := typ.Read(c, spec)
	if err != nil || !ok {
		t.Fatalf("read: %v, %v", ok, err)
	}
	want, err := typ.Desired(c, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(live, want) {
		t.Fatalf("not converged: %v, want %v", live, want)
	}
}
