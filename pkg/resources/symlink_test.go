package resources

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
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
