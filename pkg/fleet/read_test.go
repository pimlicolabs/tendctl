package fleet

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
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
		line := h.Name + " " + h.Reached()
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

func TestLoadErrors(t *testing.T) {
	t.Setenv("DIR", "")
	os.Unsetenv("DIR")
	write(t, map[string]string{"base/main.hcl": "", "file": ""})
	if err := os.Symlink("..", "base/up"); err != nil {
		t.Fatal(err)
	}
	const config = "\n config = [\"./base\"]\n"
	for name, c := range map[string]struct{ src, want string }{
		"syntax":             {"host \"a\" {\n ssh = \n}", "fleet.hcl:2: Invalid expression"},
		"unknown block":      {"\ngroup \"a\" {}", "fleet.hcl:2: Unsupported block type"},
		"unknown attribute":  {"host \"a\" {" + config + " group = \"x\"\n}", "fleet.hcl:3: Unsupported argument"},
		"block in a host":    {"host \"a\" {" + config + " vars {}\n}", "fleet.hcl:3: Unsupported block type"},
		"number":             {"host \"a\" {" + config + " vars = { mode = 0644 }\n}", "fleet.hcl:3: a number is written otherwise than it reads"},
		"ssh":                {"host \"a\" {" + config + " ssh = [\"b\"]\n}", "fleet.hcl:3: ssh must be a string"},
		"container":          {"host \"a\" {" + config + " container = {}\n}", "fleet.hcl:3: container must be a string"},
		"config":             {"host \"a\" {\n config = \"./base\"\n}", `fleet.hcl:2: config must be a list of directories, such as ["./base"]`},
		"config with null":   {"host \"a\" {\n config = [null]\n}", "fleet.hcl:2: config must be a list of directories"},
		"vars":               {"host \"a\" {" + config + " vars = [1]\n}", `fleet.hcl:3: vars must be an object, such as { domain = "example.com" }`},
		"ssh_options":        {"host \"a\" {" + config + " ssh_options = \"-p 1\"\n}", "fleet.hcl:3: ssh_options must be a list of strings"},
		"null option":        {"host \"a\" {" + config + " ssh_options = [null]\n}", "fleet.hcl:3: ssh_options must be a list of strings"},
		"sudo_password":      {"host \"a\" {" + config + " sudo_password = true\n}", "fleet.hcl:3: sudo_password must be a string in quotes"},
		"reference":          {"host \"a\" {" + config + " ssh = host.b.ssh\n}", "fleet.hcl:3: a fleet file can refer only to local.<name>"},
		"reference in local": {"locals {\n a = var.x\n}", "fleet.hcl:2: a fleet file can refer only to local.<name>"},
		"all locals":         {"locals {\n a = 1\n b = local\n}", "fleet.hcl:3: a fleet file can refer only to local.<name>"},
		"undeclared local":   {"host \"a\" {" + config + " ssh = local.x\n}", "fleet.hcl:3: Unsupported attribute"},
		"cycle":              {"locals {\n a = local.b\n b = local.a\n}", "fleet.hcl:2: local reference cycle: [local.a local.b local.a]"},
		"function":           {"locals {\n a = file(\"none\")\n}", "fleet.hcl:2: Error in function call\n\nCall to function \"file\" failed: open none: "},
		"environment":        {"locals {\n a = env(\"PATH\").x\n b = local.a\n}", "fleet.hcl:2: Unsupported attribute"},
		"two hosts":          {"host \"a\" {" + config + "}\nhost \"a\" {}", `fleet.hcl:4: host "a" is already declared at fleet.hcl:1`},
		"no name":            {"host \"\" {" + config + "}", `fleet.hcl:1: "" is not a valid host name`},
		"comma":              {"host \"a,b\" {" + config + "}", `fleet.hcl:1: "a,b" is not a valid host name`},
		"space":              {"host \"a b\" {" + config + "}", `fleet.hcl:1: "a b" is not a valid host name`},
		"option":             {"host \"-oProxyCommand=x\" {" + config + "}", `fleet.hcl:1: "-oProxyCommand=x" is not a valid host name`},
		"both ways":          {"host \"web-1\" {" + config + " ssh = \"a\"\n container = \"b\"\n}", `fleet.hcl:1: host "web-1" has both ssh and container: it is reached one way`},
		"both, one unset":    {"host \"web-1\" {" + config + " ssh = env(\"DIR\")\n container = \"b\"\n}", `fleet.hcl:1: host "web-1" has both ssh and container`},
		"absolute":           {"host \"a\" {\n config = [\n  \"./base\",\n  \"/base\"\n ]\n}", `fleet.hcl:4: a config directory must be a path that starts with ./ or ../, such as "./base"`},
		"bare name":          {"host \"a\" {\n config = [\"base\"]\n}", "fleet.hcl:2: a config directory must be a path"},
		"missing":            {"host \"a\" {\n config = [\"./none\"]\n}", "fleet.hcl:2: config directory ./none: open none: no such file or directory"},
		"not a directory":    {"host \"a\" {\n config = [\"./file\"]\n}", "fleet.hcl:2: config directory ./file: "},
		"of the fleet file":  {"host \"a\" {\n config = [\"./\"]\n}", "fleet.hcl:2: config directory ./: the fleet file fleet.hcl is in it"},
		"of it, by a link":   {"host \"a\" {\n config = [\"./base/up\"]\n}", "fleet.hcl:2: config directory ./base/up: the fleet file fleet.hcl is in it"},
		"no directory":       {"\nhost \"web-1\" {}", `fleet.hcl:2: host "web-1" gets no config directory`},
		"empty config":       {"\nhost \"web-1\" {\n config = []\n}", `fleet.hcl:2: host "web-1" gets no config directory`},
		"unknown config":     {"host \"a\" {\n config = [\"./${env(\"DIR\")}\"]\n}", "fleet.hcl:2: config needs the environment variable DIR, which is not set"},
		"unknown vars":       {"host \"a\" {" + config + " vars = env(\"DIR\") == \"a\" ? { a = 1 } : { a = 2 }\n}", "fleet.hcl:3: vars needs the environment variable DIR, which is not set"},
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

func TestSelect(t *testing.T) {
	write(t, map[string]string{"base/main.hcl": ""})
	f := loaded(t, "host \"b\" {\n config = [\"./base\"]\n}\nhost \"a\" {\n config = [\"./base\"]\n}\nhost \"c\" {\n config = [\"./base\"]\n}")
	for _, c := range []struct {
		on   []string
		want string
	}{
		{nil, "b a c"},
		{[]string{"c", "b", "c"}, "b c"},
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
	if _, err := f.Select([]string{"a", "x", "x", "y"}); err == nil || err.Error() != "fleet.hcl has no host \"x\"\nfleet.hcl has no host \"y\"" {
		t.Errorf("unknown: %v", err)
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
		`env("UNSET")`:                             {true, "UNSET"},
		`{ a = ["x", env("UNSET")] }`:              {true, "UNSET"},
		`"${env("SET")}-${env("UNSET")}"`:          {true, "UNSET"},
		`local.unset`:                              {true, "UNSET"},
		`templatefile("unset.tmpl", {})`:           {true, "UNSET"},
		`templatefile("var.tmpl", local.template)`: {true, "UNSET"},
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
	// A mark on the whole object is one on every value.
	for _, h := range loaded(t, "host \"a\" {\n config = [\"./base\"]\n vars = env(\"SET\") == \"x\" ? { a = 1 } : { a = 2 }\n}").Hosts {
		if v := h.Values["a"]; !v.Env || v.ContainsMarked() || !v.RawEquals(cty.NumberIntVal(2)) {
			t.Errorf("a: %#v", v)
		}
	}
}

func TestPasswordIsNotShown(t *testing.T) {
	const secret = "hunter2"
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
		"one line, no =":   "host \"a\" { hunter2 \"x\" }",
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
