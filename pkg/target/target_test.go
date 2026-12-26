package target

import (
	"os"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// TestLocalEnvironment: a run on this machine has the environment that one over
// SSH has. The facts come before it: the config, read after them, sees what the
// person who runs tend has set.
func TestLocalEnvironment(t *testing.T) {
	t.Setenv("HOME", "/x")
	t.Setenv("PATH", "/x")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	old := syscall.Umask(0o027)
	t.Cleanup(func() { syscall.Umask(old) })
	l := &Local{StateDir: t.TempDir()}
	if _, err := l.Facts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if home, path := os.Getenv("HOME"), os.Getenv("PATH"); home != "/x" || path != "/x" {
		t.Errorf("after Facts: HOME %q, PATH %q", home, path)
	}
	if _, err := l.Plan(t.Context(), &graph.Graph{}); err != nil {
		t.Fatal(err)
	}
	if home, path, lang := os.Getenv("HOME"), os.Getenv("PATH"), os.Getenv("LC_ALL"); home == "/x" || path == "/x" || lang != "C" {
		t.Errorf("after Plan: HOME %q, PATH %q, LC_ALL %q", home, path, lang)
	}
}
