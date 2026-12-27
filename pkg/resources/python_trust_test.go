package resources

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// The groups of the tests of what others can change: walkUID is in one, and
// nobody in the other.
const (
	sharedGID = 3999000001
	aloneGID  = 3999000002
)

// testGroups makes a getent that knows them.
func testGroups(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "getent"), `#!/bin/sh
case "$1 $2" in
"group ") printf 'root:x:0:\ntend-shared:x:3999000001:root,tend-walk\ntend-alone:x:3999000002:root\n' ;;
"passwd ") printf 'root:x:0:0::/root:/bin/sh\n' ;;
*) exit 2 ;;
esac
`, 0o755)
	onPath(t, dir)
	has := nss.HasGetent
	nss.HasGetent = true
	t.Cleanup(func() { nss.HasGetent = has })
}

func TestOthersChange(t *testing.T) {
	relaxed := rootsAlone
	rootsAlone = strictRootsAlone
	t.Cleanup(func() { rootsAlone = relaxed })
	testGroups(t)
	path := filepath.Join(t.TempDir(), "f")
	mustWrite(t, path, "", 0o644)
	const file, link = unix.S_IFREG, unix.S_IFLNK
	var o othersCheck
	for _, tc := range []struct {
		st   unix.Stat_t
		want string
	}{
		{unix.Stat_t{Mode: file | 0o644}, ""},
		{unix.Stat_t{Gid: sharedGID, Mode: file | 0o644}, ""},
		{unix.Stat_t{Gid: aloneGID, Mode: file | 0o664}, ""},
		{unix.Stat_t{Gid: aloneGID, Mode: file | 0o666}, "every user can write "},
		{unix.Stat_t{Gid: sharedGID, Mode: file | 0o664}, "group 3999000001, or an ACL's users, can write "},
		{unix.Stat_t{Gid: sharedGID, Mode: link | 0o777}, ""},
		{unix.Stat_t{Uid: walkUID, Mode: link | 0o777}, "12345 owns "},
		{unix.Stat_t{Uid: walkUID, Mode: file | 0o600}, "12345 owns "},
	} {
		want := tc.want
		if want != "" {
			want += path
		}
		if got, err := o.change(&tc.st, path); err != nil || got != want {
			t.Errorf("%+v: %q, %v, want %q", tc.st, got, err, want)
		}
	}
}

// testEnv makes the environment app/venv of root's in dir, which strict gave, on
// the interpreter py/bin/python3 there, and returns its path.
func testEnv(t *testing.T, dir string) string {
	t.Helper()
	mkTree(t, dir, "py/bin/python3", "app/venv/bin/python>python3", "app/venv/bin/python3>"+dir+"/py/bin/python3",
		"app/venv/lib/python3.12/site-packages/six.py", "app/venv/lib64>lib", "app/venv/var/log", "app/venv/.lock")
	venv := filepath.Join(dir, "app", "venv")
	mustWrite(t, filepath.Join(venv, "pyvenv.cfg"), "home = "+dir+"/py/bin\nversion = 3.12.3\n", 0o644)
	return venv
}

