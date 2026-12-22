package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestPythonVenvSpecNormalize(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want PythonVenvSpec // when err is ""
		err  string
	}{
		{`{"path":"/opt/app/venv"}`, PythonVenvSpec{Path: "/opt/app/venv", Python: "python3", User: "root"}, ""},
		{`{"path":"/opt/tend venv","python":"python3.12","user":"app","system_site_packages":true}`,
			PythonVenvSpec{Path: "/opt/tend venv", Python: "python3.12", User: "app", SystemSitePackages: true}, ""},
		{`{"path":"/v","python":"pypy3"}`, PythonVenvSpec{Path: "/v", Python: "pypy3", User: "root"}, ""},
		{`{"path":"/v","python":"/opt/python 3.10/bin/python3"}`, PythonVenvSpec{Path: "/v", Python: "/opt/python 3.10/bin/python3", User: "root"}, ""},
		{`{"path":"/v","python":"python3.13t"}`, PythonVenvSpec{Path: "/v", Python: "python3.13t", User: "root"}, ""},
		{`{"path":"venv"}`, PythonVenvSpec{}, `path "venv" must be absolute`},
		{`{"path":"/opt/v/"}`, PythonVenvSpec{}, `path "/opt/v/" is not clean; write "/opt/v"`},
		{`{"path":"/"}`, PythonVenvSpec{}, `path must not be /`},
		{`{"path":""}`, PythonVenvSpec{}, `path "" must be absolute`},
		{`{"path":"/v","python":"   "}`, PythonVenvSpec{}, `python "   " must be a command name, such as "python3.12", or an absolute path`},
		{`{"path":"/v","python":"bin/python3"}`, PythonVenvSpec{}, `python: path "bin/python3" must be absolute`},
		{`{"path":"/v","python":"./python3"}`, PythonVenvSpec{}, `python: path "./python3" must be absolute`},
		{`{"path":"/v","python":"/usr/bin/../bin/python3"}`, PythonVenvSpec{}, `python: path "/usr/bin/../bin/python3" is not clean; write "/usr/bin/python3"`},
		{`{"path":"/v","python":"-c"}`, PythonVenvSpec{}, `python "-c" must be a command name`},
		{`{"path":"/v","python":"python 3"}`, PythonVenvSpec{}, `python "python 3" must be a command name`},
		{`{"path":"/v","python":"python3;id"}`, PythonVenvSpec{}, `python "python3;id" must be a command name`},
		// Names no interpreter has: dots and plus signs alone.
		{`{"path":"/v","python":"."}`, PythonVenvSpec{}, `python "." must be a command name, such as "python3.12", or an absolute path`},
		{`{"path":"/v","python":".."}`, PythonVenvSpec{}, `python ".." must be a command name`},
		{`{"path":"/v","python":"..."}`, PythonVenvSpec{}, `python "..." must be a command name`},
		{`{"path":"/v","python":"+"}`, PythonVenvSpec{}, `python "+" must be a command name`},
		{`{"path":"/v","python":"._"}`, PythonVenvSpec{}, `python "._" must be a command name`},
		{`{"path":"/v","python":".python3"}`, PythonVenvSpec{}, `python ".python3" must be a command name`},
		{`{"path":"/v","user":"a:b"}`, PythonVenvSpec{}, `user "a:b"`},
		{`{"path":"/v","user":"123"}`, PythonVenvSpec{}, `user "123"`},
	} {
		spec, err := PythonVenv.Decode(json.RawMessage(tc.raw))
		if tc.err != "" {
			if err == nil || !strings.HasPrefix(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.raw, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if got := *spec.(*PythonVenvSpec); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.raw, got, tc.want)
		}
		if id := PythonVenv.ID(spec); id != tc.want.Path {
			t.Errorf("%s: ID %q", tc.raw, id)
		}
	}
}

