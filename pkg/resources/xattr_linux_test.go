package resources

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// acl encodes a POSIX ACL as the kernel takes it in system.posix_acl_*:
// entries of tag, permissions and id (-1 for the owner, group and others).
func acl(entries ...[3]int) string {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(e[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(e[1]))
		b = binary.LittleEndian.AppendUint32(b, uint32(int32(e[2])))
	}
	return string(b)
}

const (
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclMask     = 0x10
	aclOther    = 0x20
)

// A file without an ACL, in a directory with a default ACL, keeps having
// none when it is edited: the temp file's inherited ACL is dropped. One with
// an ACL keeps its own.
func TestEditFileKeepsACLsUnderADefaultACL(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain")
	withACL := filepath.Join(dir, "acl")
	write(t, plain, "k=1\n", 0o640)
	write(t, withACL, "k=1\n", 0o640)
	own := acl([3]int{aclUserObj, 6, -1}, [3]int{aclUser, 4, 1}, [3]int{aclGroupObj, 4, -1}, [3]int{aclMask, 4, -1}, [3]int{aclOther, 0, -1})
	if err := setXattr(withACL, "system.posix_acl_access", own); err != nil {
		t.Skipf("no POSIX ACLs here: %v", err)
	}
	inherited := acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, 7, 1}, [3]int{aclGroupObj, 5, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 0, -1})
	if err := setXattr(dir, "system.posix_acl_default", inherited); err != nil {
		t.Skipf("no default ACLs here: %v", err)
	}

	for path, want := range map[string]string{plain: "", withACL: own} {
		if _, err := editFile(path, nil, "", func(old []byte) ([]byte, error) { return []byte("k=2\n"), nil }); err != nil {
			t.Fatal(err)
		}
		if got := read(t, path); got != "k=2\n" {
			t.Fatalf("%s: content %q", path, got)
		}
		if got, err := getXattr(path, "system.posix_acl_access"); err != nil || got != want {
			t.Fatalf("%s: ACL %q, want %q (%v)", path, got, want, err)
		}
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil || os.FileMode(st.Mode)&permBits != 0o640 {
			t.Fatalf("%s: mode %o, %v", path, st.Mode, err)
		}
	}

	// A directory copied into one with a default ACL ends with the ACLs
	// of the original: none.
	src := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(src, 0o750); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "f"), "x", 0o640)
	dst := filepath.Join(dir, "tree")
	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dst, filepath.Join(dst, "f")} {
		for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
			if got, err := getXattr(p, name); err != nil || got != "" {
				t.Fatalf("%s: %s %q, %v", p, name, got, err)
			}
		}
	}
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
