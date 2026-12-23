package resources

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// walkUID is the user who owns directories in the tests of the rule: one
// that is not root, whether it has an account or not.
const walkUID = 12345

// strict gives a directory of root's, with nothing above it that another
// user can change, and the rule as it is. It needs root.
func strict(t *testing.T) string {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	relaxed := rootsAlone
	rootsAlone = strictRootsAlone
	t.Cleanup(func() { rootsAlone = relaxed })
	dir, err := os.MkdirTemp("/var/lib", "tend-walk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// userDir makes a directory of walkUID's.
func userDir(t *testing.T, path string) string {
	t.Helper()
	must(t, os.MkdirAll(path, 0o755))
	must(t, os.Chown(path, walkUID, walkUID))
	return path
}

// userLink makes a link of walkUID's.
func userLink(t *testing.T, target, path string) {
	t.Helper()
	must(t, os.Symlink(target, path))
	must(t, os.Lchown(path, walkUID, walkUID))
}

func TestWalkFollowsRootsLinks(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "real/sub/f", "real/up>..", "abs>"+dir+"/real", "rel>real/sub/../sub", "twice>rel", "file>real/sub/f", "dangling>real/none", "tofile>file")
	for path, want := range map[string]struct{ at, file string }{
		"abs/sub/f":        {"real/sub/f", "real/sub/f"},
		"abs/up/real/sub":  {"real/sub", "real/sub"},
		"rel/f":            {"real/sub/f", "real/sub/f"},
		"twice//./f/":      {"real/sub/f", "real/sub/f"},
		"twice/../sub/f":   {"real/sub/f", "real/sub/f"},
		"twice/../../real": {"real", "real"},
		"abs":              {"abs", "real"},
		"file":             {"file", "real/sub/f"},
		"tofile":           {"tofile", "real/sub/f"},
		"dangling":         {"dangling", "real/none"},
		"abs/up":           {"real/up", "."},
	} {
		for _, w := range []struct {
			walk func(string) (*entry, error)
			want string
		}{{walkTo, want.at}, {walkToFile, want.file}} {
			e, err := w.walk(dir + "/" + path)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			if e.path != filepath.Join(dir, w.want) || e.shared != "" || e.movable != "" {
				t.Errorf("%s: %s, shared %q, movable %q; want %s", path, e.path, e.shared, e.movable, w.want)
			}
			// What the entry reaches is what its path names.
			a, errA := os.Lstat(e.at())
			b, errB := os.Lstat(e.path)
			if (errA == nil) != (errB == nil) || errA == nil && !os.SameFile(a, b) {
				t.Errorf("%s: %s is not %s: %v, %v", path, e.at(), e.path, errA, errB)
			}
			e.Close()
		}
	}
	// The host's own links, and /.
	for path, want := range map[string]string{"/bin/sh": "/usr/bin/sh", "/var/run/tend-x": "/run/tend-x", "/..": "/", "/": "/", "/var/../etc": "/etc"} {
		e, err := walkTo(path)
		if err != nil || e.path != want || e.shared != "" {
			t.Errorf("%s: %+v, %v", path, e, err)
			continue
		}
		if fi, err := e.lstat(); err != nil || fi == nil && path != "/var/run/tend-x" {
			t.Errorf("%s: %v, %v", path, fi, err)
		}
		e.Close()
	}
	if _, err := walkTo("relative/path"); err == nil {
		t.Error("a relative path: no error")
	}
}

func TestWalkErrors(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "file", "loop>loop", "a>b", "b>a")
	for path, want := range map[string]error{
		"none/x":      fs.ErrNotExist,
		"none/deep/x": fs.ErrNotExist,
		"file/x":      syscall.ENOTDIR,
		"loop/x":      syscall.ELOOP,
		"a/x":         syscall.ELOOP,
	} {
		_, err := walkTo(filepath.Join(dir, path))
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", path, err, want)
		}
		if want != syscall.ELOOP && !isGone(err) {
			t.Errorf("%s: not gone: %v", path, err)
		}
	}
	if _, err := walkToFile(filepath.Join(dir, "loop")); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("loop: %v", err)
	}
	if fi, err := lstat(filepath.Join(dir, "file/x")); fi != nil || err != nil {
		t.Errorf("lstat under a file: %v, %v", fi, err)
	}
}

