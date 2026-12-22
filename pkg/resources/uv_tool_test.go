package resources

import (
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestUvToolSpecNormalize(t *testing.T) {
	for _, tc := range []struct{ in, want UvToolSpec }{
		{UvToolSpec{Name: "ruff"}, UvToolSpec{Name: "ruff"}},
		{UvToolSpec{Name: "Pre_Commit"}, UvToolSpec{Name: "pre-commit"}},
		{UvToolSpec{Name: "zope.testrunner"}, UvToolSpec{Name: "zope-testrunner"}},
		{UvToolSpec{Name: "a__b-.c"}, UvToolSpec{Name: "a-b-c"}},
		{UvToolSpec{Name: "ruff", User: "dev", Version: "0.14.4", Python: "3.12"}, UvToolSpec{Name: "ruff", User: "dev", Version: "0.14.4", Python: "3.12"}},
		{UvToolSpec{Name: "x", Version: "1.0rc1.post2.dev3+local.7"}, UvToolSpec{Name: "x", Version: "1.0rc1.post2.dev3+local.7"}},
		{UvToolSpec{Name: "x", Python: "3.9"}, UvToolSpec{Name: "x", Python: "3.9"}},
		{UvToolSpec{Name: "x", Python: "10.0"}, UvToolSpec{Name: "x", Python: "10.0"}},
		{UvToolSpec{Name: "x", Extras: []string{"Socks", "i18n", "socks"}}, UvToolSpec{Name: "x", Extras: []string{"i18n", "socks"}}},
		{UvToolSpec{Name: "x", Extras: []string{}}, UvToolSpec{Name: "x"}},
		{UvToolSpec{Name: "mkdocs", With: []string{"PyYAML", "mkdocs_material==9.6.0"}}, UvToolSpec{Name: "mkdocs", With: []string{"mkdocs-material==9.6.0", "pyyaml"}}},
		{UvToolSpec{Name: "x", With: []string{}}, UvToolSpec{Name: "x"}},
		{UvToolSpec{Name: "x", With: []string{"Six==1.16.0"}}, UvToolSpec{Name: "x", With: []string{"six==1.16.0"}}},
		{UvToolSpec{Name: "x", Source: "/opt/w x/pycowsay-0.0.0.2-py3-none-any.whl"}, UvToolSpec{Name: "x", Source: "/opt/w x/pycowsay-0.0.0.2-py3-none-any.whl"}},
		{UvToolSpec{Name: "x", Source: "git+https://github.com/org/tool@v1.2.0"}, UvToolSpec{Name: "x", Source: "git+https://github.com/org/tool@v1.2.0"}},
		{UvToolSpec{Name: "x", Source: "git+ssh://git@github.com/org/tool"}, UvToolSpec{Name: "x", Source: "git+ssh://git@github.com/org/tool"}},
		{UvToolSpec{Name: "x", Source: "https://h/x-1.0.tar.gz", Version: "1.0"}, UvToolSpec{Name: "x", Source: "https://h/x-1.0.tar.gz", Version: "1.0"}},
	} {
		s := tc.in
		if err := s.Normalize(); err != nil || !reflect.DeepEqual(s, tc.want) {
			t.Errorf("Normalize(%+v) = %v, %+v; want %+v", tc.in, err, s, tc.want)
		}
	}

	const nameHint = `: put the version in version and extras in extras`
	const pythonForm = ` must be a version as major.minor, such as "3.12"`
	const withForm = ` must be a package name, or name==version, such as "mkdocs-material==9.6.0"`
	for _, tc := range []struct {
		spec UvToolSpec
		want string
	}{
		{UvToolSpec{Name: "ruff==0.14.4"}, `name "ruff==0.14.4" must be a Python package name, such as "requests"` + nameHint},
		{UvToolSpec{Name: "httpie[socks]"}, `name "httpie[socks]" must be a Python package name`},
		{UvToolSpec{Name: "sphinx >= 8.2"}, `name "sphinx >= 8.2" must be`},
		{UvToolSpec{Name: "a,b"}, `name "a,b" must be`},
		{UvToolSpec{Name: "tool @ https://h/t.whl"}, `name "tool @ https://h/t.whl" must be`},
		{UvToolSpec{Name: ""}, `name "" must be`},
		{UvToolSpec{Name: "-x"}, `name "-x" must be`},
		{UvToolSpec{Name: "x", User: "-dev"}, `user "-dev" must be a user or group name`},
		{UvToolSpec{Name: "x", User: "a b"}, `user "a b" must be a user or group name`},
		{UvToolSpec{Name: "x", Version: "v1.0"}, `version "v1.0" must be one exact version in PEP 440's normal form`},
		{UvToolSpec{Name: "x", Version: ">=1.0"}, `version ">=1.0" must be one exact version`},
		{UvToolSpec{Name: "x", Version: "0.0.0.02"}, `: write it as "0.0.0.2"`},
		{UvToolSpec{Name: "x", Extras: []string{"so cks"}}, `extras "so cks" must be a Python package name`},
		{UvToolSpec{Name: "x", Extras: []string{"[socks]"}}, `extras "[socks]" must be`},
		{UvToolSpec{Name: "x", With: []string{"pygments>=2.0"}}, `with entry "pygments>=2.0"` + withForm},
		{UvToolSpec{Name: "x", With: []string{"requests[socks]"}}, `with entry "requests[socks]"` + withForm},
		{UvToolSpec{Name: "x", With: []string{"six @ https://h/six.whl"}}, `with entry "six @ https://h/six.whl"` + withForm},
		{UvToolSpec{Name: "x", With: []string{"==1.0"}}, `with entry "==1.0"` + withForm},
		{UvToolSpec{Name: "x", With: []string{"six==1.16.0==2"}}, `with entry "six==1.16.0==2": version "1.16.0==2" must be one exact version`},
		{UvToolSpec{Name: "x", With: []string{"six=="}}, `with entry "six==": version "" must be`},
		{UvToolSpec{Name: "x", With: []string{"six==01.0"}}, `with entry "six==01.0": version "01.0" must be one exact version in PEP 440's normal form, as pip list shows it, such as "2.32.3", "1.0rc1" or "2024.1.15": write it as "1.0"`},
		{UvToolSpec{Name: "x", With: []string{"Six", "six==1.16.0"}}, `with names six twice`},
		{UvToolSpec{Name: "pre-commit", With: []string{"Pre_Commit==4.0.1"}}, `with entry "Pre_Commit==4.0.1" is the tool itself: set its version in version`},
		{UvToolSpec{Name: "x", Python: "3"}, `python "3"` + pythonForm},
		{UvToolSpec{Name: "x", Python: "3.12.3"}, `python "3.12.3"` + pythonForm},
		{UvToolSpec{Name: "x", Python: "python3.12"}, `python "python3.12"` + pythonForm},
		{UvToolSpec{Name: "x", Python: "/usr/bin/python3"}, `python "/usr/bin/python3"` + pythonForm},
		{UvToolSpec{Name: "x", Python: "cpython@3.12"}, `python "cpython@3.12"` + pythonForm},
		{UvToolSpec{Name: "x", Python: "03.12"}, `python "03.12"` + pythonForm},
		{UvToolSpec{Name: "x", Python: "3.012"}, `python "3.012"` + pythonForm},
		{UvToolSpec{Name: "x", Source: "dist/x.whl"}, `source "dist/x.whl" must be an absolute path or a URL`},
		{UvToolSpec{Name: "x", Source: "/opt/../x.whl"}, `source: path "/opt/../x.whl" is not clean; write "/x.whl"`},
		{UvToolSpec{Name: "x", Source: "git@github.com:org/tool"}, `write git@host:org/repo as git+ssh://git@host/org/repo`},
		{UvToolSpec{Name: "x", Source: "https://token@github.com/org/tool"}, `holds credentials`},
		{UvToolSpec{Name: "x", Source: "git+https://u:p@github.com/org/tool"}, `holds credentials`},
	} {
		s := tc.spec
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Normalize(%+v) = %v, want %q", tc.spec, err, tc.want)
		}
	}
}