func TestOthersEnv(t *testing.T) {
	testGroups(t)
	shared := func(t *testing.T, path string) {
		t.Helper()
		must(t, os.Chown(path, 0, sharedGID))
		must(t, os.Chmod(path, 0o775))
	}
	replace := func(t *testing.T, target, path string) {
		t.Helper()
		must(t, os.Remove(path))
		must(t, os.Symlink(target, path))
	}
	const site = "/app/venv/lib/python3.12/site-packages"
	group := "group 3999000001, or an ACL's users, can write "
	for name, tc := range map[string]struct {
		change func(t *testing.T, dir string)
		// who can change it, with dir at %, and whether a rebuild helps.
		want    string
		rebuild bool
	}{
		"nobody": {func(t *testing.T, dir string) {}, "", false},
		"what Python does not load": {func(t *testing.T, dir string) {
			must(t, os.Chmod(dir+"/app/venv/.lock", 0o666))
			must(t, os.Chown(dir+"/app/venv/var/log", walkUID, walkUID))
		}, "", false},
		"a group without others": {func(t *testing.T, dir string) {
			must(t, os.Chown(dir+site, 0, aloneGID))
			must(t, os.Chmod(dir+site, 0o775))
		}, "", false},
		"the packages":          {func(t *testing.T, dir string) { shared(t, dir+site) }, group + "%" + site, true},
		"a package":             {func(t *testing.T, dir string) { shared(t, dir+site+"/six.py") }, group + "%" + site + "/six.py", true},
		"a package of a user's": {func(t *testing.T, dir string) { must(t, os.Chown(dir+site+"/six.py", walkUID, 0)) }, "12345 owns %" + site + "/six.py", true},
		"the commands":          {func(t *testing.T, dir string) { must(t, os.Chmod(dir+"/app/venv/bin", 0o777)) }, "every user can write %/app/venv/bin", true},
		"pyvenv.cfg":            {func(t *testing.T, dir string) { must(t, os.Chmod(dir+"/app/venv/pyvenv.cfg", 0o666)) }, "every user can write %/app/venv/pyvenv.cfg", true},
		"its directory":         {func(t *testing.T, dir string) { shared(t, dir+"/app/venv") }, group + "%/app/venv", true},
		"the directory above":   {func(t *testing.T, dir string) { shared(t, dir+"/app") }, group + "%/app", false},
		"the interpreter":       {func(t *testing.T, dir string) { shared(t, dir+"/py/bin/python3") }, group + "%/py/bin/python3, where its Python is", true},
		"the way to it":         {func(t *testing.T, dir string) { shared(t, dir+"/py") }, group + "%/py, where its Python is", true},
		"a link on the way to it": {func(t *testing.T, dir string) {
			userLink(t, dir+"/py", dir+"/link")
			replace(t, "../../../link/bin/python3", dir+"/app/venv/bin/python")
		}, "12345 owns %/link, where its Python is", true},
		"python3 alone": {func(t *testing.T, dir string) {
			mkTree(t, userDir(t, dir+"/theirs"), "python3")
			replace(t, dir+"/py/bin/python3", dir+"/app/venv/bin/python")
			replace(t, dir+"/theirs/python3", dir+"/app/venv/bin/python3")
		}, "12345 owns %/theirs, where its Python is", true},
		"the home of a copy": {func(t *testing.T, dir string) {
			userDir(t, dir+"/theirs")
			mustWrite(t, dir+"/app/venv/pyvenv.cfg", "home = "+dir+"/theirs\nversion = 3.12.3\n", 0o644)
		}, "12345 owns %/theirs, where its Python is", true},
		"a gone interpreter in a directory for everyone": {func(t *testing.T, dir string) {
			must(t, os.Mkdir(dir+"/tmp", 0o755))
			must(t, os.Chmod(dir+"/tmp", 0o777|os.ModeSticky))
			replace(t, dir+"/tmp/python3", dir+"/app/venv/bin/python")
		}, "every user can write %/tmp, where its Python is", true},
		"an interpreter in a directory for everyone": {func(t *testing.T, dir string) {
			mkTree(t, dir, "tmp/python3")
			must(t, os.Chmod(dir+"/tmp", 0o777|os.ModeSticky))
			replace(t, dir+"/tmp/python3", dir+"/app/venv/bin/python")
		}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := strict(t)
			venv := testEnv(t, dir)
			tc.change(t, dir)
			want := strings.ReplaceAll(tc.want, "%", dir)
			if got, err := new(othersCheck).env(venv); err != nil || got != want {
				t.Errorf("env: %q, %v, want %q", got, err, want)
			}
			if !tc.rebuild {
				want = ""
			}
			if got, err := takenPython(&resource.Ctx{}, venv, account{Name: "root"}); err != nil || got != want {
				t.Errorf("takenPython: %q, %v, want %q", got, err, want)
			}
			if got, err := takenPython(&resource.Ctx{}, venv, account{Name: "tend-walk", UID: walkUID}); err != nil || got != "" {
				t.Errorf("takenPython for a user: %q, %v", got, err)
			}
		})
	}

	dir := strict(t)
	venv := testEnv(t, dir)
	if got, err := new(othersCheck).env(dir + "/none"); err != nil || got != "" {
		t.Errorf("no environment: %q, %v", got, err)
	}
	if who := letUserWrite(t, dir+site); who != "" {
		if got, err := new(othersCheck).env(venv); err != nil || got != who+" "+dir+site {
			t.Errorf("an ACL: %q, %v", got, err)
		}
		must(t, os.Chmod(dir+site, 0o755))
	}
	// A rebuild leaves what other resources manage; what root runs is that too.
	six := dir + site + "/six.py"
	must(t, os.Chown(six, walkUID, 0))
	c := &resource.Ctx{Managed: map[string]bool{six: true}}
	if got, err := takenPython(c, venv, account{Name: "root"}); err != nil || got != "" {
		t.Errorf("managed: takenPython: %q, %v", got, err)
	}
	// By a link of root's.
	must(t, os.Symlink("app/venv", dir+"/current"))
	if got, err := new(othersCheck).env(dir + "/current"); err != nil || got != "12345 owns "+six {
		t.Errorf("by a link: %q, %v", got, err)
	}
}