// Every link that someone besides root can change is refused, wherever it
// leads, and names itself, who can change it and its target.
func TestWalkRefusesOthersLinks(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "etc/shadow", "home/", "group/", "world/", "sticky/", "trusted/", "in/deep/", "acl/")
	home := userDir(t, filepath.Join(dir, "home"))
	owner := userName(walkUID)
	mode := func(path string, m os.FileMode) {
		t.Helper()
		must(t, os.Chmod(filepath.Join(dir, path), m))
	}
	root := func(target, path string) {
		t.Helper()
		must(t, os.Symlink(target, filepath.Join(dir, path)))
	}
	etc := filepath.Join(dir, "etc")
	// Root's link in a directory that is not only root's, too: whoever can
	// write there can put it anywhere, or another in its place.
	root(etc, "home/link")
	userLink(t, "own", filepath.Join(home, "own-link"))
	userDir(t, filepath.Join(home, "own"))
	root(etc, "group/link")
	mode("group", 0o775)
	root(etc, "world/link")
	mode("world", 0o777)
	root(etc, "sticky/link")
	mode("sticky", 0o777|os.ModeSticky)
	// A user's link that root's directory holds, by whatever way it came.
	userLink(t, etc, filepath.Join(dir, "trusted/link"))
	// A root's directory in a user's one: they can rename it.
	must(t, os.Mkdir(filepath.Join(home, "roots"), 0o755))
	root(etc, "home/roots/link")
	// Root's link into a user's directory leads there, and no further.
	root(home, "tohome")
	cases := map[string]string{
		"home/link":       owner + " owns " + home,
		"home/own-link":   owner + " owns " + home,
		"group/link":      "group root, or an ACL's users, can write " + dir + "/group",
		"world/link":      "every user can write " + dir + "/world",
		"sticky/link":     "every user can write " + dir + "/sticky",
		"trusted/link":    owner + " owns it",
		"home/roots/link": owner + " owns " + home,
		"tohome/link":     owner + " owns " + home,
	}
	acl := acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, 7, walkUID}, [3]int{aclGroupObj, 5, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 5, -1})
	if err := setXattrAt(filepath.Join(dir, "acl"), "system.posix_acl_access", acl); err == nil {
		root(etc, "acl/link")
		cases["acl/link"] = "group root, or an ACL's users, can write " + dir + "/acl"
	}
	for path, who := range cases {
		link := filepath.Join(dir, path)
		if strings.HasPrefix(path, "tohome") {
			link = filepath.Join(home, "link")
		}
		target, err := os.Readlink(link)
		must(t, err)
		want := fmt.Sprintf("%s is a symbolic link that not only root can change (%s), so tend, which runs as root, does not follow it: if the link is meant to be there, manage its target, %q, by its own path; otherwise remove the link", link, who, target)
		check := func(what string, err error) {
			t.Helper()
			if err == nil || err.Error() != want {
				t.Errorf("%s: %s:\n%v, want\n%s", path, what, err, want)
			}
		}
		full := filepath.Join(dir, path)
		_, err = walkTo(full + "/shadow")
		check("on the way", err)
		_, err = walkToFile(full)
		check("at the path", err)
		// Everything that reads or writes through it.
		m := myMeta(t, "0644")
		c := &resource.Ctx{Log: func(string) {}}
		_, _, err = readText(full)
		check("readText", err)
		_, _, err = readText(full + "/shadow")
		check("readText under", err)
		_, err = sha256File(full + "/shadow")
		check("sha256File", err)
		_, err = lstat(full + "/shadow")
		check("lstat", err)
		_, _, err = openRegular(full + "/shadow")
		check("openRegular", err)
		check("checkParent", checkParent(full+"/new"))
		check("writeFile", writeFile(full+"/shadow", []byte("x"), m, nil, ""))
		_, err = editFile(full+"/shadow", nil, "", func([]byte) ([]byte, error) { return []byte("x"), nil })
		check("editFile under", err)
		_, err = editFile(full, &idMeta{Mode: 0o644}, "", func([]byte) ([]byte, error) { return []byte("x"), nil })
		check("editFile", err)
		_, err = setMeta(full+"/shadow", m, nil)
		check("setMeta", err)
		check("removeFile", removeFile(full+"/shadow"))
		check("removeTree", removeTree(full+"/shadow"))
		check("link", linkAt(full+"/shadow", "x"))
		check("mkdirParents", mkdirParents(full+"/a/b", m))
		_, err = openTree(full + "/shadow")
		check("openTree", err)
		_, err = openRoot(full)
		check("openRoot", err)
		_, _, err = openHome(account{Home: full})
		check("openHome", err)
		_, _, err = readFlags(full + "/shadow")
		check("readFlags", err)
		check("ownTree", ownTree(c, full+"/shadow", 0, 0))
		check("makeMountPoint", func() error { _, err := makeMountPoint(full + "/a"); return err }())
	}
	if got := listTree(t, etc); got != "shadow" {
		t.Errorf("etc holds %s", got)
	}
}