func TestUvToolID(t *testing.T) {
	for _, tc := range []struct {
		s    UvToolSpec
		want string
	}{
		{UvToolSpec{Name: "ruff"}, "ruff"},
		{UvToolSpec{Name: "ruff", User: "dev"}, "ruff (user dev)"},
		{UvToolSpec{Name: "Pre_Commit", User: "dev"}, "pre-commit (user dev)"},
	} {
		s := tc.s
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		if got := (uvToolImpl{}).ID(&s); got != tc.want {
			t.Errorf("ID(%+v) = %q, want %q", tc.s, got, tc.want)
		}
	}
}

func TestParseUvToolList(t *testing.T) {
	rec := func(version, python string, extras, with []string, exes ...string) uvListed {
		return uvListed{uvToolRecord: uvToolRecord{Version: version, Python: python, Extras: extras, With: with}, Executables: exes}
	}
	for name, tc := range map[string]struct {
		out  string
		want map[string]uvListed
	}{
		// uv 0.12.7, 0.13.14 and 0.14.0 print the same.
		"every group": {
			"mkdocs v1.6.1 [extras: i18n] [with: mkdocs-material==9.6.0, pyyaml] [CPython 3.15.3]\n- mkdocs\n",
			map[string]uvListed{"mkdocs": rec("1.6.1", "3.15", []string{"i18n"}, []string{"mkdocs-material==9.6.0", "pyyaml"}, "mkdocs")},
		},
		"sorted": {
			"pre-commit v4.0.1 [extras: b, a] [with: pyyaml, mkdocs-material==9.6.0, six, requests>=2.0] [CPython 3.12.16]\n- pre-commit\n",
			map[string]uvListed{"pre-commit": rec("4.0.1", "3.12", []string{"a", "b"}, []string{"mkdocs-material==9.6.0", "pyyaml", "requests>=2.0", "six"}, "pre-commit")},
		},
		"several tools and executables": {
			"httpie v3.2.4 [CPython 3.13.5]\n- http\n- httpie\n- https\nruff v0.14.4 [CPython 3.12.3]\n- ruff\nruff-lsp v0.0.62 [CPython 3.12.3]\n- ruff-lsp\n",
			map[string]uvListed{
				"httpie":   rec("3.2.4", "3.13", nil, nil, "http", "httpie", "https"),
				"ruff":     rec("0.14.4", "3.12", nil, nil, "ruff"),
				"ruff-lsp": rec("0.0.62", "3.12", nil, nil, "ruff-lsp"),
			},
		},
		"no tools":    {"", map[string]uvListed{}},
		"notice":      {"No tools installed\n", map[string]uvListed{}},
		"no version":  {"pyinfra\n- pyinfra\n", map[string]uvListed{"pyinfra": rec("", "", nil, nil, "pyinfra")}},
		"no groups":   {"pyinfra v3.5.1\n- pyinfra\n", map[string]uvListed{"pyinfra": rec("3.5.1", "", nil, nil, "pyinfra")}},
		"a range":     {"x v1.0 [with: pygments>=2.0, <3]\n", map[string]uvListed{"x": rec("1.0", "", nil, []string{"pygments>=2.0, <3"})}},
		"two ranges":  {"x v1.0 [with: b>=2, <3, !=2.5, a~=1.0]\n", map[string]uvListed{"x": rec("1.0", "", nil, []string{"a~=1.0", "b>=2, <3, !=2.5"})}},
		"pypy":        {"x v1.0 [PyPy 3.10.14]\n", map[string]uvListed{"x": rec("1.0", "3.10", nil, nil)}},
		"free thread": {"x v1.0 [CPython 3.14.0+freethreaded]\n", map[string]uvListed{"x": rec("1.0", "3.14", nil, nil)}},
		"required":    {"x v1.0 [required: ==1.0] [CPython 3.12.1]\n", map[string]uvListed{"x": rec("1.0", "3.12", nil, nil)}},
		"crlf":        {"x v1.0 [CPython 3.12.1]\r\n- x\r\n", map[string]uvListed{"x": rec("1.0", "3.12", nil, nil, "x")}},
		"stray executable": {
			"- lost\nweird line here!\n- also lost\nx v1.0\n- x\n",
			map[string]uvListed{"x": rec("1.0", "", nil, nil, "x")},
		},
	} {
		if got := parseUvToolList(tc.out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: parseUvToolList(%q) = %+v, want %+v", name, tc.out, got, tc.want)
		}
	}
}

