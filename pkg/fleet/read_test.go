package fleet

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

var testFacts = &facts.Facts{OS: facts.OS{ID: "ubuntu", VersionID: "24.04"}, Arch: "amd64", User: "dev", Home: "/home/dev", Interfaces: map[string]facts.Interface{"eth0": {}}}

// write makes a new directory with files, by path, and works in it.
func write(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
}

// printed is what tend prints of diagnostics.
func printed(t *testing.T, res *config.Result, diags hcl.Diagnostics) string {
	t.Helper()
	files := map[string]*hcl.File{}
	if res != nil && res.Files != nil {
		files = res.Files
	}
	var out bytes.Buffer
	if err := hcl.NewDiagnosticTextWriter(&out, files, 0, false).WriteDiagnostics(diags); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// load reads fleet.hcl with this content.
func load(t *testing.T, src string) (*Fleet, string) {
	t.Helper()
	if err := os.WriteFile("fleet.hcl", []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	f, diags := Load("fleet.hcl")
	return f, printed(t, nil, diags)
}

// loaded is load without an error.
func loaded(t *testing.T, src string) *Fleet {
	t.Helper()
	f, errs := load(t, src)
	if errs != "" {
		t.Fatal(errs)
	}
	return f
}

func TestLoad(t *testing.T) {
	write(t, map[string]string{"infra/base/main.hcl": "", "infra/web/main.hcl": "", "shared/main.hcl": "", "infra/motd": "hi\n",
		"infra/fleet.hcl": `
locals {
  common = { motd = file("motd"), port = 8080 }
  dirs   = ["./base", "./web/"]
}
host "web-1" {
  config = local.dirs
  vars   = local.common
}
host "deploy@203.0.113.11" {
  config = ["./web", "./base", "./web/../web", "./also", "../shared"]
  vars = {
    name = upper("x")
    (lower("LIST")) = [1, null]
  }
}
host "2001:db8::1" {
  ssh       = null
  container = "c"
  config    = ["./base"]
  vars      = null
}
`})
	if err := os.Symlink("web", "infra/also"); err != nil {
		t.Fatal(err)
	}
	f, diags := Load("infra/fleet.hcl")
	if diags.HasErrors() {
		t.Fatal(printed(t, nil, diags))
	}
	var got []string
	for _, h := range f.Hosts {
		line := h.Name + " " + h.Reached(false)
		for _, d := range h.Dirs {
			line += " " + d.Path
			if d.From != h.Name {
				t.Errorf("%s: %s comes from %s", h.Name, d.Path, d.From)
			}
		}
		got = append(got, line)
	}
	want := `web-1 web-1 infra/base infra/web
deploy@203.0.113.11 deploy@203.0.113.11 infra/web infra/base shared
2001:db8::1 container c infra/base`
	if got := strings.Join(got, "\n"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	for _, c := range []struct {
		host  int
		name  string
		value cty.Value
		line  int
	}{
		{0, "motd", cty.StringVal("hi\n"), 8},
		{0, "port", cty.NumberIntVal(8080), 8},
		{1, "name", cty.StringVal("X"), 13},
		{1, "list", cty.TupleVal([]cty.Value{cty.NumberIntVal(1), cty.NullVal(cty.DynamicPseudoType)}), 14},
	} {
		h := f.Hosts[c.host]
		v := h.Values[c.name]
		if v.Value == cty.NilVal || !v.RawEquals(c.value) || v.Range.Start.Line != c.line || v.From != h.Name || v.Env {
			t.Errorf("%s of %s: %#v", c.name, h.Name, v)
		}
	}
	if len(f.Hosts[2].Values) != 0 {
		t.Errorf("null vars: %v", f.Hosts[2].Values)
	}
}

// A .. in the path of the fleet file goes up from where the working directory
// is, not from the link that leads there.
func TestLinkedWorkingDirectory(t *testing.T) {
	write(t, map[string]string{
		"real/infra/base/main.hcl": "file \"x\" {\n path = \"/x\"\n content = file(\"x.txt\")\n}",
		"real/infra/base/x.txt":    "x",
		"real/infra/motd":          "hi",
		"real/infra/fleet.hcl":     "host \"a\" {\n config = [\"./base\", \"../infra/also\"]\n ssh = file(\"motd\")\n}",
		"real/work/x":              "",
	})
	for link, to := range map[string]string{"work": "real/work", "real/infra/also": "base"} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(wd, "work")) // absolute, so that PWD names the link
	f, diags := Load("../infra/fleet.hcl")
	if diags.HasErrors() {
		t.Fatal(printed(t, nil, diags))
	}
	h := f.Hosts[0]
	if len(h.Dirs) != 1 || h.Dirs[0].Path != "../infra/base" || h.SSH != "hi" {
		t.Errorf("%v, reached as %s", h.Dirs, h.SSH)
	}
	if res, diags := h.Config(testFacts, nil); diags.HasErrors() || len(res.Graph.Resources) != 1 {
		t.Error(printed(t, res, diags))
	}
}

// The same .. goes up from where a link before it leads, in the path of the
// fleet file and in the paths of what is next to it.
func TestLinkInPath(t *testing.T) {
	const file = "host \"a\" {\n config = [\"./base\", \"../shared\"]\n ssh = file(\"../motd\")\n}"
	write(t, map[string]string{
		"srv/infra/fleet.hcl": file, "srv/infra/base/main.hcl": "", "srv/infra/sub/fleet.hcl": strings.ReplaceAll(file, "./base", "../base"), "srv/shared/main.hcl": "",
		"srv/infra/shared/main.hcl": "", "srv/motd": "right", "srv/infra/motd": "right",
		"base/main.hcl": "", "shared/main.hcl": "", "motd": "wrong", "x/y": "",
	})
	for link, to := range map[string]string{"cur": "srv/infra/sub", "x/cur": "../srv/infra/sub"} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	for path, c := range map[string]struct{ dir, want string }{
		"cur/../fleet.hcl":           {"srv/infra", "srv/infra/base srv/shared"},
		"x/../x/cur/../fleet.hcl":    {"srv/infra", "srv/infra/base srv/shared"},
		"cur/fleet.hcl":              {"srv/infra/sub", "srv/infra/base srv/infra/shared"},
		"./srv//infra/fleet.hcl":     {"srv/infra", "srv/infra/base srv/shared"},
		"srv/infra/sub/fleet.hcl":    {"srv/infra/sub", "srv/infra/base srv/infra/shared"},
		"srv/../srv/infra/fleet.hcl": {"srv/infra", "srv/infra/base srv/shared"},
	} {
		f, diags := Load(path)
		if diags.HasErrors() {
			t.Errorf("%s: %s", path, printed(t, nil, diags))
			continue
		}
		var dirs []string
		for _, d := range f.Hosts[0].Dirs {
			dirs = append(dirs, d.Path)
		}
		if got := strings.Join(dirs, " "); got != c.want || f.Hosts[0].SSH != "right" {
			t.Errorf("%s: %s, reached as %s, want %s", path, got, f.Hosts[0].SSH, c.want)
		}
		at, err := f.Hosts[0].Target(Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := at.(*target.Remote).Transport.(*target.SSH).Dir; filepath.Clean(got) != c.dir {
			t.Errorf("%s: ssh runs in %q, want %s", path, got, c.dir)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	t.Setenv("DIR", "")
	os.Unsetenv("DIR")
	write(t, map[string]string{"base/main.hcl": "", "file": "", "backup/main.hcl.bak": ""})
	if err := os.Symlink("..", "base/up"); err != nil {
		t.Fatal(err)
	}
	const config = "\n config = [\"./base\"]\n"
	for name, c := range map[string]struct{ src, want string }{
		"syntax":             {"host \"a\" {\n ssh = \n}", "fleet.hcl:2: Invalid expression"},
		"unknown block":      {"\nhots \"a\" {}", "fleet.hcl:2: Unsupported block type"},
		"unknown attribute":  {"host \"a\" {" + config + " group = \"x\"\n}", "fleet.hcl:3: Unsupported argument"},
		"block in a host":    {"host \"a\" {" + config + " vars {}\n}", "fleet.hcl:3: Unsupported block type"},
		"number":             {"host \"a\" {" + config + " vars = { mode = 0644 }\n}", "fleet.hcl:3: a number is written otherwise than it reads"},
		"ssh":                {"host \"a\" {" + config + " ssh = [\"b\"]\n}", "fleet.hcl:3: ssh must be a string"},
		"container":          {"host \"a\" {" + config + " container = {}\n}", "fleet.hcl:3: container must be a string"},
		"empty ssh":          {"host \"a\" {" + config + " ssh = \"\"\n}", "fleet.hcl:3: ssh is empty"},
		"empty container":    {"host \"a\" {" + config + " container = \"\"\n}", "fleet.hcl:3: container is empty"},
		"not finite":         {"host \"a\" {" + config + " vars = {\n  a = 1\n  x = 1/0\n }\n}", "fleet.hcl:5: vars.x has a number that is not finite"},
		"not finite, nested": {"group \"a\" {\n vars = { x = { y = [null, -1/0] } }\n}", "fleet.hcl:2: vars.x has a number that is not finite"},
		"config":             {"host \"a\" {\n config = \"./base\"\n}", `fleet.hcl:2: config must be a list of directories, such as ["./base"]`},
		"config with null":   {"host \"a\" {\n config = [null]\n}", "fleet.hcl:2: config must be a list of directories"},
		"vars":               {"host \"a\" {" + config + " vars = [1]\n}", `fleet.hcl:3: vars must be an object, such as { domain = "example.com" }`},
		"ssh_options":        {"host \"a\" {" + config + " ssh_options = \"-p 1\"\n}", "fleet.hcl:3: ssh_options must be a list of strings"},
		"null option":        {"host \"a\" {" + config + " ssh_options = [null]\n}", "fleet.hcl:3: ssh_options must be a list of strings"},
		"sudo_password":      {"host \"a\" {" + config + " sudo_password = true\n}", "fleet.hcl:3: sudo_password must be a string in quotes"},
		"key twice":          {"host \"a\" {" + config + " vars = { a = 1, a = 2 }\n}", "fleet.hcl:3: this key is the same as the one at fleet.hcl:3,11-12: write each key once\n\n"},
		"key twice, nested":  {"group \"a\" {\n vars = { x = {\n  a = 1\n  \"a\" = 2\n } }\n}", "fleet.hcl:4: this key is the same as the one at fleet.hcl:3,3-4: write each key once\n\n"},
		"key twice, local":   {"locals {\n x = {\n  a = 1\n  a = 2\n }\n}", "fleet.hcl:4: this key is the same as the one at fleet.hcl:3,3-4: write each key once\n\n"},
		"key twice, no host": {"hosts {" + config + " for_each = {}\n vars = {\n  a = 1\n  a = 2\n }\n}", "fleet.hcl:6: this key is the same as the one at fleet.hcl:5,3-4: write each key once\n\n"},
		"key twice, of one":  {"hosts {" + config + " for_each = [\"a\", \"b\"]\n vars = {\n  b = 1\n  (each.key) = 2\n }\n}", "fleet.hcl:6: b: this key is the same as the one at fleet.hcl:5,3-4: write each key once\n\n"},
		"reference":          {"host \"a\" {" + config + " ssh = host.b.ssh\n}", "fleet.hcl:3: a fleet file can refer only to local.<name>, and text must be written in quotes"},
		"reference in local": {"locals {\n a = var.x\n}", "fleet.hcl:2: a fleet file can refer only to local.<name>, and text must be written in quotes"},
		"all locals":         {"locals {\n a = 1\n b = local\n}", "fleet.hcl:3: a fleet file can refer only to local.<name>, and text must be written in quotes"},
		"undeclared local":   {"host \"a\" {" + config + " ssh = local.x\n}", `fleet.hcl:3: reference to undeclared local "x"`},
		"undeclared in try":  {"host \"a\" {" + config + " vars = { a = try(local.x, 1) }\n}", `fleet.hcl:3: reference to undeclared local "x"`},
		"unknown function":   {"host \"a\" {" + config + " vars = { a = try(nope(1), 1) }\n}", `fleet.hcl:3: Call to unknown function`},
		"unknown, in locals": {"locals {\n a = try(nope(1), 1)\n}", `fleet.hcl:2: Call to unknown function`},
		"undeclared nested":  {"locals {\n a = 1\n}\nhost \"a\" {" + config + " vars = {\n  x = [upper(local.a), \"${local.b.c}\"]\n }\n}", `fleet.hcl:7: reference to undeclared local "b"`},
		"undeclared, group":  {"group \"a\" {\n vars = local.x\n}", `fleet.hcl:2: reference to undeclared local "x"`},
		"cycle":              {"locals {\n a = local.b\n b = local.a\n}", "fleet.hcl:2: local reference cycle: [local.a local.b local.a]"},
		"function":           {"locals {\n a = file(\"none\")\n}", "fleet.hcl:2: Error in function call\n\nCall to function \"file\" failed: open none: "},
		"environment":        {"locals {\n a = env(\"PATH\").x\n b = local.a\n}", "fleet.hcl:2: Unsupported attribute"},
		"two hosts":          {"host \"a\" {" + config + "}\nhost \"a\" {}", `fleet.hcl:4: host "a" is already declared at fleet.hcl:1`},
		"no name":            {"host \"\" {" + config + "}", `fleet.hcl:1: "" is not a valid host name`},
		"comma":              {"host \"a,b\" {" + config + "}", `fleet.hcl:1: "a,b" is not a valid host name`},
		"space":              {"host \"a b\" {" + config + "}", `fleet.hcl:1: "a b" is not a valid host name`},
		"option":             {"host \"-oProxyCommand=x\" {" + config + "}", `fleet.hcl:1: "-oProxyCommand=x" is not a valid host name`},
		"both ways":          {"host \"web-1\" {" + config + " ssh = \"a\"\n container = \"b\"\n}", "fleet.hcl:1: both ssh and container are set: a host is reached one way"},
		"both, one unset":    {"host \"web-1\" {" + config + " ssh = env(\"DIR\")\n container = \"b\"\n}", "fleet.hcl:1: both ssh and container are set"},
		"absolute":           {"host \"a\" {\n config = [\n  \"./base\",\n  \"/base\"\n ]\n}", `fleet.hcl:4: a config directory must be a path that starts with ./ or ../, such as "./base"`},
		"bare name":          {"host \"a\" {\n config = [\"base\"]\n}", "fleet.hcl:2: a config directory must be a path"},
		"missing":            {"host \"a\" {\n config = [\"./none\"]\n}", "fleet.hcl:2: config directory ./none: open none: no such file or directory"},
		"not a directory":    {"host \"a\" {\n config = [\"./file\"]\n}", "fleet.hcl:2: config directory ./file: "},
		"no config files":    {"host \"a\" {\n config = [\n  \"./base\",\n  \"./backup\"\n ]\n}", "fleet.hcl:4: config directory ./backup: it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it\n\n"},
		"group's, no files":  {"group \"all\" {\n config = [\"./backup\"]\n}\nhost \"a\" {" + config + "}", "fleet.hcl:2: config directory ./backup: it has no *.hcl files"},
		"made, no files":     {"hosts {\n for_each = [\"base\", \"backup\"]\n config = [\"./${each.key}\"]\n}", "fleet.hcl:3: backup: config directory ./backup: it has no *.hcl files"},
		"of the fleet file":  {"host \"a\" {\n config = [\"./\"]\n}", "fleet.hcl:2: config directory ./: the fleet file fleet.hcl is in it"},
		"of it, by a link":   {"host \"a\" {\n config = [\"./base/up\"]\n}", "fleet.hcl:2: config directory ./base/up: the fleet file fleet.hcl is in it"},
		"no directory":       {"\nhost \"web-1\" {}", `fleet.hcl:2: host "web-1" gets no config directory from a group or itself`},
		"empty config":       {"\nhost \"web-1\" {\n config = []\n}", `fleet.hcl:2: host "web-1" gets no config directory`},
		"none from a group":  {"group \"all\" {}\ngroup \"web\" {\n vars = { a = 1 }\n}\nhost \"web-1\" {\n groups = [\"web\"]\n}", `fleet.hcl:5: host "web-1" gets no config directory`},
		"group's directory":  {"group \"web\" {\n config = [\"web\"]\n}\nhost \"web-1\" {\n groups = [\"web\"]\n}", "fleet.hcl:2: a config directory must be a path"},
		"group's vars":       {"group \"web\" {\n vars = 1\n}", "fleet.hcl:2: vars must be an object"},
		"group's attribute":  {"group \"web\" {\n ssh = \"a\"\n}", "fleet.hcl:2: Unsupported argument"},
		"group's options":    {"group \"web\" {\n ssh_options = \"-p 1\"\n}", `fleet.hcl:2: ssh_options must be a list of strings, such as ["-p", "2222"]`},
		"null, in a group":   {"group \"all\" {\n ssh_options = [\"-p\", null]\n}\nhosts {" + config + " for_each = [\"a\", \"b\"]\n}", "fleet.hcl:2: ssh_options must be a list of strings"},
		"two groups":         {"group \"web\" {}\n\ngroup \"web\" {}", `fleet.hcl:3: group "web" is already declared at fleet.hcl:1`},
		"all twice":          {"group \"all\" {}\ngroup \"all\" {}", `fleet.hcl:2: group "all" is already declared at fleet.hcl:1`},
		"group name":         {"group \"web.eu\" {}", `fleet.hcl:1: "web.eu" is not a valid group name: use letters, digits, _ and -, and start with a letter or _`},
		"group with digit":   {"group \"1x\" {}", `fleet.hcl:1: "1x" is not a valid group name: use letters, digits, _ and -, and start with a letter or _`},
		"group without name": {"group \"\" {}", `fleet.hcl:1: "" is not a valid group name`},
		"no such group":      {"group \"db\" {}\nhost \"a\" {" + config + " groups = [\n  \"db\",\n  \"web\"\n ]\n}", `fleet.hcl:6: there is no group "web": declare it in a block, which can be empty`},
		"host as a group":    {"host \"a\" {" + config + "}\nhost \"b\" {" + config + " groups = [\"a\"]\n}", `fleet.hcl:6: there is no group "a"`},
		"groups with all":    {"group \"all\" {}\nhost \"a\" {" + config + " groups = [\"all\"]\n}", "fleet.hcl:4: every host is in the group all: leave it out of groups"},
		"groups with twice":  {"group \"db\" {}\nhost \"a\" {" + config + " groups = [\"db\", \"db\"]\n}", `fleet.hcl:4: groups names "db" twice`},
		"groups":             {"host \"a\" {" + config + " groups = \"db\"\n}", `fleet.hcl:3: groups must be a list of names of groups, such as ["web"]`},
		"unknown groups":     {"host \"a\" {" + config + " groups = [env(\"DIR\")]\n}", "fleet.hcl:3: groups needs the environment variable DIR, which is not set"},
		"host and group":     {"host \"web\" {" + config + "}\ngroup \"web\" {}", `fleet.hcl:1: host "web" has the name of the group declared at fleet.hcl:4`},
		"host named all":     {"host \"all\" {" + config + "}", "fleet.hcl:1: a host cannot be named all"},
		"host and group all": {"group \"all\" {}\nhost \"all\" {" + config + "}", `fleet.hcl:2: host "all" has the name of the group declared at fleet.hcl:1`},
		"unknown config":     {"host \"a\" {\n config = [\"./${env(\"DIR\")}\"]\n}", "fleet.hcl:2: config needs the environment variable DIR, which is not set"},
		"unknown vars":       {"host \"a\" {" + config + " vars = env(\"DIR\") == \"a\" ? { a = 1 } : { a = 2 }\n}", "fleet.hcl:3: vars needs the environment variable DIR, which is not set"},
		"each":               {"host \"a\" {" + config + " ssh = each.key\n}", "fleet.hcl:3: each.key and each.value are known only in a hosts block, and not in its for_each"},
		"each in a group":    {"group \"a\" {\n vars = { x = each.value }\n}", "fleet.hcl:2: each.key and each.value are known only in a hosts block"},
		"each in a local":    {"locals {\n a = each.value\n}", "fleet.hcl:2: each.key and each.value are known only in a hosts block"},
		"each in for_each":   {"hosts {" + config + " for_each = [each.key]\n}", "fleet.hcl:3: each.key and each.value are known only in a hosts block, and not in its for_each"},
		"for_each of a host": {"host \"a\" {" + config + " for_each = [\"b\"]\n}", "fleet.hcl:3: Unsupported argument"},
		"hosts with a label": {"hosts \"a\" {" + config + " for_each = [\"b\"]\n}", "fleet.hcl:1: Extraneous label for hosts"},
		"hosts, attribute":   {"hosts {" + config + " for_each = [\"b\"]\n group = \"x\"\n}", "fleet.hcl:4: Unsupported argument"},
		"no for_each":        {"\nhosts {" + config + "}", "fleet.hcl:2: a hosts block needs for_each: a map with a key for the name of each host, or a list of names"},
		"for_each of null":   {"hosts {" + config + " for_each = null\n}", "fleet.hcl:3: for_each: must not be null"},
		"for_each, a text":   {"hosts {" + config + " for_each = \"a\"\n}", "fleet.hcl:3: for_each: must be a map, or a set or list of strings, not string"},
		"for_each, objects":  {"hosts {" + config + " for_each = [{ name = \"a\" }]\n}", "fleet.hcl:3: for_each: a list or set must hold strings; use a map for other values"},
		"for_each, unset":    {"hosts {" + config + " for_each = jsondecode(env(\"DIR\"))\n}", "fleet.hcl:3: for_each needs the environment variable DIR, which is not set"},
		"for_each, in part":  {"hosts {" + config + " for_each = { a = { ip = env(\"DIR\") } }\n}", "fleet.hcl:3: for_each needs the environment variable DIR, which is not set"},
		"for_each, unmarked": {"hosts {" + config + " for_each = { (env(\"DIR\")) = 1 }\n}", "fleet.hcl:3: for_each needs an environment variable that is not set"},
		// What is wrong for every host is reported once, and without any host too.
		"hosts, reference":   {"hosts {" + config + " for_each = [\"a\", \"b\"]\n ssh = host.b.ssh\n}", "fleet.hcl:4: a fleet file can refer only to local.<name>, and text must be written in quotes"},
		"hosts, undeclared":  {"hosts {" + config + " for_each = []\n ssh = local.x\n}", `fleet.hcl:4: reference to undeclared local "x"`},
		"each, bare":         {"hosts {" + config + " for_each = []\n vars = each\n}", "fleet.hcl:4: each has only each.key, the name of the host, and each.value"},
		"each, misspelt":     {"hosts {" + config + " for_each = []\n ssh = each.name\n}", "fleet.hcl:4: each has only each.key, the name of the host, and each.value"},
		"made, name":         {"hosts {" + config + " for_each = [\"a\", \"a b\"]\n}", `fleet.hcl:3: "a b" is not a valid host name: it cannot be empty, start with - or have a comma or white space in it`},
		"made, no name":      {"hosts {" + config + " for_each = { \"\" = 1 }\n}", `fleet.hcl:3: "" is not a valid host name`},
		"made, all":          {"hosts {" + config + " for_each = [\"all\"]\n}", "fleet.hcl:3: all: a host cannot be named all"},
		"made, group":        {"hosts {" + config + " for_each = [\"web\"]\n}\ngroup \"web\" {}", `fleet.hcl:1: host "web" has the name of the group declared at fleet.hcl:5`},
		"made twice":         {"hosts {" + config + " for_each = [\"a\", \"b\", \"a\"]\n}", `fleet.hcl:3: for_each has the host "a" twice`},
		"made twice, object": {"hosts {" + config + " for_each = {\n  a = 1\n  (\"a\") = 2\n }\n}", "fleet.hcl:5: this key is the same as the one at fleet.hcl:4,3-4: write each key once\n\n"},
		"made twice, local":  {"locals {\n b = \"a\"\n}\nhosts {" + config + " for_each = {\n  a = 1\n  (local.b) = 2\n }\n}", "fleet.hcl:8: this key is the same as the one at fleet.hcl:7,3-4: write each key once\n\n"},
		"made twice, JSON":   {"hosts {" + config + " for_each = jsondecode(\"{\\\"a\\\": 1, \\\"a\\\": 2}\")\n}", "fleet.hcl:3: Error in function call\n\nCall to function \"jsondecode\" failed: the text is not valid JSON: "},
		"made and written":   {"hosts {" + config + " for_each = [\"a\"]\n}\nhost \"a\" {}", `fleet.hcl:5: host "a" is already declared at fleet.hcl:1`},
		"written and made":   {"host \"a\" {" + config + "}\nhosts {\n for_each = [\"a\"]\n}", `fleet.hcl:4: host "a" is already declared at fleet.hcl:1`},
		"made by two":        {"hosts {" + config + " for_each = [\"a\"]\n}\nhosts {\n for_each = { a = 1 }\n}", `fleet.hcl:5: host "a" is already declared at fleet.hcl:1`},
		"made, no directory": {"\nhosts {\n for_each = [\"a\"]\n}", `fleet.hcl:2: host "a" gets no config directory from a group or itself`},
		// An error of one of them names it.
		"made, both ways":    {"hosts {" + config + " for_each = [\"a\"]\n ssh = \"b\"\n container = \"c\"\n}", "fleet.hcl:1: a: both ssh and container are set: a host is reached one way"},
		"made, no attribute": {"hosts {" + config + " for_each = { a = { ip = \"x\" }, b = {} }\n ssh = each.value.ip\n}", "fleet.hcl:4: b: Unsupported attribute"},
		"made, null":         {"hosts {" + config + " for_each = { a = { ip = \"x\" }, b = null }\n ssh = each.value.ip\n}", "fleet.hcl:4: b: Attempt to get attribute from null value"},
		"made, wrong ssh":    {"hosts {" + config + " for_each = { a = \"x\", b = [\"hunter2\"] }\n ssh = each.value\n}", "fleet.hcl:4: b: ssh must be a string\n\n"},
		"made, wrong vars":   {"hosts {" + config + " for_each = { a = {}, b = \"hunter2\" }\n vars = each.value\n}", "fleet.hcl:4: b: vars must be an object"},
		"made, no group":     {"group \"db\" {}\nhosts {" + config + " for_each = { a = [\"db\"], b = [\"web\"] }\n groups = each.value\n}", `fleet.hcl:5: b: there is no group "web": declare it in a block, which can be empty`},
		"made, function":     {"hosts {" + config + " for_each = [\"base\", \"b\"]\n vars = { x = file(\"${each.key}/main.hcl\") }\n}", "fleet.hcl:4: b: Error in function call\n\nCall to function \"file\" failed: open b/main.hcl: "},
		"JSON":               {"locals {\n a = jsondecode(\"{\")\n}", "fleet.hcl:2: Error in function call\n\nCall to function \"jsondecode\" failed: "},
		"unknown, unmarked":  {"host \"a\" {" + config + " vars = { (env(\"DIR\")) = 1 }\n}", "fleet.hcl:3: vars needs an environment variable that is not set"},
	} {
		_, got := load(t, c.src)
		if !strings.HasPrefix(got, "Error: "+c.want) || strings.Count(got, "Error: ") != 1 {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	if _, diags := Load("none.hcl"); !strings.Contains(printed(t, nil, diags), "the fleet file: open none.hcl: no such file or directory") {
		t.Errorf("no file: %v", diags)
	}
}

// A hosts block makes the hosts that blocks with their names would, in the place
// of the block. A map has them in the order of its keys, and a list in its own.
func TestHostsBlock(t *testing.T) {
	write(t, map[string]string{
		"base/main.hcl": "", "a/main.hcl": "", "b/main.hcl": "",
		"hosts.json": `{"b": {"ip": "10.0.0.2", "groups": ["web"], "vars": {"n": 1.50, "l": [1, "x", null]}}, "a": {"ip": "10.0.0.1", "container": "c", "vars": {}}}`,
	})
	const groups = "group \"all\" { config = [\"./base\"] }\ngroup \"web\" { vars = { n = 2 } }\n"
	for name, c := range map[string]struct{ src, want string }{
		"JSON": {`hosts {
  for_each  = jsondecode(file("hosts.json"))
  ssh       = lookup(each.value, "container", "") == "" ? "root@${each.value.ip}" : null
  container = lookup(each.value, "container", "") == "" ? null : each.value.container
  groups    = lookup(each.value, "groups", [])
  config    = ["./${each.key}"]
  vars      = merge(each.value.vars, { ip = each.value.ip, (each.key) = true })
}`, `a: container c; all; base of all a of a; a = true of a:9 ip = "10.0.0.1" of a:9
b: root@10.0.0.2; all web; base of all b of b; b = true of b:9 ip = "10.0.0.2" of b:9 l = [1,"x",null] of b:9 n = 1.5 of b:9`},
		"map": {"hosts {\n for_each = tomap({ b = 1, a = 2 })\n vars = {\n  x = each.value\n  (each.key) = each[\"key\"]\n }\n}",
			"a: a; all; base of all; a = \"a\" of a:7 x = 2 of a:6\nb: b; all; base of all; b = \"b\" of b:7 x = 1 of b:6"},
		"object": {"hosts {\n for_each = { b = { x = 1 }, a = {} }\n vars = each.value\n}", "a: a; all; base of all;\nb: b; all; base of all; x = 1 of b:5"},
		"set":    {"hosts {\n for_each = toset([\"b\", \"a\", \"b\"])\n vars = { x = each.value }\n}", "a: a; all; base of all; x = \"a\" of a:5\nb: b; all; base of all; x = \"b\" of b:5"},
		"list":   {"hosts {\n for_each = tolist([\"b\", \"a\"])\n vars = { x = each.value }\n}", "b: b; all; base of all; x = \"b\" of b:5\na: a; all; base of all; x = \"a\" of a:5"},
		"tuple":  {"hosts {\n for_each = [\"b\", 1]\n vars = { x = each.value, y = [for each in [1] : each] }\n}", "b: b; all; base of all; x = \"b\" of b:5 y = [1] of b:5\n1: 1; all; base of all; x = \"1\" of 1:5 y = [1] of 1:5"},
		"none":   {"hosts {\n for_each = []\n vars = { x = each.value.x }\n}\nhosts { for_each = {} }\nhost \"a\" {}\nhosts { for_each = jsondecode(\"{}\") }", "a: a; all; base of all;"},
		"several": {"hosts { for_each = [\"z\"] }\nhost \"y\" {}\nhosts { for_each = [\"x\", \"w\"] }\nhost \"v\" {}",
			"z: z; all; base of all;\ny: y; all; base of all;\nx: x; all; base of all;\nw: w; all; base of all;\nv: v; all; base of all;"},
	} {
		var got []string
		for _, h := range loaded(t, groups+c.src).Hosts {
			got = append(got, h.Name+": "+h.Reached(false)+"; "+inherited(h))
		}
		if got := strings.Join(got, "\n"); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, c.want)
		}
	}
	if _, err := loaded(t, "hosts { for_each = [] }").Select(nil); err == nil || err.Error() != "fleet.hcl has no hosts" {
		t.Errorf("no hosts: %v", err)
	}
}

// What for_each has from the environment is known to be in each, and the rest of
// it is shown. The name of a host always is.
func TestHostsFromEnvironment(t *testing.T) {
	const secret = "s3cret"
	t.Setenv("TOKEN", secret)
	t.Setenv("HOSTS", `{"a": {"ip": "s3cret", "token": "s3cret"}}`)
	t.Setenv("NAMES", "a,b")
	write(t, map[string]string{"base/main.hcl": ""})
	const all = "group \"all\" { config = [\"./base\"] }\n"
	for src, want := range map[string]string{
		`hosts {
  for_each = jsondecode(env("HOSTS"))
  ssh      = each.value.ip
  vars     = { name = each.key, token = each.value.token, all = jsonencode(each.value), x = 1 }
}`: "a: (from the environment); all; base of all; all = (from the environment) of a:5 name = (from the environment) of a:5 token = (from the environment) of a:5 x = 1 of a:5",
		`hosts {
  for_each = { a = { ip = "10.0.0.1", token = env("TOKEN") }, b = { ip = "10.0.0.2", token = "x" } }
  ssh      = each.value.ip
  vars     = { name = each.key, token = each.value.token }
}`: "a: 10.0.0.1; all; base of all; name = \"a\" of a:5 token = (from the environment) of a:5\n" +
			"b: 10.0.0.2; all; base of all; name = \"b\" of b:5 token = \"x\" of b:5",
		`hosts {
  for_each = concat(split(",", env("NAMES")), ["c"])
  vars     = { x = each.value }
}`: "a: a; all; base of all; x = (from the environment) of a:4\nb: b; all; base of all; x = (from the environment) of b:4\nc: c; all; base of all; x = (from the environment) of c:4",
	} {
		f := loaded(t, all+src)
		var got []string
		for _, h := range f.Hosts {
			got = append(got, h.Name+": "+h.Reached(false)+"; "+inherited(h))
			for name, v := range h.Values {
				if v.ContainsMarked() {
					t.Errorf("%s: %s has marks", h.Name, name)
				}
			}
		}
		if got := strings.Join(got, "\n"); got != want || strings.Contains(got, secret) {
			t.Errorf("%s\n%s\nwant\n%s", src, got, want)
		}
	}
	// A variable that is not set and is not in for_each is an error of the hosts
	// that need it alone.
	f := loaded(t, all+"hosts {\n for_each = { a = \"TOKEN\", b = \"TEND_TEST_UNSET\" }\n ssh = env(each.value)\n vars = { x = env(each.value) }\n}")
	if h := f.Hosts[0]; h.SSH != secret || len(h.lacks) > 0 {
		t.Errorf("a: %+v", h)
	}
	if got, want := strings.Join(f.Hosts[1].lacks, ""), "fleet.hcl:4: ssh needs the environment variable TEND_TEST_UNSET, which is not set"; got != want {
		t.Errorf("b lacks %q, want %q", got, want)
	}
	_, diags := f.Hosts[1].Config(testFacts, nil)
	if got, want := printed(t, nil, diags), "Error: fleet.hcl:5: b: vars.x needs the environment variable TEND_TEST_UNSET, which is not set\n\n"; got != want {
		t.Errorf("b: %s", got)
	}
}

// Only a fleet file that ends in .hcl would be read as a config next to it.
func TestFleetFileNextToConfig(t *testing.T) {
	write(t, map[string]string{"main.hcl": "variable \"x\" {}\n", "fleet": "host \"a\" {\n config = [\"./\"]\n vars = { x = 1 }\n}"})
	f, diags := Load("fleet")
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if got, want := inherited(f.Hosts[0]), "all; . of a; x = 1 of a:3"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if _, diags := f.Hosts[0].Config(testFacts, nil); diags.HasErrors() {
		t.Error(diags)
	}
}

func TestSelect(t *testing.T) {
	write(t, map[string]string{"base/main.hcl": ""})
	f := loaded(t, `group "web" {}
group "db" {}
group "empty" {}
host "b" {
  config = ["./base"]
  groups = ["web"]
}
host "a" { config = ["./base"] }
host "c" {
  config = ["./base"]
  groups = ["db", "web"]
}`)
	for _, c := range []struct {
		on   []string
		want string
	}{
		{nil, "b a c"},
		{[]string{"c", "b", "c"}, "b c"},
		{[]string{"all"}, "b a c"}, // which has no block
		{[]string{"web"}, "b c"},
		{[]string{"db", "a"}, "a c"},
		{[]string{"web", "c", "db"}, "b c"},
		{[]string{"empty", "a"}, "a"},
	} {
		hosts, err := f.Select(c.on)
		var names []string
		for _, h := range hosts {
			names = append(names, h.Name)
		}
		if got := strings.Join(names, " "); err != nil || got != c.want {
			t.Errorf("%q: %s %v, want %s", c.on, got, err, c.want)
		}
	}
	if _, err := f.Select([]string{"a", "x", "x", "y"}); err == nil || err.Error() != "fleet.hcl has no host or group \"x\"\nfleet.hcl has no host or group \"y\"" {
		t.Errorf("unknown: %v", err)
	}
	if _, err := f.Select([]string{"empty"}); err == nil || err.Error() != "no host is in empty" {
		t.Errorf("a group without hosts: %v", err)
	}
	if _, err := f.Select([]string{""}); err == nil {
		t.Error("an empty name selects a host")
	}
	if _, err := loaded(t, "locals {}").Select(nil); err == nil || err.Error() != "fleet.hcl has no hosts" {
		t.Errorf("no hosts: %v", err)
	}
}

// What is read from the environment is known to be, however it gets into a
// value, and what is missing there is an error only where it is needed.
func TestEnvironment(t *testing.T) {
	t.Setenv("SET", "s3cret")
	t.Setenv("UNSET", "")
	os.Unsetenv("UNSET")
	write(t, map[string]string{"base/main.hcl": "", "set.tmpl": `x ${env("SET")}`, "unset.tmpl": `x ${env("UNSET")}`, "var.tmpl": "x ${v}"})
	for expr, c := range map[string]struct {
		env   bool
		unset string
	}{
		`"dev"`:                                    {false, ""},
		`env("SET")`:                               {true, ""},
		`{ a = ["x", env("SET")] }`:                {true, ""},
		`"${upper(env("SET"))}!"`:                  {true, ""},
		`split(",", env("SET"))[0]`:                {true, ""},
		`local.set`:                                {true, ""},
		`templatefile("set.tmpl", {})`:             {true, ""},
		`templatefile("var.tmpl", { v = "x" })`:    {false, ""},
		`false ? env("UNSET") : "dev"`:             {true, ""},
		`env(env("UNSET"))`:                        {true, "UNSET"},
		`env("UNSET")`:                             {true, "UNSET"},
		`{ a = ["x", env("UNSET")] }`:              {true, "UNSET"},
		`"${env("SET")}-${env("UNSET")}"`:          {true, "UNSET"},
		`local.unset`:                              {true, "UNSET"},
		`templatefile("unset.tmpl", {})`:           {true, "UNSET"},
		`templatefile("var.tmpl", local.template)`: {true, "UNSET"},
		`upper(env("UNSET"))`:                      {true, "UNSET"},
		`join(",", [env("UNSET")])`:                {true, "UNSET"},
		`jsondecode(env("UNSET"))`:                 {true, "UNSET"},
		`jsondecode("[\"${env("SET")}\"]")[0]`:     {true, ""},
		`try(env("SET").nope, "dev")`:              {true, ""},
		`can(regex("^x", env("SET")))`:             {true, ""},
		`try({ a = "dev" }.a, env("SET"))`:         {false, ""},
		`try(env("UNSET"), "dev")`:                 {true, "UNSET"},
		`can(env("UNSET"))`:                        {true, "UNSET"},
	} {
		f := loaded(t, "locals {\n set = [env(\"SET\")]\n unset = \"${env(\"UNSET\")}\"\n template = { v = local.unset }\n}\n"+
			"host \"web-1\" {\n config = [\"./base\"]\n vars = {\n  a = 1\n  x = "+expr+"\n }\n}")
		v := f.Hosts[0].Values["x"]
		if v.Env != c.env || strings.Join(v.unset, " ") != c.unset || v.IsWhollyKnown() != (c.unset == "") || v.ContainsMarked() {
			t.Errorf("%s: env %v, unset %q, %#v", expr, v.Env, v.unset, v.Value)
		}
		if a := f.Hosts[0].Values["a"]; a.Env || !a.IsWhollyKnown() {
			t.Errorf("%s: next to it: %#v", expr, a)
		}
	}
	// HCL drops the mark of an unknown key.
	f := loaded(t, "host \"a\" {\n config = [\"./base\"]\n vars = { x = { a = 1 }[env(\"UNSET\")] }\n}")
	if x := f.Hosts[0].Values["x"]; !x.Env || x.IsKnown() || x.String() != "(from the environment)" {
		t.Errorf("x: %#v", x)
	}
	// The environment can choose the name of a variable too.
	f = loaded(t, "host \"a\" {\n config = [\"./base\"]\n vars = {\n  a = 1\n  (env(\"SET\")) = 1\n }\n}")
	if v := f.Hosts[0].Values["s3cret"]; !v.Env || v.ContainsMarked() || !v.RawEquals(cty.NumberIntVal(1)) || v.Range.Start.Line != 5 {
		t.Errorf("a name: %#v", f.Hosts[0].Values)
	}
	// A mark on the whole object is one on every value.
	for _, h := range loaded(t, "host \"a\" {\n config = [\"./base\"]\n vars = env(\"SET\") == \"x\" ? { a = 1 } : { a = 2 }\n}").Hosts {
		if v := h.Values["a"]; !v.Env || v.ContainsMarked() || !v.RawEquals(cty.NumberIntVal(2)) {
			t.Errorf("a: %#v", v)
		}
	}
}

func TestPasswordIsNotShown(t *testing.T) {
	const secret = "hunter2"
	t.Setenv("TOKENS", "hunter2,b,hunter2")
	t.Setenv("TOKEN", "hunter2")
	write(t, map[string]string{"base/main.hcl": ""})
	for name, src := range map[string]string{
		"unclosed quote":   "host \"a\" {\n sudo_password = \"hunter2\n}",
		"stray token":      "host \"a\" {\n sudo_password = \"hunter2\" x\n}",
		"stray word":       "host \"a\" {\n sudo_password = \"x\" hunter2\n}",
		"no quotes":        "host \"a\" {\n config = [\"./base\"]\n sudo_password = hunter2\n}",
		"no equals sign":   "host \"a\" {\n sudo_password hunter2\n}",
		"list":             "host \"a\" {\n config = [\"./base\"]\n sudo_password = [\"hunter2\"]\n}",
		"template":         "host \"a\" {\n sudo_password = \"x%{hunter2}\"\n}",
		"one line":         "host \"a\" { sudo_password = \"hunter2\" }",
		"in a local":       "locals { password = [\"hunter2\"] }\nhost \"a\" { sudo_password = local.password }",
		"function":         "host \"a\" {\n config = [\"./base\"]\n sudo_password = hunter2(3)\n}",
		"in a namespace":   "host \"a\" {\n config = [\"./base\"]\n sudo_password = hunter2::x(3)\n}",
		"in a template":    "host \"a\" {\n config = [\"./base\"]\n sudo_password = \"x${hunter2(3)}\"\n}",
		"function, local":  "locals {\n password = hunter2(3)\n}",
		"key, local":       "locals { t = [\"hunter2\", \"hunter2\"] }\ngroup \"a\" {\n vars = { x = { for t in local.t : t => 1 } }\n}",
		"key, environment": "locals {\n t = { for t in split(\",\", env(\"TOKENS\")) : t => 1 }\n}",
		"key, one result":  "locals {\n t = true ? { for t in split(\",\", env(\"TOKEN\")) : t => 1 } : { a = [] }\n}",
		"one line, no =":   "host \"a\" { hunter2 \"x\" }",
		"made, no quotes":  "hosts {\n config = [\"./base\"]\n for_each = [\"a\"]\n sudo_password = hunter2\n}",
		"made, each":       "hosts {\n config = [\"./base\"]\n for_each = [\"a\"]\n sudo_password = each.hunter2\n}",
		"made, list":       "hosts {\n config = [\"./base\"]\n for_each = { a = [\"hunter2\"] }\n sudo_password = each.value\n}",
		"made, key":        "hosts {\n config = [\"./base\"]\n for_each = { a = [\"hunter2\", \"hunter2\"] }\n vars = { for t in each.value : t => 1 }\n}",
		"made, one result": "hosts {\n config = [\"./base\"]\n for_each = { a = { hunter2 = 1 } }\n vars = true ? each.value : { a = [] }\n}",
		"made, function":   "hosts {\n config = [\"./base\"]\n for_each = [\"a\"]\n sudo_password = hunter2(3)\n}",
		"wrong next to it": "host \"a\" {\n config = [\"./base\"]\n vars = { sudo_password = \"hunter2\", mode = 0644 }\n}",
	} {
		if _, got := load(t, src); !strings.Contains(got, "Error: fleet.hcl:") || strings.Contains(got, secret) {
			t.Errorf("%s: %s", name, got)
		}
	}
	// Numbers, wherever they are, and in an index and an escape sequence.
	for _, src := range []string{
		"host \"a\" {\n config = [\"./base\"]\n sudo_password = 12345\n}",
		"host \"a\" {\n config = [\"./base\"]\n sudo_password = 0123450\n}",
		"host \"a\" {\n config = [\"./base\"]\n sudo_password = 12345.0\n}",
		"host \"a\" {\n config = [\"./base\"]\n sudo_pasword = 0123450\n}",
		"host \"a\" {\n config = [\"./base\"]\n vars = { db_password = 0123450 }\n}",
		"locals { password = 0123450 }\nhost \"a\" {\n config = [\"./base\"]\n sudo_password = local.password\n}",
		"host \"a\" {\n sudo_password = x.12345.6\n}",
		"host \"a\" {\n sudo_password = x.*.12345.6\n}",
		"host \"a\" {\n sudo_password = \"\\U00012345\\U00d12345\"\n}",
	} {
		if _, got := load(t, src); !strings.Contains(got, "Error: fleet.hcl:") || strings.Contains(got, "12345") {
			t.Errorf("%q: %s", src, got)
		}
	}
}

// An error of a function can quote what it was given, and others name what a
// list or an object holds. None shows what was read from the environment, and
// all say as much as they can otherwise.
func TestErrorsShowNothingRead(t *testing.T) {
	const secret = "s3cret"
	t.Setenv("TOK", secret)
	t.Setenv("LIST", "s3cret,s3cret")
	t.Setenv("HERE", "base/..")
	t.Setenv("BACKUP", "s3cret-backup")
	t.Setenv("HOSTS", `{"a": {"ip": ["s3cret"], "s3cret": 1, "groups": ["s3cret"], "file": "s3cret", "list": ["s3cret", "s3cret"]}}`)
	t.Setenv("BROKEN", "s3cret")
	t.Setenv("TWICE", `{"s3cret": 1, "s3cret": 2}`)
	t.Setenv("SPACES", "s3cret s3cret")
	write(t, map[string]string{
		"base/main.hcl":              "",
		"s3cret-backup/main.hcl.bak": "",
		"file.tmpl":                  `x ${file(env("TOK"))}`,
		"key.tmpl":                   `x ${jsonencode({ for t in split(",", env("LIST")) : t => 1 })}`,
		"plain.tmpl":                 `x ${file("none")}`,
		"var.tmpl":                   `x ${file(v)}`,
	})
	const (
		read   = "Error: fleet.hcl:%d: Error in function call\n\nCall to function %q failed: an argument was read from the environment, and is not shown.\n\n"
		config = "host \"a\" {\n config = [\"./base\"]\n "
		made   = "hosts {\n for_each = jsondecode(env(\"HOSTS\"))\n config = [\"./base\"]\n "
	)
	in := func(line int, function string) string { return fmt.Sprintf(read, line, function) }
	for src, want := range map[string]string{
		config + "ssh = file(env(\"TOK\"))\n}":                                        in(3, "file"),
		config + "ssh = file(\"${env(\"TOK\")}.txt\")\n}":                             in(3, "file"),
		config + "ssh = upper(\n  filebase64(env(\"TOK\"))\n )\n}":                    in(4, "filebase64"),
		config + "vars = { x = [tomap(env(\"TOK\"))] }\n}":                            in(3, "tomap"),
		config + "vars = { x = format(\"%d\", env(\"TOK\")) }\n}":                     in(3, "format"),
		config + "vars = { x = templatefile(\"var.tmpl\", { v = env(\"TOK\") }) }\n}": in(3, "templatefile"),
		config + "vars = { x = fileset(\"base\", \"[${env(\"TOK\")}\") }\n}":          in(3, "fileset"),
		config + "vars = { x = file(split(\",\", env(\"LIST\"))...) }\n}":             "Error: fleet.hcl:3: Too many function arguments",
		"locals {\n a = env(\"TOK\")\n b = file(local.a)\n}":                          in(3, "file"),
		"locals {\n a = file(\"none\")\n}":                                            "Error: fleet.hcl:2: Error in function call\n\nCall to function \"file\" failed: open none: no such file or directory.\n\n",
		config + "ssh = file(\"none\")\n}":                                            "Error: fleet.hcl:3: Error in function call\n\nCall to function \"file\" failed: open none: no such file or directory.\n\n",
		config + "vars = { x = tomap(\"b\") }\n}":                                     "Error: fleet.hcl:3: Invalid function argument\n\nInvalid value for \"v\" parameter: cannot convert string to map of any single type.\n\n",
		config + "vars = { x = templatefile(\"plain.tmpl\", {}) }\n}":                 "Error: fleet.hcl:3: Error in function call\n\nCall to function \"templatefile\" failed: plain.tmpl:1,5-10: Error in function call; Call to function \"file\" failed: open none: no such file or directory..\n\n",
		config + "vars = { x = templatefile(\"file.tmpl\", {}) }\n}":                  "Error: fleet.hcl:3: Error in function call\n\nCall to function \"templatefile\" failed: file.tmpl:1,5-10: Error in function call; Call to function \"file\" failed: an argument was read from the environment, and is not shown..\n\n",
		config + "vars = { x = templatefile(\"key.tmpl\", {}) }\n}":                   "Error: fleet.hcl:3: Error in function call\n\nCall to function \"templatefile\" failed: key.tmpl:1,",
		"host \"a\" {\n config = [\n  \"./base\",\n  \"./${env(\"TOK\")}\"\n ]\n}":    "Error: fleet.hcl:4: config directory (from the environment): no such file or directory\n\n",
		"host \"a\" { config = [\"./${env(\"HERE\")}\"] }":                            "Error: fleet.hcl:1: config directory (from the environment): the fleet file fleet.hcl is in it",
		"host \"a\" { config = [\"./${env(\"BACKUP\")}\"] }":                          "Error: fleet.hcl:1: config directory (from the environment): it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it\n\n",
		config + "groups = [env(\"TOK\")]\n}":                                         "Error: fleet.hcl:3: there is no group (from the environment): declare it in a block, which can be empty\n\n",
		"group \"s3cret\" {}\n" + config + "groups = split(\",\", env(\"LIST\"))\n}":  "Error: fleet.hcl:4: groups names (from the environment) twice\n\n",
		config + "vars = { a = env(\"TOK\"), b = 1/0 }\n}":                            "Error: fleet.hcl:3: vars.b has a number that is not finite\n\n",

		"group \"a\" {\n ssh_options = env(\"TOK\")\n}":         "Error: fleet.hcl:2: ssh_options must be a list of strings, such as [\"-p\", \"2222\"]\n\n",
		"group \"a\" {\n ssh_options = [file(env(\"TOK\"))]\n}": in(2, "file"),

		"hosts { for_each = jsondecode(env(\"BROKEN\")) }":                                         in(1, "jsondecode"),
		"hosts { for_each = jsondecode(env(\"TWICE\")) }":                                          in(1, "jsondecode"),
		"hosts { for_each = { (env(\"SPACES\")) = 1, (env(\"SPACES\")) = 2 } }":                    "Error: fleet.hcl:1: this key is the same as the one at fleet.hcl:1,22-37: write each key once\n\n",
		"hosts { for_each = env(\"BROKEN\") }":                                                     "Error: fleet.hcl:1: for_each: must be a map, or a set or list of strings, not string\n\n",
		"hosts { for_each = [env(\"SPACES\")] }":                                                   "Error: fleet.hcl:1: (from the environment) is not a valid host name: it cannot be empty, start with - or have a comma or white space in it\n\n",
		"hosts { for_each = { (env(\"SPACES\")) = 1 } }":                                           "Error: fleet.hcl:1: (from the environment) is not a valid host name: it cannot be empty, start with - or have a comma or white space in it\n\n",
		made + "ssh = each.value.ip\n}":                                                            "Error: fleet.hcl:4: a: ssh must be a string\n\n",
		made + "ssh = each.value.none\n}":                                                          "Error: fleet.hcl:4: a: Unsupported attribute\n\nThis object does not have an attribute named \"none\".\n\n",
		made + "ssh = file(each.value.file)\n}":                                                    "Error: fleet.hcl:4: a: " + strings.TrimPrefix(in(4, "file"), "Error: fleet.hcl:4: "),
		made + "groups = each.value.groups\n}":                                                     "Error: fleet.hcl:4: a: there is no group (from the environment): declare it in a block, which can be empty\n\n",
		made + "vars = { for t in each.value.list : t => 1 }\n}":                                   "Error: fleet.hcl:4: a: Duplicate object key\n\nTwo items of this for expression have the same key.",
		made + "vars = true ? each.value : { a = [] }\n}":                                          "Error: fleet.hcl:4: a: Inconsistent conditional result types\n\nThe two results of a conditional must have",
		"hosts {\n for_each = jsondecode(env(\"HOSTS\"))\n config = [\"./${each.value.file}\"]\n}": "Error: fleet.hcl:3: a: config directory (from the environment): no such file or directory\n\n",
	} {
		_, got := load(t, src)
		if !strings.HasPrefix(got, want) || strings.HasSuffix(want, "\n") && got != want || strings.Contains(got, secret) {
			t.Errorf("%s\n%s\nwant\n%s", src, got, want)
		}
	}
	// Those of a host. The environment chooses between whole objects, and what
	// is in them is not shown, but the names are: a misspelt one has to be.
	f := loaded(t, `group "one" { vars = env("TOK") == "x" ? { nmae = "s3cret" } : { nmae = "s3cret-1" } }
group "second" { vars = { nmae = 2 } }
host "a" {
  config = ["./base"]
  groups = ["one", "second"]
}
host "b" {
  config = ["./base"]
  vars   = env("TOK") == "x" ? { name = "" } : { name = env("NONE") }
}
host "c" {
  config = ["./base"]
  groups = ["one"]
}
host "d" {
  config = ["./base"]
  vars   = { a = env(env("TOK")) }
}`)
	for i, want := range []string{
		"Error: a gets nmae from two groups:\n  (from the environment)  one     fleet.hcl:1\n  2                       second  fleet.hcl:2\nset it on the host, or in one group\n\n",
		"Error: fleet.hcl:9: b: vars.name needs the environment variable NONE, which is not set\n\n",
		"Error: fleet.hcl:1: c: a value was given for variable \"nmae\", which the host's config does not declare\n\n",
		"Error: fleet.hcl:17: d: vars.a needs an environment variable that is not set\n\n",
	} {
		res, diags := f.Hosts[i].Config(testFacts, nil)
		if got := printed(t, res, diags); got != want {
			t.Errorf("%s\nwant\n%s", got, want)
		}
	}
}

// Every function gives what it makes of an environment value its mark.
func TestFunctionsKeepMarks(t *testing.T) {
	t.Setenv("TOK", "s3cret")
	write(t, map[string]string{"s3cret": "s3cret", "dir/s3cret": "", "x.tmpl": "${v}"})
	for _, expr := range []string{
		`coalesce(null, env("TOK"))`, `concat(["a"], [env("TOK")])`, `distinct([env("TOK"), "a"])`, `flatten([["a"], [env("TOK")]])`,
		`format("%s", env("TOK"))`, `indent(2, env("TOK"))`, `join(",", [env("TOK")])`, `jsondecode("\"${env("TOK")}\"")`, `jsonencode({ a = env("TOK") })`, `keys({ (env("TOK")) = 1 })`,
		`length(env("TOK") == "x" ? ["a"] : ["b", "c"])`, `lookup({ a = env("TOK") }, "a", "")`, `lookup({ a = 1 }, "b", env("TOK"))`, `lower(env("TOK"))`,
		`merge({ a = 1 }, { (env("TOK")) = 1 })`, `replace("a", "a", env("TOK"))`, `sort([env("TOK")])`, `split("", env("TOK"))`,
		`tolist([env("TOK")])`, `tomap({ a = env("TOK") })`, `toset([env("TOK")])`, `trimprefix(env("TOK"), "x")`, `trimspace(env("TOK"))`,
		`trimsuffix(env("TOK"), "x")`, `upper(env("TOK"))`, `values({ a = env("TOK") })`, `file(env("TOK"))`, `filebase64(env("TOK"))`,
		`fileexecutable(env("TOK"))`, `fileset("dir", env("TOK"))`, `setsubtract([env("TOK")], ["a"])`, `contains(["a"], env("TOK"))`,
		`base64decode(base64encode(env("TOK")))`, `can(regex("x", env("TOK")))`, `fileexists(env("TOK"))`, `one([env("TOK")])`, `range(length(split("", env("TOK"))))`,
		`regex("[a-z]", env("TOK"))`, `replace(env("TOK"), "/[0-9]/", "")`, `try(regex("x", env("TOK")), "no")`, `urlencode(env("TOK"))`,
		`yamldecode(env("TOK"))`, `yamlencode({ a = env("TOK") })`,
		`templatefile("x.tmpl", { v = env("TOK") })`, `{ for k in split(",", env("TOK")) : k => 1 }`, `[env("TOK")][*]`, `"${env("TOK")}"`,
	} {
		f, got := load(t, "group \"x\" {\n vars = { x = "+expr+" }\n}")
		if v := f.groups["x"].values["x"]; got != "" || !v.Env || !v.IsWhollyKnown() {
			t.Errorf("%s: %s%#v", expr, got, v)
		}
	}
}

// inherited says what a host gets, and from where.
func inherited(h *Host) string {
	out := strings.Join(h.Groups, " ") + ";"
	for _, d := range h.Dirs {
		out += " " + d.Path + " of " + d.From
	}
	out += ";"
	for _, name := range slices.Sorted(maps.Keys(h.Values)) {
		v := h.Values[name]
		out += fmt.Sprintf(" %s = %s of %s:%d", name, v, v.From, v.Range.Start.Line)
	}
	return out
}

func TestGroups(t *testing.T) {
	write(t, map[string]string{"base/main.hcl": "", "web/main.hcl": "", "db/main.hcl": "", "own/main.hcl": ""})
	if err := os.Symlink("web", "also"); err != nil {
		t.Fatal(err)
	}
	f := loaded(t, `host "a" {
  config = ["./own", "./base"]
  groups = ["web", "db"]
  vars   = { own = 1, settled = "a" }
}
host "b" {
  groups = ["db", "web"]
  vars   = { settled = null }
}
host "c" { config = ["./own"] }
group "web" {
  config = ["./web", "./web/../web"]
  vars = {
    level   = "web"
    same    = ["x"]
    settled = "web"
  }
}
group "db" {
  config = ["./db", "./also", "./base"]
  vars = {
    own     = "db"
    same    = split(",", "x")
    settled = "db"
  }
}
group "all" {
  config = ["./base"]
  vars = {
    level = "all"
    own   = "all"
    every = "all"
  }
}`)
	for i, want := range []string{
		`all web db; base of all web of web db of db own of a; every = "all" of all:32 level = "web" of web:14 own = 1 of a:4 same = ["x"] of web:15 settled = "a" of a:4`,
		`all db web; base of all db of db also of db; every = "all" of all:32 level = "web" of web:14 own = "db" of db:22 same = ["x"] of db:23 settled = null of b:8`,
		`all; base of all own of c; every = "all" of all:32 level = "all" of all:30 own = "all" of all:31`,
	} {
		if got := inherited(f.Hosts[i]); got != want {
			t.Errorf("%s gets\n%s\nwant\n%s", f.Hosts[i].Name, got, want)
		}
		if c := f.Hosts[i].conflicts; len(c) > 0 { // its own value settles them
			t.Errorf("%s: %q", f.Hosts[i].Name, c)
		}
	}
}

// Groups that disagree are an error of the hosts that are in both.
func TestConflicts(t *testing.T) {
	const secret = "s3cret"
	t.Setenv("SET", secret)
	t.Setenv("UNSET", "")
	os.Unsetenv("UNSET")
	write(t, map[string]string{"base/main.hcl": "variable \"x\" { default = 1 }\nvariable \"y\" { default = 1 }\n"})
	const src = `group "all" {
  config = ["./base"]
  vars   = { x = "all" }
}
group "one" { vars = { x = %s } }
group "second" { vars = { x = %s } }
group "third" { vars = { x = "c" } }
host "stage-1" { groups = ["one", "second"] }
host "stage-2" { groups = ["third", "second", "one"] }
host "web-1" { groups = ["second"] }
`
	const (
		end   = "set it on the host, or in one group\n\n"
		unset = "Error: fleet.hcl:%d: stage-1: vars.x needs the environment variable UNSET, which is not set\n\n"
	)
	for _, c := range []struct{ one, second, checked, run string }{
		{`"a"`, `"a"`, "", ""},
		{`{ a = [1, null] }`, `{ a = [1, null] }`, "", ""},
		{`"example.com"`, `"b"`, "Error: stage-1 gets x from two groups:\n  \"example.com\"  one     fleet.hcl:5\n  \"b\"            second  fleet.hcl:6\n" + end, "same"},
		{`4`, `"4"`, "Error: stage-1 gets x from two groups:\n  4    one     fleet.hcl:5\n  \"4\"  second  fleet.hcl:6\n" + end, "same"},
		{`9007199254740992`, `9007199254740993`, "Error: stage-1 gets x from two groups:\n  9007199254740992  one     fleet.hcl:5\n  9007199254740993  second  fleet.hcl:6\n" + end, "same"},
		{`"<a&b>"`, `null`, "Error: stage-1 gets x from two groups:\n  \"<a&b>\"  one     fleet.hcl:5\n  null     second  fleet.hcl:6\n" + end, "same"},
		{`env("SET")`, `"b"`, "Error: stage-1 gets x from two groups:\n  (from the environment)  one     fleet.hcl:5\n  \"b\"                     second  fleet.hcl:6\n" + end, "same"},
		// What an unset variable would be is not known.
		{`env("UNSET")`, `"b"`, "", fmt.Sprintf(unset, 5)},
		{`"b"`, `env("UNSET")`, "", fmt.Sprintf(unset, 6)},
	} {
		f := loaded(t, fmt.Sprintf(src, c.one, c.second))
		if c.run == "same" {
			c.run = c.checked
		}
		for want, fs := range map[*string]*facts.Facts{&c.checked: nil, &c.run: testFacts} {
			res, diags := f.Hosts[0].Config(fs, nil)
			if got := printed(t, res, diags); got != *want || strings.Contains(got, secret) {
				t.Errorf("%s and %s, a run %v:\n%s\nwant\n%s", c.one, c.second, fs != nil, got, *want)
			}
		}
		if _, ok := f.Hosts[0].Values["x"]; ok != !strings.Contains(c.checked, "gets x") {
			t.Errorf("%s and %s: %v", c.one, c.second, f.Hosts[0].Values)
		}
		if _, diags := f.Hosts[2].Config(nil, nil); diags.HasErrors() {
			t.Errorf("a host in one of them: %v", diags)
		}
	}
	// Every group that sets it is listed, in the order of the host.
	f := loaded(t, fmt.Sprintf(src, `"a"`, `"b"`))
	_, diags := f.Hosts[1].Config(nil, nil)
	if got, want := printed(t, nil, diags), "Error: stage-2 gets x from 3 groups:\n  \"c\"  third   fleet.hcl:7\n  \"b\"  second  fleet.hcl:6\n  \"a\"  one     fleet.hcl:5\n"+end; got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}
	// What is known around an unset one must still agree.
	f = loaded(t, fmt.Sprintf(src, `"a"`, `env("UNSET")`))
	for _, fs := range []*facts.Facts{nil, testFacts} {
		_, diags := f.Hosts[1].Config(fs, nil)
		if got, want := printed(t, nil, diags), "Error: stage-2 gets x from 3 groups:\n  \"c\"                     third   fleet.hcl:7\n  (from the environment)  second  fleet.hcl:6\n  \"a\"                     one     fleet.hcl:5\n"+end; got != want {
			t.Errorf("%s\nwant\n%s", got, want)
		}
	}
	// All variables that they disagree on are reported at once, with what else
	// is wrong, and by name: hosts with the same errors share a heading. Maps
	// have another order each time, so once could be luck.
	want := ""
	for _, name := range []string{"a", "b", "c", "d"} {
		want += "Error: a gets " + name + " from two groups:\n  1  one     fleet.hcl:1\n  2  second  fleet.hcl:2\n" + end
	}
	for _, name := range []string{"e", "f", "g", "h"} {
		want += "Error: fleet.hcl:6: a: vars." + name + " needs the environment variable UNSET, which is not set\n\n"
	}
	for range 10 {
		f = loaded(t, `group "one" { vars = { d = 1, c = 1, b = 1, a = 1 } }
group "second" { vars = { d = 2, c = 2, b = 2, a = 2 } }
host "a" {
  config = ["./base"]
  groups = ["one", "second"]
  vars   = { h = env("UNSET"), g = env("UNSET"), f = env("UNSET"), e = env("UNSET") }
}`)
		res, diags := f.Hosts[0].Config(testFacts, nil)
		if got := printed(t, res, diags); got != want {
			t.Fatalf("%s\nwant\n%s", got, want)
		}
	}
}
