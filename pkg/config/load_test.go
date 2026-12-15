package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tend/pkg/facts"
	"github.com/pimlicolabs/tend/pkg/graph"
	"github.com/pimlicolabs/tend/pkg/resources"
)

var testFacts = &facts.Facts{OS: facts.OS{ID: "ubuntu", VersionID: "24.04"}, Arch: "amd64", User: "dev", Home: "/home/dev"}

// write creates files in a new directory: name -> content.
func write(t *testing.T, files map[string]string) string {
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
  depends_on = [file.motd]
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
		"missing required": {`file "a" { path = "/a" }`, nil, `"content" is required`},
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
		"triggers on a type without trigger action": {`file "a" {
  path    = "/a"
  content = ""
}
file "b" {
  path     = "/b"
  content  = ""
  triggers = [file.a]
}`, nil, "no trigger action"},
		"bad on_remove": {`file "a" {
  path    = "/a"
  content = ""
  lifecycle { on_remove = "keep" }
}`, nil, "on_remove must be"},
		"unknown block type": {`fiel "a" {}`, nil, `Did you mean "file"?`},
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