// TestParseUvReceipt: receipts as uv 0.14.0 writes them.
func TestParseUvReceipt(t *testing.T) {
	const entrypoints = `entrypoints = [
    { name = "pycowsay", install-path = "/home/dev/.local/bin/pycowsay", from = "pycowsay" },
]
`
	for name, tc := range map[string]struct {
		receipt           string
		specifier, python string
	}{
		"unpinned, a python request": {`[tool]
requirements = [
    { name = "pycowsay" },
    { name = "six", specifier = "==1.16.0" },
]
python = "3.12"
` + entrypoints, "", "3.12"},
		"pinned": {`[tool]
requirements = [{ name = "pycowsay", specifier = "==0.0.0.1" }]
` + entrypoints + `
[tool.options]
exclude-newer-package = {}
`, "==0.0.0.1", ""},
		"a range with extras, after a with": {`[tool]
requirements = [
    { name = "six" },
    { name = "pycowsay", extras = ["x"], specifier = ">=0.0.0.1,<1" },
]
python = "cpython@3.12"
` + entrypoints, ">=0.0.0.1,<1", "cpython@3.12"},
		"a path": {`[tool]
requirements = [{ name = "pycowsay", path = "/opt/w/pycowsay-0.0.0.2-py3-none-any.whl" }]
` + entrypoints, "", ""},
		"a marker": {`[tool]
requirements = [{ name = "pycowsay", specifier = "==0.0.0.2", marker = "python_full_version >= '3.8'" }]
` + entrypoints, "", ""},
		"an index": {`[tool]
requirements = [{ name = "pycowsay", specifier = "==0.0.0.2", index = "https://example.org/simple" }]
` + entrypoints, "", ""},
		"requirements as strings": {`[tool]
requirements = ["pycowsay==0.0.0.1"]
python = "3.11"
` + entrypoints, "", "3.11"},
		"none": {"", "", ""},
	} {
		specifier, python, err := parseUvReceipt("pycowsay", []byte(tc.receipt))
		if err != nil || specifier != tc.specifier || python != tc.python {
			t.Errorf("%s: parseUvReceipt = %q, %q, %v; want %q, %q", name, specifier, python, err, tc.specifier, tc.python)
		}
	}
	if _, _, err := parseUvReceipt("pycowsay", []byte("[tool\n")); err == nil {
		t.Error("a broken receipt parses")
	}
}

