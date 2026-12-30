package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

var testFacts = &facts.Facts{OS: facts.OS{ID: "ubuntu", VersionID: "24.04"}, Arch: "amd64", User: "dev", Home: "/home/dev"}

// realDir is a new directory by the path that no link is on, as errors in a
// module name it: a Mac's temporary directory is reached through one.
func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// write creates files in a new directory: name -> content.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := realDir(t)
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func load(t *testing.T, opts Options) (*graph.Graph, string) {
	t.Helper()
	opts.Registry = resources.Registry()
	res, diags := Load(opts)
	if diags.HasErrors() {
		var msgs []string
		for _, d := range diags {
			msgs = append(msgs, d.Error())
		}
		return nil, strings.Join(msgs, "\n")
	}
	return res.Graph, ""
}

func spec(t *testing.T, g *graph.Graph, addr string) map[string]any {
	t.Helper()
	for _, r := range g.Resources {
		if r.Address() == addr {
			var m map[string]any
			if err := json.Unmarshal(r.Spec, &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatalf("%s not in graph", addr)
	return nil
}

func TestReferencesDefaultsAndTemplates(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl": `
variable "domain" {}

directory "sites" {
  path = "/etc/caddy/sites"
}

file "caddyfile" {
  path    = "${directory.sites.path}/main"
  content = templatefile("caddy.tmpl", { domain = var.domain, user = host.user })
}

symlink "current" {
  path   = "/etc/caddy/current"
  target = file.caddyfile.path
}
`,
		"caddy.tmpl": "${domain} for ${user} mode ${upper(\"x\")}\n",
	})
	g, err := load(t, Options{Dirs: []string{dir}, Vars: map[string]string{"domain": "example.com"}, Facts: testFacts})
	if err != "" {
		t.Fatal(err)
	}
	f := spec(t, g, "file.caddyfile")
	if f["path"] != "/etc/caddy/sites/main" || f["content"] != "example.com for dev mode X\n" || f["mode"] != "0644" {
		t.Fatalf("file spec: %v", f)
	}
	for _, r := range g.Resources {
		if r.Address() == "symlink.current" && strings.Join(r.DependsOn, ",") != "file.caddyfile" {
			t.Fatalf("symlink deps: %v", r.DependsOn)
		}
	}
}

func TestLayeredDirectoriesAndWhen(t *testing.T) {
	base := write(t, map[string]string{"base.hcl": `
variable "extra" { default = "" }
file "motd" {
  path    = "/etc/motd"
  content = "hi"
}
file "extra" {
  when    = var.extra != ""
  path    = "/etc/extra"
  content = var.extra
}
`})
	person := write(t, map[string]string{"me.hcl": `
file "mine" {
  path       = "/etc/mine"
  content    = file.motd.content
  depends_on = [file.motd, file.extra]
}

file "extra_copy" {
  when    = var.extra != ""
  path    = "/etc/extra-copy"
  content = file.extra.content
}
`})
	g, err := load(t, Options{Dirs: []string{base, person}, Facts: testFacts})
	if err != "" {
		t.Fatal(err)
	}
	var addrs []string
	for _, r := range g.Resources {
		addrs = append(addrs, r.Address())
	}
	if strings.Join(addrs, " ") != "file.motd file.mine" {
		t.Fatalf("resources: %v", addrs)
	}
}

func TestErrors(t *testing.T) {
	cases := map[string]struct {
		src  string
		vars map[string]string
		want string
	}{
		"unknown attribute": {`file "a" {
  pth     = "/a"
  content = ""
}`, nil, `Did you mean "path"?`},
		"missing required": {`file "a" { content = "" }`, nil, `"path" is required`},
		"relative path": {`file "a" {
  path    = "a"
  content = ""
}`, nil, "must be absolute"},
		"missing variable": {`variable "x" {}`, nil, `variable "x" has no default`},
		"undeclared var given": {`file "a" {
  path    = "/a"
  content = ""
}`, map[string]string{"nope": "1"}, `no config declares`},
		"undeclared reference": {`file "a" {
  path    = "/a"
  content = file.b.content
}`, nil, "undeclared resource file.b"},
		"disabled reference": {`file "a" {
  when    = false
  path    = "/a"
  content = ""
}
file "b" {
  path    = "/b"
  content = file.a.content
}`, nil, "which is disabled"},
		"cycle": {`file "a" {
  path    = file.b.path
  content = ""
}
file "b" {
  path    = file.a.path
  content = ""
}`, nil, "cycle"},
		"triggered_by on a type without trigger action": {`file "a" {
  path    = "/a"
  content = ""
}
file "b" {
  path         = "/b"
  content      = ""
  triggered_by = [file.a]
}`, nil, "file resources have no trigger action, so triggered_by does nothing"},
		"triggers a type without trigger action": {`file "a" {
  path     = "/a"
  content  = ""
  triggers = [file.b]
}
file "b" {
  path    = "/b"
  content = ""
}`, nil, "file resources have no trigger action, so file.a cannot trigger file.b"},
		"bad on_remove": {`file "a" {
  path    = "/a"
  content = ""
  lifecycle { on_remove = "keep" }
}`, nil, "on_remove must be"},
		"unknown block type": {`fiel "a" {}`, nil, `Did you mean "file"?`},
		"depends_on a missing instance": {`apt_package "tools" {
  for_each = toset(["jq", "htop"])
  name     = each.value
  when     = each.key != "htop"
}
file "a" {
  path       = "/a"
  content    = ""
  depends_on = [apt_package.tools["nope"]]
}`, nil, `refers to apt_package.tools["nope"], which does not exist`},
		"triggered_by a missing instance": {`apt_package "tools" {
  for_each = toset(["jq"])
  name     = each.value
}
systemd_service "s" {
  name         = "ssh"
  running      = true
  restarted_by = [apt_package.tools["nope"]]
}`, nil, `refers to apt_package.tools["nope"], which does not exist`},
		"triggers a missing instance": {`file "a" {
  path     = "/a"
  content  = ""
  triggers = [systemd_service.s["nope"].restart]
}
systemd_service "s" {
  for_each = toset(["ssh"])
  name     = each.value
  running  = true
}`, nil, `refers to systemd_service.s["nope"], which does not exist`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := write(t, map[string]string{"main.hcl": tc.src})
			_, err := load(t, Options{Dirs: []string{dir}, Vars: tc.vars, Facts: testFacts})
			if !strings.Contains(err, tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

// TestNumbersForStrings: a number written as it reads is that number, and
// as a string its text; one written otherwise, such as 3.10 (the number
// 3.1), is an error wherever it is, since HCL keeps only the number: on the
// attribute, through a local, a variable's default, for_each or a template,
// and in a number context too.
func TestNumbersForStrings(t *testing.T) {
	for src, want := range map[string]string{
		`uv_python "py" { version = 3.10 }`:  `3.10 is a number, which reads as 3.1: write "3.10", in quotes, for text, or 3.1 for the number`,
		`uv_python "py" { version = 3.120 }`: `3.120 is a number, which reads as 3.12: write "3.120", in quotes, for text, or 3.12 for the number`,
		`file "a" {
  path    = "/a"
  content = ""
  mode    = 0644
}`: `0644 is a number, which reads as 644: write "0644", in quotes, for text, or 644 for the number`,
		`exec "a" {
  command = "true"
  creates = "/a"
  env     = { RATIO = 1.50 }
}`: `1.50 is a number, which reads as 1.5: write "1.50", in quotes, for text, or 1.5 for the number`,
		`directory "a" {
  path          = "/a"
  purge_exclude = ["x", 1.0]
}`: `1.0 is a number, which reads as 1: write "1.0", in quotes, for text, or 1 for the number`,
		`locals { py = 3.10 }
uv_python "py" { version = local.py }`: `main.hcl:1,15-19: 3.10 is a number`,
		`variable "py" { default = 3.10 }
uv_python "py" { version = var.py }`: `main.hcl:1,27-31: 3.10 is a number`,
		`uv_python "py" {
  for_each = { a = 3.10 }
  version  = each.value
}`: `main.hcl:2,20-24: 3.10 is a number`,
		`uv_python "py" { version = "${3.10}" }`:          `main.hcl:1,31-35: 3.10 is a number`,
		`uv_python "py" { version = format("%v", 3.10) }`: `main.hcl:1,41-45: 3.10 is a number`,
		// A number context: the number is right, but its text is not.
		`archive "a" {
  path             = "/a"
  source           = "/a.tar.gz"
  sha256           = "5ef099434875a9c9178db4c6d058b829f9b0619aaf9258ee38dec848acc216b9"
  strip_components = 1.0
}`: `1.0 is a number, which reads as 1: write "1.0", in quotes, for text, or 1 for the number`,
		`locals { new = 24.10 }
file "a" {
  path    = "/a"
  content = ""
  when    = 24.04 < local.new
}`: `24.10 is a number, which reads as 24.1`,
		`user "a" {
  name = "a"
  uid  = 1e3
}`: `1e3 is a number, which reads as 1000: write "1e3", in quotes, for text, or 1000 for the number`,
	} {
		_, err := load(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": src})}, Facts: testFacts})
		if !strings.Contains(err, want) {
			t.Errorf("%s:\nerror %q does not contain %q", src, err, want)
		}
	}
	// A number written as it reads is that number, and as a string its
	// text, wherever it comes from.
	g, err := load(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": `
locals { py = 3.13 }
variable "workers" { default = 4 }
uv_python "py" { version = 3.12 }
uv_python "local" {
  user    = "a"
  version = local.py
}
uv_python "each" {
  for_each = { b = 3.11 }
  user     = each.key
  version  = "${each.value}"
}
file "a" {
  path    = "/a"
  content = 42
}
exec "a" {
  command      = "true"
  creates      = "/a"
  irreversible = true
  env          = { WORKERS = var.workers, OFFSET = -1, RATIO = 0.5 }
}
user "a" {
  name = "a"
  uid  = 1000
}
`})}, Facts: testFacts})
	if err != "" {
		t.Fatal(err)
	}
	for addr, want := range map[string]string{`uv_python.py`: "3.12", `uv_python.local`: "3.13", `uv_python.each["b"]`: "3.11"} {
		if v := spec(t, g, addr)["version"]; v != want {
			t.Errorf("%s: version %v, want %s", addr, v, want)
		}
	}
	if c := spec(t, g, "file.a")["content"]; c != "42" {
		t.Errorf("content = 42: %v", c)
	}
	if e := spec(t, g, "exec.a")["env"].(map[string]any); e["WORKERS"] != "4" || e["OFFSET"] != "-1" || e["RATIO"] != "0.5" {
		t.Errorf("env: %v", e)
	}
	if u := spec(t, g, "user.a")["uid"]; u != 1000.0 {
		t.Errorf("uid: %v", u)
	}
}

// TestDependsOnDisabledBlocks: depends_on and restarted_by naming a disabled
// block, or a disabled instance of a for_each block, add nothing and are
// no error, so a config can list the tool of each family.
func TestDependsOnDisabledBlocks(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
apt_package "a" {
  when = host.os.family == "debian"
  name = "openssh-client"
}
file "b" {
  when    = host.os.family == "rhel"
  path    = "/etc/b"
  content = ""
}
apt_package "tools" {
  for_each = toset(["jq", "htop"])
  name     = each.value
  when     = each.key != "htop"
}
file "c" {
  path       = "/etc/c"
  content    = ""
  depends_on = [apt_package.a, file.b, apt_package.tools["htop"]]
}
systemd_service "s" {
  name         = "ssh"
  running      = true
  restarted_by = [apt_package.a, file.b, apt_package.tools["htop"]]
}
`})
	edges := func(g *graph.Graph, addr string) (deps, triggeredBy string) {
		t.Helper()
		for _, r := range g.Resources {
			if r.Address() == addr {
				return strings.Join(r.DependsOn, " "), strings.Join(r.TriggeredBy, " ")
			}
		}
		t.Fatalf("%s not in graph", addr)
		return "", ""
	}
	for _, tc := range []struct {
		os   facts.OS
		want string
	}{
		{facts.OS{ID: "ubuntu", VersionID: "24.04", Family: "debian"}, "apt_package.a"},
		{facts.OS{ID: "rocky", VersionID: "9.6", Family: "rhel"}, "file.b"},
	} {
		t.Run(tc.os.Family, func(t *testing.T) {
			f := *testFacts
			f.OS = tc.os
			g, errs := load(t, Options{Dirs: []string{dir}, Facts: &f})
			if errs != "" {
				t.Fatal(errs)
			}
			if deps, _ := edges(g, "file.c"); deps != tc.want {
				t.Errorf("file.c depends on %q, want %q", deps, tc.want)
			}
			if _, by := edges(g, "systemd_service.s"); by != tc.want {
				t.Errorf("systemd_service.s is triggered by %q, want %q", by, tc.want)
			}
		})
	}
	// Checking without facts, every `when` is unknown: every instance
	// counts, and none is an error.
	if _, errs := load(t, Options{Dirs: []string{dir}}); errs != "" {
		t.Fatalf("partial load: %s", errs)
	}
}

// TestTriggers: what a resource triggers is triggered by it in the graph.
func TestTriggers(t *testing.T) {
	const services = `
systemd_service "s" {
  name         = "ssh"
  running      = true
  restarted_by = [file.listed]
}
systemd_service "each" {
  for_each = toset(["a", "b"])
  name     = each.value
  running  = true
}
systemd_service "off" {
  when    = false
  name    = "off"
  running = true
}
file "listed" {
  path    = "/listed"
  content = ""
}
`
	for name, tc := range map[string]struct {
		file string // the meta-arguments of file.f
		// want is what triggers systemd_service.s, each["a"] and each["b"].
		want [3]string
	}{
		"a resource":           {`triggers = [systemd_service.s.restart]`, [3]string{"file.f file.listed", "", ""}},
		"listed twice":         {`triggers = [systemd_service.s.restart, systemd_service.s.restart]`, [3]string{"file.f file.listed", "", ""}},
		"every instance":       {`triggers = [systemd_service.each.reload]`, [3]string{"file.listed", "file.f", "file.f"}},
		"one instance":         {`triggers = [systemd_service.each["b"].reload]`, [3]string{"file.listed", "", "file.f"}},
		"a disabled resource":  {`triggers = [systemd_service.off.reload]`, [3]string{"file.listed", "", ""}},
		"by a for_each block":  {"for_each = toset([\"x\", \"y\"])\n  triggers = [systemd_service.s.reload]", [3]string{"file.f file.listed", "", ""}},
		"by disabled resource": {"when = false\n  triggers = [systemd_service.s.reload]", [3]string{"file.listed", "", ""}},
		"by an empty for_each": {"for_each = toset([])\n  triggers = [systemd_service.s.reload]", [3]string{"file.listed", "", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			path := `"/f"`
			if strings.Contains(tc.file, "for_each") {
				path = `"/f/${each.key}"`
			}
			// Two layers: the one with the file adds to the other's service.
			base := write(t, map[string]string{"main.hcl": services})
			layer := write(t, map[string]string{"main.hcl": "file \"f\" {\n  path = " + path + "\n  content = \"\"\n  " + tc.file + "\n}\n"})
			g, errs := load(t, Options{Dirs: []string{base, layer}, Facts: testFacts})
			if errs != "" {
				t.Fatal(errs)
			}
			if err := g.Validate(); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, r := range g.Resources {
				got[r.Address()] = strings.Join(r.TriggeredBy, " ")
			}
			for i, addr := range []string{"systemd_service.s", `systemd_service.each["a"]`, `systemd_service.each["b"]`} {
				if got[addr] != tc.want[i] {
					t.Errorf("%s is triggered by %q, want %q", addr, got[addr], tc.want[i])
				}
			}
			if _, errs := load(t, Options{Dirs: []string{base, layer}}); errs != "" {
				t.Errorf("partial load: %s", errs)
			}
		})
	}
}

// TestHostSELinux: configs guard SELinux resources with host.selinux,
// which is known from facts and type-checks without them.
func TestHostSELinux(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
file "label" {
  when    = host.selinux != "disabled"
  path    = "/etc/tend-selinux"
  content = host.selinux
}
file "always" {
  path    = "/etc/tend-always"
  content = ""
}
`})
	for _, tc := range []struct{ selinux, want string }{
		{"disabled", "file.always"},
		{"enforcing", "file.label file.always"},
		{"permissive", "file.label file.always"},
	} {
		t.Run(tc.selinux, func(t *testing.T) {
			f := *testFacts
			f.SELinux = tc.selinux
			g, errs := load(t, Options{Dirs: []string{dir}, Facts: &f})
			if errs != "" {
				t.Fatal(errs)
			}
			var addrs []string
			for _, r := range g.Resources {
				addrs = append(addrs, r.Address())
			}
			if got := strings.Join(addrs, " "); got != tc.want {
				t.Fatalf("resources: %s, want %s", got, tc.want)
			}
			if tc.selinux != "disabled" {
				if got := spec(t, g, "file.label")["content"]; got != tc.selinux {
					t.Fatalf("content = %v", got)
				}
			}
		})
	}
	if _, errs := load(t, Options{Dirs: []string{dir}}); errs != "" {
		t.Fatalf("partial load: %s", errs)
	}
	bad := write(t, map[string]string{"main.hcl": `
file "a" {
  when    = host.selinux.mode == "enforcing"
  path    = "/etc/a"
  content = ""
}
`})
	if _, errs := load(t, Options{Dirs: []string{bad}}); !strings.Contains(errs, "primitive-typed value (string)") {
		t.Fatalf("host.selinux is not a string: %q", errs)
	}
}

func TestSELinuxBooleanValue(t *testing.T) {
	boolean := func(value string) string {
		return write(t, map[string]string{"main.hcl": `
selinux_boolean "b" {
  when  = host.selinux != "disabled"
  name  = "httpd_can_network_connect"
  value = ` + value + `
}
`})
	}
	f := *testFacts
	f.SELinux = "enforcing"
	for value, want := range map[string]bool{`true`: true, `false`: false, `"true"`: true, `"off" == "on"`: false} {
		g, errs := load(t, Options{Dirs: []string{boolean(value)}, Facts: &f})
		if errs != "" {
			t.Fatalf("value = %s: %s", value, errs)
		}
		if got := spec(t, g, "selinux_boolean.b")["value"]; got != want {
			t.Fatalf("value = %s: %v, want %v", value, got, want)
		}
	}
	for value, want := range map[string]string{`"really-off"`: "value: a bool is required", `"on"`: "value: a bool is required", `1`: "value: bool required, but have number"} {
		if _, errs := load(t, Options{Dirs: []string{boolean(value)}, Facts: &f}); !strings.Contains(errs, want) {
			t.Fatalf("value = %s: %q", value, errs)
		}
	}
	if _, errs := load(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": `
selinux_boolean "b" {
  name = "httpd_can_network_connect"
}
`})}, Facts: &f}); !strings.Contains(errs, `"value" is required`) {
		t.Fatalf("without value: %q", errs)
	}
}

func TestPartialLoadWithoutFacts(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
variable "secret" {}
file "a" {
  path    = "${host.home}/.config"
  content = "${var.secret}${env("TEND_TEST_SURELY_UNSET")}"
  mode    = "0600"
}
file "b" {
  path    = "/b"
  content = file.a.mode
}
`})
	if _, err := load(t, Options{Dirs: []string{dir}}); err != "" {
		t.Fatalf("partial load failed: %s", err)
	}
	// Type errors are still found without facts.
	bad := write(t, map[string]string{"main.hcl": `
file "a" {
  path    = host.home
  content = ["not", "a", "string"]
}
`})
	if _, err := load(t, Options{Dirs: []string{bad}}); !strings.Contains(err, "content") {
		t.Fatalf("type error not found: %q", err)
	}
}

