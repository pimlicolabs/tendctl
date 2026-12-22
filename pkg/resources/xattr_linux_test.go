package resources

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
