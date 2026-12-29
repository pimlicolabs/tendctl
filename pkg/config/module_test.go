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
)

var rockyFacts = &facts.Facts{OS: facts.OS{ID: "rocky", VersionID: "9.5", Family: "rhel"}, Arch: "amd64"}

// loaded loads a config of these files, whose root is the directory config, and
// checks that the graph is valid, and that only checking finds no error.
func loaded(t *testing.T, files map[string]string, opts Options) *graph.Graph {
	t.Helper()
	dir := write(t, files)
	opts.Dirs = []string{filepath.Join(dir, "config")}
	if opts.Facts == nil {
		opts.Facts = testFacts
	}
	g, errs := load(t, opts)
	if errs != "" {
		t.Fatal(errs)
	}
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, errs := load(t, Options{Dirs: opts.Dirs, Providers: opts.Providers}); errs != "" {
		t.Fatalf("only checking: %s", errs)
	}
	return g
}

// failed loads a config of these files and returns its errors, one per line,
// with paths relative to the directory of config.
func failed(t *testing.T, files map[string]string, opts Options) string {
	t.Helper()
	dir := write(t, files)
	opts.Dirs = []string{filepath.Join(dir, "config")}
	_, errs := load(t, opts)
	return strings.ReplaceAll(errs, dir+"/", "")
}

func addresses(g *graph.Graph) []string {
	var out []string
	for _, r := range g.Resources {
		out = append(out, r.Address())
	}
	return out
}