func TestUvToolProblems(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	env := filepath.Join(root, "tools", "x")
	for _, d := range []string{bin, filepath.Join(env, "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, exe := range []string{"good", "foreign", "copy", "gone", "dangling"} {
		mustWrite(t, filepath.Join(env, "bin", exe), "#!/bin/sh\n", 0o755)
	}
	mustLink(t, filepath.Join(env, "bin", "good"), filepath.Join(bin, "good"))
	mustLink(t, "/bin/true", filepath.Join(bin, "foreign"))
	mustWrite(t, filepath.Join(bin, "copy"), "#!/bin/sh\n", 0o755)
	mustLink(t, filepath.Join(env, "bin", "nothing"), filepath.Join(bin, "dangling"))
	mustLink(t, filepath.Join(env, "bin", "good"), filepath.Join(bin, "noenv"))

	got := uvToolProblems(bin, env, "x", []string{"good", "foreign", "copy", "gone", "dangling", "noenv"})
	want := []string{
		bin + "/copy is not x's command",
		bin + "/dangling is not x's command",
		bin + "/foreign is not x's command",
		bin + "/gone is missing",
		bin + "/noenv is not x's command",
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
	if got := uvToolProblems(bin, env, "x", []string{"good"}); got != nil {
		t.Errorf("problems of a good command = %q", got)
	}

	// An environment whose Python is gone: uv lists it nowhere, and Read
	// shows that problem alone.
	if uvEnvBroken(env) {
		t.Error("an environment without bin/python is broken")
	}
	mustLink(t, "/nonexistent/python3.12", filepath.Join(env, "bin", "python"))
	if !uvEnvBroken(env) {
		t.Error("a dangling bin/python is not broken")
	}
	sc := scope{User: "dev", Owner: account{Name: "dev", Home: root}}
	if err := os.MkdirAll(filepath.Join(root, ".local", "share", "uv", "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(env, filepath.Join(root, ".local", "share", "uv", "tools", "x")); err != nil {
		t.Fatal(err)
	}
	o, ok, err := uvToolObserve(&UvToolSpec{Name: "x", User: "dev", Version: "1.0"}, sc, uvListed{}, false)
	if err != nil || !ok || !reflect.DeepEqual(o, uvToolObserved{Problems: []string{uvPythonGone}}) {
		t.Errorf("observe a broken environment: %+v, %v, %v", o, ok, err)
	}
	if _, ok, _ := uvToolObserve(&UvToolSpec{Name: "y", User: "dev"}, sc, uvListed{}, false); ok {
		t.Error("an unlisted tool without an environment exists")
	}
	if err := os.Remove(filepath.Join(env, "bin", "python")); err != nil {
		t.Fatal(err)
	}
	mustLink(t, filepath.Join(env, "bin", "good"), filepath.Join(env, "bin", "python"))
	if uvEnvBroken(env) {
		t.Error("a bin/python that resolves is broken")
	}
	if _, ok, _ := uvToolObserve(&UvToolSpec{Name: "x", User: "dev"}, sc, uvListed{}, false); ok {
		t.Error("an unlisted tool with its Python exists")
	}

	// A listed tool: version and python only when the spec sets them.
	listed := uvListed{uvToolRecord: uvToolRecord{Version: "1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six"}}, Executables: []string{"good"}}
	mustLink(t, filepath.Join(env, "bin", "good"), filepath.Join(root, ".local", "bin", "good"))
	o, ok, err = uvToolObserve(&UvToolSpec{Name: "x", User: "dev"}, sc, listed, true)
	if err != nil || !ok || !reflect.DeepEqual(o, uvToolObserved{Extras: []string{"a"}, With: []string{"six"}}) {
		t.Errorf("observe unpinned: %+v, %v, %v", o, ok, err)
	}
	o, _, _ = uvToolObserve(&UvToolSpec{Name: "x", User: "dev", Version: "2.0", Python: "3.13"}, sc, listed, true)
	if !reflect.DeepEqual(o, uvToolObserved{Version: "1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six"}}) {
		t.Errorf("observe pinned: %+v", o)
	}
	// A version that == holds the listed one to, as uv installs by it, is
	// the spec's: 1.0.0 is 1.0.
	o, _, _ = uvToolObserve(&UvToolSpec{Name: "x", User: "dev", Version: "1.0.0"}, sc, listed, true)
	if o.Version != "1.0.0" {
		t.Errorf("observe 1.0 under version 1.0.0: %q", o.Version)
	}
	listed.Executables = []string{"good", "missing"}
	o, _, _ = uvToolObserve(&UvToolSpec{Name: "x", User: "dev"}, sc, listed, true)
	if want := []string{root + "/.local/bin/missing is missing"}; !slices.Equal(o.Problems, want) {
		t.Errorf("problems %q, want %q", o.Problems, want)
	}
}

func TestUvToolInstallArgs(t *testing.T) {
	for _, tc := range []struct {
		in   uvInstall
		want string
	}{
		{uvInstall{Name: "ruff"}, "tool install ruff"},
		{uvInstall{Name: "ruff", Version: "0.14.4"}, "tool install ruff==0.14.4"},
		{uvInstall{Name: "mkdocs", Version: "1.6.1", Extras: []string{"i18n"}, With: []string{"mkdocs-material==9.6.0", "pyyaml"}},
			"tool install --with mkdocs-material==9.6.0 --with pyyaml mkdocs[i18n]==1.6.1"},
		{uvInstall{Name: "pycowsay", Version: "0.0.0.2", Source: "/opt/w/pycowsay-0.0.0.2-py3-none-any.whl"},
			"tool install pycowsay @ file:///opt/w/pycowsay-0.0.0.2-py3-none-any.whl"},
		{uvInstall{Name: "tool", Source: "git+https://github.com/org/tool@v1.2.0", Reinstall: true},
			"tool install --reinstall-package tool tool @ git+https://github.com/org/tool@v1.2.0"},
		{uvInstall{Name: "ruff", Version: "0.14.4", Python: "3.12", Reinstall: true, With: []string{"pygments>=2.0, <3"}},
			"tool install --python 3.12 --reinstall-package ruff --with pygments>=2.0, <3 ruff==0.14.4"},
		// A receipt's specifier, when the install names neither version
		// nor source.
		{uvInstall{Name: "mkdocs", Extras: []string{"i18n"}, Specifier: ">=1.6,<2", Python: "cpython@3.12"},
			"tool install --python cpython@3.12 mkdocs[i18n]>=1.6,<2"},
		{uvInstall{Name: "ruff", Version: "0.14.4", Specifier: "==0.14.0"}, "tool install ruff==0.14.4"},
	} {
		if got := strings.Join(tc.in.args(), " "); got != tc.want {
			t.Errorf("args(%+v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestUvToolSpecInstall: what an update installs, from the spec where Read
// differs from it, else as uv lists the tool, and the version an unpinned
// spec keeps.
func TestUvToolSpecInstall(t *testing.T) {
	listed := uvListed{uvToolRecord: uvToolRecord{Version: "1.0", Python: "3.12", Extras: []string{"old"}, With: []string{"six"}}}
	requested := listed
	requested.Specifier, requested.PythonRequest = "==1.0", "cpython@3.12"
	for name, tc := range map[string]struct {
		s       UvToolSpec
		current uvToolObserved
		t       uvListed
		listed  bool
		want    uvInstall
		keep    string
	}{
		"new tool": {
			s:    UvToolSpec{Name: "x", Version: "2.0", Python: "3.13", Extras: []string{"a"}, With: []string{"b"}},
			want: uvInstall{Name: "x", Version: "2.0", Python: "3.13", Extras: []string{"a"}, With: []string{"b"}},
		},
		"its Python gone": {
			s:       UvToolSpec{Name: "x", With: []string{"b"}},
			current: uvToolObserved{Problems: []string{uvPythonGone}},
			want:    uvInstall{Name: "x", With: []string{"b"}},
		},
		"a version": {
			s:       UvToolSpec{Name: "x", Version: "2.0", Extras: []string{"old"}, With: []string{"six"}},
			current: uvToolObserved{Version: "1.0", Extras: []string{"old"}, With: []string{"six"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Version: "2.0", Extras: []string{"old"}, With: []string{"six"}},
		},
		"unpinned, with changed": {
			s:       UvToolSpec{Name: "x", Extras: []string{"old"}},
			current: uvToolObserved{Extras: []string{"old"}, With: []string{"six"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Extras: []string{"old"}},
			keep: "1.0",
		},
		"a python": {
			s:       UvToolSpec{Name: "x", Python: "3.13", Extras: []string{"old"}, With: []string{"six"}},
			current: uvToolObserved{Python: "3.12", Extras: []string{"old"}, With: []string{"six"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Python: "3.13", Extras: []string{"old"}, With: []string{"six"}},
			keep: "1.0",
		},
		"python kept": {
			s:       UvToolSpec{Name: "x", Python: "3.12", Version: "1.0", Extras: []string{"new"}, With: []string{"six"}},
			current: uvToolObserved{Python: "3.12", Version: "1.0", Extras: []string{"old"}, With: []string{"six"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Python: "3.12", Version: "1.0", Extras: []string{"new"}, With: []string{"six"}},
		},
		// ignore_changes: Update sees an ignored attribute at its desired
		// value, and the install leaves it as uv has it.
		"ignored with and version": {
			s:       UvToolSpec{Name: "x", Version: "3.0", Extras: []string{"new"}, With: []string{"plugin"}},
			current: uvToolObserved{Version: "3.0", Extras: []string{"old"}, With: []string{"plugin"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Version: "1.0", Extras: []string{"new"}, With: []string{"six"}},
		},
		"links to repair": {
			s:       UvToolSpec{Name: "x", Extras: []string{"old"}, With: []string{"six"}},
			current: uvToolObserved{Extras: []string{"old"}, With: []string{"six"}, Problems: []string{"/usr/local/bin/x is missing"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Extras: []string{"old"}, With: []string{"six"}, Reinstall: true},
			keep: "1.0",
		},
		// What the spec does not set stays as the receipt asks: a person's
		// pin and Python request.
		"unpinned, a person's pin and python request": {
			s:       UvToolSpec{Name: "x", Extras: []string{"old"}},
			current: uvToolObserved{Extras: []string{"old"}, With: []string{"six"}},
			t:       requested, listed: true,
			want: uvInstall{Name: "x", Specifier: "==1.0", Python: "cpython@3.12", Extras: []string{"old"}},
			keep: "1.0",
		},
		"a version over a person's pin": {
			s:       UvToolSpec{Name: "x", Version: "2.0", Extras: []string{"old"}, With: []string{"six"}},
			current: uvToolObserved{Version: "1.0", Extras: []string{"old"}, With: []string{"six"}},
			t:       requested, listed: true,
			want: uvInstall{Name: "x", Version: "2.0", Python: "cpython@3.12", Extras: []string{"old"}, With: []string{"six"}},
		},
		"a python over a python request": {
			s:       UvToolSpec{Name: "x", Python: "3.13", Extras: []string{"old"}, With: []string{"six"}},
			current: uvToolObserved{Python: "3.12", Extras: []string{"old"}, With: []string{"six"}},
			t:       requested, listed: true,
			want: uvInstall{Name: "x", Specifier: "==1.0", Python: "3.13", Extras: []string{"old"}, With: []string{"six"}},
			keep: "1.0",
		},
		"a source": {
			s:       UvToolSpec{Name: "x", Source: "/w/x.whl", Version: "1.0", Extras: []string{"old"}, With: []string{"six"}},
			current: uvToolObserved{Version: "1.0", Extras: []string{"old"}, With: []string{"six"}, Problems: []string{"/usr/local/bin/x is missing"}},
			t:       listed, listed: true,
			want: uvInstall{Name: "x", Source: "/w/x.whl", Version: "1.0", Extras: []string{"old"}, With: []string{"six"}, Reinstall: true},
		},
	} {
		in, keep := uvSpecInstall(&tc.s, tc.current, tc.t, tc.listed)
		if !reflect.DeepEqual(in, tc.want) || keep != tc.keep {
			t.Errorf("%s: uvSpecInstall = %+v, keep %q; want %+v, keep %q", name, in, keep, tc.want, tc.keep)
		}
	}
}

func TestUvToolRestore(t *testing.T) {
	unpinned := uvToolRecord{Version: "1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}
	// A tool a person pinned, with --python.
	pinned := unpinned
	pinned.Specifier, pinned.PythonRequest = "==1.0", "3.12"
	now := func(version, python string, extras, with []string) uvListed {
		return uvListed{uvToolRecord: uvToolRecord{Version: version, Python: python, Extras: extras, With: with}}
	}
	asks := func(l uvListed, specifier, python string) uvListed {
		l.Specifier, l.PythonRequest = specifier, python
		return l
	}
	for name, tc := range map[string]struct {
		s      UvToolSpec
		orig   *uvToolRecord
		now    uvListed
		listed bool
		want   uvInstall
		keep   string
		needed bool
	}{
		"unchanged": {
			s:   UvToolSpec{Name: "x", Version: "2.0", Python: "3.13"},
			now: now("1.0", "3.12", []string{"a"}, []string{"six==1.16.0"}), listed: true,
		},
		"upgraded by hand, unpinned spec": {
			s:   UvToolSpec{Name: "x"},
			now: now("1.5", "3.13", []string{"a"}, []string{"six==1.16.0"}), listed: true,
		},
		// The original version comes back held, and unpinned as it was.
		"pinned spec": {
			s:   UvToolSpec{Name: "x", Version: "2.0"},
			now: asks(now("2.0", "3.12", []string{"a"}, []string{"six==1.16.0"}), "==2.0", ""), listed: true,
			want: uvInstall{Name: "x", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		"pinned spec, the pin alone": {
			s:   UvToolSpec{Name: "x", Version: "1.0"},
			now: asks(now("1.0", "3.12", []string{"a"}, []string{"six==1.16.0"}), "==1.0", ""), listed: true,
			want: uvInstall{Name: "x", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		"pinned spec, a person's pin": {
			s: UvToolSpec{Name: "x", Version: "2.0"}, orig: &pinned,
			now: asks(now("2.0", "3.12", []string{"a"}, []string{"six==1.16.0"}), "==2.0", "3.12"), listed: true,
			want: uvInstall{Name: "x", Specifier: "==1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		// tend's installs kept the pin and the Python request the spec
		// does not set: removal keeps them too.
		"with changed, a person's pin and python request": {
			s: UvToolSpec{Name: "x"}, orig: &pinned,
			now: asks(now("1.0", "3.12", nil, nil), "==1.0", "3.12"), listed: true,
			want: uvInstall{Name: "x", Specifier: "==1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		"python set, a python request": {
			s: UvToolSpec{Name: "x", Python: "3.13"}, orig: &pinned,
			now: asks(now("1.0", "3.13", []string{"a"}, []string{"six==1.16.0"}), "==1.0", "3.13"), listed: true,
			want: uvInstall{Name: "x", Specifier: "==1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		// The interpreter it had, without the request tend's install
		// added: nothing for python alone; an install for another reason
		// leaves out --python, which drops the request.
		"python set, the request alone": {
			s:   UvToolSpec{Name: "x", Python: "3.12"},
			now: asks(now("1.0", "3.12", []string{"a"}, []string{"six==1.16.0"}), "", "3.12"), listed: true,
		},
		"python set, with changed": {
			s:   UvToolSpec{Name: "x", Python: "3.12"},
			now: asks(now("1.0", "3.12", nil, nil), "", "3.12"), listed: true,
			want: uvInstall{Name: "x", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		"python set": {
			s:   UvToolSpec{Name: "x", Python: "3.13"},
			now: now("1.5", "3.13", []string{"a"}, []string{"six==1.16.0"}), listed: true,
			want: uvInstall{Name: "x", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.5", needed: true,
		},
		"with changed, unpinned spec": {
			s:   UvToolSpec{Name: "x"},
			now: now("1.5", "3.13", nil, nil), listed: true,
			want: uvInstall{Name: "x", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.5", needed: true,
		},
		"its Python gone": {
			s:    UvToolSpec{Name: "x"},
			want: uvInstall{Name: "x", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
		"its Python gone, a person's pin and python request": {
			s: UvToolSpec{Name: "x"}, orig: &pinned,
			want: uvInstall{Name: "x", Specifier: "==1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six==1.16.0"}}, keep: "1.0", needed: true,
		},
	} {
		orig := unpinned
		if tc.orig != nil {
			orig = *tc.orig
		}
		in, keep, needed := uvRestore(&tc.s, orig, tc.now, tc.listed)
		if !reflect.DeepEqual(in, tc.want) || keep != tc.keep || needed != tc.needed {
			t.Errorf("%s: uvRestore = %+v, keep %q, needed %v; want %+v, %q, %v", name, in, keep, needed, tc.want, tc.keep, tc.needed)
		}
	}
}

// uvToolHost runs uv_tool against a fake uv on PATH, for a user that is the
// one running the test, so commands run without switching. The fake prints
// the content of <dir>/list for tool list, fails for an install that names a
// requirement listed in <dir>/fail, and, as uv removes the commands its
// record lists, uninstalls by removing the paths listed in <dir>/receipt.
func uvToolHost(t *testing.T) (c *resource.Ctx, me, home, argsLog, dir string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	home = t.TempDir()
	fakeAccounts(t, map[string]string{u.Username: home})
	dir = t.TempDir()
	argsLog = fakeTool(t, dir, "uv", `case "$*" in
*" tool list "*) cat `+dir+`/list 2>/dev/null ;;
*" tool install "*) for a; do last=$a; done; grep -qxF "$last" `+dir+`/fail 2>/dev/null && { echo "error: $last failed" >&2; exit 2; } ;;
*" tool uninstall "*) [ -f `+dir+`/receipt ] && while read -r p; do rm -f "$p"; done < `+dir+`/receipt ;;
esac
exit 0
`)
	onPath(t, dir)
	c = &resource.Ctx{Context: context.Background()}
	// uvVersion runs uv as root: the run already knows it.
	c.Keep("uv --version", func() (string, error) { return "0.14.0", nil })
	return c, u.Username, home, argsLog, dir
}

func TestUvToolOnAFakeUv(t *testing.T) {
	c, me, home, argsLog, dir := uvToolHost(t)
	const flags = "--no-progress --color never "
	list := func(out string) { mustWrite(t, filepath.Join(dir, "list"), out, 0o644) }
	ran := func() []string {
		t.Helper()
		b, _ := os.ReadFile(argsLog)
		os.Remove(argsLog)
		var out []string
		for l := range strings.Lines(string(b)) {
			l = strings.TrimSuffix(l, "\n")
			if !strings.Contains(l, " tool list ") {
				out = append(out, strings.TrimPrefix(l, flags))
			}
		}
		return out
	}
	tools := filepath.Join(home, ".local", "share", "uv", "tools")
	bin := filepath.Join(home, ".local", "bin")
	env := filepath.Join(tools, "pycowsay")
	for _, d := range []string{filepath.Join(env, "bin"), bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(env, "bin", "pycowsay"), "#!/bin/sh\n", 0o755)

	s := &UvToolSpec{Name: "pycowsay", User: me, With: []string{"six==1.16.0"}}
	if _, ok, err := UvTool.Read(c, s); err != nil || ok {
		t.Fatalf("Read of a tool uv does not list: %v, %v", ok, err)
	}

	// A command uv lists but that is missing from bin is a problem; the
	// update reinstalls the tool at its version, then writes uv's record
	// unpinned again.
	list("pycowsay v0.0.0.1 [with: six==1.16.0] [CPython 3.13.5]\n- pycowsay\n")
	o, ok, err := UvTool.Read(c, s)
	if want := map[string]any{"with": []any{"six==1.16.0"}, "problems": []any{bin + "/pycowsay is missing"}}; err != nil || !ok || !reflect.DeepEqual(o, want) {
		t.Fatalf("Read = %v, %v, %v; want %v", o, ok, err, want)
	}
	if err := UvTool.Update(c, s, nil, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"tool install --reinstall-package pycowsay --with six==1.16.0 pycowsay==0.0.0.1",
		"tool install --with six==1.16.0 pycowsay",
	}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("update ran %q, want %q", got, want)
	}

	// Removing a tool tend installed uninstalls it.
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Owned}); err != nil {
		t.Fatal(err)
	}
	if got, want := ran(), []string{"tool uninstall pycowsay"}; !slices.Equal(got, want) {
		t.Errorf("delete ran %q, want %q", got, want)
	}

	// Removing an adopted one puts back what tend changed: its with.
	data := mustJSON(t, uvToolData{Original: &uvToolRecord{Version: "0.0.0.1", With: []string{"six"}}})
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Adopted, Data: data}); err != nil {
		t.Fatal(err)
	}
	want = []string{"tool install --with six pycowsay==0.0.0.1", "tool install --with six pycowsay"}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("restore ran %q, want %q", got, want)
	}
	// A failed restore says how to remove the resource without it.
	mustWrite(t, filepath.Join(dir, "fail"), "pycowsay==0.0.0.1\n", 0o644)
	err = UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Adopted, Data: data})
	if err == nil || !strings.HasPrefix(err.Error(), "cannot restore pycowsay: uv: exit status 2\nerror: pycowsay==0.0.0.1 failed; set lifecycle { on_remove = \"forget\" }") {
		t.Errorf("failed restore: %v", err)
	}
	ran()
	os.Remove(filepath.Join(dir, "fail"))

	// A person pinned the tool and asked for a Python: the receipt says
	// so. An update keeps both, in one install, and so does a restore.
	receipt := filepath.Join(env, "uv-receipt.toml")
	mustWrite(t, receipt, `[tool]
requirements = [
    { name = "pycowsay", specifier = "==0.0.0.1" },
    { name = "six", specifier = "==1.16.0" },
]
python = "3.12"
`, 0o644)
	if err := UvTool.Update(c, s, nil, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	want = []string{"tool install --python 3.12 --reinstall-package pycowsay --with six==1.16.0 pycowsay==0.0.0.1"}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("update over a person's pin ran %q, want %q", got, want)
	}
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Adopted, Data: data}); err != nil {
		t.Fatal(err)
	}
	want = []string{"tool install --python 3.12 --with six pycowsay==0.0.0.1"}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("restore over a person's pin ran %q, want %q", got, want)
	}
	// A user's receipt is read inside their home: a link out of it is an
	// error, and nothing runs.
	outside := filepath.Join(t.TempDir(), "uv-receipt.toml")
	mustWrite(t, outside, "[tool]\npython = \"secret\"\n", 0o644)
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	mustLink(t, outside, receipt)
	if err := UvTool.Update(c, s, nil, map[string]any{}); err == nil {
		t.Error("update read a receipt out of the home")
	}
	if got := ran(); got != nil {
		t.Errorf("ran %q", got)
	}
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}

	// Nothing to remove without the environment, and nothing to restore
	// for an adopted tool whose Python was already gone.
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Adopted}); err != nil {
		t.Fatal(err)
	}
	// Nor with an environment uv does not list, whose Python is there.
	list("")
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Owned}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(env); err != nil {
		t.Fatal(err)
	}
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Owned}); err != nil {
		t.Fatal(err)
	}
	if got := ran(); got != nil {
		t.Errorf("ran %q", got)
	}

	// A source that holds another version than the spec's: a new tool is
	// uninstalled.
	src := &UvToolSpec{Name: "pycowsay", User: me, Version: "0.0.0.1", Source: "/w/pycowsay-0.0.0.2-py3-none-any.whl"}
	list("pycowsay v0.0.0.2 [CPython 3.13.5]\n- pycowsay\n")
	_, err = uvToolImpl{}.Create(c, src, nil)
	if err == nil || err.Error() != "/w/pycowsay-0.0.0.2-py3-none-any.whl installs pycowsay 0.0.0.2, not 0.0.0.1" {
		t.Errorf("Create from a source of another version: %v", err)
	}
	want = []string{"tool install pycowsay @ file:///w/pycowsay-0.0.0.2-py3-none-any.whl", "tool uninstall pycowsay"}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("create ran %q, want %q", got, want)
	}
	// A version == holds equal to the source's is that version.
	src.Version = "0.0.0.2.0"
	if _, err := (uvToolImpl{}).Create(c, src, nil); err != nil {
		t.Errorf("Create from a source of version 0.0.0.2 for 0.0.0.2.0: %v", err)
	}
	want = []string{"tool install pycowsay @ file:///w/pycowsay-0.0.0.2-py3-none-any.whl"}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("create ran %q, want %q", got, want)
	}
}

// TestUvToolDeleteKeepsForeign: uv tool uninstall removes every command its
// record lists, whatever is there; the removal of a tool tend installed
// keeps what is not the tool's command, and leaves no second link behind.
func TestUvToolDeleteKeepsForeign(t *testing.T) {
	c, me, home, argsLog, dir := uvToolHost(t)
	var logs []string
	c.Log = func(msg string) { logs = append(logs, msg) }
	bin := filepath.Join(home, ".local", "bin")
	env := filepath.Join(home, ".local", "share", "uv", "tools", "pycowsay")
	other := filepath.Join(t.TempDir(), "true")
	mustWrite(t, other, "#!/bin/sh\n", 0o755)
	link := func(target, path string) {
		t.Helper()
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	// What is in bin: names, with a link's target after "->".
	inBin := func() []string {
		t.Helper()
		entries, err := os.ReadDir(bin)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			p := filepath.Join(bin, e.Name())
			if target, err := os.Readlink(p); err == nil {
				out = append(out, e.Name()+" -> "+target)
				continue
			}
			b, _ := os.ReadFile(p)
			out = append(out, e.Name()+": "+string(b))
		}
		return out
	}
	s := &UvToolSpec{Name: "pycowsay", User: me}
	rec := &state.Record{Type: "uv_tool", Spec: mustJSON(t, s), Ownership: state.Owned}

	// uv lists four commands: its own link, its own link whose file in the
	// environment is gone, a person's script and a person's link.
	mustWrite(t, filepath.Join(env, "bin", "pycowsay"), "#!/bin/sh\n", 0o755)
	mustWrite(t, filepath.Join(env, "bin", "cowthink"), "#!/bin/sh\n", 0o755)
	mustWrite(t, filepath.Join(env, "bin", "cowsay"), "#!/bin/sh\n", 0o755)
	mustWrite(t, filepath.Join(bin, "cowthink"), "mine\n", 0o755)
	link(filepath.Join(env, "bin", "pycowsay"), filepath.Join(bin, "pycowsay"))
	link(filepath.Join(env, "bin", "moo"), filepath.Join(bin, "moo"))
	link(other, filepath.Join(bin, "cowsay"))
	mustWrite(t, filepath.Join(dir, "list"), "pycowsay v0.0.0.2 [CPython 3.13.5]\n- cowsay\n- cowthink\n- moo\n- pycowsay\n", 0o644)
	var receipt string
	for _, exe := range []string{"cowsay", "cowthink", "moo", "pycowsay"} {
		receipt += filepath.Join(bin, exe) + "\n"
	}
	mustWrite(t, filepath.Join(dir, "receipt"), receipt, 0o644)
	if err := UvTool.Delete(c, rec); err != nil {
		t.Fatal(err)
	}
	if got, want := inBin(), []string{"cowsay -> " + other, "cowthink: mine\n"}; !slices.Equal(got, want) {
		t.Errorf("bin holds %q, want %q", got, want)
	}
	if want := []string{
		"uv tool uninstall pycowsay (user " + me + ")",
		"keeping " + bin + "/cowsay: it is not pycowsay's command",
		"keeping " + bin + "/cowthink: it is not pycowsay's command",
	}; !slices.Equal(logs, want) {
		t.Errorf("logs %q, want %q", logs, want)
	}

	// A tool whose Python is gone is not listed: every name in the
	// environment's bin is kept where it is not the environment's, also one
	// uv does not remove.
	os.Remove(argsLog)
	mustWrite(t, filepath.Join(dir, "list"), "", 0o644)
	link("/nonexistent/python3.13", filepath.Join(env, "bin", "python"))
	mustWrite(t, filepath.Join(bin, "pycowsay"), "mine too\n", 0o755)
	mustWrite(t, filepath.Join(bin, "python"), "a python\n", 0o755)
	mustWrite(t, filepath.Join(dir, "receipt"), filepath.Join(bin, "pycowsay")+"\n", 0o644)
	if err := UvTool.Delete(c, rec); err != nil {
		t.Fatal(err)
	}
	if got, want := inBin(), []string{"cowsay -> " + other, "cowthink: mine\n", "pycowsay: mine too\n", "python: a python\n"}; !slices.Equal(got, want) {
		t.Errorf("bin holds %q, want %q", got, want)
	}
	if got, want := readLines(t, argsLog), []string{"--no-progress --color never tool list --no-cache --show-with --show-extras --show-python", "--no-progress --color never tool uninstall pycowsay"}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
