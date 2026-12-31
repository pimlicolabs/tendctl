package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// Each shorthand must produce the same graph, down to the normalized specs,
// as spelling out for_each. No new attributes should reach the host.
func TestPluralArguments(t *testing.T) {
	cases := map[string]struct{ singular, values, rest string }{
		"apt_package":     {"name", `["curl", "jq", "ripgrep"]`, `hold = true`},
		"dnf_package":     {"name", `["git", "jq"]`, `absent = true`},
		"snap_package":    {"name", `["certbot", "hello-world"]`, `channel = "latest/stable"`},
		"flatpak_package": {"name", `["org.videolan.VLC", "org.gimp.GIMP"]`, `remote = "flathub"`},
		"brew_package":    {"name", `["node@24", "jq"]`, `hold = true`},
		"brew_cask":       {"name", `["ghostty", "firefox"]`, ""},
		"brew_tap":        {"name", `["hashicorp/tap", "acme/tools"]`, ""},
		"pip_package":     {"name", `["PyYAML", "attrs"]`, `venv = "/opt/env"`},
		"pipx_package":    {"name", `["black", "ansible"]`, `user = host.user`},
		"uv_tool":         {"name", `["ruff", "black"]`, `user = host.user`},
		"uv_python":       {"version", `["3.11", "3.12.4"]`, ""},
		"npm_package":     {"name", `["@vue/cli", "typescript"]`, `user = host.user`},
		"pnpm_package":    {"name", `["typescript", "@biomejs/biome"]`, `user = host.user`},
		"gem_package":     {"name", `["rails", "actionpack"]`, `version = "7.2.0"`},
		"cargo_package":   {"name", `["ripgrep", "bat"]`, `locked = true`},
		"go_package":      {"package", `["example.org/a", "example.org/b/v2"]`, `user = host.user`},
		"group":           {"name", `["wheel", "staff"]`, `system = true`},
		"locale":          {"name", `toset(["de_DE.UTF-8", "fr_FR.UTF-8"])`, ""},
		"kernel_module":   {"name", `["8021q", "tcp_bbr"]`, ""},
		"selinux_boolean": {"name", `["httpd_can_network_connect", "httpd_enable_cgi"]`, `value = true`},
		"firewall_port":   {"port", `[80, 443]`, `source = "10.0.0.0/8"`},
		"selinux_port":    {"port", `["8000-8010", 8080]`, `type = "http_port_t"`},
	}
	for typ, rt := range resources.Registry() {
		tc, ok := cases[typ]
		if !ok {
			if rt.Plural != nil {
				t.Errorf("untested plural of %s", typ)
			}
			continue
		}
		t.Run(typ, func(t *testing.T) {
			plural := tc.singular + "s"
			attrs := rt.Schema().Attributes
			for name, kind := range map[string]string{tc.singular: "string", plural: "list of string"} {
				if !slices.ContainsFunc(attrs, func(a resource.Attribute) bool {
					return a.Name == name && a.Type == kind && !a.Required
				}) {
					t.Errorf("%s missing from schema or wrong type or requirement", name)
				}
			}
			read := func(args string) *graph.Graph {
				t.Helper()
				src := fmt.Sprintf("%s \"items\" {\n  %s\n  %s\n}\n", typ, args, tc.rest)
				g, errs := load(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": src})}, Facts: testFacts})
				if errs != "" {
					t.Fatal(errs)
				}
				return g
			}
			want := read("for_each = " + tc.values + "\n  " + tc.singular + " = each.key")
			got := read(plural + " = " + tc.values)
			if len(got.Resources) < 2 || !reflect.DeepEqual(got, want) {
				t.Fatalf("graph:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestPluralReferences(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
variable "tools" { type = list(string) }
file "list" {
  path = "/etc/tools"
  content = "curl"
}
apt_package "tools" {
  names = concat(var.tools, [file.list.content])
  when = each.key != "skip"
  hold = each.value == "jq"
  lifecycle { on_remove = "forget" }
}
import { to = apt_package.tools }
removed {
  from = apt_package.tools["old"]
  on_remove = "delete"
}
file "one" {
  path = "/etc/one"
  content = apt_package.tools["jq"].name
  depends_on = apt_package.tools["skip"]
}
exec "reload" {
  command = "true"
  unless = "false"
  irreversible = true
  triggered_by = apt_package.tools
}
`})
	opts := Options{Dirs: []string{dir}}
	// validate sees a list of unknown length.
	if _, errs := load(t, opts); errs != "" {
		t.Fatal(errs)
	}
	opts.Facts, opts.Vars = testFacts, map[string]string{"tools": `["skip", "jq"]`}
	g, errs := load(t, opts)
	if errs != "" {
		t.Fatal(errs)
	}
	const jq, curl = `apt_package.tools["jq"]`, `apt_package.tools["curl"]`
	if !slices.Equal(g.Imports, []graph.Import{{To: jq}, {To: curl}}) {
		t.Fatalf("imports: %v", g.Imports)
	}
	if !slices.Equal(resourceOf(t, g, jq).DependsOn, []string{"file.list"}) || spec(t, g, jq)["hold"] != true || spec(t, g, curl)["hold"] != nil {
		t.Fatalf("instances: %+v", g.Resources)
	}
	if spec(t, g, "file.one")["content"] != "jq" || !slices.Equal(resourceOf(t, g, "exec.reload").TriggeredBy, []string{"apt_package.tools"}) {
		t.Fatalf("references: %+v", g.Resources)
	}
	if rules := g.RemovalRules(); rules.OnRemove(`apt_package.tools["old"]`, "") != "delete" || rules.OnRemove(`apt_package.tools["other"]`, "") != "forget" {
		t.Fatalf("rules: %+v", rules)
	}
}

func TestPluralModule(t *testing.T) {
	dir := write(t, map[string]string{
		"main.hcl": `
module "teams" {
  source = "./groups"
  for_each = { empty = [], ops = ["deploy"] }
  groups = each.value
}
module "staff" {
  source = "./groups"
  groups = ["staff"]
}
file "after" {
  path = "/after"
  depends_on = [module.teams["empty"].all, module.teams["ops"].all, module.staff.all]
}`,
		"groups/main.hcl": `
variable "groups" { type = list(string) }
group "team" { names = var.groups }
output "all" { value = group.team }
`,
	})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if len(g.Resources) != 3 || spec(t, g, `module.teams["ops"].group.team["deploy"]`)["name"] != "deploy" || spec(t, g, `module.staff.group.team["staff"]`)["name"] != "staff" {
		t.Fatalf("groups: %+v", g.Resources)
	}
	if got := resourceOf(t, g, "file.after").DependsOn; !slices.Equal(got, []string{"module.staff.group.team", `module.teams["ops"].group.team`}) {
		t.Fatalf("depends_on: %q", got)
	}
}

func TestPluralErrors(t *testing.T) {
	for src, want := range map[string]string{
		`apt_package "x" {}`:                        "set either name or names",
		`firewall_port "x" {}`:                      "set either port or ports",
		`apt_package "x" { names = "jq" }`:          "names must be a list or set",
		`apt_package "x" { names = null }`:          "names must be a list or set",
		`apt_package "x" { names = { jq = true } }`: "names must be a list or set",
		`apt_package "x" { names = ["jq", null] }`:  "names must be a list or set",
		`apt_package "x" { names = [["jq"]] }`:      "names must be a list or set",
		`apt_package "x" { names = ["jq", true] }`:  "names must be a list or set",
		`group "x" { names = [123] }`:               "names must be a list or set",
		`apt_package "x" { names = ["jq", "jq"] }`:  `names: "jq" appears twice`,
		`apt_package "x" { names = ["jq", "*"] }`:   `name "*" must be a package name`,
		`apt_package "x" {
 names = []
 name = "jq"
}`: "names excludes name",
		`apt_package "x" {
 names = []
 for_each = []
}`: "names excludes for_each",
		`apt_package "x" {
 names = ["jq"]
 deb = "/tmp/jq.deb"
}`: "names excludes deb",
		`dnf_package "x" {
 names = ["jq"]
 rpm = "/tmp/jq.rpm"
}`: "names excludes rpm",
		`group "x" {
 names = ["web", "ops"]
 gid = 42
}`: "names excludes gid",
		`pip_package "x" {
 names = ["pip"]
 source = "/tmp/pip"
}`: "names excludes source",
		`cargo_package "x" {
 names = ["foo"]
 path = "/tmp/foo"
}`: "names excludes path",
		`brew_tap "x" {
 names = ["me/tools"]
 url = "https://example.org/tools"
}`: "names excludes url",
		`firewall_port "x" { ports = [false] }`:             "ports must be a list or set of strings or numbers",
		`firewall_port "x" { ports = [80, "80"] }`:          `ports: "80" appears twice`,
		`firewall_port "x" { ports = [80, 99999] }`:         `port "99999" must be a port`,
		`flatpak_package "x" { names = ["org.gimp.GIMP"] }`: `"remote" is required`,
		`user "x" { names = ["web", "ops"] }`:               `"names" is not expected`,
		`hostname "x" { names = ["web", "ops"] }`:           `"names" is not expected`,
	} {
		dir := write(t, map[string]string{"main.hcl": src})
		if _, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts}); !strings.Contains(errs, want) {
			t.Errorf("%s: got %q, want %q", src, errs, want)
		}
	}
}

func TestPluralUnknownTypes(t *testing.T) {
	for _, tc := range []struct {
		ty, block string
		valid     bool
	}{
		{"list(bool)", `apt_package "x" { names = var.x }`, false},
		{"set(number)", `group "x" { names = var.x }`, false},
		{"list(list(string))", `group "x" { names = var.x }`, false},
		{"list(number)", `firewall_port "x" { ports = var.x }`, true},
		{"set(string)", `locale "x" { names = var.x }`, true},
	} {
		src := "variable \"x\" { type = " + tc.ty + " }\n" + tc.block
		got := diags(t, write(t, map[string]string{"main.hcl": src}), Options{})
		if tc.valid && got != "" || !tc.valid && !strings.Contains(got, "must be a list or set") {
			t.Errorf("%s: %s", src, got)
		}
	}
}

// hosts_entry has always had one list of aliases for one address.
func TestNamesAsSpecAttribute(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `hosts_entry "app" {
  address = "192.0.2.1"
  names   = ["app.example.org", "app"]
}`})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if len(g.Resources) != 1 || !reflect.DeepEqual(spec(t, g, "hosts_entry.app")["names"], []any{"app.example.org", "app"}) {
		t.Fatalf("hosts entry: %+v", g.Resources)
	}
}

func TestPluralSensitive(t *testing.T) {
	for _, list := range []string{`[var.secret]`, `toset([var.secret])`, `sensitive(["jq"])`} {
		dir := write(t, map[string]string{"main.hcl": `variable "secret" { sensitive = true }
apt_package "tools" { names = ` + list + ` }`})
		opts := Options{Dirs: []string{dir}}
		for _, opts.Facts = range []*facts.Facts{nil, testFacts} {
			got := printed(t, opts)
			if !strings.Contains(got, "names must not be sensitive") || strings.Contains(got, hunter) {
				t.Errorf("%s: %s", list, got)
			}
			opts.Vars = map[string]string{"secret": hunter}
		}
	}
}
