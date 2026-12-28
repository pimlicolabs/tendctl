package resources

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestPipPackageSpecNormalize(t *testing.T) {
	ok := []struct {
		in   PipPackageSpec
		want PipPackageSpec
	}{
		{PipPackageSpec{Venv: "/srv/app/venv", Name: "Junit-XML"},
			PipPackageSpec{Venv: "/srv/app/venv", Name: "junit-xml", Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "zope.interface", Installer: "uv"},
			PipPackageSpec{Venv: "/v", Name: "zope-interface", Installer: "uv"}},
		{PipPackageSpec{Venv: "/v", Name: "typing_extensions"},
			PipPackageSpec{Venv: "/v", Name: "typing-extensions", Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "PyYAML", Version: "6.0.2"},
			PipPackageSpec{Venv: "/v", Name: "pyyaml", Version: "6.0.2", Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "urllib3", Extras: []string{"Socks", "socks", "brotli"}},
			PipPackageSpec{Venv: "/v", Name: "urllib3", Extras: []string{"brotli", "socks"}, Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "six", Extras: []string{}},
			PipPackageSpec{Venv: "/v", Name: "six", Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "six", Source: "/opt/w/six 1.whl"},
			PipPackageSpec{Venv: "/v", Name: "six", Source: "/opt/w/six 1.whl", Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "app", Source: "git+ssh://git@github.com/o/r"},
			PipPackageSpec{Venv: "/v", Name: "app", Source: "git+ssh://git@github.com/o/r", Installer: "pip"}},
		{PipPackageSpec{Venv: "/v", Name: "app", Source: "https://example.com/app-1.0.tar.gz"},
			PipPackageSpec{Venv: "/v", Name: "app", Source: "https://example.com/app-1.0.tar.gz", Installer: "pip"}},
	}
	for _, v := range []string{"2.32.3", "0.0.1a2", "1!2.0", "2.9.0.post0", "1.0.dev3", "2.1.0+cpu"} {
		ok = append(ok, struct{ in, want PipPackageSpec }{
			PipPackageSpec{Venv: "/v", Name: "x", Version: v},
			PipPackageSpec{Venv: "/v", Name: "x", Version: v, Installer: "pip"},
		})
	}
	for _, c := range ok {
		s := c.in
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", c.in, err)
			continue
		}
		if s.Venv != c.want.Venv || s.Name != c.want.Name || s.Version != c.want.Version || !slices.Equal(s.Extras, c.want.Extras) ||
			s.Source != c.want.Source || s.Installer != c.want.Installer {
			t.Errorf("%+v normalized to %+v, want %+v", c.in, s, c.want)
		}
	}

	bad := []struct {
		s    PipPackageSpec
		want string
	}{
		{PipPackageSpec{Venv: "venv", Name: "x"}, `venv: path "venv" must be absolute`},
		{PipPackageSpec{Venv: "/srv/app/../venv", Name: "x"}, `venv: path "/srv/app/../venv" is not clean`},
		{PipPackageSpec{Venv: "/v", Name: ""}, `name "" must be a Python package name, such as "requests": put extras in extras and the version in version`},
		{PipPackageSpec{Venv: "/v", Name: "-x"}, `name "-x" must be a Python package name`},
		{PipPackageSpec{Venv: "/v", Name: "requests[socks]"}, `put extras in extras and the version in version`},
		{PipPackageSpec{Venv: "/v", Name: "bottle==0.11"}, `name "bottle==0.11" must be`},
		{PipPackageSpec{Venv: "/v", Name: "django>1.11.0,<1.12.0"}, `must be a Python package name`},
		{PipPackageSpec{Venv: "/v", Name: "djan=+-~!@#$go>1.11.1,<1.11.3"}, `must be a Python package name`},
		{PipPackageSpec{Venv: "/v", Name: "a,b"}, `name "a,b" must be`},
		{PipPackageSpec{Venv: "/v", Name: "copier @ git@github.com:o/r"}, `must be a Python package name`},
		{PipPackageSpec{Venv: "/v", Name: "x", Version: "<100,!=1.0,>0.0.0"}, `version "<100,!=1.0,>0.0.0" must be one exact version`},
		{PipPackageSpec{Venv: "/v", Name: "x", Version: "1.0-alpha2"}, `version "1.0-alpha2" must be one exact version`},
		{PipPackageSpec{Venv: "/v", Name: "x", Version: "2024.01.15"}, `: write it as "2024.1.15"`},
		{PipPackageSpec{Venv: "/v", Name: "x", Version: "v1.0"}, `version "v1.0" must be one exact version`},
		{PipPackageSpec{Venv: "/v", Name: "x", Extras: []string{"socks", "a b"}}, `extras "a b" must be a Python package name`},
		{PipPackageSpec{Venv: "/v", Name: "x", Source: "x.whl"}, `source "x.whl" must be an absolute path or a URL`},
		{PipPackageSpec{Venv: "/v", Name: "x", Source: "/opt/../x"}, `source: path "/opt/../x" is not clean`},
		{PipPackageSpec{Venv: "/v", Name: "x", Source: "git@github.com:o/r.git"}, `write git@host:org/repo as git+ssh://git@host/org/repo`},
		{PipPackageSpec{Venv: "/v", Name: "x", Source: "https://u:t@h/x.whl"}, `source holds a password or token`},
		{PipPackageSpec{Venv: "/v", Name: "x", Source: "git+https://ghp_x@github.com/o/r"}, `source holds a password or token`},
		{PipPackageSpec{Venv: "/v", Name: "x", Installer: "pipx"}, `installer "pipx" must be "pip" or "uv"`},
	}
	for _, c := range bad {
		s := c.s
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.s, err, c.want)
		}
	}
}

func TestPipPackageID(t *testing.T) {
	s := PipPackageSpec{Venv: "/srv/app/venv", Name: "PyYAML"}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if got := (pipImpl{}).ID(&s); got != "/srv/app/venv: pyyaml" {
		t.Errorf("ID = %q", got)
	}
}

