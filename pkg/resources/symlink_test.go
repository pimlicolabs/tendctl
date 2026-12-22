package resources

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestLink(t *testing.T) {
	// check fails the test unless path is a link to want and link left
	// no temporary link beside it.
	check := func(t *testing.T, path, want string) {
		t.Helper()
		got, err := os.Readlink(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("link points to %q, want %q", got, want)
		}
		if _, err := os.Lstat(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tend-link")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary link left: %v", err)
		}
	}

	t.Run("a new link", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "l")
		if err := link(path, "/etc/hostname"); err != nil {
			t.Fatal(err)
		}
		check(t, path, "/etc/hostname")
	})

	t.Run("a link replaced", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "l")
		if err := os.Symlink("../usr/share/zoneinfo/UTC", path); err != nil {
			t.Fatal(err)
		}
		if err := link(path, "/usr/share/zoneinfo/Europe/Amsterdam"); err != nil {
			t.Fatal(err)
		}
		check(t, path, "/usr/share/zoneinfo/Europe/Amsterdam")
	})

	t.Run("a broken link replaced by itself", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "l")
		if err := os.Symlink("missing", path); err != nil {
			t.Fatal(err)
		}
		if err := link(path, "missing"); err != nil {
			t.Fatal(err)
		}
		check(t, path, "missing")
	})

	t.Run("a regular file replaced by a link", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "l")
		if err := os.WriteFile(path, []byte("TZif"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := link(path, "/usr/share/zoneinfo/Etc/UTC"); err != nil {
			t.Fatal(err)
		}
		check(t, path, "/usr/share/zoneinfo/Etc/UTC")
	})

	t.Run("a leftover temporary link replaced", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "l")
		if err := os.Symlink("stale", filepath.Join(dir, ".l.tend-link")); err != nil {
			t.Fatal(err)
		}
		if err := link(path, "fresh"); err != nil {
			t.Fatal(err)
		}
		check(t, path, "fresh")
	})

	t.Run("a missing directory fails", func(t *testing.T) {
		if err := link(filepath.Join(t.TempDir(), "missing", "l"), "x"); err == nil {
			t.Fatal("no error")
		}
	})
}

// TestSymlinkLifecycle takes over a link, and deletes it; anything else at
// the path is refused and stays.
func TestSymlinkLifecycle(t *testing.T) {
	c, impl := &resource.Ctx{}, linkImpl{}
	dir := t.TempDir()
	mkTree(t, dir, "l>old", "file", "dir/x")
	s := &SymlinkSpec{Path: filepath.Join(dir, "l"), Target: "file"}
	o, exists, err := impl.Read(c, s)
	if err != nil || !exists || o.Target != "old" {
		t.Fatalf("read %+v, %v, %v", o, exists, err)
	}
	d, err := impl.Create(c, s, &o)
	if err != nil {
		t.Fatal(err)
	}
	converged(t, Symlink, c, s)
	// Again: nothing there is no error. The target stays.
	for range 2 {
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		gone(t, s.Path)
	}
	for _, name := range []string{"file", "dir"} {
		s := &SymlinkSpec{Path: filepath.Join(dir, name), Target: "x"}
		if _, _, err := impl.Read(c, s); err == nil || !strings.HasSuffix(err.Error(), name+" exists but is not a symbolic link") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if got := listTree(t, dir); got != "dir/ dir/x file" {
		t.Fatalf("left %s", got)
	}
}