// TestUnsure: a check says which resources a host can turn out not to have.
func TestUnsure(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl": `
variable "secret" {}
file "always" {
  path    = "/always"
  content = var.secret
}
file "never" {
  path = "/never"
  when = false
}
file "maybe" {
  path = "/maybe"
  when = host.os.family == "debian"
}
file "some" {
  for_each = host.interfaces
  path     = "/${each.key}"
}
module "m" {
  source = "./outer"
  when   = var.secret == "x"
}
`,
		"outer/main.hcl": "module \"inner\" { source = \"../inner\" }",
		"inner/main.hcl": "file \"deep\" { path = \"/deep\" }",
	})
	for name, c := range map[string]struct {
		opts   Options
		unsure []string
	}{
		"check": {Options{}, []string{"file.maybe", "module.m.module.inner.file.deep"}},
		"run":   {Options{Facts: testFacts, Vars: map[string]string{"secret": "x"}}, nil},
	} {
		c.opts.Dirs, c.opts.Registry = []string{dir}, resources.Registry()
		res, diags := Load(c.opts)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		if got := slices.Sorted(maps.Keys(res.Unsure)); !slices.Equal(got, c.unsure) {
			t.Errorf("%s: unsure = %q, want %q", name, got, c.unsure)
		}
	}
}

func TestOptionalBoolsAndMaps(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
systemd_service "caddy" {
  name    = "caddy"
  enabled = false
  running = false
}
exec "bun" {
  command      = "curl -fsSL https://bun.sh/install | bash"
  creates      = "~/.bun/bin/bun"
  irreversible = true
  user         = host.user
  env          = { BUN_INSTALL = "${host.home}/.bun" }
}
file "note" {
  path    = "/etc/note"
  content = "${systemd_service.caddy.name} enabled=${systemd_service.caddy.enabled}"
}
`})
	g, err := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if err != "" {
		t.Fatal(err)
	}
	svc := spec(t, g, "systemd_service.caddy")
	if svc["name"] != "caddy.service" || svc["enabled"] != false || svc["running"] != false {
		t.Fatalf("service spec: %v", svc)
	}
	if e := spec(t, g, "exec.bun"); e["user"] != "dev" || e["env"].(map[string]any)["BUN_INSTALL"] != "/home/dev/.bun" {
		t.Fatalf("exec spec: %v", e)
	}
	if n := spec(t, g, "file.note"); n["content"] != "caddy.service enabled=false" {
		t.Fatalf("note: %v", n)
	}
}