// edges returns "<address>: <depends_on> | <triggered_by>" of the resources
// that have any.
func edges(g *graph.Graph) []string {
	var out []string
	for _, r := range g.Resources {
		if len(r.DependsOn)+len(r.TriggeredBy) > 0 {
			out = append(out, r.Address()+": "+strings.TrimSpace(strings.Join(r.DependsOn, " ")+" | "+strings.Join(r.TriggeredBy, " ")))
		}
	}
	return out
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// caddy is the module of the design.
var caddy = map[string]string{
	"config/modules/caddy/caddy.hcl": `
variable "email" {
  description = "Account for Let's Encrypt."
}
apt_repository "caddy" {
  name  = "caddy"
  url   = "https://dl.cloudsmith.io/public/caddy/stable/deb/debian"
  suite = "any-version"
  key   = file("caddy.asc")
}
apt_package "caddy" {
  name       = "caddy"
  depends_on = [apt_repository.caddy]
}
directory "sites" {
  path       = "/etc/caddy/sites"
  depends_on = [apt_package.caddy]
}
file "caddyfile" {
  path     = "/etc/caddy/Caddyfile"
  content  = templatefile("Caddyfile.tmpl", {
    email = var.email
    sites = directory.sites.path
  })
  validate = "caddy validate --adapter caddyfile --config %s"
}
systemd_service "caddy" {
  name        = "caddy"
  running     = true
  reloaded_by = [file.caddyfile]
  depends_on  = [apt_package.caddy]
}
output "sites_dir" {
  description = "Put one file here for each site."
  value       = directory.sites.path
}
output "service" {
  description = "Reloads Caddy when it is triggered."
  value       = systemd_service.caddy
}
`,
	"config/modules/caddy/caddy.asc":      publicKey(),
	"config/modules/caddy/Caddyfile.tmpl": "{ email ${email} }\nimport ${sites}/*\n",
	"config/main.hcl": `
module "caddy" {
  source = "./modules/caddy"
  email  = "ops@example.com"
}
`,
}

func publicKey() string {
	raw, err := os.ReadFile("../../e2e/testdata/tend-2020.asc")
	if err != nil {
		panic(err)
	}
	return string(raw)
}

const site = `
variable "domain" {}
variable "upstream" {
  description = "Where the app listens."
}
variable "aliases" {
  type    = list(string)
  default = []
}
variable "sites_dir" {}
file "vhost" {
  path    = "${var.sites_dir}/${var.domain}"
  content = templatefile("site.tmpl", {
    names    = concat([var.domain], var.aliases)
    upstream = var.upstream
  })
}
`

func with(files ...map[string]string) map[string]string {
	all := map[string]string{}
	for _, f := range files {
		maps.Copy(all, f)
	}
	return all
}

// The caddy module, a file of the caller among its resources, and a site for
// each key of a map.
func TestCaddyAndSites(t *testing.T) {
	g := loaded(t, with(caddy, map[string]string{
		"config/status.hcl": `
file "status" {
  path     = "${module.caddy.sites_dir}/status"
  content  = file("status.caddy")
  triggers = [module.caddy.service.reload]
}
`,
		"config/status.caddy": "status.example.com\n",
		"config/sites.hcl": `
module "site" {
  source   = "./modules/site"
  for_each = {
    blog = "localhost:3000"
    shop = "localhost:3100"
  }
  domain    = "${each.key}.example.com"
  upstream  = each.value
  sites_dir = module.caddy.sites_dir
  triggers  = [module.caddy.service.reload]
}
`,
		"config/modules/site/site.hcl":  site,
		"config/modules/site/site.tmpl": "%{ for n in names }${n} %{ endfor }{ reverse_proxy ${upstream} }\n",
	}), Options{})
	same(t, "edges", edges(g), []string{
		"module.caddy.apt_package.caddy: module.caddy.apt_repository.caddy |",
		"module.caddy.directory.sites: module.caddy.apt_package.caddy |",
		"module.caddy.file.caddyfile: module.caddy.directory.sites |",
		"module.caddy.systemd_service.caddy: module.caddy.apt_package.caddy | file.status module.caddy.file.caddyfile module.site",
		`module.site["blog"].file.vhost: module.caddy.directory.sites |`,
		`module.site["shop"].file.vhost: module.caddy.directory.sites |`,
		"file.status: module.caddy.directory.sites |",
	})
	if f := spec(t, g, "module.caddy.file.caddyfile"); f["content"] != "{ email ops@example.com }\nimport /etc/caddy/sites/*\n" {
		t.Errorf("caddyfile: %v", f)
	}
	if f := spec(t, g, `module.site["shop"].file.vhost`); f["path"] != "/etc/caddy/sites/shop.example.com" || f["content"] != "shop.example.com { reverse_proxy localhost:3100 }\n" {
		t.Errorf("shop: %v", f)
	}
	for _, r := range g.Resources {
		if r.Address() == `module.site["blog"].file.vhost` {
			if raw, _ := json.Marshal(r); !strings.HasPrefix(string(raw), `{"module":"module.site[\"blog\"]","type":"file","name":"vhost",`) {
				t.Errorf("as JSON: %s", raw)
			}
		}
	}
}

func TestModuleSeesTheHost(t *testing.T) {
	files := map[string]string{
		"config/main.hcl": `module "chrony" { source = "./modules/chrony" }`,
		"config/modules/chrony/chrony.hcl": `
locals {
  unit = host.os.family == "debian" ? "chrony" : "chronyd"
}
apt_package "chrony" {
  when = host.os.family == "debian"
  name = "chrony"
}
dnf_package "chrony" {
  when = host.os.family == "rhel"
  name = "chrony"
}
systemd_service "chrony" {
  name       = local.unit
  running    = true
  depends_on = [apt_package.chrony, dnf_package.chrony]
}
`,
	}
	g := loaded(t, files, Options{Facts: rockyFacts})
	same(t, "edges", edges(g), []string{"module.chrony.systemd_service.chrony: module.chrony.dnf_package.chrony |"})
	if s := spec(t, g, "module.chrony.systemd_service.chrony"); s["name"] != "chronyd.service" {
		t.Errorf("service: %v", s)
	}
}

// A call with when, after another module, with a secret that the caller reads.
func TestCallOnSomeHosts(t *testing.T) {
	t.Setenv("RUNNER_TOKEN", "s3cret")
	files := map[string]string{
		"config/main.hcl": `
module "docker" {
  source = "./modules/docker"
}
module "runner" {
  source     = "./modules/ci_runner"
  when       = host.hostname == "build-1"
  token      = env("RUNNER_TOKEN")
  depends_on = [module.docker]
}
`,
		"config/modules/docker/main.hcl":    `apt_package "docker" { name = "docker.io" }`,
		"config/modules/ci_runner/main.hcl": "variable \"token\" {}\nfile \"token\" {\n path = \"/etc/token\"\n content = var.token\n}",
	}
	g := loaded(t, files, Options{Facts: &facts.Facts{Hostname: "build-1"}})
	same(t, "edges", edges(g), []string{"module.runner.file.token: module.docker |"})
	if f := spec(t, g, "module.runner.file.token"); f["content"] != "s3cret" {
		t.Errorf("token: %v", f)
	}
	g = loaded(t, files, Options{Facts: &facts.Facts{Hostname: "web-1"}})
	same(t, "elsewhere", addresses(g), []string{"module.docker.apt_package.docker"})
}

// A module is a config: it runs by itself, reads what a config can, and can
// have variables with a name that a call would take.
func TestModuleRunsByItself(t *testing.T) {
	dir := write(t, with(caddy, map[string]string{
		"config/modules/caddy/more.hcl": "variable \"source\" { default = \"x\" }\nfile \"more\" {\n path = \"/more\"\n content = \"${env(\"MORE\")}${file(\"../../more\")}\"\n}",
		"config/more":                   "!",
	}))
	t.Setenv("MORE", "more")
	g, errs := load(t, Options{Dirs: []string{filepath.Join(dir, "config/modules/caddy")}, Facts: testFacts, Vars: map[string]string{"email": "me@example.com"}})
	if errs != "" {
		t.Fatal(errs)
	}
	if f := spec(t, g, "file.more"); f["content"] != "more!" {
		t.Errorf("more: %v", f)
	}
	if len(g.Resources) != 6 {
		t.Errorf("resources: %v", addresses(g))
	}
}

func TestCallErrors(t *testing.T) {
	const main = "config/main.hcl:"
	module := map[string]string{
		"config/m/main.hcl": `
variable "a" {}
variable "b" {
  type    = list(string)
  default = []
}
file "x" { path = "/x" }
output "x" { value = file.x }
`,
	}
	for name, c := range map[string]struct {
		call string
		want string
	}{
		"no source":           {"module \"m\" {\n a = 1\n}", main + `1,1-11: module.m needs a source: a literal path that starts with ./ or ../, such as "./modules/caddy"`},
		"source without dot":  {"module \"m\" {\n source = \"m\"\n a = 1\n}", main + `2,11-14: the source of a module must be a literal path that starts with ./ or ../`},
		"absolute source":     {"module \"m\" {\n source = \"/m\"\n a = 1\n}", main + `2,11-15: the source of a module must be`},
		"git source":          {"module \"m\" {\n source = \"git::https://example.com/m.git\"\n a = 1\n}", main + `2,11-43: the source of a module must be`},
		"computed source":     {"module \"m\" {\n source = \"./${host.os.id}\"\n a = 1\n}", main + `2,11-28: the source of a module must be a literal path`},
		"source is no string": {"module \"m\" {\n source = 1\n a = 1\n}", main + `2,11-12: the source of a module must be`},
		"no such directory":   {"module \"m\" {\n source = \"./nope\"\n a = 1\n}", main + `2,11-19: the source of module.m: lstat config/nope: no such file or directory`},
		"a file":              {"module \"m\" {\n source = \"./main.hcl\"\n a = 1\n}", main + `2,11-23: the source of module.m: `},
		"no config files":     {"module \"m\" {\n source = \"./empty\"\n a = 1\n}", main + `2,11-20: the source of module.m: it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it`},
		"unknown variable":    {"module \"m\" {\n source = \"./m\"\n a = 1\n aa = 2\n}", main + `4,2-4: module.m has no variable "aa": its variables are a, b`},
		"provider":            {"module \"m\" {\n source = \"./m\"\n a = 1\n provider = 2\n}", main + `4,2-10: module.m has no variable "provider"`},
		"missing variable":    {"module \"m\" {\n source = \"./m\"\n}", main + `1,1-11: module.m must set the variable "a", which has no default`},
		"wrong type":          {"module \"m\" {\n source = \"./m\"\n a = 1\n b = \"x\"\n}", main + `4,6-9: variable "b" must be list(string): list of string required`},
		"triggered_by":        {"module \"m\" {\n source = \"./m\"\n a = 1\n triggered_by = []\n}", main + `4,2-19: module.m cannot take triggered_by: a module has no trigger action. In what should trigger it, set triggers to an output of the module that is a resource, such as triggers = [module.m.service]. For a type that names its trigger actions, the one to run comes after it: module.m.service.reload`},
		"lifecycle":           {"module \"m\" {\n source = \"./m\"\n a = 1\n lifecycle {}\n}", main + `4,2-11: module.m cannot take lifecycle: set it in the resources of the module`},
		"other block":         {"module \"m\" {\n source = \"./m\"\n a = 1\n other {}\n}", main + `4,2-7: Unexpected "other" block`},
		"twice":               {"module \"m\" {\n source = \"./m\"\n a = 1\n}\nmodule \"m\" {\n source = \"./m\"\n a = 1\n}", main + `5,1-11: module "m" is already declared at config/main.hcl:1,1-11`},
		"bad name":            {"module \"m n\" {\n source = \"./m\"\n a = 1\n}", main + `1,8-13: "m n" is not a valid name`},
	} {
		files := with(module, map[string]string{"config/main.hcl": c.call, "config/empty/readme": ""})
		for _, facts := range []*facts.Facts{testFacts, nil} {
			if got := failed(t, files, Options{Facts: facts}); !strings.Contains(got, c.want) || strings.Contains(got, "\n") {
				t.Errorf("%s: %q, want only %q", name, got, c.want)
			}
		}
	}
}

// TestMistakeInAModuleFile: a file of a module that cannot be read says nothing
// about the variables of the module, so nor does the call.
func TestMistakeInAModuleFile(t *testing.T) {
	const call = "module \"m\" {\n source = \"./m\"\n a = 1\n}"
	for src, want := range map[string]string{
		"file \"x\" {\n path = \"/x\"\nvariable \"a\" {}\n":         "config/m/main.hcl:1,10-11: Unclosed configuration block",
		"variable \"a\" {}\nvariable \"source\" {}":                 `config/m/main.hcl:2,1-18: a module cannot have the variable "source"`,
		"variable \"a\" {}\nvariable \"b\" {\n defualt = 1\n}":      "config/m/main.hcl:3,2-9: Unsupported argument",
		"variable \"a\" {}\nvariable \"b\" {}\nlocals { v = 3.10 }": "config/m/main.hcl:3,14-18: 3.10 is a number",
	} {
		got := failed(t, map[string]string{"config/main.hcl": call, "config/m/main.hcl": src}, Options{Facts: testFacts})
		if !strings.HasPrefix(got, want) || strings.Contains(got, "\n") {
			t.Errorf("%q, want only %q", got, want)
		}
	}
}

// TestMistakeInEveryCopy: one mistake in a module is reported once, however many
// copies and calls have it, and for the first of them. Two are two.
func TestMistakeInEveryCopy(t *testing.T) {
	const calls = `
module "m" {
  source   = "./m"
  for_each = { a = "9", b = "9", c = "8" }
  in       = each.value
}
module "again" {
  source = "./m"
  in     = "9"
}
module "outer" {
  source   = "./outer"
  for_each = ["x", "y"]
}
`
	const outer = `
module "m" {
  source   = "../m"
  for_each = ["a", "b"]
  in       = "9"
}
`
	const at = "config/m/main.hcl:2,1-9: "
	for name, c := range map[string]struct {
		src  string
		want []string
	}{
		"a wrong value": {"file \"x\" {\n path = \"/x\"\n mode = \"9\"\n}\nfile \"y\" {\n path = \"/y\"\n content = file.x.mode\n}",
			[]string{at + `module.m["a"].file.x: mode "9" must be four octal digits, such as "0644"`}},
		"a wrong input": {"file \"x\" {\n path = \"/x\"\n mode = var.in\n}",
			[]string{at + `module.m["a"].file.x: mode "9" must be four octal digits, such as "0644"`, at + `module.m["c"].file.x: mode "8" must be four octal digits, such as "0644"`}},
		"something disabled": {"file \"x\" {\n path = file.off.path\n}\nfile \"off\" {\n when = false\n path = \"/off\"\n}",
			[]string{at + `module.m["a"].file.x refers to module.m["a"].file.off, which is disabled`}},
		"an instance that is disabled": {"file \"x\" {\n for_each = file.off\n path = file.each[each.key].path\n}\nfile \"off\" {\n for_each = [\"a\", \"b\"]\n path = \"/off\"\n}\nfile \"each\" {\n for_each = [\"a\", \"b\"]\n when = false\n path = \"/each\"\n}",
			[]string{`config/m/main.hcl:4,9-33: module.m["a"].file.x refers to module.m["a"].file.each["a"], which is disabled`}},
		"an unknown key": {"file \"x\" {\n path = \"/x\"\n depends_on = [file.each[\"z\"]]\n}\nfile \"each\" {\n for_each = [\"a\"]\n path = \"/each\"\n}",
			[]string{at + `module.m["a"].file.x refers to module.m["a"].file.each["z"], which does not exist`}},
		"a reference to itself": {"file \"x\" {\n path = file.x.path\n}",
			[]string{"config/m/main.hcl:3,9-20: module.m.file.x refers to itself"}},
		"a wrong call": {"module \"n\" {\n source = \"../n\"\n nope = 1\n}",
			[]string{"config/m/main.hcl:4,2-6: module.m.module.n has no variable \"nope\": it has none"}},
	} {
		files := map[string]string{"config/main.hcl": calls, "config/outer/main.hcl": outer, "config/m/main.hcl": "variable \"in\" {}\n" + c.src, "config/n/main.hcl": ""}
		got := strings.Split(failed(t, files, Options{Facts: testFacts}), "\n")
		for i := range got {
			got[i] = strings.TrimSuffix(got[i], "; ")
		}
		same(t, name, got, c.want)
	}
}

// What is wrong with the inputs of a call is reported all at once.
func TestWrongInputs(t *testing.T) {
	got := failed(t, map[string]string{
		"config/main.hcl":   "module \"m\" {\n source = \"./m\"\n a = \"x\"\n b = [1]\n c = {}.x\n}",
		"config/m/main.hcl": "variable \"a\" { type = number }\nvariable \"b\" { type = bool }\nvariable \"c\" {}\nlocals { d = var.a + 1 }\nfile \"x\" {\n path = \"/${local.d}\"\n}",
	}, Options{Facts: testFacts})
	for _, want := range []string{`main.hcl:3,6-9: variable "a" must be number`, `main.hcl:4,6-9: variable "b" must be bool`, "main.hcl:5,8-10: Unsupported attribute"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if n := strings.Count(got, "\n") + 1; n != 3 {
		t.Errorf("%d errors: %s", n, got)
	}
}

func TestModuleErrors(t *testing.T) {
	const at = "config/m/main.hcl:"
	for name, c := range map[string]struct{ src, want string }{
		"env":                  {"file \"x\" {\n path = \"/x\"\n content = env(\"HOME\")\n}", at + `3,12-23: env cannot be used in a module: pass the value in from the call, such as token = env("TOKEN")`},
		"env in what is off":   {"file \"x\" {\n when = false\n path = \"/x\"\n content = false ? \"${env(\"HOME\")}\" : \"\"\n}", at + `4,23-34: env cannot be used in a module`},
		"env in a template":    {"file \"x\" {\n path = \"/x\"\n content = templatefile(\"env.tmpl\", {})\n}", `env cannot be used in a module`},
		"env, unknown vars":    {"file \"x\" {\n path = \"/x\"\n content = templatefile(\"env.tmpl\", { a = host.arch })\n}", `env cannot be used in a module`},
		"import":               {"file \"x\" { path = \"/x\" }\nimport { to = file.x }", at + `2,1-7: import cannot be in a module: it is about the records of one host, so it belongs in the config that calls the module`},
		"removed":              {"removed {\n from = file.x\n on_remove = \"delete\"\n}", at + `1,1-8: removed cannot be in a module`},
		"variable source":      {"variable \"source\" { default = 1 }", at + `1,1-18: a module cannot have the variable "source": in a call this name means something else`},
		"variable provider":    {"variable \"provider\" {}", `a module cannot have the variable "provider"`},
		"variable when":        {"variable \"when\" {}", `a module cannot have the variable "when"`},
		"variable triggers":    {"variable \"triggers\" {}", `a module cannot have the variable "triggers"`},
		"variable lifecycle":   {"variable \"lifecycle\" {}", `a module cannot have the variable "lifecycle"`},
		"caller's variable":    {"file \"x\" {\n path = \"/${var.outer}\"\n}", at + `2,13-22: reference to undeclared variable "outer"`},
		"a variable in a list": {"variable \"service\" { default = 1 }\nfile \"x\" {\n path = \"/x\"\n triggers = [var.service]\n}", at + `4,14-25: var.service is a value, not a resource: to name something outside the module, set depends_on or triggers on its call`},
		"caller's local":       {"locals { x = local.outer }", at + `1,14-25: reference to undeclared local "outer"`},
		"caller's resource":    {"file \"x\" {\n path = file.outer.path\n}", at + `2,9-24: reference to undeclared resource file.outer`},
		"caller's module":      {"file \"x\" {\n path = module.m.x\n}", at + `2,9-19: reference to undeclared module "m"`},
		"caller's each":        {"file \"x\" {\n path = \"/${each.key}\"\n}", at + `2,13-17: Unknown variable`},
		"number":               {"locals { v = 3.10 }", at + `1,14-18: 3.10 is a number, which reads as 3.1`},
		"mode":                 {"file \"x\" {\n path = \"/x\"\n mode = 0644\n}", at + `3,9-13: 0644 is a number, which reads as 644`},
		"no provider":          {"acme_thing \"x\" { name = \"x\" }", at + `1,1-15: acme_thing is a type of the provider acme, which this module must declare to use it: add provider "acme" {}`},
		"unknown type":         {"fiel \"x\" {}", at + `1,1-5: Unsupported block type`},
		"output without value": {"output \"x\" {}", at + `1,12-12: Missing required argument`},
		"output twice":         {"output \"x\" { value = 1 }\noutput \"x\" { value = 2 }", at + `2,1-11: output "x" is already declared at config/m/main.hcl:1,1-11`},
		"local and output":     {"module \"n\" { source = \"../n\" }\nlocals { x = module.n.y }", at + `2,14-24: locals cannot refer to the outputs of modules`},
		"local and resource":   {"file \"x\" { path = \"/x\" }\nlocals { x = file.x.path }", at + `2,14-25: locals cannot refer to resources`},
	} {
		files := map[string]string{
			"config/main.hcl":   "provider \"acme\" {}\nvariable \"outer\" { default = \"x\" }\nlocals { outer = \"x\" }\nfile \"outer\" { path = \"/outer\" }\nmodule \"m\" {\n source = \"./m\"\n for_each = [\"a\", \"b\"]\n}",
			"config/m/main.hcl": c.src, "config/m/env.tmpl": "${env(\"HOME\")}",
			"config/n/main.hcl": "output \"y\" { value = 1 }",
		}
		for _, facts := range []*facts.Facts{testFacts, nil} {
			got := failed(t, files, Options{Facts: facts, Providers: testProviders(t)})
			if !strings.Contains(got, c.want) {
				t.Errorf("%s: %q, want %q", name, got, c.want)
			}
			// Once, though there are two copies.
			if strings.Count(got, c.want) > 1 {
				t.Errorf("%s: repeated: %s", name, got)
			}
		}
	}
}

// pipeHasPath reports whether a pipe's place in /dev/fd is a file of its own, as
// on a Mac, and not a link to what is no path, as on Linux.
func pipeHasPath(pipe *os.File) bool {
	_, err := filepath.EvalSymlinks(fmt.Sprintf("/dev/fd/%d", pipe.Fd()))
	return err == nil
}

func TestModuleReadsItsOwnDirectory(t *testing.T) {
	const module = "variable \"path\" {}\nfile \"x\" {\n path = \"/x\"\n content = jsonencode(%s)\n}"
	dir := write(t, map[string]string{
		"config/main.hcl":       "variable \"path\" {}\nmodule \"m\" {\n source = \"./link\"\n path = var.path\n}",
		"config/real/a.txt":     "a",
		"config/real/sub/b.txt": "b",
		"config/real/in.tmpl":   "${file(path)}",
		"config/secret":         "secret",
		"config/secrets/c.txt":  "c",
	})
	// A pipe that tend has open has no path on Linux.
	pipe, end, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	fmt.Fprint(end, "secret")
	end.Close()
	for link, to := range map[string]string{"link": "real", "real/out": "../secret", "real/outdir": "../secrets", "real/in": "sub/b.txt", "real/indir": "sub", "real/dangling": "nowhere", "real/pipe": fmt.Sprintf("/dev/fd/%d", pipe.Fd()), "real/gone": "../nowhere/x", "real/sub/up": "../../secrets"} {
		if err := os.Symlink(to, filepath.Join(dir, "config", link)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(expr, path string) (string, string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config/real/main.hcl"), fmt.Appendf(nil, module, expr), 0o644); err != nil {
			t.Fatal(err)
		}
		g, errs := load(t, Options{Dirs: []string{filepath.Join(dir, "config")}, Facts: testFacts, Vars: map[string]string{"path": path}})
		if errs != "" {
			return "", strings.ReplaceAll(errs, dir+"/", "")
		}
		return spec(t, g, "module.m.file.x")["content"].(string), ""
	}
	// All of them resolve paths alike; each has a different kind of path.
	all := map[string]string{
		"file(var.path)": "", "filebase64(var.path)": "", "fileexecutable(var.path)": "", "templatefile(var.path, {})": "",
		`templatefile("in.tmpl", { path = var.path })`: "",
		`fileset(var.path, "**")`:                      "dir", `dirset(var.path, "**")`: "dir", `symlinkset(var.path, "**")`: "dir",
	}
	for expr, kind := range all {
		inside, outside := []string{"a.txt", "./a.txt", "sub/../a.txt", "in", "indir/b.txt", filepath.Join(dir, "config/real/a.txt"), filepath.Join(dir, "config/link/a.txt"), dir + "/config/real/indir/../a.txt"}, []string{"../secret", "out", "outdir/c.txt", "outdir/nope", "/etc/hostname", "/nope", "../nope", "sub/../../secret", filepath.Join(dir, "config/secret"), dir + "/config/real/outdir/../secret", dir + "/config/real/outdir/../nope"}
		if kind == "dir" {
			inside, outside = []string{".", "sub", "indir", "sub/.."}, []string{"..", "../secrets", "outdir", "/etc", "outdir/nope", dir + "/config/real/outdir/../secrets"}
		}
		for _, path := range inside {
			if _, errs := run(expr, path); errs != "" {
				t.Errorf("%s of %s: %s", expr, path, errs)
			}
		}
		for _, path := range outside {
			want := strings.ReplaceAll(path, dir+"/", "") + " is outside the directory of the module, config/real, and a module reads only its own files: pass the content in from the call"
			if got, errs := run(expr, path); !strings.Contains(errs, want) {
				t.Errorf("%s of %s: %s%s, want %s", expr, path, got, errs, want)
			}
		}
		if _, errs := run(expr, "nope"); !strings.Contains(errs, "config/real/nope: no such file or directory") {
			t.Errorf("%s: %s", expr, errs)
		}
	}
	// Whether there is a file outside is not said either.
	for path, want := range map[string]string{"a.txt": `"true"`, "in": `"true"`, "nope": `"false"`, "sub/nope": `"false"`, "dangling": `"false"`, "../secret": "is outside", "../nope": "is outside", "out": "is outside", "outdir/nope": "is outside", "/nope": "is outside", "sub": "is not a regular file"} {
		if got, errs := run(`fileexists(var.path) ? "true" : "false"`, path); got != want && (errs == "" || !strings.Contains(errs, want)) {
			t.Errorf("fileexists of %s: %s%s, want %s", path, got, errs, want)
		}
	}
	for expr := range all {
		want := fmt.Sprintf("config/real/pipe is a link to /dev/fd/%d: ", pipe.Fd())
		if pipeHasPath(pipe) {
			want = "pipe is outside the directory of the module, config/real, "
		}
		if got, errs := run(expr, "pipe"); !strings.Contains(errs, want) {
			t.Errorf("%s of a pipe: %s%s, want %s", expr, got, errs, want)
		}
	}
	if got, errs := run(`fileset("sub", var.path)`, "../**"); !strings.Contains(errs, "must not have . or .. segments") {
		t.Errorf("a pattern that leads out: %s%s", got, errs)
	}
	for _, fn := range []string{"fileset", "dirset", "symlinkset"} {
		// Whether it matches something there or not.
		for _, pattern := range []string{"outdir/*", "outdir/nope", "outdir/**", "outdir/*/x", "{nope,outdir}/c.txt", "indir/../outdir/c.txt", "sub/up/*"} {
			want := "is outside the directory of the module, config/real, and a module reads only its own files: pass the content in from the call"
			if strings.Contains(pattern, "..") {
				want = "must not have . or .. segments"
			}
			if got, errs := run(fn+`(".", var.path)`, pattern); !strings.Contains(errs, want) {
				t.Errorf("%s through a link, %s: %s%s", fn, pattern, got, errs)
			}
		}
		if got, errs := run(fn+`(".", var.path)`, "indir/*"); !strings.Contains(errs, "config/real/indir is a symbolic link: point path at its target instead") {
			t.Errorf("%s through a link in the module: %s%s", fn, got, errs)
		}
	}
	for _, pattern := range []string{"*", "o*", "{out,outdir,dangling,gone}", "**"} {
		if got, errs := run(`symlinkset(".", var.path)`, pattern); errs != "" || !strings.Contains(got, `"out":"../secret","outdir":"../secrets"`) {
			t.Errorf("links that lead out, %s: %s%s", pattern, got, errs)
		}
	}
}

// TestLinksToConfigFiles: a config file of a module can be a link to another file
// of it, and not to one elsewhere, whose text errors would show. The config that
// is run reads what it links to.
func TestLinksToConfigFiles(t *testing.T) {
	pipe, end, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	fmt.Fprint(end, "s3cret")
	end.Close()
	pipeError := fmt.Sprintf("m/x.hcl is a link to /dev/fd/%d: ", pipe.Fd())
	if pipeHasPath(pipe) {
		pipeError = "leads out"
	}
	const calls = "module \"m\" { source = \"./m\" }\nmodule \"again\" { source = \"./m\" }\n"
	for to, want := range map[string]string{
		"sub/in.hcl":                         "",
		"../secret.env":                      "leads out",
		"../secret.hcl":                      "leads out",
		"/etc/hosts":                         "leads out",
		fmt.Sprintf("/dev/fd/%d", pipe.Fd()): pipeError,
		"nowhere":                            "m/x.hcl is a link to nowhere: ",
	} {
		dir := write(t, map[string]string{
			"config/main.hcl":     calls,
			"config/m/main.hcl":   "file \"x\" { path = \"/x\" }",
			"config/m/sub/in.hcl": "locals { token = \"in\" }",
			"config/secret.env":   "TOKEN=s3cret",
			"config/secret.hcl":   "locals { token = \"s3cret\" }",
		})
		if err := os.Symlink(to, filepath.Join(dir, "config/m/x.hcl")); err != nil {
			t.Fatal(err)
		}
		if want == "leads out" {
			want = "main.hcl:1,23-28: the source of module.m: m/x.hcl is a link that leads out of the module's directory, and a module reads only its own files; "
		}
		if got := diags(t, filepath.Join(dir, "config"), Options{Facts: testFacts}); !strings.Contains(got, want) || want == "" && got != "" || strings.Contains(got, "s3cret") || strings.Contains(got, "\n") {
			t.Errorf("%s: %q, want only %q", to, got, want)
		}
	}
	dir := write(t, map[string]string{"config/a.hcl": "file \"x\" { path = \"/x\" }", "shared.hcl": "file \"y\" { path = \"/y\" }"})
	if err := os.Symlink("../shared.hcl", filepath.Join(dir, "config/b.hcl")); err != nil {
		t.Fatal(err)
	}
	if got := diags(t, filepath.Join(dir, "config"), Options{Facts: testFacts}); got != "" {
		t.Error(got)
	}
}

// TestDirectoryAfterALink: the names in a config directory are those of the
// files that are read, also when its path goes through a link and up again.
func TestDirectoryAfterALink(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": "file \"here\" { path = \"/here\" }", "real/other.hcl": "file \"there\" { path = \"/there\" }", "real/sub/x": ""})
	if err := os.Symlink("real/sub", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	g, errs := load(t, Options{Dirs: []string{dir + "/link/.."}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	same(t, "addresses", addresses(g), []string{"file.here"})
}

// TestLinkedWorkingDirectory: a .. in the path of a config goes up from where
// the working directory is, not from the link that leads there.
func TestLinkedWorkingDirectory(t *testing.T) {
	dir := write(t, map[string]string{
		"real/config/main.hcl":   `module "m" { source = "./m" }`,
		"real/config/m/main.hcl": "file \"x\" {\n path = \"/x\"\n content = file(\"x.txt\")\n}",
		"real/config/m/x.txt":    "x",
		"real/work/x":            "",
	})
	if err := os.Symlink("real/work", filepath.Join(dir, "work")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "work"))
	g, errs := load(t, Options{Dirs: []string{"../config"}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if got := spec(t, g, "module.m.file.x")["content"]; got != "x" {
		t.Fatalf("read %q", got)
	}
}

func TestModulesInModules(t *testing.T) {
	files := map[string]string{
		"config/main.hcl": `
variable "name" { default = "outer" }
file "top" { path = "/top" }
module "app" {
  source = "./modules/app"
  name   = "app"
  top    = file.top.path
}
`,
		"config/modules/app/app.hcl": `
variable "name" {}
variable "top" {}
module "part" {
  source   = "../part"
  for_each = ["x", "y"]
  name     = "${var.name}-${each.key}"
  top      = var.top
}
file "all" {
  path    = "/all"
  content = jsonencode(module.part[*].path)
}
file "one" {
  path = "${module.part["y"].path}/one"
}
output "part" { value = module.part["x"].path }
`,
		"config/modules/part/part.hcl": `
variable "name" {}
variable "top" {}
directory "d" {
  for_each = [var.name]
  path     = "/${each.key}"
}
file "top" { path = "${var.top}.${var.name}" }
output "path" { value = directory.d[var.name].path }
`,
	}
	// Only the variables of the config that is run are set from outside.
	if got := failed(t, files, Options{Vars: map[string]string{"top": "/nope"}}); got != `config/main.hcl:4,1-13: a value was given for variable "top" of module.app: set it in the call, since --var is for the variables of the config that is run; ` {
		t.Error(got)
	}
	g := loaded(t, files, Options{Vars: map[string]string{"name": "x"}, EnvVars: map[string]string{"top": "/nope"}})
	same(t, "edges", edges(g), []string{
		`module.app.module.part["x"].file.top: file.top |`,
		`module.app.module.part["y"].file.top: file.top |`,
		`module.app.file.all: module.app.module.part["x"].directory.d module.app.module.part["y"].directory.d |`,
		`module.app.file.one: module.app.module.part["y"].directory.d |`,
	})
	if f := spec(t, g, "module.app.file.all"); f["content"] != `["/app-x","/app-y"]` {
		t.Errorf("all: %v", f)
	}
	same(t, "addresses", addresses(g)[1:3], []string{`module.app.module.part["x"].directory.d["app-x"]`, `module.app.module.part["x"].file.top`})
}

func TestModuleReachesItself(t *testing.T) {
	const call = "module \"%s\" { source = \"%s\" }\n"
	got := failed(t, map[string]string{
		"config/main.hcl":     fmt.Sprintf(call, "a", "./m/a"),
		"config/m/a/main.hcl": fmt.Sprintf(call, "b", "../b"),
		"config/m/b/main.hcl": fmt.Sprintf(call, "c", "../b/../a"),
	}, Options{Facts: testFacts})
	if want := "config/m/b/main.hcl:1,23-34: module.a.module.b.module.c calls itself: config/m/a calls config/m/b calls config/m/a"; got[:min(len(got), len(want))] != want {
		t.Errorf("%q, want %q", got, want)
	}
	// Through a link, and back to the config that is run.
	dir := write(t, map[string]string{
		"config/main.hcl":   fmt.Sprintf(call, "a", "./a"),
		"config/a/main.hcl": fmt.Sprintf(call, "up", "./up"),
	})
	if err := os.Symlink("..", filepath.Join(dir, "config/a/up")); err != nil {
		t.Fatal(err)
	}
	if got := diags(t, filepath.Join(dir, "config"), Options{}); !strings.Contains(got, "module.a.module.up calls itself: ") {
		t.Error(got)
	}
	// Itself, at once.
	if got := failed(t, map[string]string{"config/main.hcl": fmt.Sprintf(call, "a", "./../config")}, Options{}); !strings.Contains(got, "module.a calls itself: config calls config") {
		t.Error(got)
	}
	// Two calls of one directory are no cycle, nor is a layer that calls another.
	loaded(t, map[string]string{
		"config/main.hcl":     fmt.Sprintf(call, "a", "./m/a") + fmt.Sprintf(call, "b", "./m/b"),
		"config/m/a/main.hcl": fmt.Sprintf(call, "b", "../b"),
		"config/m/b/main.hcl": "locals {}",
	}, Options{})
}

// Layers share calls and outputs, and the paths of each are its own.
func TestLayersWithModules(t *testing.T) {
	dir := write(t, map[string]string{
		"base/main.hcl":   "module \"m\" {\n source = \"./m\"\n name = var.name\n}\noutput \"o\" { value = 1 }",
		"base/m/main.hcl": "variable \"name\" {}\nfile \"base\" { path = \"/${var.name}\" }\noutput \"path\" { value = file.base.path }",
		"ada/main.hcl":    "variable \"name\" { default = \"ada\" }\nmodule \"n\" { source = \"./m\" }\nfile \"x\" { path = \"${module.m.path}/x\" }",
		"ada/m/main.hcl":  "file \"ada\" { path = \"/own\" }",
		"bad/main.hcl":    "module \"m\" { source = \"../ada/m\" }\noutput \"o\" { value = 2 }",
	})
	at := func(name string) string { return filepath.Join(dir, name) }
	g, errs := load(t, Options{Dirs: []string{at("base"), at("ada")}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	same(t, "addresses", addresses(g), []string{"module.m.file.base", "module.n.file.ada", "file.x"})
	_, errs = load(t, Options{Dirs: []string{at("base"), at("ada"), at("bad")}, Facts: testFacts})
	for _, want := range []string{`module "m" is already declared at`, `output "o" is already declared at`} {
		if !strings.Contains(errs, want) {
			t.Errorf("%q, want %q", errs, want)
		}
	}
}

func TestProvidersInModules(t *testing.T) {
	const thing = "acme_thing \"x\" { name = \"x\" }\n"
	files := map[string]string{
		"config/main.hcl":   "module \"m\" { source = \"./m\" }",
		"config/m/main.hcl": "provider \"acme\" {}\n" + thing,
	}
	g := loaded(t, files, Options{Providers: testProviders(t)})
	if !slices.Equal(g.Providers, []string{"acme"}) {
		t.Errorf("providers: %v", g.Providers)
	}
	// What a module declares is not declared for its caller.
	files["config/main.hcl"] += "\n" + thing
	if got := failed(t, files, Options{Providers: testProviders(t)}); !strings.Contains(got, `config/main.hcl:2,1-11: Unsupported block type`) {
		t.Error(got)
	}
}

// Keys can hold any text, in the addresses of copies too.
func TestHostileKeysOfCopies(t *testing.T) {
	keys := []string{"", ".", "a.b", `x"].file.y["z`, "[", "]", `\`, "ü 世界", "line\nbreak", "module.site", "${x}"}
	var list []string
	for _, k := range keys {
		list = append(list, strings.ReplaceAll(fmt.Sprintf("%q", k), "${", "$${"))
	}
	g := loaded(t, map[string]string{
		"config/main.hcl": fmt.Sprintf(`
module "site" {
  source   = "./m"
  for_each = [%[1]s]
  in       = each.key
}
file "all" {
  for_each   = [%[1]s]
  path       = "/all"
  content    = module.site[each.key].in
  depends_on = [module.site[%[2]s], module.site.x]
}
import { to = module.site[%[2]s].file.x }
`, strings.Join(list, ", "), list[3]),
		"config/m/main.hcl": "variable \"in\" {}\nfile \"x\" { path = \"/x\" }\noutput \"x\" { value = file.x }\noutput \"in\" { value = var.in }",
	}, Options{})
	if len(g.Resources) != 2*len(keys) {
		t.Errorf("resources: %v", addresses(g))
	}
}

// TestModuleIsReadOnce: a directory is read once, however often it is called and
// whatever the path that leads to it, so a mistake in it shows once.
func TestModuleIsReadOnce(t *testing.T) {
	dir := write(t, map[string]string{
		"config/main.hcl":   "module \"a\" { source = \"./m\" }\nmodule \"b\" { source = \"./m\" }",
		"config/n/main.hcl": "module \"c\" { source = \"../m\" }",
		"config/m/main.hcl": "locals { v = 3.10 }",
	})
	t.Chdir(dir)
	res, errs := Load(Options{Dirs: []string{"config", filepath.Join(dir, "config/n")}, Facts: testFacts})
	if len(res.Files) != 3 {
		t.Errorf("read %d files", len(res.Files))
	}
	if errs == nil || strings.Count(errs.Error(), "3.10 is a number") != 1 {
		t.Errorf("want one error: %v", errs)
	}
}

// TestSplatInAModuleCalledTwice: the calls of a module share what is read from
// its files, and each has copies of its own to go over.
func TestSplatInAModuleCalledTwice(t *testing.T) {
	g := loaded(t, map[string]string{
		"config/main.hcl": "module \"one\" {\n source = \"./outer\"\n in = \"one\"\n}\nmodule \"two\" {\n source = \"./outer\"\n in = \"two\"\n}",
		"config/outer/main.hcl": `
variable "in" {}
module "inner" {
  source   = "../inner"
  for_each = ["x", "y"]
  path     = "/${var.in}-${each.key}"
}
file "all" {
  path    = "/${var.in}"
  content = join(" ", module.inner[*].path)
}
`,
		"config/inner/main.hcl": "variable \"path\" {}\nfile \"f\" { path = var.path }\noutput \"path\" { value = file.f.path }",
	}, Options{})
	same(t, "edges", edges(g), []string{
		`module.one.file.all: module.one.module.inner["x"].file.f module.one.module.inner["y"].file.f |`,
		`module.two.file.all: module.two.module.inner["x"].file.f module.two.module.inner["y"].file.f |`,
	})
	for _, name := range []string{"one", "two"} {
		if got, want := spec(t, g, "module."+name+".file.all")["content"], fmt.Sprintf("/%[1]s-x /%[1]s-y", name); got != want {
			t.Errorf("%s: %v, want %s", name, got, want)
		}
	}
}
