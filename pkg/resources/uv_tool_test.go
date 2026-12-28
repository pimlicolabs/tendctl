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

	"github.com/BurntSushi/toml"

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
		{UvToolSpec{Name: "x", Source: "https://token@github.com/org/tool"}, `source holds a password or token`},
		{UvToolSpec{Name: "x", Source: "git+https://u:p@github.com/org/tool"}, `source holds a password or token`},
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
		return uvListed{Version: version, Python: python, Extras: extras, With: with, Executables: exes}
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
	from := func(keys string) string {
		return "[tool]\nrequirements = [{ name = \"pycowsay\", " + keys + " }]\n" + entrypoints
	}
	for name, tc := range map[string]struct {
		receipt string
		want    uvAsked
	}{
		"unpinned, a python request": {`[tool]
requirements = [
    { name = "pycowsay" },
    { name = "six", specifier = "==1.16.0" },
]
python = "3.12"
` + entrypoints, uvAsked{Python: "3.12"}},
		"pinned": {`[tool]
requirements = [{ name = "pycowsay", specifier = "==0.0.0.1" }]
` + entrypoints + `
[tool.options]
exclude-newer-package = {}
`, uvAsked{Specifier: "==0.0.0.1"}},
		"a range with extras, after a with from git": {`[tool]
requirements = [
    { name = "six", git = "https://github.com/org/six" },
    { name = "pycowsay", extras = ["x"], specifier = ">=0.0.0.1,<1" },
]
python = "cpython@3.12"
` + entrypoints, uvAsked{Specifier: ">=0.0.0.1,<1", Python: "cpython@3.12"}},
		"requirements as strings": {`[tool]
requirements = ["pycowsay==0.0.0.1"]
python = "3.11"
` + entrypoints, uvAsked{Python: "3.11"}},
		"none": {},

		"a wheel":     {from(`path = "/opt/w/pycowsay-0.0.0.2-py3-none-any.whl"`), uvAsked{Origin: "/opt/w/pycowsay-0.0.0.2-py3-none-any.whl"}},
		"a directory": {from(`extras = ["x"], directory = "/srv/cow"`), uvAsked{Origin: "/srv/cow"}},
		"editable":    {from(`editable = "/srv/cow"`), uvAsked{Origin: "/srv/cow"}},
		"a URL":       {from(`url = "https://example.org/pycowsay-0.0.0.2-py3-none-any.whl"`), uvAsked{Origin: "https://example.org/pycowsay-0.0.0.2-py3-none-any.whl"}},
		"a URL, of a directory in it": {from(`url = "https://example.org/cow.tar.gz", subdirectory = "sub/dir"`),
			uvAsked{Origin: "https://example.org/cow.tar.gz#subdirectory=sub/dir"}},
		"git": {from(`git = "https://github.com/org/cow"`), uvAsked{Origin: "git+https://github.com/org/cow"}},
		"git, a revision and a directory": {from(`git = "ssh://git@github.com/org/cow?subdirectory=sub%2Fdir&rev=v2"`),
			uvAsked{Origin: "git+ssh://git@github.com/org/cow@v2#subdirectory=sub/dir"}},

		"--index": {from(`specifier = "==0.0.0.2"`) + `
[tool.options]
index = [{ url = "https://example.org/simple", explicit = false, default = false, format = "simple", authenticate = "auto" }]
`, uvAsked{Specifier: "==0.0.0.2", Indexes: []uvIndex{{"index", "https://example.org/simple"}}}},
		"--index-url, --extra-index-url and --find-links": {from(`extras = []`) + `
[tool.options]
index-url = "https://a.example.org/simple"
extra-index-url = ["https://b.example.org/simple"]
no-index = false
find-links = ["file:///srv/wheels"]
prerelease = "allow"
`, uvAsked{Indexes: []uvIndex{{"index", "https://b.example.org/simple"}, {"index", "https://a.example.org/simple"}, {"find-links", "file:///srv/wheels"}}}},
		"--index, over an explicit one of uv.toml": {from(`specifier = "==0.0.0.2"`) + `
[tool.options]
index = [{ url = "https://a.example.org/simple", explicit = false, default = false }, { name = "b", url = "https://b.example.org/simple", explicit = true, default = false }]
`, uvAsked{Specifier: "==0.0.0.2", Indexes: []uvIndex{{"index", "https://a.example.org/simple"}}}},
		"an index of its own": {from(`specifier = "==0.0.0.2", index = "https://example.org/simple"`),
			uvAsked{Specifier: "==0.0.0.2", Indexes: []uvIndex{{"index", "https://example.org/simple"}}}},

		"a marker": {from(`specifier = "==0.0.0.2", marker = "python_full_version >= '3.8'"`),
			uvAsked{Specifier: "==0.0.0.2", Options: []string{`the marker "python_full_version >= '3.8'"`}}},
		"constraints, overrides and more": {`[tool]
requirements = [{ name = "pycowsay" }]
constraints = [{ name = "six", specifier = "==1.16.0" }]
overrides = [{ name = "six", specifier = "==1.15.0" }]
excludes = ["attrs"]
build-constraint-dependencies = [{ name = "wheel", specifier = "==0.45.0" }]
` + entrypoints, uvAsked{Options: []string{"constraints", "overrides", "excludes", "build constraints"}}},
	} {
		got, err := parseUvReceipt("pycowsay", []byte(tc.receipt))
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: parseUvReceipt = %+v, %v; want %+v", name, got, err, tc.want)
		}
	}
	if _, err := parseUvReceipt("pycowsay", []byte("[tool\n")); err == nil {
		t.Error("a broken receipt parses")
	}
}

