package resources

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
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

// labelAs makes copyLinkLabel copy the attribute name for one test: unit
// tests cannot set security.selinux, and links take no user attributes,
// so the copy itself is checked between regular files.
func labelAs(t *testing.T, name string) {
	old := labelXattr
	labelXattr = name
	t.Cleanup(func() { labelXattr = old })
}

func TestCopyLinkLabel(t *testing.T) {
	const attr = "user.tend-test-label"
	labelAs(t, attr)
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(dst, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	label := func(path string) string {
		t.Helper()
		v, err := xattrBuf(func(b []byte) (int, error) { return unix.Lgetxattr(path, attr, b) })
		if errors.Is(err, unix.ENODATA) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(v)
	}

	t.Run("a missing source copies nothing", func(t *testing.T) {
		if err := copyLinkLabel(filepath.Join(dir, "missing"), dst); err != nil {
			t.Fatal(err)
		}
		if got := label(dst); got != "" {
			t.Fatalf("label %q", got)
		}
	})

	t.Run("a source without a label copies nothing", func(t *testing.T) {
		src := filepath.Join(dir, "plain")
		if err := os.WriteFile(src, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := copyLinkLabel(src, dst); err != nil {
			t.Fatal(err)
		}
		if got := label(dst); got != "" {
			t.Fatalf("label %q", got)
		}
	})

	t.Run("a link without a label copies nothing", func(t *testing.T) {
		src := filepath.Join(dir, "link")
		if err := os.Symlink("plain", src); err != nil {
			t.Fatal(err)
		}
		if err := copyLinkLabel(src, dst); err != nil {
			t.Fatal(err)
		}
		if got := label(dst); got != "" {
			t.Fatalf("label %q", got)
		}
	})

	// labelled makes a file labelled locale_t, or skips the test where the
	// filesystem takes no user attributes.
	labelled := func(t *testing.T) string {
		t.Helper()
		src := filepath.Join(dir, "labelled")
		if err := os.WriteFile(src, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := unix.Lsetxattr(src, attr, []byte("system_u:object_r:locale_t:s0"), 0); err != nil {
			if unsupported(err) {
				t.Skipf("no user attributes here: %v", err)
			}
			t.Fatal(err)
		}
		return src
	}

	t.Run("a label is copied", func(t *testing.T) {
		if err := copyLinkLabel(labelled(t), dst); err != nil {
			t.Fatal(err)
		}
		if got := label(dst); got != "system_u:object_r:locale_t:s0" {
			t.Fatalf("label %q", got)
		}
	})

	t.Run("a failed set is an error", func(t *testing.T) {
		err := copyLinkLabel(labelled(t), filepath.Join(dir, "missing"))
		if err == nil || err.Error() != "set the SELinux label of "+filepath.Join(dir, "missing")+": no such file or directory" {
			t.Fatalf("err = %v", err)
		}
	})
}