func TestWithSystemSite(t *testing.T) {
	for _, tc := range []struct {
		cfg  string
		v    bool
		want string
	}{
		// The stdlib's file, either way.
		{"home = /usr/bin\ninclude-system-site-packages = false\nversion = 3.12.3\n", true,
			"home = /usr/bin\ninclude-system-site-packages = true\nversion = 3.12.3\n"},
		{"home = /usr/bin\ninclude-system-site-packages = true\nversion = 3.12.3\n", false,
			"home = /usr/bin\ninclude-system-site-packages = false\nversion = 3.12.3\n"},
		// Keys as site.py finds them: any case, blanks around; every line
		// of the key; CRLF kept.
		{"Include-System-Site-Packages=TRUE\r\nhome = /usr/bin\r\n  include-system-site-packages\t=  yes\r\n", false,
			"Include-System-Site-Packages = false\r\nhome = /usr/bin\r\n  include-system-site-packages = false\r\n"},
		// A value holding "=", the last line without a newline.
		{"home = /a=b\ninclude-system-site-packages = false", true,
			"home = /a=b\ninclude-system-site-packages = true"},
		// None: one is appended, after a missing newline.
		{"home = /usr/bin\nversion_info = 3.13.1", false,
			"home = /usr/bin\nversion_info = 3.13.1\ninclude-system-site-packages = false\n"},
		{"", true, "include-system-site-packages = true\n"},
		// A line that only mentions the key is not it.
		{"prompt = include-system-site-packages\n", true,
			"prompt = include-system-site-packages\ninclude-system-site-packages = true\n"},
	} {
		got := string(withSystemSite([]byte(tc.cfg), tc.v))
		if got != tc.want {
			t.Errorf("%q, %v:\ngot  %q\nwant %q", tc.cfg, tc.v, got, tc.want)
		}
	}
	// What it writes, parsePyvenvCfg reads.
	dir := t.TempDir()
	cfg := filepath.Join(dir, "pyvenv.cfg")
	for _, v := range []bool{true, false} {
		if err := os.WriteFile(cfg, withSystemSite([]byte("home = /usr/bin\nINCLUDE-system-site-packages = x\nversion = 3.9.25\n"), v), 0o644); err != nil {
			t.Fatal(err)
		}
		p, err := parsePyvenvCfg(cfg)
		if err != nil || p.SystemSite != v {
			t.Errorf("%v: %+v, %v", v, p, err)
		}
	}
}

