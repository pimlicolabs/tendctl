package resources

import (
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestUvPythonSpecNormalize(t *testing.T) {
	for _, tc := range []struct {
		spec               UvPythonSpec
		id, minor, command string
		exact              bool
	}{
		{UvPythonSpec{Version: "3.12"}, "3.12", "3.12", "python3.12", false},
		{UvPythonSpec{Version: "3.12.4"}, "3.12", "3.12", "python3.12", true},
		{UvPythonSpec{Version: "3.9"}, "3.9", "3.9", "python3.9", false},
		{UvPythonSpec{Version: "3.10.0"}, "3.10", "3.10", "python3.10", true},
		{UvPythonSpec{Version: "3.7"}, "3.7", "3.7", "python3.7", false},
		{UvPythonSpec{Version: "3.12", User: "tester"}, "3.12 (user tester)", "3.12", "python3.12", false},
		{UvPythonSpec{Version: "3.13.1", User: "app_1.svc"}, "3.13 (user app_1.svc)", "3.13", "python3.13", true},
	} {
		s := tc.spec
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", tc.spec, err)
			continue
		}
		if s != tc.spec {
			t.Errorf("%+v normalized to %+v", tc.spec, s)
		}
		if id := (uvPythonImpl{}).ID(&s); id != tc.id || s.minor() != tc.minor || s.command() != tc.command || s.exact() != tc.exact {
			t.Errorf("%+v: ID %q, minor %q, command %q, exact %v", tc.spec, id, s.minor(), s.command(), s.exact())
		}
	}
	for _, v := range []string{"", "3", "3.", "3.12.", "3.12.4.1", "v3.12", " 3.12", "3.12 ", "03.12", "3.012", "3.12.04",
		"3.12.0a5", "3.13t", "3.13.1+freethreaded", "cpython@3.12", "cpython-3.12", ">=3.12", "==3.12", "2.7", "2.0", "4.0", "3.8.post2", "3.x", "latest"} {
		s := UvPythonSpec{Version: v}
		err := s.Normalize()
		if want := `version "` + v + `" must be a CPython 3 version: "3.12" for any 3.12 release, or "3.12.4" for exactly that one`; err == nil || err.Error() != want {
			t.Errorf("version %q: %v", v, err)
		}
	}
	for _, u := range []string{"-x", "123", "a b", "..", "x:y", strings.Repeat("a", 33)} {
		s := UvPythonSpec{Version: "3.12", User: u}
		if err := s.Normalize(); err == nil || !strings.HasPrefix(err.Error(), `user "`+u+`" must be a user or group name`) {
			t.Errorf("user %q: %v", u, err)
		}
	}
}

