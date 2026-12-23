package resources

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCheckNpmName(t *testing.T) {
	for _, ok := range []string{"typescript", "@vue/cli", "JSONStream", "lodash.merge", "@babel/parser", "a", "1", "x~y", "@a-b/c_d.e",
		strings.Repeat("a", 214), "@s/" + strings.Repeat("a", 211)} {
		if err := checkNpmName(ok); err != nil {
			t.Errorf("checkNpmName(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "semver@7.6.3", "git@1.1", "/app dir; rm -rf /", "a b", "a;b", "$(x)", "a'b", "a(b)", "a!b", "a*b",
		".hidden", "_x", "-x", "@scope", "@scope/", "@/x", "a/b", "@a/b/c", "@x/..", "@x/.", "..", "node_modules", "favicon.ico",
		"@.a/b", "@_a/b", strings.Repeat("a", 215), "@s/" + strings.Repeat("a", 212), "café", "a\nb"} {
		want := "name " + strconv.Quote(bad) + ` must be an npm package name, such as "typescript" or "@vue/cli"`
		if err := checkNpmName(bad); err == nil || err.Error() != want {
			t.Errorf("checkNpmName(%q) = %v, want %s", bad, err, want)
		}
	}
}

func TestCheckSemver(t *testing.T) {
	for _, ok := range []string{"7.6.3", "0.0.0", "1.0.0-beta.1", "2.0.0-rc.1+build.5", "1.0.0+20130313144700", "1.0.0-0.3.7", "1.0.0-x.7.z.92",
		"1.0.0-alpha-a.b-c", "1.0.0-0a", "10.20.30"} {
		if err := checkSemver(ok); err != nil {
			t.Errorf("checkSemver(%q): %v", ok, err)
		}
	}
	const generic = ` must be one exact version, such as "1.2.3": not a range or a tag, such as "^1.2.0", "1.2" or "latest"`
	for bad, want := range map[string]string{
		"^7.6.0":     generic,
		"~1.2":       generic,
		"7.x":        generic,
		">=1.0.0":    generic,
		"latest":     generic,
		"7.6":        generic,
		"7":          generic,
		"01.2.3":     generic,
		"1.02.3":     generic,
		"1.0.0-01":   generic,
		"1.0.0-":     generic,
		"1.0.0+":     generic,
		"1.0.0-a..b": generic,
		"":           generic,
		" 1.0.0":     generic,
		"1.0.0 ":     generic,
		"vv1.0.0":    generic,
		"v7.6":       generic,
		"v7.6.3":     `: write it without the "v"`,
		"=7.6.3":     `: write it without the "="`,
		"v1.0.0-rc1": `: write it without the "v"`,
	} {
		w := "version " + strconv.Quote(bad) + want
		if want != generic {
			w = "version " + strconv.Quote(bad) + " must be one exact version" + want
		}
		if err := checkSemver(bad); err == nil || err.Error() != w {
			t.Errorf("checkSemver(%q) = %v, want %s", bad, err, w)
		}
	}
}

func TestReadPackageJSON(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "package.json")
	if err := os.WriteFile(p, []byte(`{"name":"@babel/parser","version":"7.24.0","bin":{"parser":"./bin/babel-parser.js"},"main":"x.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg, err := readPackageJSON(dir)
	if err != nil || pkg.Name != "@babel/parser" || pkg.Version != "7.24.0" || string(pkg.Bin) != `{"parser":"./bin/babel-parser.js"}` {
		t.Fatalf("readPackageJSON = %+v, %v", pkg, err)
	}

	missing := filepath.Join(dir, "missing")
	if _, err := readPackageJSON(missing); !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(missing, "package.json")) {
		t.Errorf("missing: %v", err)
	}
	if err := os.WriteFile(p, []byte(`{"name": "x",`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPackageJSON(dir); err == nil || !strings.HasPrefix(err.Error(), p+": ") || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("malformed: %v", err)
	}
	if err := os.WriteFile(p, []byte(`{"name": 7}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPackageJSON(dir); err == nil || !strings.HasPrefix(err.Error(), p+": ") {
		t.Errorf("name not a string: %v", err)
	}
	other := t.TempDir()
	if err := os.Symlink(filepath.Join(other, "gone.json"), filepath.Join(other, "package.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := readPackageJSON(other); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("dangling link: %v", err)
	}
}

func TestPackageBins(t *testing.T) {
	for _, tc := range []struct {
		name, bin string
		want      map[string]string
	}{
		{"semver", `"bin/semver.js"`, map[string]string{"semver": "bin/semver.js"}},
		{"@babel/parser", `"./bin/babel-parser.js"`, map[string]string{"parser": "bin/babel-parser.js"}},
		{"typescript", `{"tsc":"./bin/tsc","tsserver":"./bin/tsserver"}`, map[string]string{"tsc": "bin/tsc", "tsserver": "bin/tsserver"}},
		{"x", `{"../x":"a.js","a/b":"b.js","c:d":"c.js","e\\f":"e.js",".":"dot.js","..":"dots.js","":"empty.js","g/":"g.js","/":"slash.js"}`,
			map[string]string{"x": "a.js", "b": "b.js", "d": "c.js", "f": "e.js", "g": "g.js"}},
		{"x", `{"a":"./bin/x.js","b":"../../etc/passwd","c":"","d":7,"e":null,"f":"bin\\win.js","g":"/abs/x.js","h":"."}`,
			map[string]string{"a": "bin/x.js", "b": "etc/passwd", "f": "bin/win.js", "g": "abs/x.js"}},
		{"x", `["bin/one.js","./two.js",3]`, map[string]string{"one.js": "bin/one.js", "two.js": "two.js"}},
		{"x", `{"a/x":"1.js","b/x":"2.js"}`, map[string]string{"x": "2.js"}},
		{"x", `{}`, nil},
		{"x", `{"c":""}`, nil},
		{"x", `""`, nil},
		{"", `"bin/x.js"`, nil},
		{"x", `null`, nil},
		{"x", `7`, nil},
		{"x", `true`, nil},
		{"x", ``, nil},
	} {
		var raw json.RawMessage
		if tc.bin != "" {
			raw = json.RawMessage(tc.bin)
		}
		got := packageBins(pkgJSON{Name: tc.name, Bin: raw})
		if !maps.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("packageBins(%s, %s) = %q, want %q", tc.name, tc.bin, got, tc.want)
		}
	}

	// directories.bin: each of its files, unless bin is set.
	for _, tc := range []struct {
		pkg, dir string
	}{
		{`{"directories":{"bin":"./cmds/"}}`, "cmds"},
		{`{"directories":{"bin":"../../etc"}}`, "etc"},
		{`{"directories":{"bin":"/abs"}}`, "abs"},
		{`{"directories":{"bin":"."},"bin":null}`, "."},
		{`{"directories":{"bin":"cmds"},"bin":""}`, "cmds"},
		{`{"directories":{"bin":"cmds"},"bin":"x.js"}`, ""},
		{`{"directories":{"bin":"cmds"},"bin":{"x":"x.js"}}`, ""},
		{`{"directories":{"bin":""}}`, ""},
		{`{"directories":{"bin":["a"]}}`, ""},
		{`{"directories":{"lib":"lib"}}`, ""},
		{`{"directories":"cmds"}`, ""},
		{`{}`, ""},
	} {
		p, err := decodePackageJSON("package.json", []byte(tc.pkg))
		if err != nil {
			t.Fatal(err)
		}
		if dir, ok := p.binDir(); dir != tc.dir || ok != (tc.dir != "") {
			t.Errorf("binDir(%s) = %q, %v, want %q", tc.pkg, dir, ok, tc.dir)
		}
	}
	if got, want := packageBins(pkgJSON{Name: "x", BinFiles: []string{"cmds/a", "cmds/b", "cmds/more/b"}}), map[string]string{"a": "cmds/a", "b": "cmds/more/b"}; !maps.Equal(got, want) {
		t.Errorf("packageBins = %q, want %q", got, want)
	}

	// From a package.json without bin.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"lodash","version":"4.17.21"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if pkg, err := readPackageJSON(dir); err != nil || packageBins(pkg) != nil {
		t.Errorf("no bin: %+v, %v", pkg, err)
	}
}