// Root's Python of the config, by its path, by its name, and as one of an
// environment.
func TestRefusePython(t *testing.T) {
	const remedy = "): set python to one that only root can change, or user to the user it is for"
	testGroups(t)
	dir := strict(t)
	venv := testEnv(t, dir)
	theirs := filepath.Join(userDir(t, dir+"/theirs"), "python3.99")
	mustWrite(t, theirs, "", 0o755)
	must(t, os.Chmod(dir+"/py/bin/python3", 0o755))
	must(t, os.Symlink(theirs, dir+"/py/bin/python3.99"))
	onPath(t, dir+"/py/bin")
	for _, tc := range []struct{ python, who string }{
		{dir + "/py/bin/python3", ""},
		{venv + "/bin/python", ""},
		{"python-tend-missing", ""},
		{dir + "/missing/python3", ""},
		{theirs, "12345 owns " + dir + "/theirs"},
		{dir + "/theirs/missing", "12345 owns " + dir + "/theirs"},
		{dir + "/py/bin/python3.99", "12345 owns " + dir + "/theirs"},
		{"python3.99", "12345 owns " + dir + "/theirs"},
	} {
		want := ""
		if tc.who != "" {
			want = "root does not run " + tc.python + ", as not only root can change it (" + tc.who + remedy
		}
		if err := refusePython(tc.python, "root"); errText(err) != want {
			t.Errorf("%s: %v, want %q", tc.python, err, want)
		}
		for _, user := range []string{"daemon", "tend-no-such-user"} {
			if err := refusePython(tc.python, user); err != nil {
				t.Errorf("%s for %s: %v", tc.python, user, err)
			}
		}
	}
	six := venv + "/lib/python3.12/site-packages/six.py"
	must(t, os.Chown(six, walkUID, 0))
	if err := refusePython(venv+"/bin/python", "root"); err == nil || !strings.Contains(err.Error(), "(12345 owns "+six+remedy) {
		t.Errorf("in an environment: %v", err)
	}
	// Everything that runs one that the config names refuses it.
	c := &resource.Ctx{Context: context.Background(), Log: func(string) {}}
	if _, _, _, err := probeInterpreter(c, theirs, "root"); err == nil || !strings.Contains(err.Error(), remedy) {
		t.Errorf("probeInterpreter: %v", err)
	}
	// A script of root's that starts theirs.
	script := fakePython(t, dir+"/py/bin", "python3.98", "3.98", dir+"/theirs")
	if _, _, _, err := probeInterpreter(c, script, "root"); err == nil || !strings.Contains(err.Error(), "root does not run "+script+", as not only root can change it (12345 owns "+dir+"/theirs"+remedy) {
		t.Errorf("a script: %v", err)
	}
	if err := makeVenv(c, &PythonVenvSpec{Path: dir + "/new", Python: theirs, User: "root"}); err == nil || !strings.Contains(err.Error(), remedy) {
		t.Errorf("makeVenv: %v", err)
	}
	if _, err := (pipxImpl{}).Desired(c, &PipxPackageSpec{Name: "x", Python: theirs}); err == nil || !strings.Contains(err.Error(), remedy) {
		t.Errorf("pipx: %v", err)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// A package of an environment of root's that others can change: refused, unless
// the config has a python_venv that comes first.
func TestPipOthersEnv(t *testing.T) {
	testGroups(t)
	dir := strict(t)
	venv := testEnv(t, dir)
	mkTree(t, dir, "app/venv/lib/python3.12/site-packages/six-1.16.0.dist-info/")
	cfg := venv + "/pyvenv.cfg"
	must(t, os.Chmod(cfg, 0o666))
	s := &PipPackageSpec{Venv: venv, Name: "six", Version: "1.16.0", Installer: "pip"}
	want := errNotRoots{venv, "every user can write " + cfg}
	declared := func(user string) *resource.Ctx {
		return &resource.Ctx{Context: context.Background(), Log: func(string) {}, Declared: map[string]any{"python_venv " + venv: &PythonVenvSpec{Path: venv, User: user}}}
	}

	none := &resource.Ctx{Context: context.Background()}
	if _, _, err := (pipImpl{}).Read(none, s); err != want {
		t.Errorf("read: %v", err)
	}
	if err := (pipImpl{}).Delete(none, s, struct{}{}); err == nil || err.Error() != want.Error() {
		t.Errorf("delete: %v", err)
	}
	if _, err := needVenv(none, s); err != want {
		t.Errorf("needVenv: %v", err)
	}
	// Rebuilt first, empty.
	if o, ok, err := (pipImpl{}).Read(declared("root"), s); err != nil || ok {
		t.Errorf("rebuilt: read %+v, %v, %v", o, ok, err)
	}
	if err := (pipImpl{}).Delete(declared("root"), s, struct{}{}); err != nil {
		t.Errorf("rebuilt: delete: %v", err)
	}
	// Given to a user first, with its packages.
	if o, ok, err := (pipImpl{}).Read(declared("dev"), s); err != nil || !ok || o.Version != "1.16.0" {
		t.Errorf("given away: read %+v, %v, %v", o, ok, err)
	}
	// Forgotten, so nothing comes first.
	c := declared("root")
	c.Forgotten = map[string]bool{"python_venv " + venv: true}
	if _, _, err := (pipImpl{}).Read(c, s); err != want {
		t.Errorf("forgotten: read: %v", err)
	}
	// It leaves with the environment.
	c = &resource.Ctx{Context: context.Background(), Log: func(string) {}, Leaving: map[string]bool{venv: true}}
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Errorf("leaving: delete: %v", err)
	}
	// What a rebuild does not help is an error.
	must(t, os.Chmod(cfg, 0o644))
	must(t, os.Chmod(dir+"/app", 0o777))
	want.who = "every user can write " + dir + "/app"
	if _, _, err := (pipImpl{}).Read(declared("root"), s); err != want {
		t.Errorf("the directory above: %v", err)
	}
}

// The first of every user's applications that others can change is named, and
// it can be removed without what it holds.
func TestRefuseOthersApps(t *testing.T) {
	testGroups(t)
	dir := strict(t)
	mkTree(t, dir, "apps/a/bin/a", "apps/b/bin/b", "apps/b/pipx_metadata.json", "bin/b>"+dir+"/apps/b/bin/b", "bin/a>"+dir+"/apps/a/bin/a", "bin/other>/bin/true")
	apps := dir + "/apps"
	check := func(want error) {
		t.Helper()
		if err := refuseOthersApps([]string{apps}, []string{apps + "/a", apps + "/none", apps + "/b"}); err != want {
			t.Errorf("err = %v, want %v", err, want)
		}
	}
	check(nil)
	record := apps + "/b/pipx_metadata.json"
	must(t, os.Chmod(record, 0o666))
	check(errOthersApp{apps + "/b", "every user can write " + record})
	must(t, os.Chmod(apps, 0o777))
	check(errOthersApp{apps, "every user can write " + apps})

	c := &resource.Ctx{Context: context.Background(), Log: func(string) {}}
	me, err := user.Current()
	must(t, err)
	must(t, removeApp(c, scope{Owner: account{Name: me.Username}, Prefix: dir, Bin: dir + "/bin"}, apps+"/b"))
	for p, there := range map[string]bool{"apps/b": false, "bin/b": false, "apps/a/bin/a": true, "bin/a": true, "bin/other": true} {
		if _, err := os.Lstat(filepath.Join(dir, p)); (err == nil) != there {
			t.Errorf("%s: %v", p, err)
		}
	}
}
