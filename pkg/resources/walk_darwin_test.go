package resources

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// asWalkUID runs the command after it as walkUID, in a shell.
// macOS's chroot starts no program of the system's.
const asWalkUID = `/usr/bin/perl -e '$( = 12345; $) = "12345 12345"; $< = $> = 12345; exec @ARGV'`

// hostLinks are links of the host's own, by where they lead.
var hostLinks = map[string]string{"/etc/hosts": "/private/etc/hosts", "/var/db/tend-x": "/private/var/db/tend-x", "/ETC/../var/run": "/private/var/run"}

// rootsDir is a directory that only root can change, as is all above it.
func rootsDir(t *testing.T) string {
	t.Helper()
	const dir = "/opt/tend-e2e/unit"
	must(t, os.MkdirAll(dir, 0o755))
	return dir
}

// exchange swaps what is at two paths.
func exchange(a, b string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_SWAP)
}

// allow adds an entry to the ACL of what is at path, as chmod +a takes it.
func allow(t *testing.T, path, entry string) {
	t.Helper()
	if out, err := exec.Command("chmod", "+a", entry, path).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %s: %v: %s", entry, err, out)
	}
}

// letUserWrite gives a user the directory at path to write, by an ACL, and
// returns what tend says of it.
func letUserWrite(t *testing.T, path string) string {
	t.Helper()
	allow(t, path, "nobody allow add_file")
	return "an ACL lets others change"
}

// hasACL reports whether what is at path has an ACL.
func hasACL(t *testing.T, path string) bool {
	t.Helper()
	var a acl
	must(t, with(path, func(f *os.File) (err error) { a, err = aclOf(f); return err }))
	return a != nil
}

// setACLAgain is perl that gives the directory $d an ACL that lets everybody do
// everything with it: chmod_extended.
func setACLAgain(t *testing.T, scratch string) string {
	t.Helper()
	d := filepath.Join(scratch, "tend-model")
	must(t, os.Mkdir(d, 0o755))
	allow(t, d, "everyone allow list,search,add_file,delete_child,writesecurity,chown")
	a, err := aclOf(opened(t, d))
	must(t, err)
	return fmt.Sprintf(`my $a = pack("H*", "%[2]x"); syscall(%[1]d, $d, 0xffffff9b, 0xffffff9b, 0xffffffff, $a)`, unix.SYS_CHMOD_EXTENDED, []byte(a))
}

// smallDisk mounts an empty file system of its own at the directory at path: a
// disk image.
func smallDisk(t *testing.T, path string) {
	t.Helper()
	must(t, os.MkdirAll(path, 0o755))
	image := filepath.Join(t.TempDir(), "tend-unit.dmg")
	for _, args := range [][]string{
		{"create", "-size", "8m", "-fs", "APFS", "-volname", "tend-unit", image},
		{"attach", image, "-mountpoint", path, "-nobrowse", "-owners", "on"},
	} {
		if out, err := exec.Command("/usr/bin/hdiutil", args...).CombinedOutput(); err != nil {
			t.Fatalf("hdiutil %v: %v: %s", args, err, out)
		}
	}
	t.Cleanup(func() {
		if out, err := exec.Command("/usr/bin/hdiutil", "detach", "-force", path).CombinedOutput(); err != nil {
			t.Errorf("hdiutil detach: %v: %s", err, out)
		}
	})
}

// What is mounted in a tree stays, whether the list of mounts tells of it, by the
// path that the writable volume has in / or by its own, or only its device does.
func TestRemovalStaysOffDisks(t *testing.T) {
	dir := strict(t)
	app := filepath.Join(dir, "app")
	mkTree(t, app, "a", "z")
	disk := filepath.Join(app, "disk")
	smallDisk(t, disk)
	must(t, os.WriteFile(filepath.Join(disk, "keep"), nil, 0o644))
	if err := removeTree(app); err == nil || !strings.Contains(err.Error(), "is mounted at "+disk) {
		t.Errorf("listed: %v", err)
	}
	t.Cleanup(func() { listMounts = hostMounts })
	listMounts = func() ([]mounted, error) { return nil, nil }
	if err := entryAt(t, app).removeAll(); err == nil || !strings.Contains(err.Error(), "a file system is mounted there") {
		t.Errorf("not listed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(disk, "keep")); err != nil {
		t.Error(err)
	}
	// What the writable volume mounts is told by the path that it has in /.
	mounts, err := hostMounts()
	must(t, err)
	for _, m := range mounts {
		if strings.HasPrefix(m.point, "/System/Volumes/Data/") || !filepath.IsAbs(m.point) {
			t.Errorf("a mount at %q", m.point)
		}
	}
}