func TestLocalsAndForEach(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl": `
locals {
  sites = { code = 8080, terminal = local.terminal_port }
}

locals {
  terminal_port = 7681
}

directory "sites" {
  path = "/etc/caddy/sites.d"
}

file "site" {
  for_each = local.sites
  path     = "${directory.sites.path}/${each.key}.caddy"
  content  = "${each.key}.example.com { reverse_proxy 127.0.0.1:${each.value} }"
}

apt_package "tools" {
  for_each = toset(["jq", "htop"])
  name     = each.value
  when     = each.key != "htop"
}

systemd_service "caddy" {
  name         = "caddy"
  running      = true
  restarted_by = [file.site]
}

file "code_only" {
  path       = "/etc/code"
  content    = file.site["code"].path
  depends_on = [apt_package.tools["jq"]]
}
`,
	})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	var addrs []string
	for _, r := range g.Resources {
		addrs = append(addrs, r.Address())
	}
	want := `directory.sites file.site["code"] file.site["terminal"] apt_package.tools["jq"] systemd_service.caddy file.code_only`
	if got := strings.Join(addrs, " "); got != want {
		t.Fatalf("addresses:\n got %s\nwant %s", got, want)
	}
	if got := spec(t, g, `file.site["terminal"]`)["content"]; got != "terminal.example.com { reverse_proxy 127.0.0.1:7681 }" {
		t.Fatalf("content: %v", got)
	}
	for _, r := range g.Resources {
		switch r.Address() {
		case "systemd_service.caddy":
			if strings.Join(r.TriggeredBy, " ") != "file.site" {
				t.Fatalf("triggered_by: %v", r.TriggeredBy)
			}
		case "file.code_only":
			if strings.Join(r.DependsOn, " ") != `apt_package.tools["jq"] file.site` {
				t.Fatalf("depends_on: %v", r.DependsOn)
			}
		}
	}
}

func TestVariablesFromTheEnvironmentAndInterfaces(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl": `
variable "domain" {}
variable "from_flag" {}

file "x" {
  path    = "/etc/x"
  content = "${var.domain} ${var.from_flag} ${host.interfaces["tailscale0"].ipv4[0]}"
}
`,
	})
	f := *testFacts
	f.Interfaces = map[string]facts.Interface{"tailscale0": {IPv4: []string{"100.64.0.1"}}}
	g, errs := load(t, Options{
		Dirs:    []string{dir},
		Vars:    map[string]string{"from_flag": "flag"},
		EnvVars: map[string]string{"domain": "example.com", "from_flag": "env", "undeclared": "ignored"},
		Facts:   &f,
	})
	if errs != "" {
		t.Fatal(errs)
	}
	if got := spec(t, g, "file.x")["content"]; got != "example.com flag 100.64.0.1" {
		t.Fatalf("content: %v", got)
	}
}

func TestForEachChecksWithoutFacts(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl": `
file "home" {
  for_each = toset([host.user])
  path     = "/home/${each.key}/x"
  content  = "x"
}

file "other" {
  path       = "/etc/other"
  content    = file.home["dev"].path
  depends_on = [file.home["dev"]]
}
`,
	})
	if _, errs := load(t, Options{Dirs: []string{dir}}); errs != "" {
		t.Fatal(errs)
	}
}

// A name that nothing declares is an error wherever it is, also in what is passed
// over: a typo in it would give the other value for ever. What is only sometimes
// there is passed over.
func TestUndeclaredIsNotPassedOver(t *testing.T) {
	for expr, want := range map[string]string{
		`try(var.nope, 1)`:             `reference to undeclared variable "nope"`,
		`try(var["nope"], 1)`:          `reference to undeclared variable "nope"`,
		`try(local.nope.x, 1)`:         `reference to undeclared local "nope"`,
		`try(file.nope.path, 1)`:       `reference to undeclared resource file.nope`,
		`try(module.nope.x, 1)`:        `reference to undeclared module "nope"`,
		`try(module.m.nope, 1)`:        `module.m has no output "nope"`,
		`try(nope, 1)`:                 `There is no variable named "nope"`,
		`try(nope(1), 1)`:              `There is no function named "nope"`,
		`try(1, upper(nope(1)))`:       `There is no function named "nope"`,
		`can(var.nope) ? 1 : 2`:        `reference to undeclared variable "nope"`,
		`true ? 1 : var.nope`:          `reference to undeclared variable "nope"`,
		`templatefile("t", { a = 1 })`: `There is no function named "nope"`,
		`try(file.off.path, 1)`:        `file.x refers to file.off, which is disabled`,

		`try(var.o.nope, 1)`:                 "",
		`try(local.o.nope, 1)`:               "",
		`try(file.each["b"].path, 1)`:        "",
		`try(file.each["off"].path, 1)`:      "",
		`[for x in [1] : try(x.nope, 1)][0]`: "",
	} {
		dir := write(t, map[string]string{"t": "${try(nope(a), 1)}", "m/main.hcl": "", "main.hcl": `
variable "o" { default = {} }
locals { o = {} }
module "m" { source = "./m" }
file "off" {
  when = false
  path = "/off"
}
file "each" {
  for_each = ["a", "off"]
  when     = each.key != "off"
  path     = "/${each.key}"
}
file "x" {
  path    = "/x"
  content = "${` + expr + `}"
}
`})
		for _, facts := range []*facts.Facts{testFacts, nil} {
			g, errs := load(t, Options{Dirs: []string{dir}, Facts: facts})
			if !strings.Contains(errs, want) || want == "" && errs != "" {
				t.Errorf("%s: %q, want %q", expr, errs, want)
			}
			if want == "" && facts != nil && errs == "" && spec(t, g, "file.x")["content"] != "1" {
				t.Errorf("%s: %v", expr, spec(t, g, "file.x"))
			}
		}
	}
}

func TestLocalsAndForEachErrors(t *testing.T) {
	cases := map[string]struct{ config, want string }{
		"undeclared local": {`
file "x" {
  path    = "/etc/x"
  content = local.missing
}`, `reference to undeclared local "missing"`},
		"local refers to local that is missing": {`
locals {
  a = local.b
}`, `undeclared local "b"`},
		"local cycle": {`
locals {
  a = local.b
  b = local.a
}`, `local reference cycle`},
		"local refers to a resource": {`
file "x" {
  path    = "/etc/x"
  content = "x"
}
locals {
  a = file.x.path
}`, `locals cannot refer to resources`},
		"for_each of numbers": {`
file "x" {
  for_each = [1, 1]
  path     = "/etc/x"
  content  = "x"
}`, `"1" appears twice`},
		"for_each of a string": {`
file "x" {
  for_each = "a"
  path     = "/etc/x"
  content  = "x"
}`, `must be a map, or a set or list of strings`},
		"missing instance": {`
file "x" {
  for_each = toset(["a"])
  path     = "/etc/${each.key}"
  content  = "x"
}
file "y" {
  path       = "/etc/y"
  content    = "y"
  depends_on = [file.x["b"]]
}`, `refers to file.x["b"], which does not exist`},
		"each outside for_each": {`
file "x" {
  path    = "/etc/${each.key}"
  content = "x"
}`, `Unknown variable`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := write(t, map[string]string{"main.hcl": c.config})
			_, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
			if !strings.Contains(errs, c.want) {
				t.Fatalf("errors %q do not contain %q", errs, c.want)
			}
		})
	}
}

// testProviders has a provider "acme" with one type, acme_thing.
func testProviders(t *testing.T) func(graph.Provider) (resource.Registry, error) {
	dir := write(t, map[string]string{"tend-acme-schema.json": fmt.Sprintf(`{"protocol": %d, "name": "acme", "types": [{
  "name": "acme_thing", "doc": "A thing.", "observed": ["size"], "attributes": [
    {"name": "name", "type": "string", "required": true, "doc": ""},
    {"name": "size", "type": "number", "required": false, "doc": ""},
    {"name": "tags", "type": ["list", "string"], "required": false, "doc": ""}]}]}`, provider.Protocol)})
	return func(p graph.Provider) (resource.Registry, error) {
		r, err := provider.OpenRelease(p.Name, dir)
		if err != nil {
			return nil, err
		}
		return r.Types()
	}
}

func TestProviders(t *testing.T) {
	// Layered directories can both declare the provider.
	base := write(t, map[string]string{"a.hcl": "provider \"acme\" { source = \"github.com/acme/tend-acme\" }\n"})
	dir := write(t, map[string]string{"b.hcl": `
provider "acme" { source = "github.com/acme/tend-acme" }
acme_thing "one" {
  name = "one"
  size = 5432
  tags = []
}
acme_thing "two" {
  for_each = ["x"]
  name     = "${acme_thing.one.name}-${each.key}-${acme_thing.one.size}"
}
file "f" {
  path    = "/f"
  content = acme_thing.two["x"].name
}
removed {
  from      = acme_thing.gone
  on_remove = "forget"
}`})
	g, msg := load(t, Options{Dirs: []string{base, dir}, Facts: testFacts, Providers: testProviders(t)})
	if msg != "" {
		t.Fatal(msg)
	}
	want := []graph.Provider{{Name: "acme", Source: "github.com/acme/tend-acme"}}
	if !slices.Equal(g.Providers, want) {
		t.Errorf("the graph has the providers %v", g.Providers)
	}
	one, _ := json.Marshal(spec(t, g, "acme_thing.one"))
	if want := `{"name":"one","size":5432,"tags":[]}`; string(one) != want {
		t.Errorf("got %s, want %s", one, want)
	}
	if two := spec(t, g, `acme_thing.two["x"]`); len(two) != 1 || two["name"] != "one-x-5432" {
		t.Errorf("got %v", two)
	}
	if f := spec(t, g, "file.f"); f["content"] != "one-x-5432" {
		t.Errorf("got %v", f)
	}

	// The host can have records of one that no resource needs.
	g, msg = load(t, Options{Dirs: []string{base}, Facts: testFacts, Providers: testProviders(t)})
	if msg != "" || !slices.Equal(g.Providers, want) {
		t.Errorf("got %+v, %s", g, msg)
	}

	for config, want := range map[string]string{
		`acme_thing "x" { name = "x" }`:                                                                  `Blocks of type "acme_thing" are not expected here`,
		`provider "other" { source = "./x" }`:                                                            "tend-other-schema.json: no such file or directory",
		"provider \"acme\" {\n  url = \"x\"\n}":                                                          `An argument named "url" is not expected here`,
		"provider \"acme\" { source = \"github.com/acme/tend-acme\" }\nacme_thing \"x\" {}":              `The argument "name" is required`,
		"provider \"acme\" { source = \"github.com/acme/tend-acme\" }\nacme_thing \"x\" {\n  nam = 1\n}": `An argument named "nam" is not expected here`,
		"removed {\n  from = acme_thing.x\n  on_remove = \"forget\"\n}":                                  "needs its provider block",
	} {
		dir := write(t, map[string]string{"a.hcl": config + "\n"})
		if _, msg := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Providers: testProviders(t)}); !strings.Contains(msg, want) {
			t.Errorf("%s\ngot %q, want %q", config, msg, want)
		}
	}
}

// An attribute that takes any value keeps what the config gives it, and has it
// for references.
func TestAnyValue(t *testing.T) {
	const block = "macos_default \"x\" {\n domain = \"d\"\n key = \"k\"\n value = %s\n}\n"
	for value, want := range map[string]string{
		`true`:                  `true`,
		`"1"`:                   `"1"`,
		`9007199254740991`:      `9007199254740991`,
		`0.1`:                   `0.1`,
		`[1, "a", [], {}]`:      `[1,"a",[],{}]`,
		`{ b = true, a = 1.5 }`: `{"a":1.5,"b":true}`,
		`toset(["b", "a"])`:     `["a","b"]`,
		`host.user`:             `"dev"`,
	} {
		dir := write(t, map[string]string{"main.hcl": fmt.Sprintf(block, value) + "file \"f\" {\n path = \"/f\"\n content = jsonencode(macos_default.x.value)\n}"})
		g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
		if errs != "" {
			t.Errorf("%s: %v", value, errs)
			continue
		}
		var spec struct{ Value, Content json.RawMessage }
		if err := json.Unmarshal(resourceOf(t, g, "macos_default.x").Spec, &spec); err != nil || string(spec.Value) != want {
			t.Errorf("%s: spec %s, want %s (%v)", value, spec.Value, want, err)
		}
		var content string
		if err := json.Unmarshal(resourceOf(t, g, "file.f").Spec, &spec); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(spec.Content, &content); err != nil || content != want {
			t.Errorf("%s: a reference gives %s, want %s (%v)", value, content, want, err)
		}
	}
	for value, want := range map[string]string{
		`null`:         "value: the value is null",
		`{ a = null }`: "value: a is null",
	} {
		dir := write(t, map[string]string{"main.hcl": fmt.Sprintf(block, value)})
		if _, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts}); !strings.Contains(errs, want) {
			t.Errorf("%s: %v, want %s", value, errs, want)
		}
	}
	// Without facts, host.user is not known.
	dir := write(t, map[string]string{"main.hcl": fmt.Sprintf(block, `{ a = [host.user] }`)})
	if _, errs := load(t, Options{Dirs: []string{dir}}); errs != "" {
		t.Errorf("unknown: %v", errs)
	}
	// A secret in it hides the whole.
	dir = write(t, map[string]string{"main.hcl": fmt.Sprintf(block, `{ a = sensitive("hunter-2") }`)})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if r := resourceOf(t, g, "macos_default.x"); !slices.Equal(r.Sensitive, []string{"value"}) || !slices.Contains(r.Secrets, "hunter-2") {
		t.Errorf("sensitive: %v %v", r.Sensitive, r.Secrets)
	}
}

// TestDirectoryWithoutFiles: only a file that somebody wrote says that a config
// is empty. That a directory has none is an error, also of one layer.
func TestDirectoryWithoutFiles(t *testing.T) {
	dir := write(t, map[string]string{
		"full/main.hcl":       "file \"x\" {\n path = \"/x\"\n content = \"\"\n}",
		"backup/main.hcl.bak": "",
		"parent/sub/main.hcl": "",
		"empty/main.hcl":      "",
		"comment/main.hcl":    "# nothing yet\n",
		"hidden/.main.hcl":    "",
	})
	if err := os.Mkdir(filepath.Join(dir, "none"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, facts := range []*facts.Facts{testFacts, nil} {
		for _, c := range []struct {
			dirs    []string
			refused string
		}{
			{[]string{"none"}, "none"},
			{[]string{"backup"}, "backup"},
			{[]string{"parent"}, "parent"},
			{[]string{"."}, "."},
			{[]string{"full", "./none/"}, "./none/"},
			{[]string{"none", "full"}, "none"},
			{[]string{"empty"}, ""},
			{[]string{"comment"}, ""},
			{[]string{"hidden"}, ""},
			{[]string{"empty", "comment"}, ""},
		} {
			g, errs := load(t, Options{Dirs: c.dirs, Facts: facts})
			if c.refused != "" {
				if want := "config directory " + c.refused + ": it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it"; !strings.Contains(errs, want) || strings.Contains(errs, "\n") {
					t.Errorf("%q: %q, want %q", c.dirs, errs, want)
				}
			} else if errs != "" || len(g.Resources) != 0 {
				t.Errorf("%q: %q, %v", c.dirs, errs, g)
			}
		}
	}
}

// TestDefaultGroup: no Mac has a group root, and a reference sees the default.
func TestDefaultGroup(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
file "a" {
  path    = "/etc/a"
  content = "x"
}
file "b" {
  path    = "/etc/b"
  content = file.a.group
}
directory "c" { path = "/etc/c" }
download "d" {
  path = "/etc/d"
  url  = "https://example.com/d"
}
archive "e" {
  path   = "/etc/e"
  source = "/etc/d"
  sha256 = "` + strings.Repeat("0", 64) + `"
}
directory "f" {
  path  = "/etc/f"
  group = "staff"
}
file "g" {
  path   = "/etc/g"
  absent = true
}
directory "h" {
  path   = "/etc/h"
  absent = true
}
`})
	for family, want := range map[string]string{"macos": "wheel", "debian": "root", "rhel": "root"} {
		g, msg := load(t, Options{Dirs: []string{dir}, Facts: &facts.Facts{OS: facts.OS{Family: family}}})
		if msg != "" {
			t.Fatal(msg)
		}
		for _, addr := range []string{"file.a", "directory.c", "download.d", "archive.e"} {
			if got := spec(t, g, addr)["group"]; got != want {
				t.Errorf("%s: group of %s = %v, want %s", family, addr, got, want)
			}
		}
		if got := spec(t, g, "file.b")["content"]; got != want {
			t.Errorf("%s: a reference gives %v, want %s", family, got, want)
		}
		if got := spec(t, g, "directory.f")["group"]; got != "staff" {
			t.Errorf("%s: a group that is set = %v", family, got)
		}
	}
}
