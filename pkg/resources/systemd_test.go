package resources

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// bootedAt makes systemdBooted look at path for one test.
func bootedAt(t *testing.T, path string) {
	old := systemdRunDir
	systemdRunDir = path
	t.Cleanup(func() { systemdRunDir = old })
}

func TestSystemdBooted(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"a directory", dir, true},
		{"a link to a directory", link, true},
		{"missing", filepath.Join(dir, "missing"), false},
		{"a file", file, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bootedAt(t, tc.path)
			if got := systemdBooted(); got != tc.want {
				t.Errorf("systemdBooted() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDaemonReload(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}

	t.Run("without systemd it runs nothing", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "systemctl", "exit 1\n")
		bootedAt(t, filepath.Join(dir, "missing"))
		if err := daemonReload(c); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(args); !os.IsNotExist(err) {
			t.Fatalf("systemctl ran: %v", err)
		}
	})

	t.Run("with systemd it reloads", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "systemctl", "")
		bootedAt(t, dir)
		if err := daemonReload(c); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{"daemon-reload"}) {
			t.Fatalf("systemctl ran with %q", got)
		}
	})

	t.Run("a failed reload is an error", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		fakeTool(t, dir, "systemctl", "echo 'Failed to reload daemon: Access denied' >&2; exit 1\n")
		bootedAt(t, dir)
		err := daemonReload(c)
		if err == nil || !strings.Contains(err.Error(), "Access denied") {
			t.Fatalf("err = %v", err)
		}
	})
}