func TestParsePipList(t *testing.T) {
	for name, c := range map[string]struct {
		out  string
		want []pipDist
	}{
		// pip 9.0.3 (EL8's Python 3.6), pip 24, and uv, which prints
		// compact JSON and a newline after [].
		"pip 9":  {`[{"name": "pip", "version": "9.0.3"}, {"name": "setuptools", "version": "39.2.0"}]`, []pipDist{{"pip", "9.0.3"}, {"setuptools", "39.2.0"}}},
		"pip 24": {`[{"name": "pip", "version": "24.0"}, {"name": "PySocks", "version": "1.7.1"}, {"name": "my-app", "version": "1.0", "editable_project_location": "/src/app"}]` + "\n", []pipDist{{"pip", "24.0"}, {"PySocks", "1.7.1"}, {"my-app", "1.0"}}},
		"uv":     {`[{"name":"urllib3","version":"2.2.3"}]` + "\n", []pipDist{{"urllib3", "2.2.3"}}},
		"empty":  {"[]\n\n", []pipDist{}},
	} {
		got, err := parsePipList(c.out)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, %v; want %v", name, got, err, c.want)
		}
	}
	if _, err := parsePipList("Package Version\n------- -------\n"); err == nil || !strings.Contains(err.Error(), "read the package list") {
		t.Errorf("columns: %v", err)
	}
	l := []pipDist{{"PySocks", "1.7.1"}, {"typing_extensions", "4.12.2"}, {"Junit.XML", "1.9"}}
	for name, want := range map[string]string{"pysocks": "1.7.1", "typing-extensions": "4.12.2", "junit-xml": "1.9"} {
		if d, ok := findDist(l, name); !ok || d.Version != want {
			t.Errorf("findDist(%s) = %v, %v", name, d, ok)
		}
	}
	if d, ok := findDist(l, "six"); ok {
		t.Errorf("findDist(six) = %v", d)
	}
}

func TestParseRequiredBy(t *testing.T) {
	for out, want := range map[string][]string{
		"Name: six\nVersion: 1.16.0\nRequires: \nRequired-by: python-dateutil\n":     {"python-dateutil"},
		"Name: six\nRequires: \nRequired-by: junit-xml, python-dateutil\n":           {"junit-xml", "python-dateutil"},
		"Name: pysocks\nVersion: 1.7.1\nLocation: /v/lib\nRequires:\nRequired-by:\n": nil,
		"Name: six\nRequired-by: \n": nil,
	} {
		if got, known := parseRequiredBy(out); !known || !slices.Equal(got, want) {
			t.Errorf("parseRequiredBy(%q) = %q, %v, want %q", out, got, known, want)
		}
	}
	// pip 9 (EL8's Python 3.6) prints no Required-by: it cannot tell.
	if got, known := parseRequiredBy("Name: six\nVersion: 1.16.0\nLocation: /v/lib/python3.6/site-packages\nRequires: \n"); known || got != nil {
		t.Errorf("pip 9: %q, %v", got, known)
	}
}

func TestParseDists(t *testing.T) {
	got, known, err := parseDists(`[{"name": "PySocks", "requires": []}, {"name": "urllib3", "requires": ["h2<5,>=4; extra == 'h2'"]}]` + "\n")
	if err != nil || !known || len(got) != 2 || got[1].Name != "urllib3" || !slices.Equal(got[1].Requires, []string{"h2<5,>=4; extra == 'h2'"}) {
		t.Errorf("dists: %+v %v %v", got, known, err)
	}
	if got, known, err := parseDists("[]\n"); err != nil || !known || len(got) != 0 {
		t.Errorf("none: %+v %v %v", got, known, err)
	}
	// Python 3.6 and 3.7 have no importlib.metadata.
	if got, known, err := parseDists("null\n"); err != nil || known || got != nil {
		t.Errorf("null: %+v %v %v", got, known, err)
	}
	if _, _, err := parseDists("Traceback"); err == nil || !strings.Contains(err.Error(), "read the installed distributions") {
		t.Errorf("garbage: %v", err)
	}
}

func TestExtrasNeeding(t *testing.T) {
	dists := []pyDist{
		// urllib3 2.2.3's, as importlib.metadata gives them.
		{"urllib3", []string{
			"brotli>=1.0.9; (platform_python_implementation == 'CPython') and extra == 'brotli'",
			"brotlicffi>=0.8.0; (platform_python_implementation != 'CPython') and extra == 'brotli'",
			"h2<5,>=4; extra == 'h2'",
			"pysocks!=1.5.7,<2.0,>=1.5.6; extra == 'socks'",
			"zstandard>=0.18.0; extra == 'zstd'",
		}},
		// Base requirements are pip show's: not counted here.
		{"python-dateutil", []string{"six>=1.5"}},
		{"requests", []string{"PySocks (!=1.5.7,>=1.5.6) ; extra == \"socks\"", "six; extra == \"Old_Six\" or extra == \"all\"", "certifi>=2017.4.17"}},
		// A package's own extras do not keep it.
		{"six", []string{"six[x]; extra == 'all'"}},
		{"Zope.Interface", []string{"Six; python_version < '3' and extra == 'compat'"}},
		// Again, from lib after lib64 on EL: counted once.
		{"urllib3", []string{"pysocks!=1.5.7,<2.0,>=1.5.6; extra == 'socks'", "six; extra == 'later'"}},
	}
	for name, want := range map[string][]string{
		"pysocks":    {"requests[socks]", "urllib3[socks]"},
		"brotli":     {"urllib3[brotli]"},
		"brotlicffi": {"urllib3[brotli]"},
		"six":        {"Zope.Interface[compat]", "requests[all,old-six]"},
		"certifi":    nil,
		"urllib3":    nil,
	} {
		if got := extrasNeeding(dists, name); !slices.Equal(got, want) {
			t.Errorf("extrasNeeding(%s) = %q, want %q", name, got, want)
		}
	}
}

func TestPipAdded(t *testing.T) {
	before := []pipDist{{"pip", "24.0"}, {"six", "1.16.0"}, {"Junit-XML", "1.9"}}
	after := []pipDist{{"pip", "24.0"}, {"python_dateutil", "2.9.0.post0"}, {"six", "1.17.0"}, {"junit_xml", "1.9"}, {"PySocks", "1.7.1"}}
	if added := pipAdded(before, after); !slices.Equal(added, []string{"python-dateutil", "pysocks"}) {
		t.Errorf("pipAdded = %q", added)
	}
	if added := pipAdded(before, before[:2]); added != nil {
		t.Errorf("removed: %q", added)
	}
}