func linkAt(path, target string) error { return link(path, target) }

// What is at the path itself, a link included, can be looked at, replaced
// and removed: that touches nothing it leads to.
func TestWalkReplacesALinkAtThePath(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "etc/shadow")
	home := userDir(t, filepath.Join(dir, "home"))
	victim := filepath.Join(dir, "etc/shadow")
	for _, name := range []string{"written", "removed", "tree", "linked"} {
		userLink(t, victim, filepath.Join(home, name))
	}
	must(t, writeFile(filepath.Join(home, "written"), []byte("new"), meta{Mode: "0600", Owner: "root", Group: "root"}, nil, ""))
	must(t, removeFile(filepath.Join(home, "removed")))
	must(t, removeTree(filepath.Join(home, "tree")))
	must(t, link(filepath.Join(home, "linked"), "elsewhere"))
	if got, err := os.Readlink(filepath.Join(home, "linked")); err != nil || got != "elsewhere" {
		t.Errorf("linked: %q, %v", got, err)
	}
	if fi, err := os.Lstat(filepath.Join(home, "written")); err != nil || !fi.Mode().IsRegular() || read(t, filepath.Join(home, "written")) != "new" {
		t.Errorf("written: %v, %v", fi, err)
	}
	if got := read(t, victim); got != "etc/shadow" {
		t.Errorf("shadow: %q", got)
	}
	if got := listTree(t, home); got != "linked written" {
		t.Errorf("left %s", got)
	}
}