// openTestVenv opens dir as openVenv does.
func openTestVenv(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := openVenv(dir)
	if err != nil || r == nil {
		t.Fatalf("openVenv(%s): %v, %v", dir, r, err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestOpenVenv(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "venv/x", "file", "link>venv", "out>/")
	r := openTestVenv(t, filepath.Join(dir, "venv"))
	if r.Name() != filepath.Join(dir, "venv") {
		t.Fatalf("name %q", r.Name())
	}
	if r, err := openVenv(filepath.Join(dir, "none")); r != nil || err != nil {
		t.Fatalf("nothing: %v, %v", r, err)
	}
	// A link is not followed, wherever it leads.
	for _, p := range []string{"file", "link", "out"} {
		if _, err := openVenv(filepath.Join(dir, p)); err == nil || !strings.Contains(err.Error(), "exists but is not a directory") {
			t.Errorf("%s: err = %v", p, err)
		}
	}
}

func TestSetSystemSite(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "pyvenv.cfg")
	if err := os.WriteFile(cfg, []byte("home = /usr/bin\ninclude-system-site-packages = false\nversion = 3.12.3\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := setSystemSite(openTestVenv(t, dir), true); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(cfg)
	if string(b) != "home = /usr/bin\ninclude-system-site-packages = true\nversion = 3.12.3\n" {
		t.Fatalf("got %q", b)
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
	// No pyvenv.cfg: an error, nothing made.
	empty := t.TempDir()
	if err := setSystemSite(openTestVenv(t, empty), true); err == nil {
		t.Fatal("no error without pyvenv.cfg")
	}
	if _, err := os.Lstat(filepath.Join(empty, "pyvenv.cfg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("made pyvenv.cfg: %v", err)
	}
	// A link the environment's user put there is refused, not followed,
	// whether it leads out of the environment or stays in it.
	victim := filepath.Join(t.TempDir(), "pyvenv.cfg")
	const original = "home = /usr/bin\ninclude-system-site-packages = false\nversion = 3.12.3\n"
	for _, target := range []string{victim, "lib/pyvenv.cfg"} {
		venv := t.TempDir()
		mkTree(t, venv, "lib/", "pyvenv.cfg>"+target)
		os.WriteFile(victim, []byte(original), 0o644)
		os.WriteFile(filepath.Join(venv, "lib/pyvenv.cfg"), []byte(original), 0o644)
		err := setSystemSite(openTestVenv(t, venv), true)
		if err == nil || !strings.Contains(err.Error(), "pyvenv.cfg is a symlink, which tend does not follow in an environment") {
			t.Errorf("%s: err = %v", target, err)
		}
		for _, p := range []string{victim, filepath.Join(venv, "lib/pyvenv.cfg")} {
			if b, _ := os.ReadFile(p); string(b) != original {
				t.Errorf("%s: %s written: %q", target, p, b)
			}
		}
	}
}

func TestMayBuild(t *testing.T) {
	for m, want := range map[fs.FileMode]bool{
		fs.ModeDir | 0o755:                 false,
		fs.ModeDir | 0o700:                 false,
		fs.ModeDir | fs.ModeSticky | 0o777: false, // /tmp: an entry is its owner's
		fs.ModeDir | 0o775:                 true,
		fs.ModeDir | 0o757:                 true,
	} {
		if got := othersRename(m); got != want {
			t.Errorf("%v: %v, want %v", m, got, want)
		}
	}
	// Root's builds: refused in a user's directory, not where only root
	// writes. Another user's are theirs to make.
	dir := t.TempDir()
	uid := os.Getuid()
	if uid == 0 {
		uid = 65534
		if err := os.Chown(dir, uid, -1); err != nil {
			t.Fatal(err)
		}
	}
	owner := userName(uint32(uid))
	root := account{Name: "root"}
	if err := mayBuild(filepath.Join(dir, "venv"), root); err == nil ||
		err.Error() != fmt.Sprintf("parent directory %s is %s's, who could swap %s/venv for a link while root builds it: set user = %q, or choose a directory only root can change", dir, owner, dir, owner) {
		t.Errorf("err = %v", err)
	}
	if err := mayBuild("/usr/venv", root); err != nil {
		t.Error(err)
	}
	if err := mayBuild(filepath.Join(dir, "venv"), account{Name: "app", UID: 1000}); err != nil {
		t.Error(err)
	}
}

func TestHandOver(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(me.Uid)
	gid, _ := strconv.Atoi(me.Gid)
	if uid == 0 {
		uid, gid = unnamedIDs(t)
	}
	a := account{Name: "app", UID: uid, GID: gid}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		t.Fatal(err)
	}
	// Another user than root builds in the directory as it is.
	before, err := handOver(openTestVenv(t, dir), a)
	if err != nil || before != (idMeta{UID: uid, GID: gid, Mode: fs.ModeDir | 0o777}) {
		t.Fatalf("%+v, %v", before, err)
	}
	if fi, _ := os.Stat(dir); fi.Mode() != fs.ModeDir|0o777 {
		t.Fatalf("mode %v", fi.Mode())
	}
	// Filled since Read: refused, and given back.
	mkTree(t, dir, "pyvenv.cfg>/etc/shadow")
	if err := os.Chmod(dir, fs.ModeSticky|0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := handOver(openTestVenv(t, dir), a); err == nil || err.Error() != dir+" is not empty any more: tend builds an environment only in an empty directory" {
		t.Fatalf("err = %v", err)
	}
	if fi, _ := os.Stat(dir); fi.Mode() != fs.ModeDir|fs.ModeSticky|0o770 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

// TestHandOverToRoot: root gets the directory sealed; refused, it gets
// back its owner, group and mode. It needs root, to chown.
func TestHandOverToRoot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	uid, gid := unnamedIDs(t)
	root := account{Name: "root"}
	dir := t.TempDir()
	if err := os.Chown(dir, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, fs.ModeSetgid|0o777); err != nil {
		t.Fatal(err)
	}
	before, err := handOver(openTestVenv(t, dir), root)
	if err != nil || before != (idMeta{UID: uid, GID: gid, Mode: fs.ModeDir | fs.ModeSetgid | 0o777}) {
		t.Fatalf("%+v, %v", before, err)
	}
	fi, _ := os.Stat(dir)
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 || st.Gid != 0 || fi.Mode()&(fs.ModePerm|fs.ModeSetgid) != fs.ModeSetgid|0o755 {
		t.Fatalf("%d:%d %v", st.Uid, st.Gid, fi.Mode())
	}
	if err := giveBack(openTestVenv(t, dir), before); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(dir)
	if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != uid || int(st.Gid) != gid || fi.Mode() != before.Mode {
		t.Fatalf("given back: %d:%d %v", st.Uid, st.Gid, fi.Mode())
	}
	// Filled since Read: given back as it was.
	mkTree(t, dir, "lib/")
	if _, err := handOver(openTestVenv(t, dir), root); err == nil || !strings.Contains(err.Error(), "is not empty any more") {
		t.Fatalf("err = %v", err)
	}
	fi, _ = os.Stat(dir)
	if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != uid || int(st.Gid) != gid || fi.Mode() != before.Mode {
		t.Fatalf("given back: %d:%d %v", st.Uid, st.Gid, fi.Mode())
	}
}

// TestSealDir: group and others lose write, other bits stay.
func TestSealDir(t *testing.T) {
	for _, m := range []struct{ before, after fs.FileMode }{
		{0o777, 0o755},
		{0o775, 0o755},
		{0o757, 0o755},
		{0o755, 0o755},
		{0o700, 0o700},
		{fs.ModeSticky | 0o777, fs.ModeSticky | 0o755},
		{fs.ModeSetgid | 0o770, fs.ModeSetgid | 0o750},
	} {
		dir := t.TempDir()
		if err := os.Chmod(dir, m.before); err != nil {
			t.Fatal(err)
		}
		d, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		err = sealDir(d, dir)
		d.Close()
		if fi, _ := os.Stat(dir); err != nil || fi.Mode() != fs.ModeDir|m.after {
			t.Errorf("%v: %v, %v; want %v", m.before, fi.Mode(), err, m.after)
		}
	}
}

// TestSealIn: the environment and the directories a rebuild keeps around
// managed paths are sealed; what it moves away, and what other resources
// manage, are left as they are.
func TestSealIn(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root, "pyvenv.cfg", "bin/tool", "lib/python3.12/site-packages/x.pth", "etc/deep/conf", "share/")
	for _, d := range []string{"", "bin", "lib", "lib/python3.12/site-packages", "etc", "etc/deep", "share"} {
		if err := os.Chmod(filepath.Join(root, d), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	c := &resource.Ctx{Managed: paths(root, "", "bin/tool", "etc/deep", "share")}
	if err := sealIn(c, openTestVenv(t, root), "."); err != nil {
		t.Fatal(err)
	}
	for d, want := range map[string]fs.FileMode{"": 0o755, "bin": 0o755, "etc": 0o755, "etc/deep": 0o777, "share": 0o777, "lib": 0o777, "lib/python3.12/site-packages": 0o777} {
		if fi, _ := os.Stat(filepath.Join(root, d)); fi.Mode().Perm() != want {
			t.Errorf("%q: %v, want %v", d, fi.Mode().Perm(), want)
		}
	}
}

// TestPythonVenvDesired: the interpreter runs as the environment's user,
// and its label names its file; a missing interpreter or user is a
// placeholder.
func TestPythonVenvDesired(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	fakePython(t, dir, "python3.14t", "3.14", "/")
	onPath(t, dir)
	desired := func(python, user string) string {
		t.Helper()
		o, err := venvImpl{}.Desired(c, &PythonVenvSpec{Path: "/opt/v", Python: python, User: user})
		if err != nil {
			t.Fatal(err)
		}
		return o.Python
	}
	if got := desired("python3.14t", me.Username); got != "3.14 (/, python3.14t)" {
		t.Errorf("got %q", got)
	}
	if got := desired("python3.99", me.Username); got != "python3.99 (not installed yet)" {
		t.Errorf("got %q", got)
	}
	if got := desired("python3.14t", "tend-no-such-user"); got != "python3.14t (user tend-no-such-user does not exist yet)" {
		t.Errorf("got %q", got)
	}
}

// TestPythonLabel: an interpreter's file is named when it is not
// python<version>, in venvs that record it.
func TestPythonLabel(t *testing.T) {
	for _, tc := range []struct{ version, executable, want string }{
		{"3.12", "", "3.12 (/usr/bin)"},
		{"3.12", "/usr/bin/python3.12", "3.12 (/usr/bin)"},
		{"3.14", "/usr/bin/python3.14t", "3.14 (/usr/bin, python3.14t)"},
		{"3.12", "/usr/lib64/pypy3.12/pypy3.12", "3.12 (/usr/bin, pypy3.12)"},
		{"3.14", "/usr/bin/python3.14d", "3.14 (/usr/bin, python3.14d)"},
		{"3.13", "/opt/uv/python/cpython-3.13.1-linux-x86_64-gnu/bin/python3.13", "3.13 (/usr/bin)"},
		{"4.0", "/usr/bin/pypy4.0", "4.0 (/usr/bin, pypy4.0)"},
		// Before 3.11 venv records no file: left out on both sides.
		{"3.10", "/usr/bin/pypy3.10", "3.10 (/usr/bin)"},
		{"3.6", "/usr/bin/python3.6m", "3.6 (/usr/bin)"},
	} {
		if got := pythonLabel(tc.version, "/usr/bin", tc.executable); got != tc.want {
			t.Errorf("pythonLabel(%s, %s) = %q, want %q", tc.version, tc.executable, got, tc.want)
		}
	}
}

func TestClearIn(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	mkTree(t, root, "pyvenv.cfg", "pip.conf", "bin/python>python3", "bin/python3", "bin/tool", "lib/python3.12/site-packages/x.py",
		"etc/deep/conf", "etc/deep/stray", "etc/other", "share/", "ln>"+target, "lib64>"+target, ".hidden")
	mkTree(t, target, "kept", "x")
	c := &resource.Ctx{
		// A managed path under a symlinked directory keeps the link and
		// what it points to.
		Managed: paths(root, "", "pip.conf", "bin/tool", "etc/deep/conf", "ln/kept"),
	}
	if err := clearIn(c, openTestVenv(t, root)); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, root); got != "bin/ bin/tool etc/ etc/deep/ etc/deep/conf ln pip.conf" {
		t.Fatalf("left %s", got)
	}
	if got := listTree(t, target); got != "kept x" {
		t.Fatalf("followed the link: %s", got)
	}
	// Nothing managed: empty, root kept.
	if err := clearIn(&resource.Ctx{}, openTestVenv(t, root)); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, root); got != "" {
		t.Fatalf("left %s", got)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal(err)
	}
}

func TestRebuildVenv(t *testing.T) {
	old := []string{"pyvenv.cfg", "pip.conf", "bin/python>python3", "bin/python3", "bin/tool", "lib/python3.9/site-packages/marker.py",
		"etc/deep/conf", "etc/deep/stray", ".tend-rebuild-crashed/x"}
	managed := []string{"", "pip.conf", "bin/tool", "etc/deep/conf"}
	const kept = "bin/ bin/tool etc/ etc/deep/ etc/deep/conf pip.conf"
	built := func(root string) func() error {
		return func() error {
			// It sees what is managed and one stash, nothing else.
			var got []string
			stashes := 0
			for _, f := range strings.Fields(listTree(t, root)) {
				top, _, _ := strings.Cut(f, "/")
				switch {
				case !strings.HasPrefix(top, ".tend-rebuild-"):
					got = append(got, f)
				case f == top+"/":
					stashes++
				}
			}
			if stashes != 1 || strings.Join(got, " ") != kept {
				return fmt.Errorf("built over %s, %d stashes", got, stashes)
			}
			mkTree(t, root, "pyvenv.cfg", "bin/python>python3", "bin/python3", "lib/python3.12/site-packages/pip/")
			return nil
		}
	}

	// Built: the old entries are gone, managed ones stay as they are.
	root := t.TempDir()
	mkTree(t, root, old...)
	if err := os.WriteFile(filepath.Join(root, "pip.conf"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Managed: paths(root, managed...)}
	if err := rebuildVenv(c, openTestVenv(t, root), built(root)); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, root); got != "bin/ bin/python bin/python3 bin/tool etc/ etc/deep/ etc/deep/conf lib/ lib/python3.12/ lib/python3.12/site-packages/ lib/python3.12/site-packages/pip/ pip.conf pyvenv.cfg" {
		t.Fatalf("rebuilt: %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "pip.conf")); string(b) != "mine" {
		t.Fatalf("pip.conf: %q", b)
	}

	// A failed build: what it made goes, what was there comes back.
	root = t.TempDir()
	mkTree(t, root, old...)
	before := listTree(t, root)
	c = &resource.Ctx{Managed: paths(root, managed...)}
	failed := errors.New("ensurepip is not available")
	err := rebuildVenv(c, openTestVenv(t, root), func() error {
		if err := built(root)(); err != nil {
			return err
		}
		mkTree(t, root, "bin/tool2", "etc/deep/new")
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("err = %v", err)
	}
	if got := listTree(t, root); got != before {
		t.Fatalf("after a failed build:\n%s\nwant\n%s", got, before)
	}
	if target, err := os.Readlink(filepath.Join(root, "bin/python")); err != nil || target != "python3" {
		t.Fatalf("bin/python: %q, %v", target, err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "lib/python3.9/site-packages/marker.py")); string(b) != "lib/python3.9/site-packages/marker.py" {
		t.Fatalf("marker: %q", b)
	}

	// Only managed entries: the build runs in what is kept.
	root = t.TempDir()
	mkTree(t, root, "pip.conf", "bin/tool", "etc/deep/conf")
	c = &resource.Ctx{Managed: paths(root, managed...)}
	if err := rebuildVenv(c, openTestVenv(t, root), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, root); got != kept {
		t.Fatalf("left %s", got)
	}

	// The environment moved away and a link put at its path while it is
	// rebuilt, as its user can when they own the parent directory: every
	// move stays in the environment that was opened, and a link its build
	// leaves to a file outside is removed, not followed.
	parent := t.TempDir()
	root = filepath.Join(parent, "venv")
	outside := t.TempDir()
	mkTree(t, root, old...)
	mkTree(t, outside, "precious")
	c = &resource.Ctx{Managed: paths(root, managed...)}
	r := openTestVenv(t, root)
	err = rebuildVenv(c, r, func() error {
		if err := os.Rename(root, root+".real"); err != nil {
			return err
		}
		if err := os.Symlink(outside, root); err != nil {
			return err
		}
		mkTree(t, root+".real", "pyvenv.cfg>"+filepath.Join(outside, "precious"))
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("err = %v", err)
	}
	if got := listTree(t, outside); got != "precious" {
		t.Fatalf("outside: %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "precious")); string(b) != "precious" {
		t.Fatalf("precious: %q", b)
	}
	if got := listTree(t, root+".real"); got != before {
		t.Fatalf("after a failed build:\n%s\nwant\n%s", got, before)
	}
}

func TestPythonVenvRead(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := &resource.Ctx{Managed: map[string]bool{}}
	read := func(path string) (venvObserved, bool, error) {
		return venvImpl{}.Read(c, &PythonVenvSpec{Path: path, Python: "python3", User: "root"})
	}

	// Nothing, and an empty directory: absent.
	mkTree(t, dir, "empty/")
	for _, p := range []string{"none", "empty"} {
		if _, ok, err := read(filepath.Join(dir, p)); ok || err != nil {
			t.Fatalf("%s: %v, %v", p, ok, err)
		}
	}
	// A file, and a directory holding something else: errors.
	mkTree(t, dir, "file", "other/x", "link>other")
	for p, want := range map[string]string{
		"file":  "exists but is not a directory",
		"link":  "exists but is not a directory",
		"other": "exists but is not a Python virtual environment (no pyvenv.cfg): remove it, or choose another path",
	} {
		if _, _, err := read(filepath.Join(dir, p)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", p, err)
		}
	}

	// An environment: the version and the home with links resolved.
	home := filepath.Join(dir, "home")
	mkTree(t, dir, "real/bin/", "home>real/bin")
	venv := filepath.Join(dir, "venv")
	mkTree(t, venv, "bin/python3", "bin/python>python3", "lib/x")
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = "+home+"\ninclude-system-site-packages = false\nversion = 3.12.3\n"), 0o644)
	o, ok, err := read(venv)
	want := venvObserved{Python: "3.12 (" + filepath.Join(dir, "real/bin") + ")", Owners: []string{me.Username}}
	if !ok || err != nil || !reflect.DeepEqual(o, want) {
		t.Fatalf("got %+v, %v, %v; want %+v", o, ok, err, want)
	}
	// Another build of the version: its file named.
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = "+home+"\ninclude-system-site-packages = false\nversion = 3.14.2\nexecutable = /usr/bin/python3.14t\n"), 0o644)
	o, ok, err = read(venv)
	want.Python = "3.14 (" + filepath.Join(dir, "real/bin") + ", python3.14t)"
	if !ok || err != nil || !reflect.DeepEqual(o, want) {
		t.Fatalf("got %+v, %v, %v; want %+v", o, ok, err, want)
	}
	// bin/python dangling; a home that does not resolve is cleaned.
	os.Remove(filepath.Join(venv, "bin/python3"))
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = /nonexistent/bin/\nversion_info = 3.13.1\n"), 0o644)
	o, ok, err = read(venv)
	want = venvObserved{Python: "3.13 (/nonexistent/bin), bin/python missing", SystemSitePackages: true, Owners: []string{me.Username}}
	if !ok || err != nil || !reflect.DeepEqual(o, want) {
		t.Fatalf("got %+v, %v, %v; want %+v", o, ok, err, want)
	}
	// A broken pyvenv.cfg is an error.
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("version = 3.12.3\n"), 0o644)
	if _, _, err := read(venv); err == nil || !strings.Contains(err.Error(), "no home") {
		t.Fatalf("err = %v", err)
	}
	// A link at pyvenv.cfg is not read, wherever it leads; one to a file
	// that is no pyvenv.cfg would say nothing either.
	other := filepath.Join(dir, "other.cfg")
	os.WriteFile(other, []byte("home = /usr/bin\nversion = 3.12.3\n"), 0o644)
	for _, target := range []string{other, "lib/x"} {
		os.Remove(filepath.Join(venv, "pyvenv.cfg"))
		os.Symlink(target, filepath.Join(venv, "pyvenv.cfg"))
		if _, _, err := read(venv); err == nil || err.Error() != filepath.Join(venv, "pyvenv.cfg")+" is a symlink, which tend does not follow in an environment: replace it with the file, or remove the environment" {
			t.Errorf("%s: err = %v", target, err)
		}
	}
}

func TestPythonVenvDelete(t *testing.T) {
	dir := t.TempDir()
	c := &resource.Ctx{Managed: map[string]bool{}}

	// Created: deleted, except what a resource staying in the config
	// manages in it; already gone is fine.
	venv := filepath.Join(dir, "venv")
	mkTree(t, venv, "pyvenv.cfg", "bin/python", "conf/pip.conf")
	c.Managed[filepath.Join(venv, "conf/pip.conf")] = true
	s := &PythonVenvSpec{Path: venv, Python: "python3", User: "root"}
	if err := (venvImpl{}).Delete(c, s, state.Owned, venvData{}); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, venv); got != "conf/ conf/pip.conf" {
		t.Fatalf("left %s", got)
	}
	// A link in it is removed, not followed, also where a directory was.
	outside := t.TempDir()
	mkTree(t, outside, "precious")
	mkTree(t, venv, "lib>"+outside, "conf/stray>"+outside)
	if err := (venvImpl{}).Delete(c, s, state.Owned, venvData{}); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, venv) + "; " + listTree(t, outside); got != "conf/ conf/pip.conf; precious" {
		t.Fatalf("left %s", got)
	}
	clear(c.Managed)
	os.RemoveAll(venv)
	if err := (venvImpl{}).Delete(c, s, state.Owned, venvData{}); err != nil {
		t.Fatal(err)
	}

	// Adopted: system_site_packages put back; the environment stays.
	mkTree(t, venv, "bin/python", "lib/x")
	cfg := filepath.Join(venv, "pyvenv.cfg")
	os.WriteFile(cfg, []byte("home = /usr/bin\ninclude-system-site-packages = false\nversion = 3.12.3\n"), 0o644)
	yes := true
	if err := (venvImpl{}).Delete(c, s, state.Adopted, venvData{SystemSitePackages: &yes}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), "include-system-site-packages = true\n") {
		t.Fatalf("pyvenv.cfg: %q", b)
	}
	if got := listTree(t, venv); got != "bin/ bin/python lib/ lib/x pyvenv.cfg" {
		t.Fatalf("left %s", got)
	}
	// Nothing recorded, or no pyvenv.cfg: nothing to do.
	if err := (venvImpl{}).Delete(c, s, state.Adopted, venvData{}); err != nil {
		t.Fatal(err)
	}
	os.Remove(cfg)
	if err := (venvImpl{}).Delete(c, s, state.Adopted, venvData{SystemSitePackages: &yes, Owner: "0:0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(cfg); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pyvenv.cfg made: %v", err)
	}
	// A recorded owner that is not uid:gid is an error.
	os.WriteFile(cfg, []byte("home = /usr/bin\n"), 0o644)
	if err := (venvImpl{}).Delete(c, s, state.Adopted, venvData{Owner: "root"}); err == nil {
		t.Fatal("no error")
	}
}