func TestOldPipError(t *testing.T) {
	const add = `pip 21.3.1 in /v cannot check extras (pip install --dry-run needs 22.2): add a pip_package for pip, version "24.3.1" or later, that this one depends on`
	for python, want := range map[string]string{
		"3.9":  add,
		"3.8":  add,
		"3.12": add,
		"3.6":  `pip 21.3.1 in /v cannot check extras (pip install --dry-run needs 22.2), and its Python 3.6 cannot run pip 24.3.1: make the venv with Python 3.8 or later, such as python3.12`,
		"3.7":  `pip 21.3.1 in /v cannot check extras (pip install --dry-run needs 22.2), and its Python 3.7 cannot run pip 24.3.1: make the venv with Python 3.8 or later, such as python3.12`,
	} {
		if got := oldPipError("21.3.1", "/v", python).Error(); got != want {
			t.Errorf("Python %s: %s", python, got)
		}
	}
}

func TestPipCanDryRun(t *testing.T) {
	for v, want := range map[string]bool{"9.0.3": false, "21.3.1": false, "22.0.2": false, "22.1.2": false,
		"22.2": true, "22.2.2": true, "23.2.1": true, "24.0": true, "26.1.2": true, "": false} {
		if got := pipCanDryRun(v); got != want {
			t.Errorf("pipCanDryRun(%q) = %v", v, got)
		}
	}
}

func TestPipCommands(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	pip := pipVenv{path: "/srv/v", python: "/srv/v/bin/python", installer: "pip", sc: scope{User: "app", Owner: account{Name: "app"}}}
	uv := pip
	uv.installer = "uv"

	got := pip.command(c, true, "list", "--format", "json")
	want := resource.Command{Name: "/srv/v/bin/python", Args: []string{"-I", "-m", "pip", "list", "--format", "json"}, User: "app",
		Env: []string{"PIP_DISABLE_PIP_VERSION_CHECK=1", "PIP_NO_INPUT=1", "PIP_CONFIG_FILE=/dev/null"}}
	if !sameCommand(got, want) {
		t.Errorf("pip read: %+v", got)
	}
	got = pip.command(c, false, "install", "-q", "six==1.16.0")
	want = resource.Command{Name: "/srv/v/bin/python", Args: []string{"-I", "-m", "pip", "install", "-q", "six==1.16.0"}, User: "app",
		Env: []string{"PIP_DISABLE_PIP_VERSION_CHECK=1", "PIP_NO_INPUT=1"}}
	if !sameCommand(got, want) {
		t.Errorf("pip install: %+v", got)
	}
	// uv as the owner, never with every user's directories: the venv's
	// Python, and --no-config for reads.
	got = uv.command(c, true, "install", "--dry-run", "--offline", "--no-index", "urllib3[socks]")
	want = resource.Command{Name: "uv", User: "app", Args: []string{"--no-progress", "--color", "never",
		"pip", "install", "--no-config", "--python", "/srv/v/bin/python", "--dry-run", "--offline", "--no-index", "urllib3[socks]"}}
	if !sameCommand(got, want) {
		t.Errorf("uv read: %+v", got)
	}
	got = uv.command(c, false, "uninstall", "six")
	want = resource.Command{Name: "uv", User: "app", Args: []string{"--no-progress", "--color", "never",
		"pip", "uninstall", "--python", "/srv/v/bin/python", "six"}}
	if !sameCommand(got, want) {
		t.Errorf("uv uninstall: %+v", got)
	}
	root := uv
	root.sc = scope{User: "root", Owner: account{Name: "root"}}
	if got := root.command(c, false, "install", "six"); got.User != "root" || len(got.Env) != 0 {
		t.Errorf("uv as root: %+v", got)
	}

	// uv copies files into the venv, rather than hardlinking its cache's.
	if got := installArgs("uv", "--reinstall-package", "six", "--no-deps"); !slices.Equal(got, []string{"--link-mode", "copy", "--reinstall-package", "six", "--no-deps"}) {
		t.Errorf("uv install: %q", got)
	}
	if got := installArgs("pip", "--no-deps"); !slices.Equal(got, []string{"-q", "--no-deps"}) {
		t.Errorf("pip install: %q", got)
	}
	// A reinstall, and an install from a source, build what the source
	// holds now, not a wheel the installer's cache kept.
	if got := reinstallArgs("pip", "six"); !slices.Equal(got, []string{"--force-reinstall", "--no-deps", "--no-cache-dir"}) {
		t.Errorf("pip reinstall: %q", got)
	}
	if got := reinstallArgs("uv", "six"); !slices.Equal(got, []string{"--reinstall-package", "six", "--no-deps", "--no-cache"}) {
		t.Errorf("uv reinstall: %q", got)
	}
	for _, c := range []struct {
		s    PipPackageSpec
		want []string
	}{
		{PipPackageSpec{Name: "six", Installer: "pip"}, nil},
		{PipPackageSpec{Name: "six", Installer: "uv", Version: "1.16.0"}, nil},
		{PipPackageSpec{Name: "app", Installer: "pip", Source: "/opt/w/app-1.0.tar.gz"}, []string{"--no-cache-dir"}},
		{PipPackageSpec{Name: "app", Installer: "uv", Source: "https://example.com/app-1.0.tar.gz"}, []string{"--no-cache"}},
	} {
		if got := sourceArgs(&c.s); !slices.Equal(got, c.want) {
			t.Errorf("sourceArgs(%+v) = %q, want %q", c.s, got, c.want)
		}
	}
	for _, c := range []struct {
		s         PipPackageSpec
		installed string
		want      string
	}{
		{PipPackageSpec{Name: "six"}, "1.16.0", "six==1.16.0"},
		{PipPackageSpec{Name: "six", Version: "1.17.0"}, "1.16.0", "six==1.17.0"},
		{PipPackageSpec{Name: "urllib3", Extras: []string{"socks"}}, "2.2.3", "urllib3[socks]==2.2.3"},
		{PipPackageSpec{Name: "six", Source: "/opt/w/six.whl"}, "1.16.0", "six @ file:///opt/w/six.whl"},
	} {
		if got := reinstallRequirement(&c.s, c.installed); got != c.want {
			t.Errorf("reinstallRequirement(%+v, %s) = %q, want %q", c.s, c.installed, got, c.want)
		}
	}
}