// A file with another hard link, where someone besides root could have made
// it, is neither read nor changed, but its name may go.
func TestWalkRefusesHardLinks(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "etc/shadow", "roots/")
	home := userDir(t, filepath.Join(dir, "home"))
	victim := filepath.Join(dir, "etc/shadow")
	must(t, os.Chmod(victim, 0o600))
	f, roots := filepath.Join(home, "f"), filepath.Join(dir, "roots/f")
	must(t, os.Link(victim, f))
	must(t, os.Link(victim, roots))
	m := meta{Mode: "0644", Owner: "root", Group: "root"}
	c := &resource.Ctx{Log: func(string) {}}
	edit := func(path string) error {
		_, err := editFile(path, nil, "", func([]byte) ([]byte, error) { return []byte("edited"), nil })
		return err
	}
	all := map[string]func(path string) error{
		"readText":    func(p string) error { _, _, err := readText(p); return err },
		"sha256File":  func(p string) error { _, err := sha256File(p); return err },
		"openRegular": func(p string) error { _, _, err := openRegular(p); return err },
		"setMeta":     func(p string) error { _, err := setMeta(p, m, nil); return err },
		"attributes":  func(p string) error { _, err := setMeta(p, m, []string{"nodump"}); return err },
		"file":        func(p string) error { _, _, err := fileImpl{}.Read(c, &FileSpec{Path: p}); return err },
		"download":    func(p string) error { _, _, err := downloadImpl{}.Read(c, &DownloadSpec{Path: p}); return err },
		"editFile":    edit,
		"writeFile":   func(p string) error { return writeFile(p, []byte("new"), m, nil, "") },
	}
	for name, do := range all {
		err := do(f)
		if err == nil || !strings.HasPrefix(err.Error(), f+" has 3 hard links, and not only root could have made them ("+userName(walkUID)+" owns "+home+")") {
			t.Errorf("%s: %v", name, err)
		}
	}
	r, _, err := openHome(account{Home: home})
	must(t, err)
	defer r.Close()
	if _, _, err := readFileIn(r, "f"); err == nil || !strings.Contains(err.Error(), "has 3 hard links") {
		t.Errorf("readFileIn: %v", err)
	}
	if _, err := editFileIn(r, "f", nil, func([]byte) ([]byte, error) { return []byte("edited"), nil }); err == nil || !strings.Contains(err.Error(), "has 3 hard links") {
		t.Errorf("editFileIn: %v", err)
	}
	if fi, err := os.Lstat(victim); err != nil || fi.Mode() != 0o600 || read(t, victim) != "etc/shadow" {
		t.Errorf("shadow: %v, %v", fi, err)
	}
	must(t, removeFile(f))
	// Where only root makes links, they are root's to make.
	_, err = setMeta(roots, m, nil)
	must(t, err)
	must(t, edit(roots))
	if read(t, roots) != "edited" || read(t, victim) != "etc/shadow" {
		t.Errorf("roots %q, shadow %q", read(t, roots), read(t, victim))
	}
}

// Who can put something else at a path of root's: whoever can write a
// directory above it, but in a sticky one only what is not there yet or not
// root's.
func TestWalkSwappable(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "roots/x", "sticky/roots/", "sticky/f", "sticky/theirs/", "group/roots/")
	home := userDir(t, filepath.Join(dir, "home"))
	mkTree(t, home, "roots/")
	userDir(t, filepath.Join(dir, "sticky/theirs"))
	must(t, os.Chmod(filepath.Join(dir, "sticky"), 0o777|os.ModeSticky))
	must(t, os.Chmod(filepath.Join(dir, "group"), 0o775))
	usersSticky := userDir(t, filepath.Join(dir, "users-sticky"))
	must(t, os.Chmod(usersSticky, 0o777|os.ModeSticky))
	for path, want := range map[string]bool{
		"roots/x": false, "none": false, "none/x": false, "sticky/f": false, "sticky/roots": false, "sticky/roots/x": false,
		"sticky/x": true, "sticky/none/x": true, "sticky/theirs": true, "sticky/theirs/x": true,
		"home": false, "home/x": true, "home/none/x": true, "home/roots/x": true, "group/x": true, "group/roots/x": true, "users-sticky/x": true,
	} {
		p := filepath.Join(dir, path)
		if who, err := swappable(p); err != nil || (who != "") != want {
			t.Errorf("%s: swappable %q, %v", path, who, err)
		}
		if err := refuseRootBuild(p, 0); (err != nil) != want {
			t.Errorf("%s: refuseRootBuild: %v", path, err)
		}
		if err := refuseRootBuild(p, walkUID); err != nil {
			t.Errorf("%s: refuseRootBuild of the user: %v", path, err)
		}
		if strings.Contains(path, "none/") {
			continue
		}
		if err := refuseMovableSwap(p); (err != nil) != want {
			t.Errorf("%s: refuseMovableSwap: %v", path, err)
		}
	}
	// In a directory that others write, root's work could be swapped too.
	for path, want := range map[string]string{
		"roots": "", "none": "", "sticky/roots": "",
		"group":  "root does not work in " + dir + "/group, as not only root decides what it would run there (group root, or an ACL's users, can write " + dir + "/group)",
		"home":   userName(walkUID) + " owns " + home,
		"sticky": "every user can write " + dir + "/sticky",
	} {
		err := refuseRootWork(filepath.Join(dir, path), 0)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: refuseRootWork: %v", path, err)
		}
		if err := refuseRootWork(filepath.Join(dir, path), walkUID); err != nil {
			t.Errorf("%s: refuseRootWork of the user: %v", path, err)
		}
	}
}