func TestParseCPythonDir(t *testing.T) {
	for name, want := range map[string]string{
		"cpython-3.12.16-linux-x86_64-gnu":     "3.12.16",
		"cpython-3.12.4-linux-aarch64-gnu":     "3.12.4",
		"cpython-3.12.4-linux-x86_64_v3-gnu":   "3.12.4",
		"cpython-3.10.0-linux-x86_64-musl":     "3.10.0",
		"cpython-3.13.1-linux-powerpc64le-gnu": "3.13.1",
	} {
		if got, ok := parseCPythonDir(name); !ok || got != want {
			t.Errorf("parseCPythonDir(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{
		"cpython-3.12-linux-x86_64-gnu",
		"cpython-3.13.18+freethreaded-linux-x86_64-gnu",
		"cpython-3.13.1+debug-linux-x86_64-gnu",
		"cpython-3.16.0a3-linux-x86_64-gnu",
		"pypy-3.10.14-linux-x86_64-gnu",
		"graalpy-3.11.0-linux-x86_64-gnu",
		"cpython-3.12.4-macos-aarch64-none",
		"cpython-3.12.4-linux-x86_64-gnu.lock",
		".temp", ".lock", ".gitignore", ".cache",
	} {
		if got, ok := parseCPythonDir(name); ok {
			t.Errorf("parseCPythonDir(%q) = %q, a release", name, got)
		}
	}
}

// uvPythonRelease makes the release v in the install directory dir, with
// its interpreter, and returns the directory's name.
func uvPythonRelease(t *testing.T, dir, v string) string {
	t.Helper()
	name := "cpython-" + v + "-linux-x86_64-gnu"
	m, _ := majorMinor(v)
	mustWrite(t, filepath.Join(dir, name, "bin", "python"+m), "#!/bin/sh\n", 0o755)
	return name
}

func TestUvPythonLook(t *testing.T) {
	type look struct {
		version, link string
		releases      []string
	}
	got := func(t *testing.T, version, dir, bin string) look {
		t.Helper()
		st, err := uvPythonLook(&UvPythonSpec{Version: version}, dir, bin)
		if err != nil {
			t.Fatal(err)
		}
		l := look{version: st.version, link: st.link}
		for _, r := range st.releases {
			l.releases = append(l.releases, r.Name+" "+r.Version)
		}
		return l
	}
	setup := func(t *testing.T) (dir, bin, cmd string) {
		root := t.TempDir()
		dir, bin = filepath.Join(root, "uv", "python"), filepath.Join(root, "bin")
		for _, d := range []string{dir, bin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// uv's own files, other versions and variants: none is a 3.12
		// release.
		mustWrite(t, filepath.Join(dir, ".lock"), "", 0o666)
		mustWrite(t, filepath.Join(dir, ".gitignore"), "*", 0o644)
		if err := os.MkdirAll(filepath.Join(dir, ".temp"), 0o755); err != nil {
			t.Fatal(err)
		}
		uvPythonRelease(t, dir, "3.13.1")
		mustWrite(t, filepath.Join(dir, "cpython-3.12.9+freethreaded-linux-x86_64-gnu", "bin", "python3.12t"), "", 0o755)
		mustWrite(t, filepath.Join(dir, "cpython-3.12.99-linux-x86_64-gnu"), "a file", 0o644)
		return dir, bin, filepath.Join(bin, "python3.12")
	}

	t.Run("uv 0.14: the command goes through the minor link", func(t *testing.T) {
		dir, bin, cmd := setup(t)
		r4, r5 := uvPythonRelease(t, dir, "3.12.4"), uvPythonRelease(t, dir, "3.12.5")
		mustLink(t, filepath.Join(dir, r5), filepath.Join(dir, "cpython-3.12-linux-x86_64-gnu"))
		target := filepath.Join(dir, "cpython-3.12-linux-x86_64-gnu", "bin", "python3.12")
		mustLink(t, target, cmd)
		releases := []string{r4 + " 3.12.4", r5 + " 3.12.5"}
		for version, want := range map[string]look{
			"3.12":   {"3.12", target, releases},
			"3.12.5": {"3.12.5", target, releases},
			"3.12.4": {"3.12.5", target, releases},
		} {
			if l := got(t, version, dir, bin); !uvPythonSame(l, want) {
				t.Errorf("%s: %+v, want %+v", version, l, want)
			}
		}
	})
	t.Run("uv 0.8.0 and exact installs: the command links a release", func(t *testing.T) {
		dir, bin, cmd := setup(t)
		r4 := uvPythonRelease(t, dir, "3.12.4")
		target := filepath.Join(dir, r4, "bin", "python3.12")
		mustLink(t, target, cmd)
		for version, want := range map[string]string{"3.12": "3.12", "3.12.4": "3.12.4", "3.12.11": "3.12.4"} {
			if l := got(t, version, dir, bin); l.version != want || l.link != target {
				t.Errorf("%s: %+v, want %s", version, l, want)
			}
		}
	})
	t.Run("a relative link, and an install directory reached through a link", func(t *testing.T) {
		dir, bin, cmd := setup(t)
		r4 := uvPythonRelease(t, dir, "3.12.4")
		mustLink(t, "../uv/python/"+r4+"/bin/python3.12", cmd)
		if l := got(t, "3.12.4", dir, bin); l.version != "3.12.4" || l.link != "../uv/python/"+r4+"/bin/python3.12" {
			t.Errorf("relative: %+v", l)
		}
		linked := filepath.Join(t.TempDir(), "python")
		mustLink(t, dir, linked)
		if l := got(t, "3.12", linked, bin); l.version != "3.12" || len(l.releases) != 1 {
			t.Errorf("through a link: %+v", l)
		}
	})
	t.Run("what is wrong with the command", func(t *testing.T) {
		dir, bin, cmd := setup(t)
		r4 := uvPythonRelease(t, dir, "3.12.4")
		for _, tc := range []struct {
			name    string
			make    func()
			version string
		}{
			{"missing", func() {}, cmd + " is missing"},
			{"a file", func() { mustWrite(t, cmd, "#!/bin/sh\n", 0o755) }, cmd + " is not uv's"},
			{"a link outside", func() { mustLink(t, "/usr/bin/python3", cmd) }, cmd + " is not uv's"},
			{"a link beside the install directory", func() { mustLink(t, dir+"-old/"+r4+"/bin/python3.12", cmd) }, cmd + " is not uv's"},
			{"dangling", func() { mustLink(t, filepath.Join(dir, "cpython-3.12.3-linux-x86_64-gnu", "bin", "python3.12"), cmd) }, cmd + " is broken"},
			{"into the install directory, not a release", func() { mustLink(t, filepath.Join(dir, ".gitignore"), cmd) }, cmd + " is broken"},
			{"into a variant", func() {
				mustLink(t, filepath.Join(dir, "cpython-3.12.9+freethreaded-linux-x86_64-gnu", "bin", "python3.12t"), cmd)
			}, cmd + " is broken"},
			{"another minor version", func() { mustLink(t, filepath.Join(dir, "cpython-3.13.1-linux-x86_64-gnu", "bin", "python3.13"), cmd) }, "3.13.1"},
		} {
			os.Remove(cmd)
			tc.make()
			l := got(t, "3.12", dir, bin)
			if l.version != tc.version || len(l.releases) != 1 || (l.link != "") != (tc.version == "3.13.1") {
				t.Errorf("%s: %+v, want %q", tc.name, l, tc.version)
			}
		}
	})
	t.Run("no release", func(t *testing.T) {
		dir, bin, cmd := setup(t)
		// The minor link alone, and a link named as a release, are none.
		mustLink(t, filepath.Join(dir, "cpython-3.13.1-linux-x86_64-gnu"), filepath.Join(dir, "cpython-3.12-linux-x86_64-gnu"))
		mustLink(t, filepath.Join(dir, "cpython-3.13.1-linux-x86_64-gnu"), filepath.Join(dir, "cpython-3.12.1-linux-x86_64-gnu"))
		mustLink(t, filepath.Join(dir, "cpython-3.12-linux-x86_64-gnu", "bin", "python3.12"), cmd)
		if l := got(t, "3.12", dir, bin); len(l.releases) != 0 {
			t.Errorf("releases: %+v", l)
		}
		if l := got(t, "3.12", filepath.Join(dir, "missing"), bin); len(l.releases) != 0 {
			t.Errorf("no install directory: %+v", l)
		}
		if l := got(t, "3.12", filepath.Join(dir, ".gitignore"), bin); len(l.releases) != 0 {
			t.Errorf("a file for the install directory: %+v", l)
		}
	})
}

func uvPythonSame(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestUvPythonDrop(t *testing.T) {
	r := func(v string) cpythonRelease { return cpythonRelease{"cpython-" + v + "-linux-x86_64-gnu", v} }
	releases := []cpythonRelease{r("3.12.4"), r("3.12.5"), r("3.12.16")}
	for _, tc := range []struct {
		keep []string
		pin  string
		want []string
	}{
		{nil, "", []string{r("3.12.4").Name, r("3.12.5").Name, r("3.12.16").Name}},
		{nil, "3.12.5", []string{r("3.12.4").Name, r("3.12.16").Name}},
		{[]string{r("3.12.4").Name}, "", []string{r("3.12.5").Name, r("3.12.16").Name}},
		{[]string{r("3.12.4").Name}, "3.12.16", []string{r("3.12.5").Name}},
		{[]string{r("3.12.4").Name, r("3.12.5").Name}, "3.12.16", nil},
		// A release in keep stays, also when it is pinned.
		{[]string{r("3.12.16").Name}, "3.12.16", []string{r("3.12.4").Name, r("3.12.5").Name}},
	} {
		if got := uvPythonDrop(releases, tc.keep, tc.pin); !slices.Equal(got, tc.want) {
			t.Errorf("keep %v, pin %q: %v, want %v", tc.keep, tc.pin, got, tc.want)
		}
	}
	if got := uvPythonDrop(nil, nil, "3.12.4"); got != nil {
		t.Errorf("no releases: %v", got)
	}
}

func TestUvPythonRelink(t *testing.T) {
	var logs []string
	c := &resource.Ctx{Context: context.Background(), Log: func(m string) { logs = append(logs, m) }}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// The test's own user: the commands that change the link run as them.
	home := t.TempDir()
	sc := scope{User: u.Username, Owner: account{Name: u.Username, Home: home}}
	dir, _, bin := uvDirs(sc.User, home)
	r4, r5 := uvPythonRelease(t, dir, "3.12.4"), uvPythonRelease(t, dir, "3.12.5")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(bin, "python3.12")
	to4 := filepath.Join(dir, r4, "bin", "python3.12")
	to5 := filepath.Join(dir, r5, "bin", "python3.12")
	relink := func(link string) {
		t.Helper()
		if err := uvPythonRelink(c, sc, dir, bin, cmd, link); err != nil {
			t.Fatal(err)
		}
	}
	readlink := func(path string) string {
		t.Helper()
		target, err := os.Readlink(path)
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return target
	}

	// Pointed back where it was, from nothing or from another release.
	relink(to4)
	if got := readlink(cmd); got != to4 {
		t.Errorf("from nothing: %q", got)
	}
	os.Remove(cmd)
	mustLink(t, to5, cmd)
	relink(to4)
	if got := readlink(cmd); got != to4 {
		t.Errorf("from 3.12.5: %q", got)
	}
	if entries, _ := os.ReadDir(bin); len(entries) != 1 {
		t.Errorf("bin holds %v, want the command alone", entries)
	}
	relink(to4)

	// Something that is not uv's stays.
	os.Remove(cmd)
	mustLink(t, "/usr/bin/python3", cmd)
	relink(to4)
	relink("")
	if got := readlink(cmd); got != "/usr/bin/python3" {
		t.Errorf("a link not uv's: %q", got)
	}
	os.Remove(cmd)
	mustWrite(t, cmd, "mine", 0o755)
	relink(to4)
	relink("")
	if got := mustRead(t, cmd); got != "mine" {
		t.Errorf("a file: %q", got)
	}
	os.Remove(cmd)

	// A link that leads nowhere any more is not made, and is logged.
	mustLink(t, to5, cmd)
	gone := filepath.Join(dir, "cpython-3.12.3-linux-x86_64-gnu", "bin", "python3.12")
	relink(gone)
	if got := readlink(cmd); got != to5 || len(logs) != 1 || logs[0] != "leaving "+cmd+" as it is: "+gone+", where it pointed before, is gone" {
		t.Errorf("gone: %q, %q", got, logs)
	}

	// With no link, uv's goes, and nothing there is fine.
	relink("")
	if got := readlink(cmd); got != "" {
		t.Errorf("no link: %q", got)
	}
	relink("")

	// ~/.local/bin an absolute link to a directory of the user's elsewhere,
	// which uv follows: so does tend, there and back.
	if err := os.RemoveAll(bin); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	mustLink(t, elsewhere, bin)
	relink(to4)
	if got := readlink(filepath.Join(elsewhere, "python3.12")); got != to4 {
		t.Errorf("through ~/.local/bin elsewhere: %q", got)
	}
	relink("")
	if got := readlink(filepath.Join(elsewhere, "python3.12")); got != "" {
		t.Errorf("removed through ~/.local/bin elsewhere: %q", got)
	}
	relink("")
}

// uvPythonFake readies a fake uv that installs and uninstalls releases in
// home's uv directories as uv 0.14 does, for the test's own user, whom a
// fake getent gives home: an installed release is left as it is, unless
// --reinstall, and the command is linked with --force. It fails an install
// of a version listed in the file fail. It returns the run, the user, the
// uv directories, and the log of uv's arguments.
func uvPythonFake(t *testing.T) (c *resource.Ctx, me, dir, bin, argsLog, fail string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	accounts, tools := t.TempDir(), t.TempDir()
	// The user's own ids, so the links tend makes for them can be theirs.
	fakeTool(t, accounts, "getent", `[ "$1 $2" = "passwd `+u.Username+`" ] || exit 2
echo '`+u.Username+`:x:`+u.Uid+`:`+u.Gid+`::`+home+`:/bin/sh'
`)
	dir, _, bin = uvDirs(u.Username, home)
	fail = filepath.Join(tools, "fail")
	argsLog = fakeTool(t, tools, "uv", `py=`+dir+` bin=`+bin+`
newest() { ls "$py" | sed -n "s/^cpython-\($1\.[0-9]*\)-linux-x86_64-gnu$/\1/p" | sort -V | tail -n 1; }
minorlink() {
	n=$(newest "$1")
	if [ -n "$n" ]; then ln -sfn "$py/cpython-$n-linux-x86_64-gnu" "$py/cpython-$1-linux-x86_64-gnu"; else rm -f "$py/cpython-$1-linux-x86_64-gnu"; fi
}
shift 3
case "$1 $2" in
"python install")
	for v; do :; done
	grep -qxF "$v" `+fail+` 2>/dev/null && { echo "error: No download found for request: cpython-$v-linux-x86_64-gnu" >&2; exit 2; }
	case $v in
	*.*.*) rel=$v minor=${v%.*} target=$py/cpython-$v-linux-x86_64-gnu ;;
	*) rel=$(newest "$v"); rel=${rel:-$v.16} minor=$v target=$py/cpython-$v-linux-x86_64-gnu ;;
	esac
	case " $* " in *" --reinstall "*) rm -rf "$py/cpython-$rel-linux-x86_64-gnu" ;; esac
	if [ ! -d "$py/cpython-$rel-linux-x86_64-gnu" ]; then
		mkdir -p "$py/cpython-$rel-linux-x86_64-gnu/bin"
		: > "$py/cpython-$rel-linux-x86_64-gnu/bin/python$minor"
	fi
	minorlink "$minor"
	case " $* " in *" --force "*) mkdir -p "$bin"; ln -sfn "$target/bin/python$minor" "$bin/python$minor" ;; esac ;;
"python uninstall")
	shift 3
	for n; do rm -rf "$py/$n"; minorlink "$(echo "$n" | sed 's/^cpython-\(3\.[0-9]*\)\..*/\1/')"; done
	for l in "$bin"/python3.*; do [ -L "$l" ] && [ ! -e "$l" ] && rm -f "$l"; done ;;
esac
exit 0
`)
	onPath(t, accounts)
	onPath(t, tools)
	c = &resource.Ctx{Context: context.Background()}
	// uvVersion runs uv as root: the run already knows it.
	c.Keep("uv --version", func() (string, error) { return "0.14.0", nil })
	return c, u.Username, dir, bin, argsLog, fail
}

// uvPythonRan gives the arguments the fake uv ran with since the last
// call, a line a run, without its global flags.
func uvPythonRan(argsLog string) []string {
	b, _ := os.ReadFile(argsLog)
	os.Remove(argsLog)
	var out []string
	for l := range strings.Lines(string(b)) {
		out = append(out, strings.TrimPrefix(strings.TrimSuffix(l, "\n"), "--no-progress --color never "))
	}
	return out
}

func TestUvPythonOnAFakeUv(t *testing.T) {
	c, me, dir, bin, argsLog, fail := uvPythonFake(t)
	cmd := filepath.Join(bin, "python3.12")
	rel := func(v string) string { return "cpython-" + v + "-linux-x86_64-gnu" }
	ran := func() []string { return uvPythonRan(argsLog) }
	read := func(version string) (map[string]any, bool) {
		t.Helper()
		o, ok, err := UvPython.Read(c, &UvPythonSpec{Version: version, User: me})
		if err != nil {
			t.Fatal(err)
		}
		return o, ok
	}
	releases := func() []string {
		t.Helper()
		rs, err := cpythonReleases(dir, "3.12")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rs {
			out = append(out, r.Version)
		}
		return out
	}
	record := func(version string, own state.Ownership, d uvPythonData) *state.Record {
		spec, _ := json.Marshal(UvPythonSpec{Version: version, User: me})
		data, _ := json.Marshal(d)
		return &state.Record{Type: "uv_python", Spec: spec, Ownership: own, Data: data}
	}
	create := func(version string) (uvPythonData, error) {
		t.Helper()
		raw, _, err := UvPython.Create(c, &UvPythonSpec{Version: version, User: me})
		var d uvPythonData
		if raw != nil {
			if err := json.Unmarshal(raw, &d); err != nil {
				t.Fatal(err)
			}
		}
		return d, err
	}

	if _, ok := read("3.12.4"); ok {
		t.Fatal("Read before uv installed anything: exists")
	}

	// Created: installed, nothing recorded.
	d, err := create("3.12.4")
	if err != nil || d.Before != nil || d.Link != "" {
		t.Fatalf("create: %+v, %v", d, err)
	}
	if got, want := ran(), []string{"python install --no-cache --force 3.12.4"}; !slices.Equal(got, want) {
		t.Errorf("create ran %q, want %q", got, want)
	}
	if o, ok := read("3.12.4"); !ok || o["version"] != "3.12.4" {
		t.Errorf("Read after create: %v %v", o, ok)
	}

	// A pin moved: the new release, and the old one uninstalled.
	if err := UvPython.Update(c, &UvPythonSpec{Version: "3.12.5", User: me}, nil, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if got, want := ran(), []string{"python install --no-cache --force 3.12.5", "python uninstall --no-cache " + rel("3.12.4")}; !slices.Equal(got, want) {
		t.Errorf("update ran %q, want %q", got, want)
	}
	if got := releases(); !slices.Equal(got, []string{"3.12.5"}) {
		t.Errorf("releases %v", got)
	}
	// Any 3.12 release will do for "3.12".
	if o, ok := read("3.12"); !ok || o["version"] != "3.12" {
		t.Errorf("Read of 3.12: %v %v", o, ok)
	}
	// A missing command is repaired without uninstalling anything.
	os.Remove(cmd)
	if o, _ := read("3.12"); o["version"] != cmd+" is missing" {
		t.Errorf("Read without the command: %v", o)
	}
	if err := UvPython.Update(c, &UvPythonSpec{Version: "3.12", User: me}, nil, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if got, want := ran(), []string{"python install --no-cache --force 3.12"}; !slices.Equal(got, want) {
		t.Errorf("repair ran %q, want %q", got, want)
	}

	// Removing a created one uninstalls every release of the minor
	// version.
	if err := UvPython.Delete(c, record("3.12", state.Owned, uvPythonData{})); err != nil {
		t.Fatal(err)
	}
	if got, want := ran(), []string{"python uninstall --no-cache " + rel("3.12.5")}; !slices.Equal(got, want) {
		t.Errorf("delete ran %q, want %q", got, want)
	}
	if _, ok := read("3.12"); ok || len(releases()) != 0 {
		t.Errorf("after delete: %v", releases())
	}
	if _, err := os.Lstat(cmd); !os.IsNotExist(err) {
		t.Errorf("the command stays: %v", err)
	}
	// Nothing left to remove: nothing runs, so no uv is needed.
	if err := UvPython.Delete(c, record("3.12", state.Owned, uvPythonData{})); err != nil || ran() != nil {
		t.Errorf("delete again: %v", err)
	}

	// A version uv cannot install leaves nothing.
	mustWrite(t, fail, "3.12.99\n", 0o644)
	if _, err := create("3.12.99"); err == nil || !strings.Contains(err.Error(), "No download found") {
		t.Errorf("3.12.99: %v", err)
	}
	if len(releases()) != 0 {
		t.Errorf("after 3.12.99: %v", releases())
	}
	ran()

	// Adopted: what was there is recorded, and comes back at removal.
	c.Run(uvCmd(c, scope{User: me, Owner: account{Name: me}}, "python", "install", "--no-cache", "--force", "3.12.4"))
	ran()
	before := []string{rel("3.12.4")}
	link := filepath.Join(dir, rel("3.12.4"), "bin", "python3.12")
	d, err = create("3.12.5")
	if err != nil || !slices.Equal(d.Before, before) || d.Link != link {
		t.Fatalf("adopt: %+v, %v", d, err)
	}
	if got, want := ran(), []string{"python install --no-cache --force 3.12.5"}; !slices.Equal(got, want) {
		t.Errorf("adopt ran %q, want %q", got, want)
	}
	if got := releases(); !slices.Equal(got, []string{"3.12.4", "3.12.5"}) {
		t.Errorf("releases %v", got)
	}
	if err := UvPython.Delete(c, record("3.12.5", state.Adopted, d)); err != nil {
		t.Fatal(err)
	}
	if got, want := ran(), []string{"python uninstall --no-cache " + rel("3.12.5")}; !slices.Equal(got, want) {
		t.Errorf("restore ran %q, want %q", got, want)
	}
	if got, _ := os.Readlink(cmd); got != link || !slices.Equal(releases(), []string{"3.12.4"}) {
		t.Errorf("restored: %q, %v", got, releases())
	}

	// Adopted as it is: nothing runs.
	d, err = create("3.12")
	if err != nil || !slices.Equal(d.Before, before) || d.Link != link || ran() != nil {
		t.Fatalf("adopt unchanged: %+v, %v", d, err)
	}

	// A failed adoption puts back what was there.
	mustWrite(t, fail, "3.12.5\n", 0o644)
	if _, err := create("3.12.5"); err == nil || !strings.Contains(err.Error(), "No download found") {
		t.Errorf("failed adoption: %v", err)
	}
	if got, _ := os.Readlink(cmd); got != link || !slices.Equal(releases(), []string{"3.12.4"}) {
		t.Errorf("after the failed adoption: %q, %v", got, releases())
	}
	ran()

	// A command that is not uv's stops the install, and stays.
	os.Remove(cmd)
	mustWrite(t, cmd, "#!/bin/sh\necho mine\n", 0o755)
	if _, err := create("3.12.4"); err == nil || err.Error() != cmd+" exists and is not uv's: remove it" {
		t.Errorf("a file at the command: %v", err)
	}
	if got := mustRead(t, cmd); got != "#!/bin/sh\necho mine\n" || ran() != nil {
		t.Errorf("the file: %q", got)
	}
	os.Remove(cmd)

	// Removal with uv gone, when a release would go.
	var keep []string
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(p, "uv")); err != nil {
			keep = append(keep, p)
		}
	}
	t.Setenv("PATH", strings.Join(keep, string(os.PathListSeparator)))
	err = UvPython.Delete(c, record("3.12", state.Owned, uvPythonData{}))
	if want := `uv is needed to remove uv_python "3.12 (user ` + me + `)": remove it before uv (depends_on), or set lifecycle { on_remove = "forget" }`; err == nil || err.Error() != want {
		t.Errorf("delete without uv: %v", err)
	}
	// Nothing to uninstall needs no uv.
	if err := UvPython.Delete(c, record("3.12", state.Adopted, uvPythonData{Before: before})); err != nil {
		t.Errorf("delete without uv, nothing to uninstall: %v", err)
	}
	// And a create says what to do.
	if _, _, err := UvPython.Create(&resource.Ctx{Context: context.Background()}, &UvPythonSpec{Version: "3.13", User: me}); err == nil ||
		err.Error() != "uv is not installed: install it first, with an apt_package or dnf_package in depends_on" {
		t.Errorf("create without uv: %v", err)
	}
}

// TestUvPythonRepairsAndKeeps: on the fake uv, a release the command runs
// that lost its interpreter is reinstalled, and the releases uv tools run
// on stay when a pin moves and at removal.
func TestUvPythonRepairsAndKeeps(t *testing.T) {
	c, me, dir, bin, argsLog, _ := uvPythonFake(t)
	var logs []string
	c.Log = func(m string) { logs = append(logs, m) }
	cmd := filepath.Join(bin, "python3.12")
	tools := filepath.Join(filepath.Dir(dir), "tools")
	rel := func(v string) string { return "cpython-" + v + "-linux-x86_64-gnu" }
	interp := func(v string) string { return filepath.Join(dir, rel(v), "bin", "python3.12") }
	sc := scope{User: me, Owner: account{Name: me}}
	spec := func(version string) *UvPythonSpec { return &UvPythonSpec{Version: version, User: me} }
	read := func(version string) any {
		t.Helper()
		o, _, err := UvPython.Read(c, spec(version))
		if err != nil {
			t.Fatal(err)
		}
		return o["version"]
	}
	update := func(version string, want ...string) {
		t.Helper()
		if err := UvPython.Update(c, spec(version), nil, map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if got := uvPythonRan(argsLog); !slices.Equal(got, want) {
			t.Errorf("update to %s ran %q, want %q", version, got, want)
		}
	}
	releases := func() []string {
		t.Helper()
		rs, err := cpythonReleases(dir, "3.12")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rs {
			out = append(out, r.Version)
		}
		return out
	}
	tool := func(name, python string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(tools, name, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(python, filepath.Join(tools, name, "bin", "python")); err != nil {
			t.Fatal(err)
		}
	}
	created := func() *state.Record {
		spec, _ := json.Marshal(UvPythonSpec{Version: "3.12", User: me})
		return &state.Record{Type: "uv_python", Spec: spec, Ownership: state.Owned, Data: []byte("{}")}
	}

	// The pinned release lost its interpreter: --force alone would leave
	// it so.
	if _, _, err := UvPython.Create(c, spec("3.12.4")); err != nil {
		t.Fatal(err)
	}
	uvPythonRan(argsLog)
	os.Remove(interp("3.12.4"))
	if got := read("3.12.4"); got != cmd+" is broken" {
		t.Fatalf("Read: %v", got)
	}
	update("3.12.4", "python install --no-cache --reinstall 3.12.4", "python install --no-cache --force 3.12.4")
	if got := read("3.12.4"); got != "3.12.4" {
		t.Errorf("after the repair: %v", got)
	}
	if !slices.Contains(logs, "uv python install --reinstall 3.12.4 (user "+me+"): "+interp("3.12.4")+" is missing") {
		t.Errorf("logs: %q", logs)
	}

	// "3.12" runs the newest release, through the minor link: that one is
	// reinstalled, not the other.
	c.Run(uvCmd(c, sc, "python", "install", "--no-cache", "3.12.5"))
	c.Run(uvCmd(c, sc, "python", "install", "--no-cache", "--force", "3.12"))
	uvPythonRan(argsLog)
	os.Remove(interp("3.12.5"))
	if got := read("3.12"); got != cmd+" is broken" {
		t.Fatalf("Read: %v", got)
	}
	update("3.12", "python install --no-cache --reinstall 3.12.5", "python install --no-cache --force 3.12")
	if got := read("3.12"); got != "3.12" {
		t.Errorf("after the repair: %v", got)
	}

	// A tool on 3.12.4's own directory keeps it when the pin moves.
	tool("cowsay", interp("3.12.4"))
	logs = nil
	update("3.12.5", "python install --no-cache --force 3.12.5")
	if want := "keeping " + filepath.Join(dir, rel("3.12.4")) + ": uv tool cowsay needs it"; !slices.Contains(logs, want) {
		t.Errorf("logs %q, want %q", logs, want)
	}
	if got := releases(); !slices.Equal(got, []string{"3.12.4", "3.12.5"}) {
		t.Errorf("releases %v", got)
	}

	// Removed: cowsay keeps 3.12.4, and a tool on the minor link moves
	// to it as 3.12.5 goes.
	tool("pycowsay", filepath.Join(dir, "cpython-3.12-linux-x86_64-gnu", "bin", "python3.12"))
	if err := UvPython.Delete(c, created()); err != nil {
		t.Fatal(err)
	}
	if got, want := uvPythonRan(argsLog), []string{"python uninstall --no-cache " + rel("3.12.5")}; !slices.Equal(got, want) {
		t.Errorf("delete ran %q, want %q", got, want)
	}
	if got, _ := filepath.EvalSymlinks(filepath.Join(tools, "pycowsay", "bin", "python")); got != interp("3.12.4") {
		t.Errorf("pycowsay runs %q", got)
	}
	if _, err := os.Lstat(cmd); !os.IsNotExist(err) || !slices.Equal(releases(), []string{"3.12.4"}) {
		t.Errorf("after delete: the command %v, releases %v", err, releases())
	}

	// The tool on the minor link alone keeps the last release; no uv runs.
	os.RemoveAll(filepath.Join(tools, "cowsay"))
	logs = nil
	if err := UvPython.Delete(c, created()); err != nil {
		t.Fatal(err)
	}
	if got := uvPythonRan(argsLog); got != nil {
		t.Errorf("delete ran %q", got)
	}
	if want := "keeping " + filepath.Join(dir, rel("3.12.4")) + ": uv tool pycowsay needs it"; !slices.Equal(logs, []string{want}) || !slices.Equal(releases(), []string{"3.12.4"}) {
		t.Errorf("logs %q, releases %v", logs, releases())
	}
}

func TestUvPythonLinks(t *testing.T) {
	r := func(v string) cpythonRelease { return cpythonRelease{"cpython-" + v + "-linux-x86_64-gnu", v} }
	// In the install directory's order: 3.12.16 before 3.12.4.
	releases := []cpythonRelease{r("3.12.16"), r("3.12.4"), r("3.12.5")}
	for version, want := range map[string]string{"3.12": "3.12.16", "3.12.4": "3.12.4", "3.12.5": "3.12.5", "3.12.9": ""} {
		got, ok := uvPythonLinks(&UvPythonSpec{Version: version}, releases)
		if ok != (want != "") || got.Version != want {
			t.Errorf("%s: %+v %v, want %q", version, got, ok, want)
		}
	}
	if _, ok := uvPythonLinks(&UvPythonSpec{Version: "3.12"}, nil); ok {
		t.Error("no release links")
	}
}

func TestUvPythonTools(t *testing.T) {
	root := t.TempDir()
	dir, tools := filepath.Join(root, "python"), filepath.Join(root, "tools")
	for _, v := range []string{"3.12.4", "3.12.5", "3.13.1"} {
		uvPythonRelease(t, dir, v)
	}
	minorLink := filepath.Join(dir, "cpython-3.12-linux-x86_64-gnu")
	if err := os.Symlink(filepath.Join(dir, "cpython-3.12.5-linux-x86_64-gnu"), minorLink); err != nil {
		t.Fatal(err)
	}
	if got, err := uvPythonTools(dir, tools, "3.12"); err != nil || got != nil {
		t.Errorf("no tools directory: %v %v", got, err)
	}
	for name, python := range map[string]string{
		"minor":    filepath.Join(minorLink, "bin", "python3.12"),
		"release":  filepath.Join(dir, "cpython-3.12.4-linux-x86_64-gnu", "bin", "python3.12"),
		"relative": "../../../python/cpython-3.12.4-linux-x86_64-gnu/bin/python3.12",
		"other":    filepath.Join(dir, "cpython-3.13.1-linux-x86_64-gnu", "bin", "python3.13"),
		"system":   "/usr/bin/python3",
		"gone":     filepath.Join(dir, "cpython-3.12.1-linux-x86_64-gnu", "bin", "python3.12"),
		"nopython": "",
		"notalink": "-",
	} {
		bin := filepath.Join(tools, name, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		switch python {
		case "":
		case "-":
			mustWrite(t, filepath.Join(bin, "python"), "#!/bin/sh\n", 0o755)
		default:
			if err := os.Symlink(python, filepath.Join(bin, "python")); err != nil {
				t.Fatal(err)
			}
		}
	}
	mustWrite(t, filepath.Join(tools, ".lock"), "", 0o644)
	got, err := uvPythonTools(dir, tools, "3.12")
	want := []uvPythonTool{
		{name: "minor", release: "cpython-3.12.5-linux-x86_64-gnu", minor: true},
		{name: "relative", release: "cpython-3.12.4-linux-x86_64-gnu"},
		{name: "release", release: "cpython-3.12.4-linux-x86_64-gnu"},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("tools: %+v %v, want %+v", got, err, want)
	}
}

func TestUvPythonSpare(t *testing.T) {
	r := func(v string) cpythonRelease { return cpythonRelease{"cpython-" + v + "-linux-x86_64-gnu", v} }
	n := func(v string) string { return r(v).Name }
	releases := []cpythonRelease{r("3.12.4"), r("3.12.5")}
	direct := func(tool, v string) uvPythonTool { return uvPythonTool{name: tool, release: n(v)} }
	minor := func(tool, v string) uvPythonTool { return uvPythonTool{name: tool, release: n(v), minor: true} }
	for _, tc := range []struct {
		name  string
		drop  []string
		tools []uvPythonTool
		rest  []string
		kept  map[string][]string
	}{
		{"no tools", []string{n("3.12.4"), n("3.12.5")}, nil, []string{n("3.12.4"), n("3.12.5")}, map[string][]string{}},
		{"on a release", []string{n("3.12.4"), n("3.12.5")}, []uvPythonTool{direct("a", "3.12.4")},
			[]string{n("3.12.5")}, map[string][]string{n("3.12.4"): {"a"}}},
		{"two on a release", []string{n("3.12.4")}, []uvPythonTool{direct("a", "3.12.4"), direct("c", "3.12.4")},
			nil, map[string][]string{n("3.12.4"): {"a", "c"}}},
		{"on a release that stays", []string{n("3.12.4")}, []uvPythonTool{direct("a", "3.12.5")},
			[]string{n("3.12.4")}, map[string][]string{}},
		{"on the minor link, nothing stays", []string{n("3.12.4"), n("3.12.5")}, []uvPythonTool{minor("b", "3.12.5")},
			[]string{n("3.12.4")}, map[string][]string{n("3.12.5"): {"b"}}},
		{"on the minor link, a release stays", []string{n("3.12.5")}, []uvPythonTool{minor("b", "3.12.5")},
			[]string{n("3.12.5")}, map[string][]string{}},
		{"on the minor link, a release kept for another", []string{n("3.12.4"), n("3.12.5")}, []uvPythonTool{direct("a", "3.12.4"), minor("b", "3.12.5")},
			[]string{n("3.12.5")}, map[string][]string{n("3.12.4"): {"a"}}},
	} {
		rest, kept := uvPythonSpare(releases, tc.drop, tc.tools)
		if !slices.Equal(rest, tc.rest) || !uvPythonSame(kept, tc.kept) {
			t.Errorf("%s: rest %v, kept %v; want %v, %v", tc.name, rest, kept, tc.rest, tc.kept)
		}
	}
}

func TestUvPythonCheckUv(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	c.Keep("uv --version", func() (string, error) { return "0.7.22", nil })
	if err := uvPythonCheckUv(c); err == nil || err.Error() != "uv 0.7.22 is too old: uv_python needs 0.8 or later" {
		t.Errorf("0.7.22: %v", err)
	}
	for _, v := range []string{"0.8.0", "0.12.7", "0.13.14", "0.14.0", "1.0.0"} {
		c := &resource.Ctx{Context: context.Background()}
		c.Keep("uv --version", func() (string, error) { return v, nil })
		if err := uvPythonCheckUv(c); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
}