// What is as the spec wants it in current but not in the venv is ignored:
// it stays as it is there.
func TestPipKeep(t *testing.T) {
	s := PipPackageSpec{Name: "urllib3", Version: "2.2.2", Extras: []string{"socks"}, Source: "/w/urllib3.whl"}
	with := func(version, source string, extras ...string) PipPackageSpec {
		return PipPackageSpec{Name: "urllib3", Version: version, Source: source, Extras: extras}
	}
	byHand := pipState{dist: pipDist{Version: "2.2.3"}, exists: true}
	met := pipState{dist: pipDist{Version: "2.2.2+local"}, exists: true, extrasMet: true}
	for _, c := range []struct {
		what    string
		st      pipState
		current pipObserved
		want    PipPackageSpec
	}{
		{"nothing ignored", byHand, pipObserved{Version: "2.2.3"}, s},
		{"version ignored", byHand, pipObserved{Version: "2.2.2"}, with("2.2.3", "", "socks")},
		{"extras ignored", byHand, pipObserved{Version: "2.2.3", Extras: s.Extras}, with("2.2.2", "/w/urllib3.whl")},
		{"converged", met, pipObserved{Version: "2.2.2", Extras: s.Extras}, s},
	} {
		if got := c.st.keep(&s, c.current); !reflect.DeepEqual(*got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.what, *got, c.want)
		}
	}
}

func sameCommand(a, b resource.Command) bool {
	return a.Name == b.Name && slices.Equal(a.Args, b.Args) && slices.Equal(a.Env, b.Env) && a.User == b.User && a.Dir == b.Dir && a.Stdin == b.Stdin
}