// userACL is an ACL that gives walkUID perm, whatever the group's bits: the
// mask lets it.
func userACL(perm int) string {
	return acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, perm, walkUID}, [3]int{aclGroupObj, 0, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 0, -1})
}

// asUser runs a shell command as walkUID and returns what it printed.
func asUser(t *testing.T, command string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: walkUID, Gid: walkUID}}
	out, _ := cmd.CombinedOutput()
	return string(out)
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
		spy := fmt.Sprintf("chroot --userspec=%[1]d:%[1]d / sh -c 'ls -A %[2]s > %[3]s; cat %[2]s/.*tend-* >> %[3]s 2>/dev/null; true'", walkUID, filepath.Dir(full), seen)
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

// In a directory a user can write, validate reads the new content where they
// cannot swap it, also as that user, and an error says what %s was.
func TestValidateInAUsersDirectory(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	must(t, os.WriteFile(filepath.Join(home, "beside"), nil, 0o644))
	m := meta{Mode: "0600", Owner: userName(walkUID), Group: userName(walkUID)}
	f := filepath.Join(home, "f")
	as := fmt.Sprintf("chroot --userspec=%[1]d:%[1]d / ", walkUID)
	swap := "for f in " + home + "/.f.tend-*; do rm $f; echo bad > $f; done; "
	for _, validate := range []string{swap + "grep -qx ok %s && grep -qx ok %s", "grep -qx ok %s", as + "grep -qx ok %s"} {
		must(t, writeFile(f, []byte("ok"), m, nil, validate))
		_, err := editFile(f, nil, validate, func([]byte) ([]byte, error) { return []byte("ok\n"), nil })
		must(t, err)
	}
	err := writeFile(f, []byte("no"), m, nil, `test -e "$(dirname %s)/beside"`)
	if want := "%s was a copy of the new content outside " + home + ", as not only root can change that (" + userName(walkUID) + " owns " + home + "): name other files by their full path"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %s", err, want)
	}
	if got := read(t, f); got != "ok\n" {
		t.Errorf("f holds %q", got)
	}
	if got := listTree(t, home); got != "beside f" {
		t.Errorf("left %s", got)
	}
	// Where only root writes, it is beside the file.
	mkTree(t, dir, "roots/beside")
	must(t, writeFile(filepath.Join(dir, "roots/f"), []byte("ok"), m, nil, `test -e "$(dirname %s)/beside"`))
}

