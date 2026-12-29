package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

// tree makes a source tree in a new directory. Entries: "f:<path>" a file
// with its own path as content, "d:<path>" a directory, "l:<path>:<target>"
// a symbolic link, "p:<path>" a FIFO.
func tree(t *testing.T, entries ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, e := range entries {
		kind, rest, _ := strings.Cut(e, ":")
		p := filepath.Join(root, strings.SplitN(rest, ":", 2)[0])
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		switch kind {
		case "f":
			err = os.WriteFile(p, []byte(rest), 0o644)
		case "d":
			err = os.Mkdir(p, 0o755)
		case "l":
			err = os.Symlink(strings.SplitN(rest, ":", 2)[1], p)
		case "p":
			err = syscall.Mkfifo(p, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// call calls a config function as a config in dir would.
func call(dir, name string, args ...cty.Value) (cty.Value, error) {
	return Functions(dir, false)[name].Call(args)
}

// strs lists a set's strings, or a map's keys and values as "key=value",
// sorted.
func strs(t *testing.T, v cty.Value) []string {
	t.Helper()
	var out []string
	for it := v.ElementIterator(); it.Next(); {
		k, e := it.Element()
		if v.Type().IsMapType() {
			out = append(out, k.AsString()+"="+e.AsString())
		} else {
			out = append(out, e.AsString())
		}
	}
	slices.Sort(out)
	return out
}

var sourceTree = []string{
	"f:a.conf", "f:b.conf", "f:.hidden", "f:sub/x.conf", "f:sub/deep/y.txt",
	"f:bin/run.sh", "f:yet () another {} file $$ __.txt", "d:empty",
	"l:link-rel:a.conf", "l:link-abs:/usr/share", "l:dangling:nowhere",
	"l:loop:.", "l:sub/loop:..", "l:sub/self:self", "l:dirlink:sub", "p:fifo",
}

func TestListings(t *testing.T) {
	root := tree(t, sourceTree...)
	cases := []struct {
		fn, pattern string
		want        string
	}{
		{"fileset", "**", ".hidden a.conf b.conf bin/run.sh sub/deep/y.txt sub/x.conf yet () another {} file $$ __.txt"},
		{"dirset", "**", "bin empty sub sub/deep"},
		{"symlinkset", "**", "dangling=nowhere dirlink=sub link-abs=/usr/share link-rel=a.conf loop=. sub/loop=.. sub/self=self"},
		{"fileset", "*", ".hidden a.conf b.conf yet () another {} file $$ __.txt"},
		{"dirset", "*", "bin empty sub"},
		{"fileset", "**/*.conf", "a.conf b.conf sub/x.conf"},
		{"fileset", "sub/**", "sub/deep/y.txt sub/x.conf"},
		{"dirset", "sub/**", "sub sub/deep"},
		{"symlinkset", "sub/**", "sub/loop=.. sub/self=self"},
		{"fileset", "{a,b}.conf", "a.conf b.conf"},
		{"fileset", "{a,b}.conf{,.bak}", "a.conf b.conf"},
		{"fileset", "sub/{x.conf,deep/*}", "sub/deep/y.txt sub/x.conf"},
		{"fileset", `yet*\{\}*`, "yet () another {} file $$ __.txt"},
		{"fileset", "[ab]*", "a.conf b.conf"},
		{"dirset", "[ab]*", "bin"},
		{"fileset", ".*", ".hidden"},
		{"fileset", "a.conf", "a.conf"},
		{"fileset", "missing.conf", ""},
		// A link named literally is the link, whether or not it resolves.
		{"symlinkset", "dangling", "dangling=nowhere"},
		{"symlinkset", "sub/self", "sub/self=self"},
		{"symlinkset", "{link-rel,dirlink}", "dirlink=sub link-rel=a.conf"},
		{"fileset", "link-rel", ""},
		{"dirset", "dirlink", ""},
	}
	for _, c := range cases {
		v, err := call(filepath.Dir(root), c.fn, cty.StringVal(filepath.Base(root)), cty.StringVal(c.pattern))
		if err != nil {
			t.Errorf("%s(%q): %v", c.fn, c.pattern, err)
			continue
		}
		if got := strings.Join(strs(t, v), " "); got != c.want {
			t.Errorf("%s(%q):\n got %s\nwant %s", c.fn, c.pattern, got, c.want)
		}
	}
}

func TestAlternatives(t *testing.T) {
	cases := map[string]string{
		"x":             "x",
		"{a,b}.conf":    "a.conf b.conf",
		"a{b,c{d,e}}":   "ab acd ace",
		"{a,b}/{c,d}":   "a/c a/d b/c b/d",
		"x{,.bak}":      "x x.bak",
		`\{a,b\}`:       `\{a,b\}`,
		"[{,]x":         "[{,]x",
		"{[],}]a,b}":    "[],}]a b",
		"{**/c/**,*.d}": "**/c/** *.d",
	}
	for pattern, want := range cases {
		if got := strings.Join(alternatives(pattern), " "); got != want {
			t.Errorf("%s: got %q, want %q", pattern, got, want)
		}
	}
}

func TestListingsFinishOnLoops(t *testing.T) {
	root := tree(t, "f:a", "l:loop:.", "l:sub/loop:..", "f:sub/b")
	done := make(chan error)
	go func() {
		_, err := call(root, "fileset", cty.StringVal("."), cty.StringVal("**"))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fileset followed a loop")
	}
}

func TestListingsOfALinkedDirectory(t *testing.T) {
	// path itself may be a link: it is followed.
	src := tree(t, "f:sub/a")
	dir := t.TempDir()
	if err := os.Symlink(src, filepath.Join(dir, "src")); err != nil {
		t.Fatal(err)
	}
	v, err := call(dir, "fileset", cty.StringVal("src"), cty.StringVal("**"))
	if err != nil || strings.Join(strs(t, v), " ") != "sub/a" {
		t.Fatalf("%v %v", v, err)
	}
}

func TestListingErrors(t *testing.T) {
	root := tree(t, append(sourceTree, "f:caf\u0065\u0301/x")...)
	bad := tree(t, "f:ok")
	badErr := os.WriteFile(filepath.Join(bad, "\xff"), nil, 0o644)
	if badErr != nil && !errors.Is(badErr, syscall.EILSEQ) {
		t.Fatal(badErr)
	}
	badLink := tree(t, "l:l:\xff")
	nfdLink := tree(t, "l:l:caf\u0065\u0301")
	cases := []struct {
		fn, path, pattern, want string
	}{
		{"fileset", "missing", "**", "no such file or directory"},
		{"fileset", "a.conf", "**", "a.conf is not a directory"},
		{"dirset", "a.conf", "**", "a.conf is not a directory"},
		{"fileset", ".", "", "pattern must not be empty"},
		{"fileset", ".", "[", `pattern "[" is not valid`},
		{"fileset", ".", "/a.conf", `pattern "/a.conf" must be relative to the directory`},
		{"fileset", ".", "./a.conf", `must not have . or .. segments`},
		{"fileset", ".", "sub/../a.conf", `must not have . or .. segments`},
		{"symlinkset", ".", "..", `must not have . or .. segments`},
		{"fileset", ".", "sub//x.conf", `pattern "sub//x.conf" has an empty segment: remove the extra /`},
		{"dirset", ".", "sub/", `pattern "sub/" has an empty segment`},
		// Each alternative is checked as the pattern it makes.
		{"dirset", ".", "{sub/,bin}", `pattern "{sub/,bin}" has an empty segment: remove the extra /`},
		{"dirset", ".", "{bin,{empty,sub/}}", `pattern "{bin,{empty,sub/}}" has an empty segment`},
		{"fileset", ".", "{a,b}/{x,/y}", `pattern "{a,b}/{x,/y}" has an empty segment`},
		{"fileset", ".", "{..,sub}/x.conf", `pattern "{..,sub}/x.conf" must not have . or .. segments`},
		{"fileset", ".", "sub/{.,deep}/*", `must not have . or .. segments`},
		{"fileset", ".", "{/a.conf,b.conf}", `pattern "{/a.conf,b.conf}" must be relative to the directory`},
		{"fileset", ".", "{a.conf,}", `pattern "{a.conf,}" can match the directory itself: remove the empty alternative`},
		{"fileset", ".", "caf*/*", `rename it: tend paths must be UTF-8 in NFC`},
		{"fileset", ".", "loop/a.conf", "/loop is a symbolic link: point path at its target instead"},
		{"fileset", ".", "dirlink/*", "/dirlink is a symbolic link: point path at its target instead"},
		{"dirset", ".", "dirlink/**", "/dirlink is a symbolic link: point path at its target instead"},
	}
	for _, c := range cases {
		_, err := call(root, c.fn, cty.StringVal(c.path), cty.StringVal(c.pattern))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s(%q, %q): %v, want %q", c.fn, c.path, c.pattern, err, c.want)
		}
	}
	// A Mac's disk holds no such name.
	if _, err := call(bad, "fileset", cty.StringVal("."), cty.StringVal("*")); badErr == nil && (err == nil || !strings.Contains(err.Error(), `\xff": rename it`)) {
		t.Errorf("non-UTF-8 name: %v", err)
	}
	for _, dir := range []string{badLink, nfdLink} {
		if _, err := call(dir, "symlinkset", cty.StringVal("."), cty.StringVal("*")); err == nil || !strings.Contains(err.Error(), "link targets must be UTF-8 in NFC") {
			t.Errorf("target: %v", err)
		}
		// fileset does not return links, so their targets do not matter.
		if _, err := call(dir, "fileset", cty.StringVal("."), cty.StringVal("*")); err != nil {
			t.Errorf("fileset: %v", err)
		}
	}
	if os.Geteuid() != 0 {
		closed := tree(t, "f:closed/x")
		if err := os.Chmod(filepath.Join(closed, "closed"), 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Join(closed, "closed"), 0o755)
		if _, err := call(closed, "fileset", cty.StringVal("."), cty.StringVal("**")); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("unreadable directory: %v", err)
		}
	}
}

func TestJSONDecode(t *testing.T) {
	const text = `{"name": "a", "ports": [80, "x", null], "on": true, "none": {}}`
	got, err := call("", "jsondecode", cty.StringVal(text))
	want := cty.ObjectVal(map[string]cty.Value{
		"name": cty.StringVal("a"), "on": cty.True, "none": cty.EmptyObjectVal,
		"ports": cty.TupleVal([]cty.Value{cty.NumberIntVal(80), cty.StringVal("x"), cty.NullVal(cty.DynamicPseudoType)}),
	})
	if err != nil || !got.RawEquals(want) {
		t.Errorf("%#v %v", got, err)
	}
	// A key that is there twice would drop a host without a word.
	for _, text := range []string{"", "{", "{} x", "{}}", `{"a": 1, "a": 2}`, `[{"a": {"b": 1, "b": 1}}]`} {
		if v, err := call("", "jsondecode", cty.StringVal(text)); err == nil {
			t.Errorf("%q: %#v", text, v)
		}
	}
	// An unknown text, as that of an unset variable while a config is checked.
	if v, err := call("", "jsondecode", cty.UnknownVal(cty.String)); err != nil || v.IsKnown() {
		t.Errorf("unknown: %#v %v", v, err)
	}
}

// evaluated returns the value of an expression as jsonencode writes it, or "error: " and why
// it has none.
func evaluated(t *testing.T, expr string, partial bool) string {
	t.Helper()
	parsed, diags := hclsyntax.ParseExpression([]byte(expr), "x.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(expr, diags)
	}
	v, diags := Evaluate(parsed, &hcl.EvalContext{Functions: Functions("", partial)})
	switch {
	case diags.HasErrors():
		return "error: " + diags.Error()
	case !v.IsWhollyKnown():
		return "unknown"
	}
	out, err := stdlib.JSONEncode(v)
	if err != nil {
		t.Fatal(expr, err)
	}
	return out.AsString()
}

func TestExpressions(t *testing.T) {
	os.Unsetenv("TEND_TEST_UNSET")
	for expr, want := range map[string]string{
		`try({ a = 1 }.a, 2)`:                       "1",
		`try({ a = 1 }.b, 2)`:                       "2",
		`try({ a = 1 }.b, [][0], "x")`:              `"x"`,
		`try({ a = null }.a, 2)`:                    "null",
		`try(env("TEND_TEST_UNSET"), "dev")`:        `"dev"`,
		`[for x in [{ p = 1 }, {}] : try(x.p, 80)]`: "[1,80]",
		`try(try({}.a), try({}.b, 3))`:              "3",
		`try({}.a, {}["b"])`:                        `error: no argument has a value:`,
		`try()`:                                     "error: at least one argument",
		`try(var.nope, 1)`:                          "1", // declared or not is seen before
		`can({ a = 1 }.a)`:                          "true",
		`can({ a = 1 }.b)`:                          "false",
		`can(regex("^v[0-9]", "v1"))`:               "true",
		`can(regex("^v[0-9]", "1"))`:                "false",

		`one([])`:                "null",
		`one(["a"])`:             `"a"`,
		`one(toset([]))`:         "null",
		`one(toset(["a", "a"]))`: `"a"`,
		`one([[1, 2]])`:          "[1,2]",
		`one(["a", "b"])`:        "error: the list has 2 elements, not one or none",
		`one(toset(["a", "b"]))`: "error: the list has 2 elements, not one or none",
		`one("a")`:               "error: it takes a list or a set, not string",
		`one({ a = 1 })`:         "error: it takes a list or a set, not object",

		`regex("[0-9]+", "a12b3")`:                     `"12"`,
		`regex("([a-z])([0-9]+)", "a12b3")`:            `["a","12"]`,
		`regex("(?P<name>[a-z])(?P<n>[0-9]+)", "a12")`: `{"n":"12","name":"a"}`,
		`regex("x", "a")`:                              "error: did not match",
		`regex("(", "a")`:                              "error: missing closing )",

		`replace("a1b22", "/[0-9]+/", "-")`: `"a-b-"`,
		`replace("ab", "/(a)(b)/", "$2$1")`: `"ba"`,
		`replace("a.b", ".", "-")`:          `"a-b"`,
		`replace("a/b", "/", "-")`:          `"a-b"`,
		`replace("http://x//y", "//", "/")`: `"http:/x/y"`,
		`replace("/etc/x", "/etc", "/opt")`: `"/opt/x"`,
		`replace("a", "/(/", "")`:           "error: error parsing regexp",

		`base64encode("é")`:       `"w6k="`,
		`base64decode("w6k=")`:    `"é"`,
		`base64decode("w6k")`:     "error: illegal base64 data",
		`base64decode("/w==")`:    "error: not valid UTF-8",
		`urlencode("a b/c+d&é%")`: `"a+b%2Fc%2Bd%26%C3%A9%25"`,

		`yamldecode("a: 1\nb: [x, true, ~]\nc: {}\n")`:                              `{"a":1,"b":["x",true,null],"c":{}}`,
		`yamldecode("x: &x {p: 1, q: 1}\nz: {<<: *x, p: 2}\n").z`:                   `{"p":2,"q":1}`,
		`yamldecode("a: 1\na: 2\n")`:                                                `error: mapping key "a" already defined at line 1`,
		`yamldecode("- {b: {c: 1, c: 1}}")`:                                         `error: mapping key "c" already defined at line 1`,
		`yamldecode("a: 1\n---\na: 2\n")`:                                           "error: extra content",
		`yamldecode("a: [")`:                                                        "error: not valid YAML",
		`yamldecode("")`:                                                            "error: missing start of document",
		`yamlencode({ b = "yes", a = 1, c = "0644", d = null, e = [] })`:            `"\"a\": 1\n\"b\": \"yes\"\n\"c\": \"0644\"\n\"d\": null\n\"e\": []\n"`,
		`yamldecode(yamlencode({ on = "no", m = "a: b\nc\n", l = [{ x = 1.5 }] }))`: `{"l":[{"x":1.5}],"m":"a: b\nc\n","on":"no"}`,
	} {
		got := evaluated(t, expr, false)
		if reason, fails := strings.CutPrefix(want, "error: "); got != want && !(fails && strings.HasPrefix(got, "error: ") && strings.Contains(got, reason)) {
			t.Errorf("%s = %s, want %s", expr, got, want)
		}
	}
	// While a config is checked, what is not known yet can still fail.
	const unset = `env("TEND_TEST_UNSET")`
	for _, expr := range []string{
		`try(` + unset + `, 1)`, `try({ a = ` + unset + ` }, 1)`, `can(` + unset + `)`, `one([` + unset + `])`, `one(toset([` + unset + `, "a"]))`,
		`regex("a", ` + unset + `)`, `regex(` + unset + `, "a")`, `base64decode(` + unset + `)`, `yamldecode(` + unset + `)`, `yamlencode([` + unset + `])`, `replace("a", ` + unset + `, "")`,
	} {
		if got := evaluated(t, expr, true); got != "unknown" {
			t.Errorf("%s = %s, want unknown", expr, got)
		}
	}
}

func TestPlistEncode(t *testing.T) {
	got, err := call("", "plistencode", cty.ObjectVal(map[string]cty.Value{
		"b": cty.TupleVal([]cty.Value{cty.NumberIntVal(1), cty.MustParseNumberVal("0.5"), cty.StringVal("x")}),
		"a": cty.SetVal([]cty.Value{cty.StringVal("z"), cty.StringVal("y")}),
	}))
	want := "\t<dict>\n\t\t<key>a</key>\n\t\t<array>\n\t\t\t<string>y</string>\n\t\t\t<string>z</string>\n\t\t</array>\n" +
		"\t\t<key>b</key>\n\t\t<array>\n\t\t\t<integer>1</integer>\n\t\t\t<real>0.5</real>\n\t\t\t<string>x</string>\n\t\t</array>\n\t</dict>\n</plist>\n"
	if err != nil || !strings.HasSuffix(got.AsString(), want) {
		t.Errorf("%#v %v", got, err)
	}
	for name, v := range map[string]cty.Value{
		"a.b is null": cty.ObjectVal(map[string]cty.Value{"a": cty.ObjectVal(map[string]cty.Value{"b": cty.NullVal(cty.DynamicPseudoType)})}),
		"[0] is null": cty.ListVal([]cty.Value{cty.NullVal(cty.String)}),
		"null":        cty.NullVal(cty.String),
	} {
		if got, err := call("", "plistencode", v); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %#v %v", name, got, err)
		}
	}
	// As a value from the host while a config is checked.
	if v, err := call("", "plistencode", cty.ObjectVal(map[string]cty.Value{"a": cty.UnknownVal(cty.String)})); err != nil || v.IsKnown() {
		t.Errorf("unknown: %#v %v", v, err)
	}
}

func TestFileFunctions(t *testing.T) {
	dir := tree(t, "d:d", "f:text")
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin"), all, 0o644); err != nil {
		t.Fatal(err)
	}

	// Binary content is refused by file() and templatefile(), and passes
	// through filebase64 byte for byte.
	for _, fn := range []string{"file", "templatefile"} {
		args := []cty.Value{cty.StringVal("bin")}
		if fn == "templatefile" {
			args = append(args, cty.EmptyObjectVal)
		}
		if _, err := call(dir, fn, args...); err == nil || !strings.Contains(err.Error(), "bin is not valid UTF-8: use filebase64 for binary files") {
			t.Errorf("%s: %v", fn, err)
		}
	}
	v, err := call(dir, "filebase64", cty.StringVal("bin"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := base64.StdEncoding.DecodeString(v.AsString()); err != nil || string(got) != string(all) {
		t.Fatalf("filebase64: %v %v", got, err)
	}
	if v, err := call(dir, "file", cty.StringVal("text")); err != nil || v.AsString() != "text" {
		t.Fatalf("file: %v %v", v, err)
	}
	if _, err := call(dir, "filebase64", cty.StringVal("d")); err == nil || !strings.Contains(err.Error(), "d is not a regular file") {
		t.Errorf("filebase64 of a directory: %v", err)
	}

	for path, want := range map[string]string{"text": "true", "bin": "true", "nope": "false", "d/nope": "false", "d": "d is not a regular file"} {
		v, err := call(dir, "fileexists", cty.StringVal(path))
		if got := fmt.Sprint(err); err == nil && fmt.Sprint(v.True()) != want || err != nil && !strings.Contains(got, want) {
			t.Errorf("fileexists of %s: %#v %v", path, v, err)
		}
	}

	for mode, want := range map[os.FileMode]bool{0o644: false, 0o664: false, 0o655: false, 0o755: true, 0o775: true, 0o711: true} {
		p := filepath.Join(dir, "m")
		os.WriteFile(p, nil, 0o600)
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		v, err := call(dir, "fileexecutable", cty.StringVal("m"))
		if err != nil || v.True() != want {
			t.Errorf("fileexecutable(%o) = %v, %v", mode, v, err)
		}
	}
	if err := os.Chmod(filepath.Join(dir, "m"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("m", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if v, err := call(dir, "fileexecutable", cty.StringVal("link")); err != nil || !v.True() {
		t.Errorf("fileexecutable of a link to an executable: %v %v", v, err)
	}
	if _, err := call(dir, "fileexecutable", cty.StringVal("d")); err == nil || !strings.Contains(err.Error(), "d is not a regular file") {
		t.Errorf("fileexecutable of a directory: %v", err)
	}
}

const mirrorConfig = `
locals {
  src  = "files/app"                        # relative to this .hcl file's directory
  skip = "{**/__pycache__/**,**/.DS_Store}" # left out of the mirror
}

directory "app" {
  path            = "/opt/app"
  purge_unmanaged = true
  purge_exclude   = ["__pycache__"] # what Python writes on the host
}

directory "app_tree" {
  for_each        = setsubtract(dirset(local.src, "**"), dirset(local.src, local.skip))
  path            = "${directory.app.path}/${each.key}"
  purge_unmanaged = true
  purge_exclude   = ["__pycache__"]
}

file "app" {
  for_each       = setsubtract(fileset(local.src, "**"), fileset(local.src, local.skip))
  path           = "${directory.app.path}/${each.key}"
  content_base64 = filebase64("${local.src}/${each.key}")
  mode           = fileexecutable("${local.src}/${each.key}") ? "0755" : "0644"
  depends_on     = [directory.app_tree]
}

symlink "app" {
  for_each   = symlinkset(local.src, "**")
  path       = "${directory.app.path}/${each.key}"
  target     = each.value
  depends_on = [directory.app_tree]
}
`

func TestMirrorRecipe(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl":                        mirrorConfig,
		"files/app/a.conf":                "a",
		"files/app/sub/b.conf":            "b",
		"files/app/__pycache__/x.pyc":     "\x00",
		"files/app/sub/__pycache__/y.pyc": "\x00",
		"files/app/.DS_Store":             "\x00",
		"files/app/bin/run.sh":            "#!/bin/sh\n",
	})
	if err := os.Mkdir(filepath.Join(dir, "files/app/empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "files/app/bin/run.sh"), 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../a.conf", filepath.Join(dir, "files/app/sub/a")); err != nil {
		t.Fatal(err)
	}
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	var addrs []string
	for _, r := range g.Resources {
		addrs = append(addrs, r.Address())
		// Each names the block of directories, not every directory in it.
		if deps := strings.Join(r.DependsOn, " "); r.Type != "directory" && deps != "directory.app directory.app_tree" {
			t.Errorf("%s depends on %s", r.Address(), deps)
		}
	}
	want := `directory.app directory.app_tree["bin"] directory.app_tree["empty"] directory.app_tree["sub"] ` +
		`file.app["a.conf"] file.app["bin/run.sh"] file.app["sub/b.conf"] symlink.app["sub/a"]`
	if got := strings.Join(addrs, " "); got != want {
		t.Fatalf("addresses:\n got %s\nwant %s", got, want)
	}
	run := spec(t, g, `file.app["bin/run.sh"]`)
	if run["mode"] != "0755" || run["content_base64"] != base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\n")) || run["path"] != "/opt/app/bin/run.sh" {
		t.Fatalf("run.sh: %v", run)
	}
	if a := spec(t, g, `file.app["a.conf"]`); a["mode"] != "0644" {
		t.Fatalf("a.conf: %v", a)
	}
	if l := spec(t, g, `symlink.app["sub/a"]`); l["target"] != "../a.conf" || l["path"] != "/opt/app/sub/a" {
		t.Fatalf("link: %v", l)
	}

	// Checking without facts, the source path may be unknown.
	unknown := write(t, map[string]string{"main.hcl": "variable \"src\" {}\n" +
		strings.Replace(mirrorConfig, `src  = "files/app"`, `src  = var.src`, 1)})
	if _, errs := load(t, Options{Dirs: []string{unknown}}); errs != "" {
		t.Fatal(errs)
	}
}