// fakeVenv makes a venv whose bin/python is a fake pip: list prints
// <dir>/list.json; an install takes the next file of <dir>/installs as the
// new list (none: unchanged) and prints <dir>/install.out; the extras'
// dry run exits with <dir>/dry.rc; show prints the next file of
// <dir>/shows, else <dir>/show.txt; uninstall takes the next file of
// <dir>/gones, else <dir>/gone.json, as the new list. As Python, it prints
// <dir>/dists.json for pyDistsScript, <dir>/direct_url.json, if it is there, for
// directURLScript and <dir>/probe.txt for probeScript.
// It returns the venv and the log of the arguments it ran with.
func fakeVenv(t *testing.T) (venv, dir, args string) {
	t.Helper()
	venv = filepath.Join(t.TempDir(), "venv")
	dir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(venv, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(venv, "pyvenv.cfg"), "home = /usr/bin\nversion = 3.12.3\n")
	writeTestFile(t, filepath.Join(dir, "list.json"), "[]")
	writeTestFile(t, filepath.Join(dir, "dists.json"), "[]\n")
	writeTestFile(t, filepath.Join(dir, "probe.txt"), "3.12\n/usr/bin\n")
	for _, queue := range []string{"installs", "shows", "gones"} {
		if err := os.MkdirAll(filepath.Join(dir, queue), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	args = fakeTool(t, filepath.Join(venv, "bin"), "python", `d=`+dir+`
case "$*" in
"-I -m pip list --format json") cat $d/list.json ;;
"-I -m pip install -q --dry-run --no-index "*) exit $(cat $d/dry.rc 2>/dev/null || echo 0) ;;
"-I -m pip install "*)
  f=$(ls $d/installs | head -n 1)
  if [ -n "$f" ]; then mv $d/installs/$f $d/list.json; fi
  cat $d/install.out 2>/dev/null; exit 0 ;;
"-I -m pip show "*)
  f=$(ls $d/shows | head -n 1)
  if [ -n "$f" ]; then cat $d/shows/$f; rm $d/shows/$f; else cat $d/show.txt; fi ;;
"-I -m pip uninstall -y "*)
  f=$(ls $d/gones | head -n 1)
  if [ -n "$f" ]; then mv $d/gones/$f $d/list.json; else cp $d/gone.json $d/list.json; fi ;;
"-I -c import json"*) cat $d/dists.json ;;
"-I -c import os, re, sys"*) cat $d/direct_url.json 2>/dev/null || true ;;
"-I -c import os,sys"*) cat $d/probe.txt ;;
*) echo "unexpected: $*" >&2; exit 3 ;;
esac
`)
	return venv, dir, args
}

// pipRan is the fake's argument log, without the lists and the probes of
// its Python's version, which every operation but Desired runs: what was
// installed, shown or uninstalled, "dists" for pyDistsScript and "origin" for
// directURLScript.
func pipRan(t *testing.T, args string) []string {
	t.Helper()
	b, err := os.ReadFile(args)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		switch {
		case l == "-I -m pip list --format json", !strings.HasPrefix(l, "-I "), strings.HasPrefix(l, "-I -c import os,sys"):
		case strings.HasPrefix(l, "-I -c import json"):
			out = append(out, "dists")
		case strings.HasPrefix(l, "-I -c import os, re, sys"):
			out = append(out, "origin")
		default:
			out = append(out, strings.TrimPrefix(l, "-I -m pip "))
		}
	}
	os.Remove(args)
	return out
}

func TestPipPackageWithFakePip(t *testing.T) {
	var logs []string
	c := &resource.Ctx{Context: context.Background(), Log: func(m string) { logs = append(logs, m) }}
	venv, dir, args := fakeVenv(t)
	spec := func(s PipPackageSpec) *PipPackageSpec {
		if s.Venv == "" {
			s.Venv = venv
		}
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	list := func(json string) { writeTestFile(t, filepath.Join(dir, "list.json"), json) }
	installs := func(lists ...string) {
		for i, l := range lists {
			writeTestFile(t, filepath.Join(dir, "installs", string(rune('a'+i))+".json"), l)
		}
	}
	const (
		none    = `[{"name": "pip", "version": "24.0"}]`
		six16   = `[{"name": "pip", "version": "24.0"}, {"name": "six", "version": "1.16.0"}]`
		six17   = `[{"name": "pip", "version": "24.0"}, {"name": "six", "version": "1.17.0"}]`
		oldPip  = `[{"name": "pip", "version": "21.3.1"}, {"name": "urllib3", "version": "2.2.3"}]`
		urllib3 = `[{"name": "pip", "version": "24.0"}, {"name": "PySocks", "version": "1.7.1"}, {"name": "urllib3", "version": "2.2.3"}]`
	)

	// Absent: not installed, and not a venv or a broken one, where
	// nothing runs.
	s := spec(PipPackageSpec{Name: "Six", Version: "1.16.0"})
	list(none)
	if _, ok, err := PipPackage.Read(c, s); ok || err != nil {
		t.Fatalf("not installed: %v, %v", ok, err)
	}
	pipRan(t, args)
	if _, ok, err := PipPackage.Read(c, spec(PipPackageSpec{Venv: filepath.Join(dir, "nothing"), Name: "six"})); ok || err != nil {
		t.Fatalf("no venv: %v, %v", ok, err)
	}
	broken := filepath.Join(t.TempDir(), "venv")
	os.MkdirAll(filepath.Join(broken, "bin"), 0o755)
	writeTestFile(t, filepath.Join(broken, "pyvenv.cfg"), "home = /gone\n")
	os.Symlink("/gone/python3", filepath.Join(broken, "bin", "python"))
	if _, ok, err := PipPackage.Read(c, &PipPackageSpec{Venv: broken, Name: "six", Installer: "pip"}); ok || err != nil {
		t.Fatalf("dangling python: %v, %v", ok, err)
	}
	if _, _, err := PipPackage.Create(c, spec(PipPackageSpec{Venv: filepath.Join(dir, "nothing"), Name: "six"})); err == nil ||
		err.Error() != filepath.Join(dir, "nothing")+" is not a virtual environment (no pyvenv.cfg): create it with python_venv" {
		t.Fatalf("create without a venv: %v", err)
	}
	if got := pipRan(t, args); got != nil {
		t.Fatalf("ran %q", got)
	}

	// Create: install, then check.
	installs(six16)
	if _, before, err := PipPackage.Create(c, s); err != nil || before != nil {
		t.Fatalf("create: %v %v", before, err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q six==1.16.0"}) {
		t.Fatalf("create ran %q", got)
	}
	if o, ok, err := PipPackage.Read(c, s); !ok || err != nil || o["version"] != "1.16.0" {
		t.Fatalf("read: %v %v %v", o, ok, err)
	}
	// A version is matched as == does: 1.16 is the 1.16.0 installed, read
	// as the spec writes it, and an install of it passes the check.
	padded := spec(PipPackageSpec{Name: "six", Version: "1.16"})
	if o, ok, err := PipPackage.Read(c, padded); !ok || err != nil || o["version"] != "1.16" {
		t.Fatalf("read 1.16: %v %v %v", o, ok, err)
	}
	if o, ok, err := PipPackage.Read(c, spec(PipPackageSpec{Name: "six", Version: "1.17"})); !ok || err != nil || o["version"] != "1.16.0" {
		t.Fatalf("read 1.17: %v %v %v", o, ok, err)
	}
	if _, before, err := PipPackage.Create(c, padded); err != nil || before == nil {
		t.Fatalf("adopt 1.16: %v %v", before, err)
	}
	if got := pipRan(t, args); got != nil {
		t.Fatalf("adopt 1.16 ran %q", got)
	}
	list(none)
	installs(six16)
	if _, before, err := PipPackage.Create(c, padded); err != nil || before != nil {
		t.Fatalf("create 1.16: %v %v", before, err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q six==1.16"}) {
		t.Fatalf("create 1.16 ran %q", got)
	}

	// Removed: pip show first; a package others need stays.
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: six\nRequired-by: python-dateutil\n")
	logs = nil
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show six"}) || !slices.Contains(logs, "keeping six in "+venv+": python-dateutil needs it") {
		t.Fatalf("kept: ran %q, logged %q", got, logs)
	}
	// Nothing needs it, also through extras: uninstalled. An extra of
	// another package that requires another one does not count.
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: six\nRequired-by: \n")
	writeTestFile(t, filepath.Join(dir, "gone.json"), none)
	writeTestFile(t, filepath.Join(dir, "dists.json"), `[{"name": "six", "requires": []}, {"name": "urllib3", "requires": ["pysocks!=1.5.7,<2.0,>=1.5.6; extra == 'socks'"]}]`)
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show six", "dists", "uninstall -y six"}) {
		t.Fatalf("delete ran %q", got)
	}
	// Required-by leaves out extras: what one needs stays.
	list(urllib3)
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: PySocks\nRequired-by: \n")
	logs = nil
	if err := (pipImpl{}).Delete(c, spec(PipPackageSpec{Name: "PySocks"}), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show pysocks", "dists"}) || !slices.Contains(logs, "keeping pysocks in "+venv+": urllib3[socks] needs it") {
		t.Fatalf("kept for extras: ran %q, logged %q", got, logs)
	}
	// A Python without importlib.metadata (3.6, 3.7) cannot tell: kept.
	writeTestFile(t, filepath.Join(dir, "dists.json"), "null\n")
	logs = nil
	if err := (pipImpl{}).Delete(c, spec(PipPackageSpec{Name: "PySocks"}), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show pysocks", "dists"}) ||
		!slices.Contains(logs, "keeping pysocks in "+venv+": its Python cannot tell what extras need it (importlib.metadata comes with Python 3.8)") {
		t.Fatalf("old Python: ran %q, logged %q", got, logs)
	}
	writeTestFile(t, filepath.Join(dir, "dists.json"), "[]\n")
	// A pip that cannot tell what needs it (pip 9) keeps it.
	list(`[{"name": "pip", "version": "9.0.3"}, {"name": "six", "version": "1.16.0"}]`)
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: six\nVersion: 1.16.0\nRequires: \n")
	logs = nil
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show six"}) || !slices.Contains(logs, "keeping six in "+venv+": pip 9.0.3 cannot tell what needs it (pip show says from pip 10 on)") {
		t.Fatalf("pip 9: ran %q, logged %q", got, logs)
	}
	list(none)
	// Gone already: nothing.
	if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil || pipRan(t, args) != nil {
		t.Fatalf("delete again: %v", err)
	}

	// A source of another version: the error, and the package uninstalled.
	src := spec(PipPackageSpec{Name: "six", Version: "1.16.0", Source: "/opt/w/six-1.17.0-py2.py3-none-any.whl"})
	installs(six17)
	_, _, err := PipPackage.Create(c, src)
	if err == nil || err.Error() != "/opt/w/six-1.17.0-py2.py3-none-any.whl installed six 1.17.0, not version 1.16.0" {
		t.Fatalf("source of another version: %v", err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q --no-cache-dir six @ file:///opt/w/six-1.17.0-py2.py3-none-any.whl", "uninstall -y six"}) {
		t.Fatalf("failed create ran %q", got)
	}
	// The dependencies it brought go too; a version it changed stays.
	list(six16)
	installs(`[{"name": "pip", "version": "24.0"}, {"name": "python-dateutil", "version": "2.9.0.post0"}, {"name": "six", "version": "1.17.0"}]`)
	writeTestFile(t, filepath.Join(dir, "gone.json"), `[{"name": "pip", "version": "24.0"}, {"name": "six", "version": "1.17.0"}]`)
	dateutil := spec(PipPackageSpec{Name: "python-dateutil", Version: "2.8.2", Source: "/opt/w/python_dateutil-2.9.0.post0-py2.py3-none-any.whl"})
	if _, _, err := PipPackage.Create(c, dateutil); err == nil || err.Error() != "/opt/w/python_dateutil-2.9.0.post0-py2.py3-none-any.whl installed python-dateutil 2.9.0.post0, not version 2.8.2" {
		t.Fatalf("source of another version, with dependencies: %v", err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q --no-cache-dir python-dateutil @ file:///opt/w/python_dateutil-2.9.0.post0-py2.py3-none-any.whl",
		"uninstall -y python-dateutil"}) {
		t.Fatalf("failed create with dependencies ran %q", got)
	}
	writeTestFile(t, filepath.Join(dir, "gone.json"), none)

	// Adopted at another version: installed at the spec's. Removal
	// uninstalls it.
	list(six16)
	s17 := spec(PipPackageSpec{Name: "six", Version: "1.17.0"})
	installs(six17)
	if raw, before, err := PipPackage.Create(c, s17); err != nil || before == nil || string(raw) != "{}" {
		t.Fatalf("adopt: %s %v %v", raw, before, err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q six==1.17.0"}) {
		t.Fatalf("adopt ran %q", got)
	}
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: six\nRequired-by: \n")
	if err := (pipImpl{}).Delete(c, s17, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show six", "dists", "uninstall -y six"}) {
		t.Fatalf("delete of an adopted one ran %q", got)
	}
	// An adoption that fails uninstalls nothing: the package was there.
	list(six17)
	installs(`[{"name": "pip", "version": "24.0"}, {"name": "six", "version": "1.18.0"}]`)
	src18 := spec(PipPackageSpec{Name: "six", Version: "1.16.0", Source: "/opt/w/six-1.18.0-py2.py3-none-any.whl"})
	if _, _, err := PipPackage.Create(c, src18); err == nil || err.Error() != "/opt/w/six-1.18.0-py2.py3-none-any.whl installed six 1.18.0, not version 1.16.0" {
		t.Fatalf("failed adopt: %v", err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q --no-cache-dir six @ file:///opt/w/six-1.18.0-py2.py3-none-any.whl"}) {
		t.Fatalf("failed adopt ran %q", got)
	}
	list(six17)

	// The pip that other pip_package resources run stays, until none does;
	// uv needs none.
	pip := spec(PipPackageSpec{Name: "pip"})
	uvOne := spec(PipPackageSpec{Name: "x", Installer: "uv"})
	c.Declared = map[string]any{"a": s17, "b": uvOne}
	logs = nil
	if err := (pipImpl{}).Delete(c, pip, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); got != nil || !slices.Equal(logs, []string{"keeping pip in " + venv + ": other pip_package resources run it"}) {
		t.Fatalf("pip in use: ran %q, logged %q", got, logs)
	}
	c.Declared = map[string]any{"b": uvOne, "c": spec(PipPackageSpec{Venv: "/other", Name: "x"})}
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: pip\nRequired-by: \n")
	if err := (pipImpl{}).Delete(c, pip, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show pip", "dists", "uninstall -y pip"}) {
		t.Fatalf("pip not in use: ran %q", got)
	}
	list(six17)

	// A trigger reinstalls the installed version alone, built anew.
	if err := (pipImpl{}).Trigger(c, spec(PipPackageSpec{Name: "six"})); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"origin", "install -q --force-reinstall --no-deps --no-cache-dir six==1.17.0"}) {
		t.Fatalf("trigger ran %q", got)
	}
	// One that a person installed from elsewhere is not taken from the index,
	// also with another version set, unless source says where from.
	direct := filepath.Join(dir, "direct_url.json")
	writeTestFile(t, direct, `{"url": "https://t0ken@github.com/org/six", "vcs_info": {"vcs": "git", "commit_id": "987c", "requested_revision": "v1"}}`)
	for _, version := range []string{"", "1.16.0", "1.17.0"} {
		err := (pipImpl{}).Trigger(c, spec(PipPackageSpec{Name: "six", Version: version}))
		if err == nil || err.Error() != "six was installed from git+https://****@github.com/org/six@v1, which a reinstall by tend would replace with the package of that name on the index: set source, or uninstall it first" {
			t.Fatalf("trigger, version %q: %v", version, err)
		}
		if got := pipRan(t, args); !slices.Equal(got, []string{"origin"}) {
			t.Fatalf("trigger, version %q ran %q", version, got)
		}
	}
	if err := (pipImpl{}).Trigger(c, spec(PipPackageSpec{Name: "six", Source: "git+https://github.com/org/six@v1"})); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q --force-reinstall --no-deps --no-cache-dir six @ git+https://github.com/org/six@v1"}) {
		t.Fatalf("trigger with a source ran %q", got)
	}
	os.Remove(direct)
	// Gone, as from a rebuilt venv: installed with its dependencies.
	list(none)
	installs(six16)
	if err := (pipImpl{}).Trigger(c, spec(PipPackageSpec{Name: "six"})); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q --no-cache-dir six"}) {
		t.Fatalf("trigger on a missing package ran %q", got)
	}

	// Extras: checked by a dry run; met, then not.
	list(urllib3)
	ext := spec(PipPackageSpec{Name: "urllib3", Extras: []string{"socks"}})
	if o, ok, err := PipPackage.Read(c, ext); !ok || err != nil || o["extras"] == nil {
		t.Fatalf("extras met: %v %v %v", o, ok, err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"install -q --dry-run --no-index urllib3[socks]"}) {
		t.Fatalf("dry run %q", got)
	}
	writeTestFile(t, filepath.Join(dir, "dry.rc"), "1")
	if o, ok, err := PipPackage.Read(c, ext); !ok || err != nil || o["extras"] != nil {
		t.Fatalf("extras missing: %v %v %v", o, ok, err)
	}
	pipRan(t, args)
	// pip below 22.2 cannot check them: shown missing, and a create or an
	// update fails with the hint before installing anything.
	list(`[{"name": "pip", "version": "21.3.1"}]`)
	_, _, err = PipPackage.Create(c, ext)
	if err == nil || err.Error() != `pip 21.3.1 in `+venv+` cannot check extras (pip install --dry-run needs 22.2): add a pip_package for pip, version "24.3.1" or later, that this one depends on` {
		t.Fatalf("old pip: %v", err)
	}
	if got := pipRan(t, args); got != nil {
		t.Fatalf("old pip ran %q", got)
	}
	// On Python 3.6, whose last pip is 21.3.1, the hint is a newer Python.
	list(oldPip)
	writeTestFile(t, filepath.Join(dir, "probe.txt"), "3.6\n/usr/bin\n")
	writeTestFile(t, filepath.Join(venv, "pyvenv.cfg"), "home = /usr/bin\nversion = 3.6.8\n")
	err = (pipImpl{}).Update(c, ext, pipObserved{}, struct{}{})
	if err == nil || err.Error() != `pip 21.3.1 in `+venv+` cannot check extras (pip install --dry-run needs 22.2), and its Python 3.6 cannot run pip 24.3.1: make the venv with Python 3.8 or later, such as python3.12` {
		t.Fatalf("old pip on Python 3.6: %v", err)
	}
	if got := pipRan(t, args); got != nil {
		t.Fatalf("old pip on Python 3.6 ran %q", got)
	}
	writeTestFile(t, filepath.Join(dir, "probe.txt"), "3.12\n/usr/bin\n")
	writeTestFile(t, filepath.Join(venv, "pyvenv.cfg"), "home = /usr/bin\nversion = 3.12.3\n")

	// pip's ERROR: lines on a success are logged.
	logs = nil
	list(none)
	installs(six16)
	writeTestFile(t, filepath.Join(dir, "install.out"), "ERROR: pip's dependency resolver does not currently take into account all the packages that are installed.\nx 1.0 requires six<1.10, but you have six 1.16.0 which is incompatible.\n")
	if _, _, err := PipPackage.Create(c, spec(PipPackageSpec{Name: "six"})); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(logs, "ERROR: pip's dependency resolver does not currently take into account all the packages that are installed.\nx 1.0 requires six<1.10, but you have six 1.16.0 which is incompatible.") {
		t.Fatalf("logs: %q", logs)
	}
}

// queue writes files into the fake's queue dir, to be taken in order.
func queue(t *testing.T, dir string, files ...string) {
	t.Helper()
	for i, f := range files {
		writeTestFile(t, filepath.Join(dir, string(rune('a'+i))+".txt"), f)
	}
}

// TestPipPackageReleasesKept: a package kept at removal because another
// needed it is uninstalled, in the same run, once a later removal
// uninstalls what needed it; while that stays, so does the package, and
// other venvs are not looked at.
func TestPipPackageReleasesKept(t *testing.T) {
	var logs []string
	c := &resource.Ctx{Context: context.Background(), Log: func(m string) { logs = append(logs, m) }}
	venv, dir, args := fakeVenv(t)
	other, otherDir, otherArgs := fakeVenv(t)
	spec := func(venv, name string) *PipPackageSpec {
		s := &PipPackageSpec{Venv: venv, Name: name}
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const (
		pip      = `{"name": "pip", "version": "24.0"}`
		dateutil = `{"name": "python-dateutil", "version": "2.9.0.post0"}`
		six      = `{"name": "six", "version": "1.17.0"}`
		junit    = `{"name": "junit-xml", "version": "1.9"}`
	)
	needs := "Name: six\nRequired-by: python-dateutil\n"
	free := func(name string) string { return "Name: " + name + "\nRequired-by: \n" }

	// six leaves first, while python-dateutil, which needs it, is
	// installed: kept. Then python-dateutil leaves: both are gone.
	writeTestFile(t, filepath.Join(dir, "list.json"), "["+pip+", "+dateutil+", "+six+"]")
	queue(t, filepath.Join(dir, "shows"), needs, free("python-dateutil"), free("six"))
	queue(t, filepath.Join(dir, "gones"), "["+pip+", "+six+"]", "["+pip+"]")
	if err := (pipImpl{}).Delete(c, spec(venv, "six"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show six"}) || !slices.Contains(logs, "keeping six in "+venv+": python-dateutil needs it") {
		t.Fatalf("six kept: ran %q, logged %q", got, logs)
	}
	logs = nil
	if err := (pipImpl{}).Delete(c, spec(venv, "python-dateutil"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show python-dateutil", "dists", "uninstall -y python-dateutil", "show six", "dists", "uninstall -y six"}) {
		t.Fatalf("both removed: ran %q", got)
	}
	if want := []string{"pip uninstall python-dateutil", "removing six in " + venv + " after all: what needed it is gone too", "pip uninstall six"}; !slices.Equal(logs, want) {
		t.Fatalf("logged %q, want %q", logs, want)
	}
	if kept := keptInRun(c); len(*kept) != 0 {
		t.Fatalf("still kept: %+v", *kept)
	}

	// six kept again, in this venv and another; junit-xml leaves, but
	// python-dateutil stays: six stays, and the other venv is not read.
	writeTestFile(t, filepath.Join(dir, "list.json"), "["+pip+", "+dateutil+", "+six+", "+junit+"]")
	writeTestFile(t, filepath.Join(otherDir, "list.json"), "["+pip+", "+dateutil+", "+six+"]")
	queue(t, filepath.Join(dir, "shows"), needs, free("junit-xml"), needs)
	queue(t, filepath.Join(dir, "gones"), "["+pip+", "+dateutil+", "+six+"]")
	writeTestFile(t, filepath.Join(otherDir, "show.txt"), needs)
	for _, v := range []string{other, venv} {
		if err := (pipImpl{}).Delete(c, spec(v, "six"), struct{}{}); err != nil {
			t.Fatal(err)
		}
	}
	pipRan(t, args)
	pipRan(t, otherArgs)
	logs = nil
	if err := (pipImpl{}).Delete(c, spec(venv, "junit-xml"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := pipRan(t, args); !slices.Equal(got, []string{"show junit-xml", "dists", "uninstall -y junit-xml", "show six"}) {
		t.Fatalf("what needs it stays: ran %q", got)
	}
	if got := pipRan(t, otherArgs); got != nil {
		t.Fatalf("the other venv ran %q", got)
	}
	if want := []string{"pip uninstall junit-xml"}; !slices.Equal(logs, want) {
		t.Fatalf("logged %q, want %q", logs, want)
	}
	if kept := keptInRun(c); len(*kept) != 2 {
		t.Fatalf("kept: %+v", *kept)
	}
}

// TestPipPackageWhenPythonMoved: a venv whose bin/python runs another
// minor version than its pyvenv.cfg says, as after a release upgrade of
// the host's Python, cannot import its packages, pip included: Read
// reports the package absent, as with a dangling bin/python, so that
// python_venv's rebuild and the package's install happen in one apply;
// installing fails, saying so, and removal does nothing.
func TestPipPackageWhenPythonMoved(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	venv, dir, args := fakeVenv(t)
	writeTestFile(t, filepath.Join(dir, "list.json"), `[{"name": "pip", "version": "24.0"}, {"name": "six", "version": "1.16.0"}]`)
	writeTestFile(t, filepath.Join(dir, "probe.txt"), "3.13\n/usr/bin\n")
	writeTestFile(t, filepath.Join(dir, "show.txt"), "Name: six\nRequired-by: \n")
	for _, installer := range []string{"pip", "uv"} {
		s := &PipPackageSpec{Venv: venv, Name: "six", Version: "1.16.0", Installer: installer}
		if _, ok, err := PipPackage.Read(c, s); ok || err != nil {
			t.Fatalf("%s: read: %v, %v", installer, ok, err)
		}
		want := venv + " cannot run its packages: it was made with Python 3.12, and its bin/python now runs 3.13; rebuild it with python_venv"
		if _, err := (pipImpl{}).Create(c, s, nil); err == nil || err.Error() != want {
			t.Fatalf("%s: create: %v", installer, err)
		}
		if err := (pipImpl{}).Update(c, s, pipObserved{}, struct{}{}); err == nil || err.Error() != want {
			t.Fatalf("%s: update: %v", installer, err)
		}
		if err := (pipImpl{}).Trigger(c, s); err == nil || err.Error() != want {
			t.Fatalf("%s: trigger: %v", installer, err)
		}
		if err := (pipImpl{}).Delete(c, s, struct{}{}); err != nil {
			t.Fatalf("%s: delete: %v", installer, err)
		}
		if got := pipRan(t, args); got != nil {
			t.Fatalf("%s: ran %q", installer, got)
		}
	}
	// The same Python: read as usual.
	writeTestFile(t, filepath.Join(dir, "probe.txt"), "3.12\n/usr/bin\n")
	if o, ok, err := PipPackage.Read(c, &PipPackageSpec{Venv: venv, Name: "six", Version: "1.16.0", Installer: "pip"}); !ok || err != nil || o["version"] != "1.16.0" {
		t.Fatalf("read: %v %v %v", o, ok, err)
	}
	// A dangling bin/python: the same at install.
	os.Remove(filepath.Join(venv, "bin", "python"))
	os.Symlink("/gone/python3", filepath.Join(venv, "bin", "python"))
	s := &PipPackageSpec{Venv: venv, Name: "six", Installer: "pip"}
	if _, err := (pipImpl{}).Create(c, s, nil); err == nil ||
		err.Error() != venv+" cannot run its packages: its Python is gone: bin/python is missing or a broken link; rebuild it with python_venv" {
		t.Fatalf("create with a dangling python: %v", err)
	}
}

// TestPipPackageNeeds: a package needs the python_venv of its environment, which
// can rebuild it, and one that pip installs the pip_package of its venv's pip too,
// which so come first and are removed last.
func TestPipPackageNeeds(t *testing.T) {
	const venv = "/opt/app/venv"
	env := resource.Need{Type: PythonVenv.Name, ID: PythonVenv.ID(&PythonVenvSpec{Path: venv}), What: "the environment it is in"}
	pip := resource.Need{Type: PipPackage.Name, ID: PipPackage.ID(&PipPackageSpec{Venv: venv, Name: "pip"}), What: "the pip it runs"}
	for _, tc := range []struct {
		name, installer string
		want            []resource.Need
	}{
		{"six", "pip", []resource.Need{env, pip}},
		{"pip", "pip", []resource.Need{env}},
		{"six", "uv", []resource.Need{env}},
	} {
		if got := PipPackage.Needs(&PipPackageSpec{Venv: venv, Name: tc.name, Installer: tc.installer}); !slices.Equal(got, tc.want) {
			t.Errorf("%s with %s needs %+v, want %+v", tc.name, tc.installer, got, tc.want)
		}
	}
}

// TestPipPackageFoundWithoutUv: with uv not installed yet, a package that is
// in the venv already is found, so it is adopted rather than taken for
// tend's own; its extras are not known to be met.
func TestPipPackageFoundWithoutUv(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	venv, _, _ := fakeVenv(t)
	fakeTool(t, filepath.Join(venv, "bin"), "python", "echo 3.12; echo /usr/bin\n")
	t.Setenv("PATH", t.TempDir())
	site := filepath.Join(venv, "lib", "python3.12", "site-packages")
	for _, d := range []string{"Junit_XML-1.9.dist-info", "six-1.16.0-py3.12.egg-info"} {
		if err := os.MkdirAll(filepath.Join(site, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		s      PipPackageSpec
		exists bool
		want   map[string]any
	}{
		{PipPackageSpec{Name: "junit-xml"}, true, map[string]any{}},
		{PipPackageSpec{Name: "junit-xml", Version: "1.9.0"}, true, map[string]any{"version": "1.9.0"}},
		{PipPackageSpec{Name: "six", Version: "1.17.0", Extras: []string{"x"}}, true, map[string]any{"version": "1.16.0"}},
		{PipPackageSpec{Name: "idna"}, false, map[string]any{}},
	} {
		tc.s.Venv, tc.s.Installer = venv, "uv"
		o, ok, err := PipPackage.Read(c, &tc.s)
		if err != nil || ok != tc.exists || !maps.Equal(o, tc.want) {
			t.Errorf("%+v: %v %v %v", tc.s, o, ok, err)
		}
	}
}

func TestPipPackageWithoutPip(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	venv := filepath.Join(t.TempDir(), "venv")
	os.MkdirAll(filepath.Join(venv, "bin"), 0o755)
	writeTestFile(t, filepath.Join(venv, "pyvenv.cfg"), "home = /usr/bin\n")
	fakeTool(t, filepath.Join(venv, "bin"), "python", "echo \"$0: No module named pip\" >&2; exit 1\n")
	_, _, err := PipPackage.Read(c, &PipPackageSpec{Venv: venv, Name: "six", Installer: "pip"})
	if err == nil || err.Error() != venv+` has no pip: set installer = "uv"` {
		t.Fatalf("no pip: %v", err)
	}
	// Removing pip itself is then done already.
	if err := (pipImpl{}).Delete(c, &PipPackageSpec{Venv: venv, Name: "pip", Installer: "pip"}, struct{}{}); err != nil {
		t.Fatalf("delete of pip: %v", err)
	}
}