// A user who held their file open, or mapped, has nothing left of it once it
// is root's.
func TestTakingAFileOver(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	for name, take := range map[string]func(path string) error{
		"file": func(p string) error {
			s := &FileSpec{Path: p, Content: "good", Mode: "4755", Owner: "root", Group: "root"}
			o, _, err := fileImpl{}.Read(nil, s)
			if err != nil {
				return err
			}
			return fileImpl{}.Update(&resource.Ctx{}, s, o, placed{})
		},
		"download": func(p string) error {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("good")) }))
			defer srv.Close()
			s := &DownloadSpec{Path: p, URL: srv.URL, SHA256: sha256Hex([]byte("good")), Mode: "4755", Owner: "root", Group: "root"}
			c := &resource.Ctx{Context: context.Background(), Log: func(string) {}}
			o, _, err := downloadImpl{}.Read(c, s)
			if err != nil {
				return err
			}
			_, err = downloadImpl{}.Create(c, s, &o)
			return err
		},
	} {
		p := filepath.Join(home, name)
		must(t, os.WriteFile(p, []byte("good"), 0o755))
		must(t, os.Chown(p, walkUID, walkUID))
		held, err := os.OpenFile(p, os.O_RDWR, 0)
		must(t, err)
		defer held.Close()
		m, err := unix.Mmap(int(held.Fd()), 0, 4, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		must(t, err)
		defer unix.Munmap(m)
		must(t, take(p))
		copy(m, "EVIL")
		fi, err := os.Lstat(p)
		must(t, err)
		if got := read(t, p); got != "good" || statOf(fi).Uid != 0 || fi.Mode() != 0o755|os.ModeSetuid {
			t.Errorf("%s: %q, uid %d, %v", name, got, statOf(fi).Uid, fi.Mode())
		}
	}
}

// A directory that a user moved to the path to get it is not given to them,
// nor, by python_venv, one that is not empty.
func TestMovedDirectoryIsNotGiven(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	mkTree(t, home, "kept/secret", "open/f", "empty/")
	must(t, os.Chmod(filepath.Join(home, "kept"), 0o700))
	must(t, os.Chmod(filepath.Join(home, "empty"), 0o700))
	c := &resource.Ctx{Log: func(string) {}}
	owner := func(name string) uint32 {
		fi, err := os.Lstat(filepath.Join(home, name))
		must(t, err)
		return statOf(fi).Uid
	}
	give := func(name string) error {
		_, err := convergeDir(c, &DirectorySpec{Path: filepath.Join(home, name), Mode: "0755", Owner: userName(walkUID), Group: userName(walkUID)})
		return err
	}
	if err := give("kept"); err == nil || !strings.Contains(err.Error(), "tend does not give it to them, since someone could have moved it there") || owner("kept") != 0 {
		t.Errorf("kept: %v, uid %d", err, owner("kept"))
	}
	for _, name := range []string{"open", "empty"} {
		if err := give(name); err != nil || owner(name) != walkUID {
			t.Errorf("%s: %v, uid %d", name, err, owner(name))
		}
	}
	r := openTestVenv(t, filepath.Join(home, "kept"))
	if err := handOver(r, account{UID: walkUID, GID: walkUID}); err == nil || !strings.Contains(err.Error(), "is not empty any more") || owner("kept") != 0 {
		t.Errorf("handOver: %v, uid %d", err, owner("kept"))
	}
}

// While an archive goes into a user's directory, what is still to be placed is
// root's alone.
func TestArchiveScratchIsRoots(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	app := userDir(t, filepath.Join(home, "app"))
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "a", body: "a"}, {name: "b", body: "b"}}), 0)
	s.Path, s.Owner, s.Group = app, userName(walkUID), userName(walkUID)
	placeHook = func(rel string) error {
		fi, err := os.Lstat(filepath.Join(app, scratchName))
		if err != nil {
			return err
		}
		if statOf(fi).Uid != 0 || fi.Mode().Perm() != 0o700 {
			return fmt.Errorf("uid %d, %v", statOf(fi).Uid, fi.Mode())
		}
		return nil
	}
	defer func() { placeHook = nil }()
	c := archiveCtx(t)
	for _, path := range []string{app, filepath.Join(home, "new")} {
		s.Path = path
		_, exists, err := archiveImpl{}.Read(c, s)
		must(t, err)
		var o *archiveObserved
		if exists {
			o = &archiveObserved{}
		}
		_, err = archiveImpl{}.Create(c, s, o)
		must(t, err)
		if fi, err := os.Lstat(path); err != nil || statOf(fi).Uid != walkUID || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %+v, %v", path, fi, err)
		}
		if got := listTree(t, path); got != "a b" {
			t.Errorf("%s holds %s", path, got)
		}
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

