package resources

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestPep503(t *testing.T) {
	for in, want := range map[string]string{
		"requests":          "requests",
		"Junit-XML":         "junit-xml",
		"typing_extensions": "typing-extensions",
		"PyYAML":            "pyyaml",
		"zope.interface":    "zope-interface",
		"a-_.-b":            "a-b",
		"A__B..C--D":        "a-b-c-d",
	} {
		if got := pep503(in); got != want {
			t.Errorf("pep503(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckPyName(t *testing.T) {
	for _, ok := range []string{"requests", "Junit-XML", "zope.interface", "typing_extensions", "PyYAML", "a", "1", "a.b-c_d"} {
		if err := checkPyName("name", ok); err != nil {
			t.Errorf("checkPyName(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "x-", ".x", "x.", "_x", "requests[socks]", "bottle==0.11",
		"django>1.11.0,<1.12.0", "djan=+-~!@#$go>1.11.1,<1.11.3", "a,b", "a b", "six @ file:///x", "café"} {
		want := "name " + strconv.Quote(bad) + ` must be a Python package name, such as "requests"`
		if err := checkPyName("name", bad); err == nil || err.Error() != want {
			t.Errorf("checkPyName(%q) = %v, want %s", bad, err, want)
		}
	}
	if err := checkPyName("inject", "a b"); err == nil || err.Error() != `inject "a b" must be a Python package name, such as "requests"` {
		t.Errorf("attr not named: %v", err)
	}
}

func TestCheckPyVersion(t *testing.T) {
	for _, ok := range []string{"2.32.3", "0.0.1a2", "1!2.0", "2.9.0.post0", "1.0.dev3", "2.1.0+cpu", "1.0rc1",
		"2024.1.15", "0", "1.0b2.post3.dev4", "1.0+ubuntu.1", "0.0.0.2", "1.0a1.post1.dev1+a", "1.0+0", "1.0+abc.0x7.10", "1.0+007abc"} {
		if err := checkPyVersion(ok); err != nil {
			t.Errorf("checkPyVersion(%q): %v", ok, err)
		}
	}
	const msg = ` must be one exact version in PEP 440's normal form, as pip list shows it, such as "2.32.3", "1.0rc1" or "2024.1.15"`
	for bad, hint := range map[string]string{
		"":                  "",
		"<100,!=1.0,>0.0.0": "",
		"1.0-alpha2":        "",
		"v1.0":              "",
		">=1.0":             "",
		"1.0.0-rc1":         "",
		"1.0RC1":            "",
		"1.0c1":             "",
		"1.0.post":          "",
		"2.1.0+CPU":         "",
		"1.*":               "",
		" 1.0":              "",
		"2024.01.15":        "2024.1.15",
		"0.0.0.02":          "0.0.0.2",
		"01.0":              "1.0",
		"1.0rc01":           "1.0rc1",
		"1.0.post007.dev00": "1.0.post7.dev0",
		"01!1.0":            "1!1.0",
		"2024.01.15-alpha":  "",
		"0.0.0.02.x":        "",
		"1.0+local.007":     "1.0+local.7",
		"00":                "0",
		"2.32.3 ":           "",
	} {
		err := checkPyVersion(bad)
		want := "version " + strconv.Quote(bad) + msg
		if hint != "" {
			want += ": write it as " + strconv.Quote(hint)
		}
		if err == nil || err.Error() != want {
			t.Errorf("checkPyVersion(%q) = %v, want %s", bad, err, want)
		}
	}
}

// TestPyVersionMatches: == as PEP 440 and the installers take it.
func TestPyVersionMatches(t *testing.T) {
	for _, tc := range []struct {
		want, have string
		match      bool
	}{
		{"0.0.0.2", "0.0.0.2", true},
		{"0.0.0.2.0", "0.0.0.2", true},
		{"0.14", "0.14.0", true},
		{"0.14.0.0", "0.14", true},
		{"0", "0.0", true},
		{"1.0", "1.0.1", false},
		{"1.1", "1.10", false},
		{"10.0", "1.0", false},
		{"1.20", "1.2", false},
		{"1.0rc1", "1.0.0rc1", true},
		{"1.0rc1", "1.0", false},
		{"1.0", "1.0rc1", false},
		{"1.0.post1", "1.0.0.post1", true},
		{"1.0.post1", "1.0", false},
		{"1.0.dev0", "1.0", false},
		{"1!1.0", "1!1.0.0", true},
		{"1!1.0", "1.0", false},
		{"1.0", "1!1.0", false},
		// A local label: ignored on have when want has none.
		{"2.1.0", "2.1.0+cpu", true},
		{"2.1", "2.1.0+cpu", true},
		{"2.1.0+cpu", "2.1.0", false},
		{"2.1.0+cpu", "2.1+cpu", true},
		{"2.1.0+cpu", "2.1.0+cu121", false},
		{"1.0+1", "1.0+1.0", false},
		// have not in normal form: only the same string matches.
		{"1.0", "1.0-1", false},
		{"1.0", "01.0", false},
	} {
		if got := pyVersionMatches(tc.want, tc.have); got != tc.match {
			t.Errorf("pyVersionMatches(%q, %q) = %v, want %v", tc.want, tc.have, got, tc.match)
		}
	}
}

func TestCheckExtras(t *testing.T) {
	for _, tc := range []struct {
		in, want []string
	}{
		{nil, nil},
		{[]string{}, nil},
		{[]string{"Socks", "socks"}, []string{"socks"}},
		{[]string{"socks", "brotli"}, []string{"brotli", "socks"}},
		{[]string{"Foo_Bar", "foo.bar", "foo-bar", "a"}, []string{"a", "foo-bar"}},
	} {
		got, err := checkExtras(tc.in)
		if err != nil || !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("checkExtras(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range [][]string{{""}, {"socks", "a b"}, {"[socks]"}, {"-x"}} {
		if _, err := checkExtras(bad); err == nil || !strings.HasPrefix(err.Error(), "extras ") {
			t.Errorf("checkExtras(%q) = %v", bad, err)
		}
	}
}

func TestCheckSource(t *testing.T) {
	for _, ok := range []string{
		"/opt/w/six-1.16.0-py2.py3-none-any.whl",
		"/opt/w x/app.tar.gz",
		"/srv/project",
		"https://files.example.com/app.whl",
		"http://h/x.whl",
		"file:///opt/w/app.whl",
		"git+https://github.com/org/app@v1.2.0",
		"git+ssh://git@github.com/o/r",
		"git+ssh://git@github.com/o/r.git@v1#egg=r",
		"ssh://git@host/o/r",
	} {
		if err := checkSource(ok); err != nil {
			t.Errorf("checkSource(%q): %v", ok, err)
		}
	}
	const form = ` must be an absolute path or a URL; write git@host:org/repo as git+ssh://git@host/org/repo`
	const creds = ` holds credentials, which plans, state and logs would show: put them in the tool's configuration (pip.conf, uv.toml, ~/.netrc) with a sensitive file`
	for bad, want := range map[string]string{
		"x.whl":                                `source "x.whl"` + form,
		"./x.whl":                              `source "./x.whl"` + form,
		"git@github.com:o/r.git":               `source "git@github.com:o/r.git"` + form,
		"copier @ git@github.com:o/copier.git": `source "copier @ git@github.com:o/copier.git"` + form,
		"HTTPS://h/x.whl":                      `source "HTTPS://h/x.whl"` + form,
		"https://h/a b.whl":                    `source "https://h/a b.whl"` + form,
		"https://":                             `source "https://"` + form,
		"https://h/%zz":                        `source "https://h/%zz"` + form,
		"/opt/../x":                            `source: path "/opt/../x" is not clean; write "/x"`,
		"/opt/w/":                              `source: path "/opt/w/" is not clean; write "/opt/w"`,
		"https://u:t@h/x.whl":                  `source "https://u:t@h/x.whl"` + creds,
		"git+https://ghp_x@github.com/o/r":     `source "git+https://ghp_x@github.com/o/r"` + creds,
		"http://token@h/x.whl":                 `source "http://token@h/x.whl"` + creds,
		"git+ssh://git:pw@host/o/r":            `source "git+ssh://git:pw@host/o/r"` + creds,
		"ftp://u:p@h/x.whl":                    `source "ftp://u:p@h/x.whl"` + creds,
	} {
		if err := checkSource(bad); err == nil || err.Error() != want {
			t.Errorf("checkSource(%q) = %v, want %s", bad, err, want)
		}
	}
}

func TestPyRequirement(t *testing.T) {
	for _, tc := range []struct {
		name            string
		extras          []string
		version, source string
		want            string
	}{
		{"six", nil, "", "", "six"},
		{"six", nil, "1.17.0", "", "six==1.17.0"},
		{"urllib3", []string{"brotli", "socks"}, "2.2.3", "", "urllib3[brotli,socks]==2.2.3"},
		{"six", nil, "", "/opt/w/six.whl", "six @ file:///opt/w/six.whl"},
		{"six", nil, "1.16.0", "/opt/w/six.whl", "six @ file:///opt/w/six.whl"},
		{"six", nil, "", "/opt/w x/six#1.whl", "six @ file:///opt/w%20x/six%231.whl"},
		{"app", []string{"cli"}, "1.2.0", "git+https://github.com/org/app@v1.2.0", "app[cli] @ git+https://github.com/org/app@v1.2.0"},
	} {
		if got := pyRequirement(tc.name, tc.extras, tc.version, tc.source); got != tc.want {
			t.Errorf("pyRequirement(%q, %q, %q, %q) = %q, want %q", tc.name, tc.extras, tc.version, tc.source, got, tc.want)
		}
	}
}

func TestParsePyvenvCfg(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name, content string
		want          pyvenv
	}{
		{"stdlib 3.6", "home = /usr/bin\ninclude-system-site-packages = false\nversion = 3.6.8\n",
			pyvenv{"/usr/bin", "3.6", false, ""}},
		{"stdlib 3.9", "home = /usr/bin\ninclude-system-site-packages = true\nversion = 3.9.25\n",
			pyvenv{"/usr/bin", "3.9", true, ""}},
		{"stdlib 3.12", "home = /usr/sbin\ninclude-system-site-packages = false\nversion = 3.12.3\nexecutable = /usr/bin/python3.12\ncommand = /usr/sbin/python3 -m venv /opt/app venv\n",
			pyvenv{"/usr/sbin", "3.12", false, "/usr/bin/python3.12"}},
		{"uv", "home = /usr/local/bin\nimplementation = CPython\nuv = 0.14.0\nversion_info = 3.13\ninclude-system-site-packages = false\n",
			pyvenv{"/usr/local/bin", "3.13", false, ""}},
		{"uv with a patch release", "home = /opt/uv/python/cpython-3.13.1-linux-x86_64-gnu/bin\nversion_info = 3.13.1\n",
			pyvenv{"/opt/uv/python/cpython-3.13.1-linux-x86_64-gnu/bin", "3.13", true, ""}},
		{"virtualenv", "home = /usr/bin\nimplementation = CPython\nversion_info = 3.12.3.final.0\nvirtualenv = 20.25.0\ninclude-system-site-packages = false\nbase-prefix = /usr\nbase-exec-prefix = /usr\nbase-executable = /usr/bin/python3.12\n",
			pyvenv{"/usr/bin", "3.12", false, ""}},
		{"version wins over version_info", "home=/a\nversion_info=3.11.2\nversion=3.12.1\n", pyvenv{"/a", "3.12", true, ""}},
		{"include TRUE", "home = /usr/bin\nversion = 3.12.3\ninclude-system-site-packages = TRUE\n", pyvenv{"/usr/bin", "3.12", true, ""}},
		{"include yes is false", "home = /usr/bin\nversion = 3.12.3\ninclude-system-site-packages = yes\n", pyvenv{"/usr/bin", "3.12", false, ""}},
		{"include absent", "home = /usr/bin\nversion = 3.12.3\n", pyvenv{"/usr/bin", "3.12", true, ""}},
		{"keys in any case, blanks, CRLF, last wins, lines without =",
			"# comment\r\n  HOME  =  /opt/py bin  \r\nVersion = 3.10.0\r\nhome = /usr/bin\r\ngarbage\r\nInclude-System-Site-Packages=False\r\n",
			pyvenv{"/usr/bin", "3.10", false, ""}},
		{"value with =", "home = /a=b\nversion = 3.12.3\n", pyvenv{"/a=b", "3.12", true, ""}},
		{"no final newline", "home = /usr/bin\nversion = 3.12.3", pyvenv{"/usr/bin", "3.12", true, ""}},
	} {
		got, err := parsePyvenvCfg(write("pyvenv.cfg", tc.content))
		if err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	for content, want := range map[string]string{
		"version = 3.12.3\n":                 "no home",
		"home = /usr/bin\n":                  "no Python version",
		"home = /usr/bin\nversion = 3\n":     "no Python version",
		"home = /usr/bin\nversion = x.y\n":   "no Python version",
		"home = /usr/bin\nversion = 3.x.1\n": "no Python version",
		"home = /usr/bin\nversion =\n":       "no Python version",
		"":                                   "no home",
	} {
		p := write("bad.cfg", content)
		if _, err := parsePyvenvCfg(p); err == nil || err.Error() != p+": "+want {
			t.Errorf("%q: %v, want %s", content, err, want)
		}
	}

	missing := filepath.Join(dir, "missing", "pyvenv.cfg")
	if _, err := parsePyvenvCfg(missing); !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Errorf("missing file: %v", err)
	}
	dangling := filepath.Join(dir, "dangling.cfg")
	if err := os.Symlink(missing, dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := parsePyvenvCfg(dangling); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("dangling link: %v", err)
	}
	if _, err := parsePyvenvCfg(dir); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("directory: %v", err)
	}
}

func TestParseProbe(t *testing.T) {
	for out, want := range map[string][2]string{
		"3.12\n/usr/bin\n":     {"3.12", "/usr/bin"},
		"3.6\n/usr/bin":        {"3.6", "/usr/bin"},
		"3.10\n/opt/py bin/\n": {"3.10", "/opt/py bin"},
	} {
		v, home, err := parseProbe("python3", out)
		if err != nil || v != want[0] || home != want[1] {
			t.Errorf("parseProbe(%q) = %q, %q, %v; want %q", out, v, home, err, want)
		}
	}
	for _, out := range []string{"", "3.12\n", "3.12", "x.y\n/usr/bin\n", "3.12.1\n/usr/bin\n", "3\n/usr/bin\n",
		"3.12\nbin\n", "3.12\n\n", "hello\n3.12\n/usr/bin\n", "3.12\n/usr/bin\nextra\n"} {
		_, _, err := parseProbe("python3.12", out)
		if want := "python3.12 printed " + strconv.Quote(out) + ", not its version"; err == nil || err.Error() != want {
			t.Errorf("parseProbe(%q) = %v, want %s", out, err, want)
		}
	}
}

// TestProbeLines: venvProbeScript's output, the interpreter's file last.
func TestProbeLines(t *testing.T) {
	lines, err := probeLines("python3.14t", "3.14\n/usr/sbin\n/usr/bin/python3.14t\n", 3)
	if err != nil || strings.Join(lines, " ") != "3.14 /usr/sbin /usr/bin/python3.14t" {
		t.Errorf("got %q, %v", lines, err)
	}
	for _, out := range []string{"3.14\n/usr/sbin\n", "3.14\n/usr/sbin\npython3.14t\n", "3.14\n/usr/sbin\n/usr/bin/python3.14t\nx\n"} {
		if _, err := probeLines("python3.14t", out, 3); err == nil || err.Error() != "python3.14t printed "+strconv.Quote(out)+", not its version" {
			t.Errorf("probeLines(%q) = %v", out, err)
		}
	}
}

// fakePython writes a script named name in dir that prints version and
// home as probeScript would, then its own path as venvProbeScript would,
// after checking it was called with -I -c.
func fakePython(t *testing.T, dir, name, version, home string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	script := "#!/bin/sh\n[ \"$1\" = -I ] && [ \"$2\" = -c ] || { echo \"bad args: $*\" >&2; exit 2; }\necho " + version + "\necho '" + home + "'\ncase \"$3\" in *realpath*) echo \"$0\";; esac\necho 'a warning' >&2\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbePython(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	real := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.Symlink(real, home); err != nil {
		t.Fatal(err)
	}
	fake := fakePython(t, dir, "python3.99", "3.99", home)
	onPath(t, dir)

	// Through PATH and by path; the home with its links resolved, and the
	// warning on stderr not read.
	for _, python := range []string{"python3.99", fake} {
		v, h, exe, err := probeInterpreter(c, python, me.Username)
		if err != nil || v != "3.99" || h != real || exe != fake {
			t.Errorf("probeInterpreter(%s) = %q, %q, %q, %v; want 3.99 %s %s", python, v, h, exe, err, real, fake)
		}
		if v, err := probePython(c, python, me.Username); err != nil || v != "3.99" {
			t.Errorf("probePython(%s) = %q, %v", python, v, err)
		}
	}
	// A home that does not resolve is returned as printed.
	gone := fakePython(t, dir, "python-gone", "3.98", "/nonexistent/tend/bin")
	if _, h, _, err := probeInterpreter(c, gone, me.Username); err != nil || h != "/nonexistent/tend/bin" {
		t.Errorf("unresolved home = %q, %v", h, err)
	}

	for _, python := range []string{"python-tend-missing", filepath.Join(dir, "missing", "python3")} {
		if _, err := probePython(c, python, me.Username); !resource.CommandMissing(err) {
			t.Errorf("missing %s: %v is not CommandMissing", python, err)
		}
	}
	if _, err := probePython(c, "python3.99", "tend-no-such-user"); !resource.UserMissing(err) {
		t.Errorf("missing user: %v is not UserMissing", err)
	}

	bad := filepath.Join(dir, "python-bad")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho Python 2.7.18\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := probePython(c, bad, me.Username); err == nil || err.Error() != bad+` printed "Python 2.7.18\n", not its version` {
		t.Errorf("bad output: %v", err)
	}
	failing := filepath.Join(dir, "python-fails")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'Unknown option: -I' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if _, err := probePython(c, failing, me.Username); !errors.As(err, &exit) || !strings.Contains(err.Error(), "Unknown option: -I") {
		t.Errorf("failing interpreter: %v", err)
	}
}

// TestCheckApplePython: macOS's python3 counts as missing without the tools that
// it starts, and only that one.
func TestCheckApplePython(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	c := &resource.Ctx{Context: context.Background()}
	dir, tools := t.TempDir(), t.TempDir()
	onPath(t, dir)
	selected := func(script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "xcode-select"), []byte("#!/bin/sh\n[ \"$*\" = -p ] || exit 9\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	check := func(goos, python string, missing bool) {
		t.Helper()
		if err := checkApplePython(c, goos, python, me.Username); resource.CommandMissing(err) != missing || !missing && err != nil {
			t.Errorf("%s on %s: %v", python, goos, err)
		}
	}
	selected("echo 'xcode-select: error: unable to get active developer directory' >&2; exit 2")
	check("darwin", applePython, true)
	check("darwin", "/opt/homebrew/bin/python3", false)
	check("linux", applePython, false)
	fakePython(t, dir, "python3", "3.14", "/")
	check("darwin", "python3", false) // another one, first on PATH
	// The directory is gone, as after an upgrade of macOS; then it is there.
	selected("echo " + tools)
	check("darwin", applePython, true)
	mkTree(t, tools, "usr/bin/python3")
	check("darwin", applePython, false)
	if err := checkApplePython(c, "darwin", "python3", "tend-no-such-user"); err != nil {
		t.Errorf("no such user: %v", err)
	}
}

// TestProbeRealPython runs the probe on the machine's python3, when it has one.
func TestProbeRealPython(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("PYTHONHOME", "/nonexistent") // -I ignores it
	v, home, exe, err := probeInterpreter(&resource.Ctx{Context: context.Background()}, python, me.Username)
	if err != nil {
		t.Fatal(err)
	}
	if python == "/usr/bin/python3" && runtime.GOOS == "darwin" {
		// Apple's only starts the one of the selected developer tools.
		out, err := exec.Command("/usr/bin/xcrun", "--find", "python3").Output()
		must(t, err)
		python = strings.TrimSpace(string(out))
	}
	real, _ := filepath.EvalSymlinks(python)
	if _, ok := majorMinor(v); !ok || !filepath.IsAbs(home) || exe != real {
		t.Errorf("probe of %s = %q, %q, %q; want the file %s", python, v, home, exe, real)
	}
}

// TestParseDirectURL: the files that pip 26.3 and uv 0.14 write.
func TestParseDirectURL(t *testing.T) {
	for content, want := range map[string]string{
		`{"archive_info": {"hash": "sha256=4a7a", "hashes": {"sha256": "4a7a"}}, "url": "file:///srv/x-1.0-py3-none-any.whl"}`:                          "/srv/x-1.0-py3-none-any.whl",
		`{"url":"file:///srv/my%20wheels/x-1.0.tar.gz","archive_info":{}}`:                                                                              "/srv/my wheels/x-1.0.tar.gz",
		`{"dir_info": {}, "url": "file:///srv/x"}`:                                                                                                      "/srv/x",
		`{"url":"file:///srv/x","dir_info":{"editable":true}}`:                                                                                          "/srv/x",
		`{"archive_info": {}, "url": "https://example.org/x-1.0-py3-none-any.whl"}`:                                                                     "https://example.org/x-1.0-py3-none-any.whl",
		`{"url":"https://example.org/x.tar.gz","archive_info":{},"subdirectory":"sub/dir"}`:                                                             "https://example.org/x.tar.gz#subdirectory=sub/dir",
		`{"url": "https://github.com/org/x", "vcs_info": {"commit_id": "987c", "vcs": "git"}}`:                                                          "git+https://github.com/org/x",
		`{"url":"file:///srv/x","vcs_info":{"vcs":"git","commit_id":"ca1b","requested_revision":"v1"}}`:                                                 "git+file:///srv/x@v1",
		`{"subdirectory": "sub/dir", "url": "ssh://git@github.com/org/x", "vcs_info": {"commit_id": "987c", "requested_revision": "v2", "vcs": "git"}}`: "git+ssh://git@github.com/org/x@v2#subdirectory=sub/dir",
	} {
		if got, err := parseDirectURL(content); err != nil || got != want {
			t.Errorf("parseDirectURL(%s) = %q, %v; want %q", content, got, err, want)
		}
	}
	if _, err := parseDirectURL("{"); err == nil {
		t.Error("a broken file is read")
	}
}

func TestRedactSource(t *testing.T) {
	for source, want := range map[string]string{
		"/srv/x-1.0-py3-none-any.whl":                       "/srv/x-1.0-py3-none-any.whl",
		"git+https://github.com/org/x@v1":                   "git+https://github.com/org/x@v1",
		"git+ssh://git@github.com/org/x@v1#subdirectory=a":  "git+ssh://git@github.com/org/x@v1#subdirectory=a",
		"git+https://t0ken@github.com/org/x@v1":             "git+https://****@github.com/org/x@v1",
		"https://alice:s3cret@example.org/x.whl?sig=s3cret": "https://alice:****@example.org/x.whl?****",
	} {
		if got := redactSource(source); got != want {
			t.Errorf("redactSource(%q) = %q, want %q", source, got, want)
		}
	}
}
