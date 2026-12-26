package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// asWalkUID runs the command after it as walkUID, in a shell.
const asWalkUID = "chroot --userspec=12345:12345 /"

// hostLinks are links of the host's own, by where they lead.
var hostLinks = map[string]string{"/bin/sh": "/usr/bin/sh", "/var/run/tend-x": "/run/tend-x", "/var/../etc": "/etc"}

// rootsDir is a directory that only root can change, as is all above it.
func rootsDir(t *testing.T) string { return "/var/lib" }

// exchange swaps what is at two paths.
func exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// letUserWrite gives walkUID the directory at path to write, by an ACL, and
// returns what tend says of it, or "" where there are no ACLs.
func letUserWrite(t *testing.T, path string) string {
	if setXattrAt(path, "system.posix_acl_access", acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, 7, walkUID}, [3]int{aclGroupObj, 5, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 5, -1})) != nil {
		return ""
	}
	return "group root, or an ACL's users, can write"
}

// userACL is an ACL that gives walkUID perm, whatever the group's bits: the
// mask lets it.
func userACL(perm int) string {
	return acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, perm, walkUID}, [3]int{aclGroupObj, 0, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 0, -1})
}

// hasACL reports whether what is at path has an ACL.
func hasACL(t *testing.T, path string) bool {
	t.Helper()
	got, err := getXattrAt(path, "system.posix_acl_access")
	must(t, err)
	return got != ""
}

// setACLAgain is perl that gives the directory $d an ACL that lets walkUID do
// everything with it: setxattr.
func setACLAgain(t *testing.T, scratch string) string {
	t.Helper()
	if err := setXattrAt(scratch, "system.posix_acl_access", userACL(7)); err != nil {
		t.Skip(err)
	}
	must(t, os.Chmod(scratch, 0o755))
	return fmt.Sprintf(`my ($n, $a) = ("system.posix_acl_access", pack("H*", "%[2]x")); syscall(%[1]d, $d, $n, $a, length $a, 0)`, unix.SYS_SETXATTR, userACL(7))
}

// An ACL that a user set on what tend then replaces, takes over or makes in
// their directory grants them nothing, neither afterwards nor while validate
// runs; root's, and a file's own user's, stay.
func TestPlantedACLs(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	const access, dflt = "system.posix_acl_access", "system.posix_acl_default"
	if err := setXattrAt(home, dflt, userACL(7)); err != nil {
		t.Skip(err)
	}
	mkTree(t, dir, "home/theirs", "home/taken/", "roots/theirs", "roots/roots")
	for _, p := range []string{"home/theirs", "home/taken", "roots/theirs"} {
		must(t, os.Chown(filepath.Join(dir, p), walkUID, walkUID))
		must(t, setXattrAt(filepath.Join(dir, p), access, userACL(7)))
	}
	must(t, setXattrAt(filepath.Join(home, "taken"), dflt, userACL(7)))
	must(t, setXattrAt(filepath.Join(dir, "roots/roots"), access, userACL(4)))
	must(t, os.Chmod(home, 0o755)) // the mask too: they own it
	c := &resource.Ctx{Log: func(string) {}}
	root := meta{Mode: "0640", Owner: "root", Group: "root"}
	for _, p := range []string{"home/theirs", "home/new", "roots/theirs"} {
		full := filepath.Join(dir, p)
		seen := filepath.Join(dir, "seen")
		must(t, os.WriteFile(seen, nil, 0o666))
		must(t, os.Chmod(seen, 0o666))
		// What the user reads of any new file beside it while validate runs.
		spy := fmt.Sprintf("%[1]s sh -c 'ls -A %[2]s > %[3]s; cat %[2]s/.*tend-* >> %[3]s 2>/dev/null; true'", asWalkUID, filepath.Dir(full), seen)
		must(t, writeFile(full, []byte("secret"), root, nil, spy))
		if got := read(t, seen); !strings.Contains(got, ".tend-") || strings.Contains(got, "secret") {
			t.Errorf("%s: read %q while validate ran", p, got)
		}
		if got := asUser(t, "cat "+full); strings.Contains(got, "secret") {
			t.Errorf("%s: read %q", p, got)
		}
	}
	for _, name := range []string{"taken", "made", "deep/er"} {
		s := &DirectorySpec{Path: filepath.Join(home, name), Mode: "0750", Owner: "root", Group: "root"}
		must(t, mkdirParents(s.Path, s.meta()))
		_, err := convergeDir(c, s)
		must(t, err)
		in := filepath.Join(s.Path, "key")
		must(t, writeFile(in, []byte("secret"), root, nil, ""))
		if got := asUser(t, "ls "+s.Path+"; cat "+in); strings.Contains(got, "secret") || strings.Contains(got, "key\n") {
			t.Errorf("%s: read %q", name, got)
		}
	}
	// Root's own ACL, in root's directory, and the user's on their own file.
	must(t, writeFile(filepath.Join(dir, "roots/roots"), []byte("shared"), root, nil, ""))
	if got := asUser(t, "cat "+filepath.Join(dir, "roots/roots")); got != "shared" {
		t.Errorf("root's ACL is gone: %q", got)
	}
	own := meta{Mode: "0640", Owner: userName(walkUID), Group: userName(walkUID)}
	must(t, writeFile(filepath.Join(home, "own"), []byte("theirs"), own, nil, ""))
	if got, err := getXattrAt(filepath.Join(home, "own"), access); err != nil || got == "" {
		t.Errorf("the user's default ACL is gone: %v", err)
	}
}