// Once reached, an entry stays in its directory: what is swapped on the way
// afterwards leads nothing elsewhere.
func TestEntryStaysWhereItWasReached(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "etc/f", "etc/t/x")
	home := userDir(t, filepath.Join(dir, "home"))
	sub := filepath.Join(home, "sub")
	m := meta{Mode: "0600", Owner: "root", Group: "root"}
	for name, do := range map[string]func(e *entry) error{
		"remove": func(e *entry) error { return e.remove() },
		"removeAll": func(e *entry) error {
			return e.beside("t").removeAll()
		},
		"rename": func(e *entry) error {
			tmp, err := e.temp()
			if err != nil {
				return err
			}
			defer tmp.Close()
			if _, err := tmp.WriteString("written"); err != nil {
				return err
			}
			if err := applyMeta(tmp, m); err != nil {
				return err
			}
			return e.rename(tmp.Name())
		},
		"mkdir": func(e *entry) error {
			d, err := e.beside("made").mkdir(0o700)
			if err == nil {
				d.Close()
			}
			return err
		},
		"open": func(e *entry) error {
			f, err := e.open()
			if err != nil {
				return err
			}
			defer f.Close()
			return applyMeta(f, m)
		},
	} {
		os.RemoveAll(sub)
		os.RemoveAll(sub + ".moved")
		mkTree(t, sub, "f", "t/x")
		e := entryAt(t, filepath.Join(sub, "f"))
		must(t, os.Rename(sub, sub+".moved"))
		userLink(t, filepath.Join(dir, "etc"), sub)
		if err := do(e); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := listTree(t, filepath.Join(dir, "etc")); got != "f t/ t/x" || read(t, filepath.Join(dir, "etc/f")) != "etc/f" {
			t.Fatalf("%s: etc holds %s", name, got)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "etc/f")); err != nil || fi.Mode() != 0o644 {
			t.Fatalf("%s: etc/f: %v, %v", name, fi, err)
		}
	}
}

// Something else put where tend just made a directory is not given away.
func TestJustMade(t *testing.T) {
	dir := strict(t)
	mkTree(t, dir, "full/x", "empty/", "f")
	userDir(t, filepath.Join(dir, "theirs"))
	for name, ok := range map[string]bool{"empty": true, "full": false, "theirs": false, "f": false} {
		f, err := os.Open(filepath.Join(dir, name))
		must(t, err)
		if err := justMade(f, name, 0); (err == nil) != ok {
			t.Errorf("%s: %v", name, err)
		}
		f.Close()
	}
	must(t, os.Symlink("empty", filepath.Join(dir, "link")))
	must(t, os.Link(filepath.Join(dir, "f"), filepath.Join(dir, "hard")))
	for _, name := range []string{"f", "hard", "empty"} {
		if err := chownLink(filepath.Join(dir, name), walkUID, walkUID); err == nil {
			t.Errorf("chownLink(%s): no error", name)
		}
	}
	must(t, chownLink(filepath.Join(dir, "link"), walkUID, walkUID))
	for name, uid := range map[string]int{"link": walkUID, "empty": 0, "f": 0} {
		if fi, err := os.Lstat(filepath.Join(dir, name)); err != nil || int(statOf(fi).Uid) != uid {
			t.Errorf("%s: %+v, %v", name, fi.Sys(), err)
		}
	}
}

