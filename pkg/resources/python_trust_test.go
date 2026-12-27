package resources

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// The groups of the tests of what others can change: walkUID is in one, and
// nobody in the other.
const (
	sharedGID = 12346
	aloneGID  = 12347
)

// testGroups makes a getent that knows them.
func testGroups(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "getent"), `#!/bin/sh
case "$1 $2" in
"group ") printf 'root:x:0:\ntend-shared:x:12346:root,tend-walk\ntend-alone:x:12347:root\n' ;;
"passwd " | "passwd root") printf 'root:x:0:0::/root:/bin/sh\n' ;;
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
		{unix.Stat_t{Gid: sharedGID, Mode: file | 0o664}, "group 12346, or an ACL's users, can write "},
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
	group := "group 12346, or an ACL's users, can write "
	for name, tc := range map[string]struct {
		change func(t *testing.T, dir string)
		// who can change it, with dir at %, and whether a rebuild helps.
		want    string
		rebuild bool
	}{
		"nobody":    {func(t *testing.T, dir string) {}, "", false},
		"uv's lock": {func(t *testing.T, dir string) { must(t, os.Chmod(dir+"/app/venv/.lock", 0o666)) }, "", false},
		"a group without others": {func(t *testing.T, dir string) {
			must(t, os.Chown(dir+site, 0, aloneGID))
			must(t, os.Chmod(dir+site, 0o775))
		}, "", false},
		"the packages":          {func(t *testing.T, dir string) { shared(t, dir+site) }, group + "%" + site, true},
		"a package":             {func(t *testing.T, dir string) { shared(t, dir+site+"/six.py") }, group + "%" + site + "/six.py", true},
		"a package of a user's": {func(t *testing.T, dir string) { must(t, os.Chown(dir+site+"/six.py", walkUID, 0)) }, "12345 owns %" + site + "/six.py", true},
		"the commands":          {func(t *testing.T, dir string) { must(t, os.Chmod(dir+"/app/venv/bin", 0o777)) }, "every user can write %/app/venv/bin", true},
		"pyvenv.cfg":            {func(t *testing.T, dir string) { must(t, os.Chmod(dir+"/app/venv/pyvenv.cfg", 0o666)) }, "every user can write %/app/venv/pyvenv.cfg", true},
		"pip's configuration": {func(t *testing.T, dir string) {
			mustWrite(t, dir+"/app/venv/pip.conf", "", 0o644)
			shared(t, dir+"/app/venv/pip.conf")
		}, group + "%/app/venv/pip.conf", true},
		"the code of pip install -e git+https": {func(t *testing.T, dir string) {
			mkTree(t, dir, "app/venv/src/app/app.py")
			must(t, os.Chmod(dir+"/app/venv/src/app", 0o777))
		}, "every user can write %/app/venv/src/app", true},
		"anything else in it": {func(t *testing.T, dir string) { must(t, os.Chown(dir+"/app/venv/var/log", walkUID, walkUID)) }, "12345 owns %/app/venv/var/log", true},
		"its directory":       {func(t *testing.T, dir string) { shared(t, dir+"/app/venv") }, group + "%/app/venv", true},
		"the directory above": {func(t *testing.T, dir string) { shared(t, dir+"/app") }, group + "%/app", false},
		"the interpreter":     {func(t *testing.T, dir string) { shared(t, dir+"/py/bin/python3") }, group + "%/py/bin/python3, where its Python is", true},
		"the way to it":       {func(t *testing.T, dir string) { shared(t, dir+"/py") }, group + "%/py, where its Python is", true},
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
		"a gone interpreter there, by a way up": {func(t *testing.T, dir string) {
			mkTree(t, dir, "tmp/sub/")
			must(t, os.Chmod(dir+"/tmp", 0o777|os.ModeSticky))
			replace(t, dir+"/tmp/sub/../python3", dir+"/app/venv/bin/python")
		}, "every user can write %/tmp, where its Python is", true},
		"a loop of links": {func(t *testing.T, dir string) { replace(t, "python", dir+"/app/venv/bin/python3") }, "", false},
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
			if got, err := new(othersCheck).env(venv, nil); err != nil || got != want {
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
	if got, err := new(othersCheck).env(dir+"/none", nil); err != nil || got != "" {
		t.Errorf("no environment: %q, %v", got, err)
	}
	if who := letUserWrite(t, dir+site); who != "" {
		if got, err := new(othersCheck).env(venv, nil); err != nil || got != who+" "+dir+site {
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
	if got, err := new(othersCheck).env(dir+"/current", nil); err != nil || got != "12345 owns "+six {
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
	want := errNotRoots{venv: venv, who: "every user can write " + cfg}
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
	// Its lifecycle ignores the owners, so it does not rebuild it.
	c = declared("root")
	c.Ignoring = map[string]map[string]any{"python_venv " + venv: {"owners": []string{"root"}}}
	ignored := want
	ignored.ignored = true
	if _, _, err := (pipImpl{}).Read(c, s); err != ignored || !strings.Contains(err.Error(), "take owners out of the ignore_changes of its python_venv") {
		t.Errorf("owners ignored: read: %v", err)
	}
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err == nil || err.Error() != ignored.Error() {
		t.Errorf("owners ignored: delete: %v", err)
	}
	// Another resource's, which can put it right before the package is installed.
	c = declared("root")
	c.Managed = map[string]bool{venv: true, cfg: true}
	managed := want
	managed.managed = true
	if o, ok, err := (pipImpl{}).Read(c, s); err != nil || !ok || o.Version != "1.16.0" {
		t.Errorf("managed: read %+v, %v, %v", o, ok, err)
	}
	if _, err := needVenv(c, s); err != managed || !strings.Contains(err.Error(), "): another resource manages that: have it let only root change it") {
		t.Errorf("managed: needVenv: %v", err)
	}
	// That is not all of it.
	must(t, os.Chmod(venv+"/bin", 0o777))
	bin := want
	bin.who = "every user can write " + venv + "/bin"
	if _, err := needVenv(c, s); err != bin {
		t.Errorf("managed, and more: needVenv: %v", err)
	}
	must(t, os.Chmod(venv+"/bin", 0o755))
	// It leaves with the environment.
	c = &resource.Ctx{Context: context.Background(), Log: func(string) {}, Leaving: map[string]bool{venv: true}}
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Errorf("leaving: delete: %v", err)
	}
	// What a rebuild does not help is an error.
	must(t, os.Chmod(cfg, 0o644))
	must(t, os.Chmod(dir+"/app", 0o777))
	want.who, want.above = "every user can write "+dir+"/app", true
	if _, _, err := (pipImpl{}).Read(declared("root"), s); err != want || !strings.Contains(err.Error(), "/app): delete it, and build it anew where only root can change it, ") {
		t.Errorf("the directory above: %v", err)
	}
	// Whatever its lifecycle ignores.
	c = declared("root")
	c.Ignoring = map[string]map[string]any{"python_venv " + venv: {"owners": []string{"root"}}}
	if _, err := needVenv(c, s); err == nil || err.Error() != want.Error() {
		t.Errorf("the directory above, owners ignored: %v", err)
	}
}

// The first of every user's applications that others can change is named.
func TestRefuseOthersApps(t *testing.T) {
	testGroups(t)
	dir := strict(t)
	mkTree(t, dir, "apps/a/bin/a", "apps/b/bin/b", "apps/b/pipx_metadata.json")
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

}

// removeApp removes the application and the links to its commands, also those that
// name it by where a link of root's leads. What others put in its place stays, and so
// does each link that leads where theirs does.
func TestRemoveApp(t *testing.T) {
	for name, tc := range map[string]struct {
		// replace puts something at apps/b, or at apps.
		replace func(dir string) error
		stays   string
		logs    []string
		err     string
	}{
		"as it was": {func(string) error { return nil }, "a other tool", []string{"remove %/bin/b: it leads to %/apps/b/bin/b", "remove %/bin/b2: it leads to %/real/b/bin/b", "remove %/apps/b"}, ""},
		"a link": {func(dir string) error {
			return errors.Join(os.RemoveAll(dir+"/real/b"), os.Symlink(dir+"/opt", dir+"/real/b"), os.Lchown(dir+"/real/b", walkUID, 0))
		}, "a other tool", []string{"remove %/bin/b: it leads to %/apps/b/bin/b", "remove %/bin/b2: it leads to %/real/b/bin/b", "keeping %/apps/b: it is no longer a directory"}, ""},
		"a link above": {func(dir string) error {
			return errors.Join(os.Remove(dir+"/apps"), os.Symlink(dir+"/opt", dir+"/apps"), os.Lchown(dir+"/apps", walkUID, 0))
		}, "a b2 other tool", []string{"remove %/bin/b: it leads to %/apps/b/bin/b"}, "%/apps is a symbolic link that not only root can change (12345 owns it)"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := strict(t)
			mkTree(t, dir, "real/a/bin/a", "real/b/bin/b", "apps>"+dir+"/real", "opt/b/bin/tool", "opt/bin/tool",
				"bin/a>"+dir+"/apps/a/bin/a", "bin/b>"+dir+"/apps/b/bin/b", "bin/b2>"+dir+"/real/b/bin/b", "bin/other>/bin/true", "bin/tool>"+dir+"/opt/b/bin/tool")
			must(t, tc.replace(dir))
			var logs []string
			c := &resource.Ctx{Context: context.Background(), Log: func(msg string) { logs = append(logs, strings.ReplaceAll(msg, dir, "%")) }}
			err := removeApp(c, scope{Owner: account{Name: "root"}, Prefix: dir, Bin: dir + "/bin"}, dir+"/apps/b")
			if want := strings.ReplaceAll(tc.err, "%", dir); (err == nil) != (want == "") || !strings.HasPrefix(errText(err), want) {
				t.Errorf("err = %v, want %q", err, want)
			}
			if !slices.Equal(logs, tc.logs) {
				t.Errorf("logged %q, want %q", logs, tc.logs)
			}
			if got := dirNames(t, dir+"/bin"); got != tc.stays {
				t.Errorf("links left: %s, want %s", got, tc.stays)
			}
			for p, there := range map[string]bool{"real/a/bin/a": true, "real/b/bin/b": false, "opt/b/bin/tool": true, "opt/bin/tool": true} {
				if _, err := os.Lstat(filepath.Join(dir, p)); (err == nil) != (there || tc.err != "") {
					t.Errorf("%s: %v", p, err)
				}
			}
		})
	}
}

// dirNames is the names of what is in the directory dir, sorted.
func dirNames(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// Of a user, also when that is root, whose home the tools then install in.
func TestRefuseOthersAppsOfAUser(t *testing.T) {
	testGroups(t)
	dir := strict(t)
	sc := func(user string, uid int) scope {
		return scope{User: user, Owner: account{Name: user, UID: uid, Home: dir}, Prefix: dir + "/.local", Bin: dir + "/.local/bin"}
	}
	root, theirs := sc("root", 0), sc("tend-walk", walkUID)
	venv, tool := pipxVenv(root, "a"), uvToolEnv(root, "a")
	_, tools, _ := uvDirs("root", dir)
	for _, env := range []string{venv, tool} {
		mkTree(t, env, "pyvenv.cfg")
	}
	check := func(what, pipx, uv string) {
		t.Helper()
		if err := refuseOthersPipx(root, "a"); errText(err) != pipx {
			t.Errorf("%s: pipx: %v, want %q", what, err, pipx)
		}
		if err := refuseOthersUv(root); errText(err) != uv {
			t.Errorf("%s: uv: %v, want %q", what, err, uv)
		}
		for _, err := range []error{refuseOthersPipx(theirs, "a"), refuseOthersUv(theirs)} {
			if err != nil {
				t.Errorf("%s: a user's: %v", what, err)
			}
		}
	}
	check("root's alone", "", "")
	must(t, os.Chmod(venv+"/pyvenv.cfg", 0o666))
	must(t, os.Chown(tool+"/pyvenv.cfg", walkUID, 0))
	check("a file", errOthersApp{venv, "every user can write " + venv + "/pyvenv.cfg"}.Error(), errOthersApp{tool, "12345 owns " + tool + "/pyvenv.cfg"}.Error())
	// uv follows a link in a tool's place when it installs that tool.
	must(t, os.Chown(tool+"/pyvenv.cfg", 0, 0))
	must(t, os.Rename(tool, dir+"/elsewhere"))
	must(t, os.Symlink(dir+"/elsewhere", tool))
	check("root's link", errOthersApp{venv, "every user can write " + venv + "/pyvenv.cfg"}.Error(), "")
	must(t, os.Lchown(tool, walkUID, 0))
	check("a link", errOthersApp{venv, "every user can write " + venv + "/pyvenv.cfg"}.Error(), errOthersApp{tool, "12345 owns " + tool}.Error())
	must(t, os.Chown(dir, walkUID, 0))
	check("the home", errOthersApp{filepath.Dir(venv), "12345 owns " + dir}.Error(), errOthersApp{tools, "12345 owns " + dir}.Error())
}

// The links that root's tool leaves, when its environment is deleted by hand, go.
// Of a user nothing goes, and a directory of commands that tend does not reach is
// left to uv.
func TestUvUnlinkGone(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	sc := scope{User: "root", Owner: account{Name: "root", Home: home}, Prefix: home + "/.local", Bin: home + "/.local/bin"}
	env := uvToolEnv(sc, "a")
	mkTree(t, home, ".local/bin/a>"+env+"/bin/a", ".local/bin/b>"+uvToolEnv(sc, "b")+"/bin/b", ".local/bin/f")
	var logged []string
	c := &resource.Ctx{Context: context.Background(), Log: func(msg string) { logged = append(logged, msg) }}
	names := func() string { return dirNames(t, sc.Bin) }
	user := sc
	user.User, user.Owner.UID = "tend-walk", walkUID
	must(t, uvUnlinkGone(c, user, "a"))
	mkTree(t, env, "bin/a")
	must(t, uvUnlinkGone(c, sc, "a"))
	if got := names(); got != "a b f" || logged != nil {
		t.Errorf("a user's, and one that is there: %s, logged %q", got, logged)
	}
	must(t, os.RemoveAll(env))
	must(t, uvUnlinkGone(c, sc, "a"))
	if got := names(); got != "b f" || len(logged) != 1 || logged[0] != "remove "+sc.Bin+"/a: it leads to "+env+"/bin/a, which is gone" {
		t.Errorf("got %s, logged %q", got, logged)
	}
	must(t, os.Rename(sc.Bin, dir+"/elsewhere"))
	must(t, os.Symlink(dir+"/elsewhere", sc.Bin))
	must(t, uvUnlinkGone(c, sc, "a"))
	must(t, uvUnlinkGone(c, user, "a"))
	must(t, os.Remove(sc.Bin))
	must(t, uvUnlinkGone(c, sc, "a"))
}

// The plan says what goes when others can change root's environment: all of it.
func TestVenvTaken(t *testing.T) {
	testGroups(t)
	dir := strict(t)
	venv := testEnv(t, dir)
	must(t, os.Chown(venv+"/var/log", walkUID, 0))
	o, ok, err := venvImpl{}.Read(&resource.Ctx{Context: context.Background()}, &PythonVenvSpec{Path: venv, Python: "python3", User: "root"})
	want := []string{"12345", "root", "a rebuild removes everything in it that no other resource manages, since 12345 owns " + venv + "/var/log"}
	if err != nil || !ok || !slices.Equal(o.Owners, want) {
		t.Errorf("read %q, %v, %v, want %q", o.Owners, ok, err, want)
	}
}

// An environment of root's whose bin/python is a loop of links is one to rebuild.
func TestVenvPythonLoop(t *testing.T) {
	dir := strict(t)
	venv := testEnv(t, dir)
	must(t, os.Remove(venv+"/bin/python3"))
	must(t, os.Symlink("python", venv+"/bin/python3"))
	o, ok, err := venvImpl{}.Read(&resource.Ctx{Context: context.Background()}, &PythonVenvSpec{Path: venv, Python: "python3", User: "root"})
	if err != nil || !ok || !strings.HasSuffix(o.Python, ", bin/python missing") || strings.Join(o.Owners, " ") != "root" {
		t.Errorf("read %+v, %v, %v", o, ok, err)
	}
	if _, err := new(othersCheck).way(venv + "/bin/python"); err == nil || err.Error() != "open "+venv+"/bin/python: too many levels of symbolic links" {
		t.Errorf("way: %v", err)
	}
}