// needMount skips a test that cannot mount, as in a container.
func needMount(t *testing.T, source, target, fstype string, flags uintptr, data string) {
	t.Helper()
	must(t, os.MkdirAll(target, 0o755))
	if err := unix.Mount(source, target, fstype, flags, data); err != nil {
		t.Skipf("mount: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(target, unix.MNT_DETACH) })
}

// What is mounted in a tree stays, also when the directory above it is renamed
// once tend looked for mounts.
func TestRemovalStaysOffMounts(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "data/keep", "home/x/app/a", "home/x/app/z")
	app := filepath.Join(dir, "home/x/app")
	needMount(t, filepath.Join(dir, "data"), filepath.Join(app, "data"), "", unix.MS_BIND, "")
	if err := removeTree(app); err == nil || !strings.Contains(err.Error(), "is mounted at "+app+"/data") {
		t.Errorf("at rest: %v", err)
	}
	e := entryAt(t, app)
	must(t, os.Rename(filepath.Join(dir, "home/x"), filepath.Join(dir, "home/y")))
	t.Cleanup(func() { unix.Unmount(filepath.Join(dir, "home/y/app/data"), unix.MNT_DETACH) })
	if err := e.removeAll(); err == nil || !strings.Contains(err.Error(), "a file system is mounted there") {
		t.Errorf("renamed: %v", err)
	}
	if got := listTree(t, filepath.Join(dir, "data")); got != "keep" {
		t.Errorf("data holds %q", got)
	}
}

// A full disk is an error about the file, not about a descriptor.
func TestFullDiskError(t *testing.T) {
	dir := strict(t)
	small := filepath.Join(dir, "small")
	needMount(t, "tmpfs", small, "tmpfs", 0, "size=64k")
	f := filepath.Join(small, "f")
	must(t, os.WriteFile(f, []byte("a"), 0o644))
	big := []byte(strings.Repeat("x", 200000))
	_, err := editFile(f, nil, "", func([]byte) ([]byte, error) { return big, nil })
	for _, err := range []error{err, writeFile(f, big, meta{Mode: "0644", Owner: "root", Group: "root"}, nil, "")} {
		if !errors.Is(err, syscall.ENOSPC) || err.Error() != "write "+f+": no space left on device" {
			t.Errorf("err = %v", err)
		}
	}
}