// TestSwapsRace has a user swap a directory of theirs, and a file in it, for
// links to root's, as fast as they can, while tend works at the path. Each
// call may succeed or be refused; root's files never change, nor does what
// tend reads ever hold them.
func TestSwapsRace(t *testing.T) {
	dir := strict(t)
	const secret = "secret"
	etc := filepath.Join(dir, "etc")
	mkTree(t, dir, "etc/f", "etc/d/keep", "etc/d/deep/keep")
	must(t, os.WriteFile(filepath.Join(etc, "f"), []byte(secret), 0o600))
	must(t, os.Chmod(filepath.Join(etc, "f"), 0o600))
	want := listTree(t, etc)
	home := userDir(t, filepath.Join(dir, "home"))
	sub := userDir(t, filepath.Join(home, "sub"))
	userLink(t, etc, filepath.Join(home, "swap"))

	var stop atomic.Bool
	done := make(chan struct{})
	exchange := func(a, b string) {
		unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	}
	go func() {
		defer close(done)
		for !stop.Load() {
			exchange(sub, filepath.Join(home, "swap"))
			exchange(filepath.Join(home, "f"), filepath.Join(home, "f-link"))
			exchange(filepath.Join(home, "f"), filepath.Join(home, "f-hard"))
		}
	}()
	defer func() { stop.Store(true); <-done }()

	c := &resource.Ctx{Log: func(string) {}}
	m := meta{Mode: "0666", Owner: "root", Group: "root"}
	in, f := filepath.Join(sub, "f"), filepath.Join(home, "f")
	d := filepath.Join(sub, "d")
	reads := func(b []byte, _ bool, _ error) {
		if strings.Contains(string(b), secret) {
			t.Error("read the secret")
		}
	}
	edit := func(old []byte) ([]byte, error) {
		reads(old, true, nil)
		return append(old, '+'), nil
	}
	ok := map[string]int{}
	try := func(name string, err error) {
		if err == nil {
			ok[name]++
		}
	}
	for i := 0; i < 1000 && !t.Failed(); i++ {
		// What tend replaced or removed was the link: another one.
		for _, name := range []string{"f-link", "f-hard"} {
			os.Remove(filepath.Join(home, name))
		}
		os.Symlink(filepath.Join(etc, "f"), filepath.Join(home, "f-link"))
		os.Link(filepath.Join(etc, "f"), filepath.Join(home, "f-hard"))
		for _, p := range []string{in, f} {
			try("write", writeFile(p, []byte("tend"), m, nil, ""))
			reads(readText(p))
			_, err := editFile(p, &idMeta{Mode: 0o666}, "", edit)
			try("edit", err)
			_, err = setMeta(p, m, nil)
			try("meta", err)
			try("remove", removeFile(p))
			try("link", link(p, "x"))
			e, err := placed{}.reach(c, p, "file", func(fs.FileMode) bool { return true })
			if err == nil && e != nil {
				try("recorded", e.remove())
				e.Close()
			}
		}
		try("mkdir", mkdirParents(filepath.Join(d, "deep"), m))
		s := &DirectorySpec{Path: d, Mode: "0777", Owner: "root", Group: "root", PurgeUnmanaged: true}
		_, err := convergeDir(c, s)
		try("purge", err)
		if t, err := openTree(d); err == nil {
			try("tree", t.removeAll("deep"))
			t.Close()
		}
		try("directory", dirImpl{}.Delete(c, s, placed{}))
		try("ownTree", ownTree(c, sub, walkUID, walkUID))
		if fi, err := os.Lstat(filepath.Join(etc, "f")); err != nil || fi.Mode() != 0o600 || statOf(fi).Uid != 0 {
			t.Fatalf("root's file: %+v, %v", fi, err)
		}
	}
	stop.Store(true)
	<-done
	if got := listTree(t, etc); got != want || read(t, filepath.Join(etc, "f")) != secret {
		t.Errorf("etc holds %s: %q", got, read(t, filepath.Join(etc, "f")))
	}
	for _, p := range []string{"d", "d/deep"} {
		if fi, err := os.Lstat(filepath.Join(etc, p)); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, %v", p, fi, err)
		}
	}
	t.Logf("succeeded: %v", ok)
	for _, name := range []string{"write", "edit", "remove", "link", "mkdir", "directory"} {
		if ok[name] == 0 {
			t.Errorf("%s never succeeded: the race tests nothing", name)
		}
	}
}
