package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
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

// A user puts a hard link to a file of root's at a path of tend's, and drops it
// again, as fast as they can. tend opens it, and by the time it counts the links
// the file can have one again: it is still not theirs. On Linux the kernel keeps
// users from making such a link (fs.protected_hardlinks).
func TestDroppedHardLinkRace(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "etc/secret", "etc/readable")
	secret, readable, link := filepath.Join(dir, "etc/secret"), filepath.Join(dir, "etc/readable"), filepath.Join(dir, "etc/link")
	// Its text is a pyvenv.cfg too, of which tend shows home.
	must(t, os.WriteFile(secret, []byte("home = etc/secret\nversion = 3.12\n"), 0o600))
	must(t, os.Chmod(secret, 0o600))
	must(t, os.Symlink("readable", link))
	home := userDir(t, filepath.Join(dir, "home"))
	repo := userDir(t, filepath.Join(home, "repo"))
	f, l, beside := filepath.Join(home, "f"), filepath.Join(home, "l"), filepath.Join(home, "beside")
	// A file that ownTree may give, for which they swap the link.
	obj := filepath.Join(repo, "obj")
	must(t, os.WriteFile(obj, nil, 0o444))
	r, _, err := openHome(account{Home: home})
	must(t, err)
	defer r.Close()

	c := &resource.Ctx{Log: func(string) {}}
	hard := func(of, at string) { unix.Linkat(unix.AT_FDCWD, of, unix.AT_FDCWD, at, 0) }
	dropped := func(of, at string) func() { return func() { hard(of, at); os.Remove(at) } }
	leaked := func(b []byte) error {
		if strings.Contains(string(b), "etc/secret") {
			return errors.New("read root's file")
		}
		return nil
	}
	given := func(path string) error {
		fi, err := os.Lstat(path)
		if err == nil && statOf(fi).Uid != 0 {
			err = errors.Join(fmt.Errorf("gave %s to uid %d", path, statOf(fi).Uid), os.Lchown(path, 0, 0))
		}
		return err
	}
	for _, tc := range []struct {
		name string
		user func()
		do   func() (bad, err error)
	}{
		{"readText", dropped(secret, f), func() (error, error) { b, _, err := readText(f); return leaked(b), err }},
		{"readFileIn", dropped(secret, f), func() (error, error) { b, _, err := readFileIn(r, "f"); return leaked(b), err }},
		{"launchd", dropped(secret, f), func() (error, error) {
			j, err := (&launchdJob{LaunchdServiceSpec: &LaunchdServiceSpec{}, dir: r, file: "f"}).read()
			return leaked(j.content), err
		}},
		{"python_venv", dropped(secret, filepath.Join(home, "pyvenv.cfg")), func() (error, error) {
			cfg, _, err := readVenvCfg(r)
			return leaked([]byte(cfg.Home)), err
		}},
		{"chownLink", dropped(link, l), func() (error, error) {
			e, err := walkTo(l)
			must(t, err)
			defer e.Close()
			err = e.chownLink(walkUID, walkUID)
			return given(link), err
		}},
		{"ownTree", func() {
			hard(readable, beside)
			exchange(obj, beside)
			os.Remove(obj)
			os.Rename(beside, obj)
		}, func() (error, error) {
			err := ownTree(c, repo, walkUID, walkUID)
			bad := given(readable)
			os.Lchown(obj, 0, 0)
			return bad, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			racing(t, tc.user)
			calls, bad, refused := 0, 0, 0
			var why error
			for start := time.Now(); time.Since(start) < 3*time.Second; calls++ {
				b, err := tc.do()
				if b != nil {
					bad, why = bad+1, b
				}
				if err != nil && !isGone(err) {
					refused++
				}
			}
			t.Logf("%d calls, %d refused", calls, refused)
			if bad > 0 {
				t.Errorf("%d of %d times: %v", bad, calls, why)
			} else if refused == 0 {
				t.Error("the link was never seen: the race tests nothing")
			}
		})
	}
}