// TestUvIndexKey: an index of a uv.toml in /etc/uv is the one that uv writes into
// a receipt for it.
func TestUvIndexKey(t *testing.T) {
	for _, tc := range []struct{ config, receipt string }{
		{"https://pypi.example.org/simple", "https://pypi.example.org/simple"},
		{"https://pypi.example.org/simple/", "https://pypi.example.org/simple"},
		{"https://pypi.example.org", "https://pypi.example.org/"},
		{"https://PyPI.example.org:8443/simple", "https://pypi.example.org:8443/simple"},
		{"https://alice:s3cret@pypi.example.org/simple", "https://pypi.example.org/simple"},
		{"https://${USER}:${PASS}@pypi.example.org/simple", "https://pypi.example.org/simple"},
		{"/srv/wheels", "file:///srv/wheels"},
		{"../../srv/my wheels", "file:///srv/my%20wheels"},
	} {
		if config, receipt := uvIndexKey(tc.config, "/etc/uv"), uvIndexKey(tc.receipt, "/"); config != receipt {
			t.Errorf("uvIndexKey(%q) = %q, of the receipt's %q", tc.config, config, receipt)
		}
	}
	for _, other := range []string{"https://example.org/simple", "http://pypi.example.org/simple", "https://pypi.example.org/simple/a", "https://pypi.example.org:8443/simple"} {
		if uvIndexKey(other, "/") == uvIndexKey("https://pypi.example.org/simple", "/") {
			t.Errorf("%s is another index", other)
		}
	}
}

// TestUvIndexOptions: the indexes that uv 0.13.7 looks in when a user's uv.toml and
// the one for every user are these. PyPI, where it looks last without a default, is
// one of them only when no other comes before it.
func TestUvIndexOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		user, system string
		want         string // their URLs
	}{
		"none":                        {"", "", "https://pypi.org/simple"},
		"both files":                  {"[[index]]\nurl = \"a\"\n", "[[index]]\nurl = \"b\"\n", "a b"},
		"the user's index-url":        {`index-url = "a"`, `index-url = "b"`, "a"},
		"index-url for every user":    {`extra-index-url = ["a"]`, "index-url = \"b\"\nextra-index-url = [\"c\"]", "a c b"},
		"find-links":                  {`find-links = ["a"]`, `find-links = ["b"]`, "https://pypi.org/simple a b"},
		"extra-index-url":             {`extra-index-url = ["a"]`, "", "a"},
		"no-index":                    {"no-index = true\nfind-links = [\"a\"]\n[[index]]\nurl = \"b\"\n", "", "a"},
		"no-index for every user":     {`find-links = ["a"]`, `no-index = true`, "a"},
		"the user's no-index":         {`no-index = false`, `no-index = true`, "https://pypi.org/simple"},
		"explicit":                    {"[[index]]\nname = \"a\"\nurl = \"a\"\nexplicit = true\n[[index]]\nurl = \"b\"\n", "", "b"},
		"only an explicit one":        {"[[index]]\nname = \"a\"\nurl = \"a\"\nexplicit = true\n", "", "https://pypi.org/simple"},
		"two of one name":             {"[[index]]\nname = \"x\"\nurl = \"a\"\n", "[[index]]\nname = \"x\"\nurl = \"b\"\n", "a"},
		"two defaults":                {"[[index]]\nurl = \"a\"\ndefault = true\n", "[[index]]\nurl = \"b\"\ndefault = true\n[[index]]\nurl = \"c\"\n", "a c"},
		"a default before index-url":  {`index-url = "a"`, "[[index]]\nurl = \"b\"\ndefault = true\n", "b"},
		"an explicit default is none": {"index-url = \"a\"\n[[index]]\nname = \"b\"\nurl = \"b\"\ndefault = true\nexplicit = true\n", "", ""},
	} {
		var user, system uvIndexOptions
		for content, o := range map[string]*uvIndexOptions{tc.user: &user, tc.system: &system} {
			if _, err := toml.Decode(content, o); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		var got []string
		for _, x := range user.over(system).withPyPI().used() {
			got = append(got, x.URL)
		}
		if strings.Join(got, " ") != tc.want {
			t.Errorf("%s: uv looks in %q, want %q", name, got, tc.want)
		}
	}
}

// TestUvSourceOrigin: a source is what uv 0.13.7 records of it.
func TestUvSourceOrigin(t *testing.T) {
	for source, receipt := range map[string]string{
		"/srv/my wheels/cow.whl":                                           `path = "/srv/my wheels/cow.whl"`,
		"file:///srv/my%20wheels/cow.whl#sha256=4a7a":                      `path = "/srv/my wheels/cow.whl"`,
		"file:///srv/cow/":                                                 `directory = "/srv/cow"`,
		"https://example.org/cow.whl":                                      `url = "https://example.org/cow.whl"`,
		"https://Example.org/cow%2D1.0.whl?x=1#sha256=4a7a":                `url = "https://example.org/cow%2D1.0.whl?x=1"`,
		"https://example.org/cow.tar.gz#egg=cow":                           `url = "https://example.org/cow.tar.gz"`,
		"https://example.org/cow.tar.gz#subdirectory=sub/a&sha256=4a7a":    `url = "https://example.org/cow.tar.gz", subdirectory = "sub/a"`,
		"git+https://github.com/org/cow":                                   `git = "https://github.com/org/cow"`,
		"git+https://github.com/org/cow@feature/x":                         `git = "https://github.com/org/cow?rev=feature%2Fx"`,
		"git+ssh://git@github.com/org/cow@v1#egg=cow&subdirectory=sub/dir": `git = "ssh://git@github.com/org/cow?subdirectory=sub%2Fdir&rev=v1"`,
	} {
		asked, err := parseUvReceipt("cow", []byte(`tool.requirements = [{ name = "cow", `+receipt+` }]`))
		if err != nil {
			t.Fatal(err)
		}
		if got := uvSourceOrigin(source); got != asked.Origin || len(asked.Options) > 0 {
			t.Errorf("uvSourceOrigin(%q) = %q, and the receipt gives %+v", source, got, asked)
		}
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
	listed := uvListed{Version: "1.0", Python: "3.12", Extras: []string{"a"}, With: []string{"six"}, Executables: []string{"good"}}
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
	listed := uvListed{Version: "1.0", Python: "3.12", Extras: []string{"old"}, With: []string{"six"}}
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
			t:       uvListed{Version: "1.0", With: []string{"b"}, Specifier: ">=1.0", PythonRequest: "3.12", PythonGone: true}, listed: true,
			want: uvInstall{Name: "x", Specifier: ">=1.0", Python: "3.12", With: []string{"b"}},
			keep: "1.0",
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

// uvToolHost runs uv_tool against a fake uv on PATH, for a user that is the
// one running the test, so commands run without switching. The fake prints
// the content of <dir>/list for tool list, fails for an install that names a
// requirement listed in <dir>/fail, and then removes pycowsay's environment and what
// is at its command, as uv does when a build fails, if <dir>/unbuilt is there. As uv
// removes the commands its record lists, it uninstalls by removing the paths listed in
// <dir>/receipt. An
// install leaves <dir>/asked, if it is there, as uv's receipt of pycowsay.
func uvToolHost(t *testing.T) (c *resource.Ctx, me, home, argsLog, dir string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	home = t.TempDir()
	fakeAccounts(t, map[string]string{u.Username: home})
	dir = t.TempDir()
	env := filepath.Join(home, ".local", "share", "uv", "tools", "pycowsay")
	argsLog = fakeTool(t, dir, "uv", `case "$*" in
*" tool list "*) cat `+dir+`/list 2>/dev/null ;;
*" tool install "*) for a; do last=$a; done; grep -qxF "$last" `+dir+`/fail 2>/dev/null && { [ ! -f `+dir+`/unbuilt ] || rm -rf `+env+` `+home+`/.local/bin/pycowsay; echo "error: $last failed" >&2; exit 2; }
  [ -f `+dir+`/asked ] && mkdir -p `+env+` && cp `+dir+`/asked `+env+`/`+uvReceipt+` ;;
*" tool uninstall "*) [ -f `+dir+`/receipt ] && while read -r p; do rm -f "$p"; done < `+dir+`/receipt ;;
esac
exit 0
`)
	onPath(t, dir)
	c = &resource.Ctx{Context: context.Background(), DataDir: filepath.Join(dir, "data")}
	// The run knows uv's version already.
	c.Keep(uvVersionKey(u.Username), func() (string, error) { return "0.14.0", nil })
	return c, u.Username, home, argsLog, dir
}

// TestUvToolKeepsOrigin: an update and a trigger that would drop what a person
// asked uv for fail before uv installs anything. A source says where the tool comes
// from, and an index of the user's uv.toml is one that tend's installs use.
func TestUvToolKeepsOrigin(t *testing.T) {
	const (
		listed = "pycowsay v0.0.0.2 [CPython 3.13.5]\n- pycowsay\n"
		index  = "[tool]\nrequirements = [{ name = \"pycowsay\" }]\n[tool.options]\nindex = [{ url = \"https://pypi.example.org/simple/\", default = false }]\n"
	)
	from := func(keys string) string { return "[tool]\nrequirements = [{ name = \"pycowsay\", " + keys + " }]\n" }
	elsewhere := func(origin string) string {
		return "pycowsay was installed from " + origin + ", which a reinstall by tend would replace with the package of that name on the index: set source, or uninstall it first"
	}
	unused := func(place string) string {
		return "pycowsay was installed from the " + place + ", where a reinstall by tend would not look first: put it in HOME/.config/uv/uv.toml, before any other, or uninstall pycowsay first"
	}
	other := unused("index https://pypi.example.org/simple/")
	wheel := from(`path = "/srv/cow.whl"`)
	pypi := from(`specifier = "==0.0.0.2"`) + "[tool.options]\nindex = [{ url = \"https://pypi.org/simple/\", default = true }]\n"
	for name, tc := range map[string]struct {
		receipt string
		list    string // listed when "", else what uv lists without its Python
		config  string // the user's uv.toml
		s, was  UvToolSpec
		want    string // "" when it is installed
	}{
		"the index":                        {receipt: from(`specifier = "==0.0.0.2"`)},
		"no receipt":                       {},
		"git":                              {receipt: from(`git = "https://github.com/org/cow?rev=v1"`), want: elsewhere("git+https://github.com/org/cow@v1")},
		"a wheel":                          {receipt: wheel, want: elsewhere("/srv/cow.whl")},
		"a login":                          {receipt: from(`url = "https://alice:s3cret@example.org/cow.whl?signature=s3cret"`), want: elsewhere("https://alice:****@example.org/cow.whl?****")},
		"its Python is gone":               {receipt: wheel, list: "No tools installed\n", want: elsewhere("/srv/cow.whl")},
		"a source":                         {receipt: wheel, s: UvToolSpec{Source: "/srv/cow.whl"}},
		"another source":                   {receipt: wheel, s: UvToolSpec{Source: "git+https://github.com/org/cow"}},
		"the source it had":                {receipt: wheel, was: UvToolSpec{Source: "/srv/cow.whl"}},
		"the source it had, with its hash": {receipt: from(`url = "https://example.org/cow.whl"`), was: UvToolSpec{Source: "https://example.org/cow.whl#sha256=4a7a"}},
		"not the source it had": {receipt: from(`git = "https://github.com/org/cow"`), was: UvToolSpec{Source: "/srv/cow.whl"},
			want: elsewhere("git+https://github.com/org/cow")},
		"an index":                {receipt: index, want: other},
		"an index of uv.toml":     {receipt: index, config: "[[index]]\nurl = \"https://bob:s3cret@pypi.example.org/simple\"\n"},
		"another index in it":     {receipt: index, config: "index-url = \"https://example.org/simple\"\n", want: other},
		"an explicit index of it": {receipt: index, config: "[[index]]\nname = \"a\"\nurl = \"https://pypi.example.org/simple\"\nexplicit = true\n", want: other},
		"an index, and a source":  {receipt: index, s: UvToolSpec{Source: "/srv/cow.whl"}},
		"PyPI, named":             {receipt: pypi},
		"PyPI, after another of uv.toml": {receipt: pypi, config: "[[index]]\nurl = \"https://pypi.example.org/simple\"\n",
			want: unused("index https://pypi.org/simple/")},
		"find-links":              {receipt: from(`extras = []`) + "[tool.options]\nfind-links = [\"file:///srv/wheels\"]\n", want: unused("find-links file:///srv/wheels")},
		"constraints":             {receipt: "[tool]\nrequirements = [{ name = \"pycowsay\" }]\nconstraints = [{ name = \"six\" }]\noverrides = [{ name = \"attrs\" }]\n", want: "pycowsay was installed with constraints and overrides, which a reinstall by tend would drop: uninstall it first"},
		"constraints and a wheel": {receipt: wheel + "constraints = [{ name = \"six\" }]\n", want: elsewhere("/srv/cow.whl")},
	} {
		t.Run(name, func(t *testing.T) {
			c, me, home, argsLog, dir := uvToolHost(t)
			env := filepath.Join(home, ".local", "share", "uv", "tools", "pycowsay")
			config := filepath.Join(home, ".config", "uv")
			for _, d := range []string{env, config} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.receipt != "" {
				mustWrite(t, filepath.Join(env, uvReceipt), tc.receipt, 0o644)
			}
			if tc.config != "" {
				mustWrite(t, filepath.Join(config, "uv.toml"), tc.config, 0o644)
			}
			if tc.list == "" {
				tc.list = listed
			} else {
				if err := os.Mkdir(filepath.Join(env, "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				mustLink(t, "/nonexistent/python3.13", filepath.Join(env, "bin", "python"))
			}
			mustWrite(t, filepath.Join(dir, "list"), tc.list, 0o644)
			tc.s.Name, tc.s.User = "pycowsay", me

			did := func(what string, err error) {
				t.Helper()
				ran, _ := os.ReadFile(argsLog)
				os.Remove(argsLog)
				installed := strings.Contains(string(ran), " tool install ")
				if tc.want == "" {
					if err != nil || !installed {
						t.Errorf("%s: %v; ran %s", what, err, ran)
					}
					return
				}
				if want := strings.ReplaceAll(tc.want, "HOME", home); err == nil || err.Error() != want {
					t.Errorf("%s: err = %v, want %s", what, err, want)
				}
				if installed {
					t.Errorf("%s: ran %s", what, ran)
				}
			}
			c.Applied = &tc.was
			did("update", UvTool.Update(c, &tc.s, nil, map[string]any{"with": []any{"six"}}))
			c.Applied = nil
			if tc.was.Source == "" {
				did("trigger", UvTool.Trigger(c, &tc.s, ""))
			}
		})
	}
}

// TestUvToolPythonGone: uv does not list a tool whose Python is gone. Its repair
// keeps what the config leaves open, or ignores, all the same: the version and the
// Python its environment has, and the pin and the Python request of uv's receipt.
func TestUvToolPythonGone(t *testing.T) {
	const (
		pinned = "[tool]\nrequirements = [{ name = \"pycowsay\", specifier = \"==0.0.0.1\" }, { name = \"six\" }]\npython = \"3.11\"\n"
		loose  = "[tool]\nrequirements = [{ name = \"pycowsay\", specifier = \">=0.0.0.1,<1\" }]\n"
		dist   = "pycowsay-0.0.0.1.dist-info"
	)
	for name, tc := range map[string]struct {
		receipt string
		dist    string // in site-packages; "" for none
		s       UvToolSpec
		ignored map[string]any
		want    []string // the installs of an update
		trigger string   // the first one of a trigger, if another than want's
	}{
		// A trigger installs the tool as it is.
		"a pin and a Python":       {receipt: pinned, dist: dist, want: []string{"--python 3.11 pycowsay==0.0.0.1"}},
		"a range":                  {receipt: loose, dist: dist, want: []string{"pycowsay==0.0.0.1", "pycowsay>=0.0.0.1,<1"}},
		"no receipt":               {dist: dist, want: []string{"pycowsay==0.0.0.1", "pycowsay"}},
		"not in its site-packages": {receipt: pinned, want: []string{"--python 3.11 pycowsay==0.0.0.1"}},
		"extras and with": {receipt: pinned, dist: dist, s: UvToolSpec{Extras: []string{"moo"}, With: []string{"attrs"}},
			want: []string{"--python 3.11 --with attrs pycowsay[moo]==0.0.0.1"}},
		"a Python in the config": {receipt: pinned, dist: dist, s: UvToolSpec{Python: "3.13"},
			want: []string{"--python 3.13 pycowsay==0.0.0.1"}, trigger: "--python 3.11 pycowsay==0.0.0.1"},
		"a version in the config": {receipt: pinned, dist: dist, s: UvToolSpec{Version: "0.0.0.2"},
			want: []string{"--python 3.11 pycowsay==0.0.0.2"}, trigger: "--python 3.11 pycowsay==0.0.0.1"},
		"a version in the config alone": {receipt: pinned, s: UvToolSpec{Version: "0.0.0.2"}, want: []string{"--python 3.11 pycowsay==0.0.0.2"}},
		"ignored": {receipt: pinned, dist: dist, s: UvToolSpec{Version: "0.0.0.2", Python: "3.13", With: []string{"attrs"}},
			ignored: map[string]any{"version": "0.0.0.2", "python": "3.13", "with": []any{"attrs"}},
			want:    []string{"--python 3.11 --with attrs pycowsay==0.0.0.1"}},
		"ignored, of no receipt": {dist: dist, s: UvToolSpec{Version: "0.0.0.2", Python: "3.13"},
			ignored: map[string]any{"version": "0.0.0.2", "python": "3.13"},
			want:    []string{"--python 3.11 pycowsay==0.0.0.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, me, home, argsLog, _ := uvToolHost(t)
			uvToolGone(t, home, tc.receipt, tc.dist)
			tc.s.Name, tc.s.User = "pycowsay", me
			installed := func(err error) (args []string) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range readLines(t, argsLog) {
					if _, a, ok := strings.Cut(l, " tool install "); ok {
						args = append(args, a)
					}
				}
				os.Remove(argsLog)
				return args
			}
			if got := installed(UvTool.Update(c, &tc.s, nil, tc.ignored)); !slices.Equal(got, tc.want) {
				t.Errorf("update installed %q, want %q", got, tc.want)
			}
			if tc.trigger != "" {
				tc.want[0] = tc.trigger
			}
			got := installed(UvTool.Trigger(c, &tc.s, ""))
			again := strings.Contains(got[0], "--reinstall-package pycowsay ")
			got[0] = strings.Replace(got[0], "--reinstall-package pycowsay ", "", 1)
			if !again || !slices.Equal(got, tc.want) {
				t.Errorf("trigger installed %q, reinstalling: %v, want %q", got, again, tc.want)
			}
		})
	}
}

// uvToolGone makes the environment of the user's pycowsay whose Python, a 3.11, is
// gone, with uv's receipt and dist in its site-packages, each if not "", and the link
// to its command. It returns the environment.
func uvToolGone(t *testing.T, home, receipt, dist string) (env string) {
	t.Helper()
	env = filepath.Join(home, ".local", "share", "uv", "tools", "pycowsay")
	for _, d := range []string{filepath.Join(env, "bin"), filepath.Join(env, "lib", "python3.11", "site-packages", dist)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustLink(t, "/nonexistent/python3.11", filepath.Join(env, "bin", "python"))
	mustWrite(t, filepath.Join(env, "pyvenv.cfg"), "home = /nonexistent\nimplementation = CPython\nuv = 0.14.0\nversion_info = 3.11.14\n", 0o644)
	mustWrite(t, filepath.Join(env, "bin", "pycowsay"), "#!"+env+"/bin/python\n", 0o755)
	mustLink(t, filepath.Join(env, "bin", "pycowsay"), filepath.Join(home, ".local", "bin", "pycowsay"))
	if receipt != "" {
		mustWrite(t, filepath.Join(env, uvReceipt), receipt, 0o644)
	}
	return env
}

// TestUvToolPythonGoneFails: a repair that fails says which attributes let another
// through, and leaves the environment and its command, which uv removes, as they were:
// the next apply keeps the same, and the tool runs again once its Python is back.
func TestUvToolPythonGoneFails(t *testing.T) {
	c, me, home, argsLog, dir := uvToolHost(t)
	receipt := "[tool]\nrequirements = [{ name = \"pycowsay\", specifier = \"==0.0.0.1\" }]\npython = \"3.11\"\n"
	env := uvToolGone(t, home, receipt, "pycowsay-0.0.0.1.dist-info")
	mustWrite(t, filepath.Join(dir, "fail"), "pycowsay==0.0.0.1\n", 0o644)
	mustWrite(t, filepath.Join(dir, "unbuilt"), "", 0o644)
	command := filepath.Join(home, ".local", "bin", "pycowsay")
	const (
		version = "\na reinstall keeps the version installed, 0.0.0.1: set version to install another"
		python  = "\na reinstall keeps the --python given to uv tool install, 3.11: set python to install it on another"
	)
	for _, tc := range []struct {
		what string
		s    UvToolSpec
		want string // the end of the error
	}{
		{"neither set", UvToolSpec{}, "error: pycowsay==0.0.0.1 failed" + version + python},
		{"again", UvToolSpec{}, "error: pycowsay==0.0.0.1 failed" + version + python},
		{"python set", UvToolSpec{Python: "3.13"}, "error: pycowsay==0.0.0.1 failed" + version},
		{"version set", UvToolSpec{Version: "0.0.0.1"}, "error: pycowsay==0.0.0.1 failed" + python},
	} {
		tc.s.Name, tc.s.User = "pycowsay", me
		if err := UvTool.Update(c, &tc.s, nil, map[string]any{}); err == nil || !strings.HasSuffix(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %s", tc.what, err, tc.want)
		}
		if got, err := os.ReadFile(filepath.Join(env, uvReceipt)); err != nil || string(got) != receipt || !uvEnvBroken(env) || installedDists(env)["pycowsay"] != "0.0.0.1" {
			t.Fatalf("%s: the environment is not back: %q, %v", tc.what, got, err)
		}
		if got, err := os.Readlink(command); got != filepath.Join(env, "bin", "pycowsay") {
			t.Fatalf("%s: the command is not back: %q, %v", tc.what, got, err)
		}
	}

	// uv removes what is at the command, also when a person put it there.
	os.Remove(command)
	mustWrite(t, command, "mine\n", 0o750)
	if err := UvTool.Update(c, &UvToolSpec{Name: "pycowsay", User: me}, nil, map[string]any{}); err == nil {
		t.Fatal("no error")
	}
	if fi, err := os.Lstat(command); err != nil || fi.Mode() != 0o750 || mustRead(t, command) != "mine\n" {
		t.Fatalf("the person's file is not back: %v, %v", fi, err)
	}

	// Another version is installed, and no copy of the environment stays.
	os.Remove(argsLog)
	if err := UvTool.Update(c, &UvToolSpec{Name: "pycowsay", User: me, Version: "0.0.0.2"}, nil, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if ran := readLines(t, argsLog); !slices.Contains(ran, "--no-progress --color never tool install --python 3.11 pycowsay==0.0.0.2") {
		t.Errorf("ran %q", ran)
	}
	entries, err := os.ReadDir(filepath.Dir(filepath.Dir(env)))
	if err != nil || len(entries) != 1 {
		t.Errorf("left %v, %v", entries, err)
	}
}

// TestUvToolMovedIndex: the indexes that uv wrote into the receipt when tend
// installed the tool were those of uv.toml, so another one there keeps tend from
// nothing. One that a person named since does.
func TestUvToolMovedIndex(t *testing.T) {
	c, me, home, argsLog, dir := uvToolHost(t)
	receipt := filepath.Join(home, ".local", "share", "uv", "tools", "pycowsay", uvReceipt)
	config := filepath.Join(home, ".config", "uv", "uv.toml")
	for _, d := range []string{filepath.Dir(receipt), filepath.Dir(config)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	asks := func(indexes ...string) string {
		s := "[tool]\nrequirements = [{ name = \"pycowsay\" }]\n"
		for _, x := range indexes {
			s += "[[tool.options.index]]\nurl = \"https://" + x + ".example.org/simple\"\n"
		}
		return s
	}
	// uv.toml has the index x now, "" for none, which an install's receipt names.
	moves := func(x string) {
		content, asked := "", asks()
		if x != "" {
			content, asked = "index-url = \"https://"+x+".example.org/simple\"\n", asks(x)
		}
		mustWrite(t, config, content, 0o644)
		mustWrite(t, filepath.Join(dir, "asked"), asked, 0o644)
	}
	s := &UvToolSpec{Name: "pycowsay", User: me}
	update := func() error { return UvTool.Update(c, s, nil, map[string]any{"with": []any{"six"}}) }
	trigger := func() error { return UvTool.Trigger(c, s, "") }
	installs := func(what string, err error) {
		t.Helper()
		ran, _ := os.ReadFile(argsLog)
		os.Remove(argsLog)
		if err != nil || !strings.Contains(string(ran), " tool install ") {
			t.Fatalf("%s: %v; ran %s", what, err, ran)
		}
	}
	refused := func(what, index string, err error) {
		t.Helper()
		if want := "pycowsay was installed from the index https://" + index + ".example.org/simple, where"; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %s", what, err, want)
		}
	}

	moves("a")
	_, before, err := UvTool.Create(c, s)
	if before != nil {
		t.Fatalf("found %v", before)
	}
	installs("create", err)
	mustWrite(t, filepath.Join(dir, "list"), "pycowsay v0.0.0.2 [CPython 3.13.5]\n- pycowsay\n", 0o644)
	moves("b")
	installs("update, with another index", update())
	moves("c")
	installs("trigger, with another index", trigger())
	// A person's upgrade adds what uv.toml has to what the receipt had.
	mustWrite(t, receipt, asks("c", "d"), 0o644)
	moves("d")
	installs("after an upgrade by hand", trigger())
	moves("")
	installs("trigger, with none", trigger())

	mustWrite(t, receipt, asks("a"), 0o644)
	refused("installed again by hand", "a", trigger())

	// Of one that is adopted, only what tend installed over it.
	moves("a")
	installs("with the index in uv.toml", update())
	moves("b")
	installs("once tend has installed it", update())

	// What a person installs after tend uninstalled it is theirs.
	if err := UvTool.Delete(c, &state.Record{Type: "uv_tool", Spec: mustJSON(t, s)}); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, receipt, asks("b"), 0o644)
	moves("")
	refused("installed by hand after its removal", "b", update())
	if left, _ := os.ReadDir(c.DataDir); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// TestUvToolLinkedData: what uv keeps for a user can be on another disk, behind a
// link that leads out of the home. uv follows it, and tend reads the receipt there.
func TestUvToolLinkedData(t *testing.T) {
	c, me, home, argsLog, dir := uvToolHost(t)
	if err := os.MkdirAll(filepath.Join(home, ".local", "share"), 0o755); err != nil {
		t.Fatal(err)
	}
	disk := t.TempDir()
	mustLink(t, disk, filepath.Join(home, ".local", "share", "uv"))
	mustWrite(t, filepath.Join(dir, "asked"), "[tool]\nrequirements = [{ name = \"pycowsay\" }]\n", 0o644)
	s := &UvToolSpec{Name: "pycowsay", User: me}
	_, _, err := UvTool.Create(c, s)
	if ran, _ := os.ReadFile(argsLog); err != nil || strings.Contains(string(ran), " tool uninstall ") {
		t.Fatalf("create: %v; ran %s", err, ran)
	}

	mustWrite(t, filepath.Join(dir, "list"), "pycowsay v0.0.0.2 [CPython 3.13.5]\n- pycowsay\n", 0o644)
	if err := UvTool.Trigger(c, s, ""); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	mustWrite(t, filepath.Join(disk, "tools", "pycowsay", uvReceipt), "[tool]\nrequirements = [{ name = \"pycowsay\", path = \"/srv/cow.whl\" }]\n", 0o644)
	if err := UvTool.Trigger(c, s, ""); err == nil || !strings.HasPrefix(err.Error(), "pycowsay was installed from /srv/cow.whl, which") {
		t.Fatalf("trigger, installed by hand from a wheel: %v", err)
	}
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
	rec := &state.Record{Type: "uv_tool", Spec: mustJSON(t, s)}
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
	// So does a trigger.
	if err := (uvToolImpl{}).Trigger(c, s); err != nil {
		t.Fatal(err)
	}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("trigger ran %q, want %q", got, want)
	}

	// The version it keeps can no longer be installed: the error says how
	// to install another.
	mustWrite(t, filepath.Join(dir, "fail"), "pycowsay==0.0.0.1\n", 0o644)
	if err := UvTool.Update(c, s, nil, map[string]any{}); err == nil ||
		!strings.HasSuffix(err.Error(), "\na reinstall keeps the version installed, 0.0.0.1: set version to install another") {
		t.Errorf("update to a version that is gone: %v", err)
	}
	ran()
	os.Remove(filepath.Join(dir, "fail"))

	// Removing it uninstalls it, created or adopted.
	if err := UvTool.Delete(c, rec); err != nil {
		t.Fatal(err)
	}
	if got, want := ran(), []string{"tool uninstall pycowsay"}; !slices.Equal(got, want) {
		t.Errorf("delete ran %q, want %q", got, want)
	}

	// A person pinned the tool and asked for a Python: the receipt says
	// so. An update keeps both, in one install.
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
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}

	// Nothing to remove with an environment uv does not list, whose Python
	// is there, nor without the environment.
	list("")
	if err := UvTool.Delete(c, rec); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(env); err != nil {
		t.Fatal(err)
	}
	if err := UvTool.Delete(c, rec); err != nil {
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

// TestUvToolFoundWithoutUv: with uv not installed yet, a tool that is there
// already is found by its receipt, so it is adopted rather than taken for
// tend's own.
func TestUvToolFoundWithoutUv(t *testing.T) {
	_, me, home, _, _ := uvToolHost(t)
	offPath(t, "uv")
	c := &resource.Ctx{Context: context.Background()}
	s := &UvToolSpec{Name: "pycowsay", User: me, Version: "0.0.0.1"}
	env := filepath.Join(home, ".local", "share", "uv", "tools", "pycowsay")
	if err := os.MkdirAll(env, 0o755); err != nil {
		t.Fatal(err)
	}
	if o, ok, err := UvTool.Read(c, s); err != nil || ok {
		t.Fatalf("a directory without a receipt: %v, %v, %v", o, ok, err)
	}
	mustWrite(t, filepath.Join(env, "uv-receipt.toml"), "[tool]\n", 0o644)
	if o, ok, err := UvTool.Read(c, s); err != nil || !ok || !reflect.DeepEqual(o, map[string]any{"problems": []any{"uv is not installed"}}) {
		t.Fatalf("Read = %v, %v, %v", o, ok, err)
	}
}

// TestUvToolDeleteKeepsForeign: uv tool uninstall removes every command its
// record lists, whatever is there; the removal of a tool keeps what is not
// the tool's command, and leaves no second link behind.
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
	rec := &state.Record{Type: "uv_tool", Spec: mustJSON(t, s)}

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
