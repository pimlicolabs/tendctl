package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
)

// app has outputs of every kind.
const app = `
variable "on" { default = true }
variable "content" { default = "" }
file "a" {
  path    = "/a"
  content = var.content
}
file "b" { path = "/b" }
file "each" {
  for_each = ["x", "y"]
  path     = "/${each.key}"
}
file "off" {
  when = var.on
  path = "/off"
}
systemd_service "app" {
  name         = "app"
  running      = true
  restarted_by = [file.a]
}
output "path" { value = file.a.path }
output "fixed" { value = "fixed" }
output "ready" {
  value      = "ready"
  depends_on = [file.b, file.each["y"], file.off]
}
output "service" { value = systemd_service.app }
output "a" { value = file.a }
output "every" { value = file.each }
output "x" { value = file.each["x"] }
output "off" { value = file.off }
output "off_path" { value = file.off.path }
output "off_or" { value = var.on ? file.off.path : "none" }
`

func TestOutputs(t *testing.T) {
	const call = "module \"app\" { source = \"./app\" }\n"
	file := func(body string) string { return "file \"t\" {\n path = \"/t\"\n" + body + "\n}\n" }
	for name, c := range map[string]struct {
		src  string
		want string // the content of file.t
		deps string // and its depends_on and triggered_by
	}{
		"value":                    {file("content = module.app.path"), "/a", "module.app.file.a |"},
		"value of no resource":     {file("content = module.app.fixed"), "fixed", ""},
		"depends_on of a value":    {file("content = module.app.ready"), "ready", `module.app.file.b module.app.file.each["y"] module.app.file.off |`},
		"attribute":                {file("content = module.app.service.name"), "app.service", "module.app.systemd_service.app |"},
		"instance":                 {file("content = module.app.x.path"), "/x", "module.app.file.each |"},
		"of every instance":        {file("content = module.app.every[\"y\"].path"), "/y", "module.app.file.each |"},
		"written with an index":    {file("content = module.app[\"path\"]"), "/a", "module.app.file.a |"},
		"in parentheses":           {file("content = (module.app).path"), "/a", "module.app.file.a |"},
		"in a template":            {file("content = \"${module.app.path}!\""), "/a!", "module.app.file.a |"},
		"in a for expression":      {file("content = jsonencode([for p in [\"1\"] : \"${p}${module.app.path}\"])"), `["1/a"]`, "module.app.file.a |"},
		"a variable called module": {file("content = jsonencode([for module in [{ app = { path = 1 } }] : module.app.path])"), `[1]`, ""},
		"in when":                  {file("when = module.app.path == \"/a\""), "-", "module.app.file.a |"},
		"in a list, as a module":   {file("depends_on = [module.app]"), "-", "module.app |"},
		"in a list, a resource":    {file("depends_on = [module.app.a, module.app.service]"), "-", "module.app.file.a module.app.systemd_service.app |"},
		"in a list, instances":     {file("depends_on = [module.app.every]"), "-", "module.app.file.each |"},
		"in a list, an instance":   {file("depends_on = [module.app.x]"), "-", `module.app.file.each["x"] |`},
		"triggered by a module":    {"exec \"t\" {\n command = \"true\"\n creates = \"/x\"\n irreversible = true\n triggered_by = [module.app]\n}\n", "-", "| module.app"},
		"triggered by an output":   {"exec \"t\" {\n command = \"true\"\n creates = \"/x\"\n irreversible = true\n triggered_by = [module.app.a, module.app.x]\n}\n", "-", `| module.app.file.a module.app.file.each["x"]`},
	} {
		g := loaded(t, map[string]string{"config/main.hcl": call + c.src, "config/app/main.hcl": app}, Options{})
		r := g.Resources[len(g.Resources)-1]
		if c.want != "-" && spec(t, g, "file.t")["content"] != c.want {
			t.Errorf("%s: %v, want %s", name, spec(t, g, "file.t")["content"], c.want)
		}
		if got := strings.TrimSpace(strings.Join(r.DependsOn, " ") + " | " + strings.Join(r.TriggeredBy, " ")); got != c.deps && got != "|"+c.deps {
			t.Errorf("%s: %s, want %s", name, got, c.deps)
		}
	}
}

// What a module triggers from outside: a resource behind an output.
func TestTriggerOutputs(t *testing.T) {
	g := loaded(t, map[string]string{
		"config/main.hcl": `
file "one" {
  path     = "/one"
  triggers = [module.app.service.restart]
}
module "outer" { source = "./outer" }
file "two" {
  path     = "/two"
  triggers = [module.outer.inner_service.reload]
}
module "app" {
  source  = "./app"
  content = file.zero.path
}
file "zero" { path = "/zero" }
`,
		"config/app/main.hcl":   app,
		"config/outer/main.hcl": "module \"app\" { source = \"../app\" }\noutput \"inner_service\" { value = module.app.service }",
	}, Options{})
	same(t, "edges", edges(g), []string{
		"module.outer.module.app.systemd_service.app: | file.two module.outer.module.app.file.a",
		"module.app.file.a: file.zero |",
		"module.app.systemd_service.app: | file.one module.app.file.a",
	})
}

func TestOutputErrors(t *testing.T) {
	const at = "config/main.hcl:"
	const outputs = "its outputs are a, every, fixed, off, off_or, off_path, path, ready, service, x"
	for name, c := range map[string]struct{ body, want string }{
		"unknown output":          {"content = module.app.nope", at + `6,12-27: module.app has no output "nope": ` + outputs + "; "},
		"a resource":              {"content = module.app.file.a.path", at + `6,12-34: module.app has no output "file": ` + outputs + ". A caller sees only the outputs of a module, not what is in it"},
		"a variable":              {"content = module.app.var.on", `module.app has no output "var": ` + outputs + ". A caller sees only the outputs"},
		"no outputs":              {"content = module.bare.x", at + `6,12-25: module.bare has no output "x": it has none`},
		"undeclared":              {"content = module.nope.x", at + `6,12-25: reference to undeclared module "nope"`},
		"module by itself":        {"content = jsonencode(module)", at + `6,23-29: module is not a value: name a call and an output of it`},
		"module by a key":         {"content = module[\"app\"].path", "module is not a value"},
		"a copy without a key":    {"content = module.many.path", at + `6,12-28: module.many has for_each: name a copy before the output, as in module.many["key"].path`},
		"unknown copy":            {"content = module.many[\"z\"].path", at + `6,23-28: Invalid index`},
		"copy, unknown output":    {"content = module.many[\"a\"].nope", at + `6,12-33: module.many has no output "nope"`},
		"any copy, no output":     {"content = module.many[host.arch].nope", at + `6,12-39: module.many has no output "nope"`},
		"splat, unknown output":   {"content = jsonencode(module.many[*].nope)", at + `6,23-42: module.many has no output "nope"`},
		"splat, then a number":    {"content = module.many[*][0].path", at + `6,26-29: Invalid index`},
		"a key without for_each":  {"content = module.app[\"k\"].path", at + `6,12-32: module.app has no output "k": ` + outputs + `. It has no for_each, so no key names a copy of it`},
		"list: unknown output":    {"depends_on = [module.app.nope]", at + `6,16-31: module.app has no output "nope"`},
		"list: a resource inside": {"depends_on = [module.app.file.a]", at + `6,16-33: module.app has no output "file": ` + outputs + ". A caller sees only the outputs"},
		"list: a value":           {"depends_on = [module.app.path]", at + `6,16-31: module.app.path is a value, not a resource: name an output that is a resource (a, every, off, service, x). Every list but triggers also takes module.app, for all that is in the module`},
		"list: an attribute":      {"depends_on = [module.app.service.name]", at + `6,16-39: module.app.service is the resource: remove what follows it`},
		"list: undeclared":        {"depends_on = [module.nope]", at + `6,16-27: reference to undeclared module "nope"`},
		"list: unknown copy":      {"depends_on = [module.many[\"z\"]]", at + `4,1-9: file.t refers to module.many["z"], which does not exist`},
		"list: copy of one":       {"depends_on = [module.app[\"z\"]]", at + `4,1-9: file.t refers to module.app["z"], which does not exist`},
		"list: unknown copy's":    {"depends_on = [module.many[\"z\"].a]", at + `4,1-9: file.t refers to module.many["z"], which does not exist`},
		"list: a parenthesis":     {"depends_on = [\"module.app\"]", at + `6,16-28: expected a resource reference`},
		"triggers a module":       {"triggers = [module.app]", at + `6,14-24: a module has no trigger action, so file.t cannot trigger module.app: name an output of it that is a resource (a, every, off, service, x)`},
		"triggers a copy":         {"triggers = [module.many[\"a\"]]", `a module has no trigger action, so file.t cannot trigger module.many["a"]`},
		"triggers a file":         {"triggers = [module.app.a]", at + `6,14-26: file resources have no trigger action, so file.t cannot trigger module.app.a`},
		"triggers a value":        {"triggers = [module.app.path]", `module.app.path is a value, not a resource`},
	} {
		files := map[string]string{
			"config/main.hcl":      "module \"app\" { source = \"./app\" }\nmodule \"bare\" { source = \"./bare\" }\nmodule \"many\" {\n source = \"./app\"\n for_each = [\"a\"]\n}\n",
			"config/app/main.hcl":  app,
			"config/bare/main.hcl": "locals {}",
		}
		// The ranges above count from the file of the resource.
		files["config/main.hcl"] = "file \"t\" {\n path = \"/t\"\n " + c.body + "\n}\n" + files["config/main.hcl"]
		want := c.want
		for _, r := range [][2]string{{"main.hcl:6,", "main.hcl:3,"}, {"main.hcl:4,", "main.hcl:1,"}} {
			want = strings.Replace(want, r[0], r[1], 1)
		}
		if got := failed(t, files, Options{Facts: testFacts}); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// Every output of the config that is run is checked, though nobody reads it.
func TestOutputsOfTheConfig(t *testing.T) {
	loaded(t, map[string]string{"config/main.hcl": "file \"a\" { path = \"/a\" }\noutput \"a\" {\n description = \"x\"\n value = file.a\n depends_on = [file.a]\n}"}, Options{})
	for src, want := range map[string]string{
		"output \"a\" { value = nope.x }":                       "main.hcl:1,22-26: Unknown variable",
		"output \"a\" { value = file.a.path }":                  "main.hcl:1,22-33: reference to undeclared resource file.a",
		"output \"a\" {\n value = 1\n depends_on = [file.a]\n}": "main.hcl:3,16-22: reference to undeclared resource file.a",
		"output \"a\" {\n value = 1\n other = 2\n}":             "main.hcl:3,2-7: Unsupported argument",
		"file \"f\" {\n for_each = [\"a\"]\n path = \"/f\"\n}\noutput \"a\" {\n value = 1\n depends_on = [file.f[\"z\"]]\n}": `main.hcl:5,1-11: output.a refers to file.f["z"], which does not exist`,
	} {
		if got := failed(t, map[string]string{"config/main.hcl": src}, Options{Facts: testFacts}); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
}

// One output of one copy brings only its resources along.
func TestOutputsOfCopies(t *testing.T) {
	const call = `
module "site" {
  source   = "./site"
  for_each = ["b", "a"]
  name     = each.key
}
module "one" {
  source   = "./site"
  name     = "one"
}
`
	const site = `
variable "name" {}
file "x" { path = "/${trimprefix(var.name, "/")}/x" }
file "y" { path = "/${trimprefix(var.name, "/")}/y" }
output "x" { value = file.x.path }
output "y" { value = file.y }
`
	for name, c := range map[string]struct{ body, want, deps string }{
		"a key":           {`content = module.site["a"].x`, "/a/x", `module.site["a"].file.x`},
		"a computed key":  {`content = module.site[lower("A")].x`, "/a/x", `module.site["a"].file.x`},
		"an attribute":    {`content = module.site[lower("A")].y.path`, "/a/y", `module.site["a"].file.y`},
		"parentheses":     {`content = (module.site[lower("A")]).x`, "/a/x", `module.site["a"].file.x`},
		"every copy's":    {`content = join(" ", module.site[*].x)`, "/a/x /b/x", `module.site["a"].file.x module.site["b"].file.x`},
		"every, further":  {`content = join(" ", module.site[*].y.path)`, "/a/y /b/y", `module.site["a"].file.y module.site["b"].file.y`},
		"every, by index": {`content = (module.site[*].x)[0]`, "/a/x", `module.site["a"].file.x module.site["b"].file.x`},
		"old splat":       {`content = join(" ", module.site.*.x)`, "/a/x /b/x", `module.site["a"].file.x module.site["b"].file.x`},
		"by its name":     {`content = (module.site[*]["x"])[0]`, "/a/x", `module.site["a"].file.x module.site["b"].file.x`},
		"the first copy": {`content = (module.site[*])[0].x`, "/a/x",
			`module.site["a"].file.x module.site["a"].file.y module.site["b"].file.x module.site["b"].file.y`}, // read as a whole
		"the last, old splat": {`content = module.site.*[1].y.path`, "/b/y",
			`module.site["a"].file.x module.site["a"].file.y module.site["b"].file.x module.site["b"].file.y`},
		"the only one": {`content = (module.one[*])[0].x`, "/one/x", `module.one.file.x module.one.file.y`},
		"in a loop": {`content = join(" ", [for k in ["a"] : module.site[k].x])`, "/a/x",
			`module.site["a"].file.x module.site["b"].file.x`}, // the key is not known before
		"as a whole": {`content = join(" ", [for k, s in module.site : "${k}=${s.x}"])`, "a=/a/x b=/b/x",
			`module.site["a"].file.x module.site["a"].file.y module.site["b"].file.x module.site["b"].file.y`},
		"a whole copy":       {`content = jsonencode(keys(module.site["a"]))`, `["x","y"]`, `module.site["a"].file.x module.site["a"].file.y`},
		"splat over one":     {`content = (module.one[*].x)[0]`, "/one/x", `module.one.file.x`},
		"list, every copy's": {`depends_on = [module.site.y]`, "", `module.site["a"].file.y module.site["b"].file.y`},
		"list, one copy's":   {`depends_on = [module.site["a"].y]`, "", `module.site["a"].file.y`},
		"list, one copy":     {`depends_on = [module.site["a"]]`, "", `module.site["a"]`},
		"list, every copy":   {`depends_on = [module.site]`, "", `module.site`},
	} {
		g := loaded(t, map[string]string{"config/main.hcl": call + "file \"t\" {\n path = \"/t\"\n " + c.body + "\n}", "config/site/main.hcl": site}, Options{})
		if got := spec(t, g, "file.t")["content"]; got != c.want && c.want != "" {
			t.Errorf("%s: %v, want %s", name, got, c.want)
		}
		if got := strings.Join(g.Resources[len(g.Resources)-1].DependsOn, " "); got != c.deps {
			t.Errorf("%s: %s, want %s", name, got, c.deps)
		}
	}
	// A variable of a for expression in the key hides what has its name outside,
	// which would be another copy.
	for expr, want := range map[string]string{
		`join(" ", [for host in [{ hostname = "a" }] : module.site[host.hostname].x])`:                 "/a/x",
		`join(" ", [for each in [{ key = "a" }] : module.site[each.key].x])`:                           "/a/x",
		`join(" ", [for var in [{ k = "a" }] : module.site[var.k].x], [var.k])`:                        "/a/x b",
		`"%{ for host in [{ hostname = "a" }] }${module.site[host.hostname].x}%{ endfor }"`:            "/a/x",
		`join(" ", [for each in ["a"] : module.site[[for each in [each] : each][0]].x], [each.value])`: "/a/x b",
	} {
		g := loaded(t, map[string]string{"config/main.hcl": call + "variable \"k\" { default = \"b\" }\nfile \"t\" {\n for_each = [\"b\"]\n path = \"/t\"\n content = " + expr + "\n}", "config/site/main.hcl": site}, Options{})
		if got := spec(t, g, `file.t["b"]`)["content"]; got != want {
			t.Errorf("%s: %v, want %s", expr, got, want)
		}
		if got := strings.Join(g.Resources[len(g.Resources)-1].DependsOn, " "); got != `module.site["a"].file.x module.site["b"].file.x` {
			t.Errorf("%s: %s", expr, got)
		}
	}
	// each.key is another copy for each instance, of a resource and of a call.
	g := loaded(t, map[string]string{"config/main.hcl": call + `
file "t" {
  for_each = ["a", "b"]
  path     = "/t/${each.key}"
  content  = module.site[each.key].x
}
module "next" {
  source   = "./site"
  for_each = ["a", "b"]
  name     = module.site[each.key].y.path
}
`, "config/site/main.hcl": site}, Options{})
	same(t, "edges", edges(g), []string{
		`file.t["a"]: module.site["a"].file.x |`,
		`file.t["b"]: module.site["b"].file.x |`,
		`module.next["a"].file.x: module.site["a"].file.y |`,
		`module.next["a"].file.y: module.site["a"].file.y |`,
		`module.next["b"].file.x: module.site["b"].file.y |`,
		`module.next["b"].file.y: module.site["b"].file.y |`,
	})
}

// A value brings what it comes from along, through variables, locals and
// outputs of any depth, and nothing else.
func TestOrderFollowsValues(t *testing.T) {
	g := loaded(t, map[string]string{
		"config/main.hcl": `
file "one" { path = "/one" }
file "two" { path = "/two" }
module "outer" {
  source = "./outer"
  one    = file.one.path
  two    = file.two.path
}
file "last" {
  path    = "/last"
  content = module.outer.out
}
`,
		"config/outer/main.hcl": `
variable "one" {}
variable "two" {}
locals {
  first = "${var.one}!"
  both  = [local.first, var.two]
}
file "uses_one" {
  path    = "/uses-one"
  content = local.first
}
file "uses_none" { path = "/uses-none" }
module "inner" {
  source = "../inner"
  in     = local.both[1]
  other  = file.uses_none.path
}
output "out" { value = module.inner.out }
`,
		"config/inner/main.hcl": `
variable "in" {}
variable "other" {}
locals { in = var.in }
file "inner" {
  path    = "/inner"
  content = var.other
}
file "in" {
  for_each = { a = local.in }
  path     = "/in"
}
output "out" { value = "${local.in} ${file.inner.path}" }
`,
	}, Options{})
	same(t, "edges", edges(g), []string{
		"module.outer.file.uses_one: file.one |",
		"module.outer.module.inner.file.inner: module.outer.file.uses_none |",
		// A list is one value: local.both comes from both.
		`module.outer.module.inner.file.in["a"]: file.one file.two |`,
		"file.last: file.one file.two module.outer.module.inner.file.inner |",
	})
}

// The depends_on of an output goes where its value goes, and where the output is
// listed.
func TestDependsOnOfOutputs(t *testing.T) {
	g := loaded(t, map[string]string{
		"config/main.hcl": `
module "db" { source = "./db" }
module "app" {
  source = "./app"
  url    = module.db.url
}
file "listed" {
  path       = "/listed"
  depends_on = [module.db.conf]
}
file "passed" {
  path    = "/passed"
  content = module.app.url
}
exec "triggered" {
  command      = "true"
  creates      = "/x"
  irreversible = true
  triggered_by = [module.db.conf]
}
exec "triggered_through" {
  command      = "true"
  creates      = "/x"
  irreversible = true
  triggered_by = [module.outer.conf, module.outer.ready]
}
module "outer" { source = "./outer" }
`,
		"config/outer/main.hcl": `
module "db" { source = "../db" }
file "outer" { path = "/outer" }
output "conf" {
  value      = module.db.conf
  depends_on = [file.outer]
}
output "ready" { value = module.db.ready }
`,
		"config/db/main.hcl": `
file "conf" { path = "/conf" }
file "ready" { path = "/ready" }
output "url" {
  value      = "db:5432"
  depends_on = [file.ready]
}
output "conf" {
  value      = file.conf
  depends_on = [file.ready]
}
output "ready" { value = file.ready }
`,
		"config/app/main.hcl": `
variable "url" {}
file "uses" {
  path    = "/uses"
  content = var.url
}
file "other" { path = "/other" }
output "url" { value = "${var.url}/x" }
`,
	}, Options{})
	same(t, "edges", edges(g), []string{
		"module.app.file.uses: module.db.file.ready |",
		"file.listed: module.db.file.conf module.db.file.ready |",
		"file.passed: module.db.file.ready |",
		"exec.triggered: module.db.file.ready | module.db.file.conf",
		"exec.triggered_through: module.outer.file.outer | module.outer.module.db.file.conf module.outer.module.db.file.ready",
	})
}

// An output whose resource is disabled brings nothing along: neither one that is
// listed, nor one that is passed on or in an expression that does not read it.
func TestDependsOnOfDisabledOutputs(t *testing.T) {
	g := loaded(t, map[string]string{
		"config/main.hcl": `
module "m" {
  source   = "./m"
  for_each = { on = true, off = false }
  on       = each.value
}
module "outer" { source = "./outer" }
file "listed" {
  path       = "/listed"
  depends_on = [module.m["off"].opt, module.outer.opt]
}
file "copies" {
  path       = "/copies"
  depends_on = [module.m.opt]
}
file "read" {
  path    = "/read"
  content = join("", [for k in ["on"] : module.m[k].opt.path])
}
`,
		"config/outer/main.hcl": `
module "m" {
  source = "../m"
  on     = false
}
file "conf" { path = "/outer" }
output "opt" {
  value      = module.m.opt
  depends_on = [file.conf]
}
`,
		"config/m/main.hcl": `
variable "on" {}
file "conf" { path = "/conf/${var.on}" }
file "opt" {
  when = var.on
  path = "/opt/${var.on}"
}
output "opt" {
  value      = file.opt
  depends_on = [file.conf]
}
`,
	}, Options{})
	same(t, "edges", edges(g), []string{
		`file.copies: module.m["on"].file.conf module.m["on"].file.opt |`,
		`file.read: module.m["on"].file.conf module.m["on"].file.opt |`,
	})
}

// each comes from what for_each does, also where only an output passes it on.
func TestOrderFollowsEach(t *testing.T) {
	g := loaded(t, map[string]string{
		"config/main.hcl": `
file "one" { path = "/one" }
module "m" {
  source   = "./m"
  for_each = { a = file.one.path }
  in       = each.value
  fixed    = "x"
}
file "in" {
  path    = "/in"
  content = module.m["a"].in
}
file "fixed" {
  path    = "/fixed"
  content = module.m["a"].fixed
}
`,
		"config/m/main.hcl": "variable \"in\" {}\nvariable \"fixed\" {}\noutput \"in\" { value = var.in }\noutput \"fixed\" { value = var.fixed }",
	}, Options{})
	same(t, "edges", edges(g), []string{"file.in: file.one |"})

	// Which copies there are comes from for_each and when, though no output does.
	const call = `
directory "one" { path = "/one" }
file "two" { path = "/two" }
module "m" {
  source   = "./m"
  for_each = toset([directory.one.path])
  when     = file.two.path != each.key
  in       = "x"
  fixed    = "x"
}
module "single" {
  source = "./m"
  when   = file.two.path != ""
  in     = "x"
  fixed  = "x"
}
`
	for user, want := range map[string]string{
		`path = "${keys(module.m)[0]}/r"`:                             "directory.one file.two",
		`path = "/${length(module.m[*].in)}"`:                         "directory.one file.two",
		`path = join("", [for k, m in module.m : k])`:                 "directory.one file.two",
		"for_each = module.m\n path = \"${each.key}/r\"":              "directory.one file.two",
		`path = "/${module.m["/one"].in}"`:                            "",
		`path = "/${module.single.in}"`:                               "",
		`path = "/${join("", [for k in ["/one"] : module.m[k].in])}"`: "",
	} {
		g := loaded(t, map[string]string{
			"config/main.hcl":   call + "file \"user\" {\n " + user + "\n}",
			"config/m/main.hcl": "variable \"in\" {}\nvariable \"fixed\" {}\noutput \"in\" { value = var.in }\noutput \"fixed\" { value = var.fixed }",
		}, Options{})
		if got := strings.Join(g.Resources[len(g.Resources)-1].DependsOn, " "); got != want {
			t.Errorf("%s: %s, want %s", user, got, want)
		}
	}
}

func TestCallMetaArguments(t *testing.T) {
	const module = `
variable "n" { default = "" }
file "x" { path = "/x${var.n}" }
module "deep" { source = "../deep" }
output "x" { value = file.x.path }
`
	files := map[string]string{
		"config/main.hcl": `
file "when" { path = "/when" }
file "each" { path = "/each" }
file "dep" { path = "/dep" }
file "input" { path = "/input" }
exec "after" {
  command = "true"
  creates = "/x"
  irreversible = true
}
module "m" {
  source     = "./m"
  when       = file.when.path != "${each.key}"
  for_each   = { a = file.each.path }
  depends_on = [file.dep, module.first]
  triggers   = [exec.after, module.first.run]
  n          = file.input.path
}
module "first" { source = "./first" }
`,
		"config/m/main.hcl":     module,
		"config/deep/main.hcl":  `file "deep" { path = "/deep" }`,
		"config/first/main.hcl": "exec \"run\" {\n command = \"true\"\n creates = \"/x\"\n irreversible = true\n}\noutput \"run\" { value = exec.run }",
	}
	// The module comes after its own trigger's target here: that is a cycle,
	// and the error shows it.
	dir := write(t, files)
	g, errs := load(t, Options{Dirs: []string{dir + "/config"}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if err := g.Validate(); err == nil || !strings.Contains(err.Error(), `dependency cycle: [module.m module.m["a"].file.x module.first module.first.exec.run module.m]`) {
		t.Errorf("cycle: %v", err)
	}

	files["config/main.hcl"] = strings.Replace(files["config/main.hcl"], ", module.first.run", "", 1)
	g = loaded(t, files, Options{})
	same(t, "edges", edges(g), []string{
		"exec.after: | module.m",
		`module.m["a"].file.x: file.dep file.each file.input file.when module.first |`,
		`module.m["a"].module.deep.file.deep: file.dep file.each file.when module.first |`,
	})

	// for_each and when as on a resource, with their errors.
	for name, c := range map[string]struct{ args, want string }{
		"for_each of numbers": {"for_each = [[1]]", `main.hcl:3,13-18: for_each: a list or set must hold strings`},
		"for_each of null":    {"for_each = null", `main.hcl:3,13-17: for_each: must not be null`},
		"when":                {"when = \"maybe\"", `main.hcl:3,9-16: when must be true or false`},
		"when of a host":      {"when = host.nope", `main.hcl:3,13-18: Unsupported attribute`},
		"depends_on":          {"depends_on = [file.nope]", `main.hcl:3,16-25: reference to undeclared resource file.nope`},
		"no list":             {"depends_on = \"file.f\"", `main.hcl:3,15-23: expected a resource reference, such as file.caddyfile or file.site["code"], or a list of them, such as [`},
		"triggers":            {"triggers = [module.m]", `main.hcl:3,14-22: a module has no trigger action, so module.m cannot trigger module.m`},
		"triggers a file":     {"triggers = [file.f]", `main.hcl:3,14-20: file resources have no trigger action, so module.m cannot trigger file.f`},
	} {
		got := failed(t, map[string]string{"config/main.hcl": "module \"m\" {\n source = \"./m\"\n " + c.args + "\n}\nfile \"f\" { path = \"/f\" }", "config/m/main.hcl": `file "x" { path = "/x" }`}, Options{Facts: testFacts})
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// What is disabled adds nothing to a list.
func TestDisabledInLists(t *testing.T) {
	const calls = `
module "app" {
  source = "./app"
  on     = false
}
module "off" {
  source = "./app"
  when   = false
}
module "some" {
  source   = "./app"
  for_each = { a = true, b = false }
  when     = each.value
}
module "none" {
  source   = "./app"
  for_each = []
}
module "bare" { source = "./bare" }
`
	files := map[string]string{"config/app/main.hcl": app, "config/bare/main.hcl": "module \"n\" {\n source = \"../app\"\n when = false\n}\nfile \"f\" {\n when = false\n path = \"/f\"\n}\noutput \"f\" { value = file.f }"}
	for list, want := range map[string]string{
		"module.app.off":        "",
		"module.app":            "module.app",
		"module.off":            "",
		"module.off.service":    "",
		"module.some":           "module.some",
		`module.some["a"]`:      `module.some["a"]`,
		`module.some["b"]`:      "",
		`module.some["b"].a`:    "",
		"module.some.a":         `module.some["a"].file.a`,
		"module.none":           "",
		"module.none.a":         "",
		"module.bare":           "",
		"module.bare.f":         "",
		"module.bare, file.one": "file.one",
	} {
		files["config/main.hcl"] = calls + fmt.Sprintf("file \"one\" { path = \"/one\" }\nexec \"t\" {\n command = \"true\"\n creates = \"/x\"\n irreversible = true\n depends_on = [%s]\n triggered_by = [%s]\n}", list, list)
		g := loaded(t, files, Options{})
		r := g.Resources[len(g.Resources)-1]
		if got := strings.Join(r.DependsOn, " "); got != want {
			t.Errorf("depends_on %s: %s, want %s", list, got, want)
		}
		if got := strings.Join(r.TriggeredBy, " "); got != want {
			t.Errorf("triggered_by %s: %s, want %s", list, got, want)
		}
	}
	// And triggers nothing.
	files["config/main.hcl"] = calls + "file \"one\" {\n path = \"/one\"\n triggers = [module.off.service.reload, module.some.service.reload, module.none.service.reload]\n}\nexec \"x\" {\n command = \"true\"\n creates = \"/x\"\n irreversible = true\n}\nmodule \"last\" {\n source = \"./bare\"\n triggers = [exec.x]\n}"
	g := loaded(t, files, Options{})
	same(t, "edges", edges(g), []string{
		"module.app.systemd_service.app: | module.app.file.a",
		`module.some["a"].systemd_service.app: | file.one module.some["a"].file.a`,
	})
}

// Using what is disabled is an error, unless the user is disabled too, however
// far the value went.
func TestDisabledInExpressions(t *testing.T) {
	const calls = `
variable "on" { default = false }
module "app" {
  source = "./app"
  on     = var.on
}
module "off" {
  source = "./app"
  when   = var.on
}
module "some" {
  source   = "./app"
  for_each = { a = true, b = var.on }
  when     = each.value
}
file "off" {
  when = var.on
  path = "/file-off"
}
file "many" {
  for_each = ["a", "b"]
  when     = var.on || each.key == "a"
  path     = "/${each.key}"
}
module "takes" {
  source = "./takes"
  in     = %s
}
file "t" {
  when    = %s
  path    = "/t"
  content = %s
}
`
	const takes = `
variable "in" {}
variable "use" { default = false }
locals { in = var.in }
file "in" {
  when    = var.use
  path    = "/in"
  content = local.in
}
output "in" { value = local.in }
`
	const at = "config/main.hcl:29,1-9: file.t refers to "
	for name, c := range map[string]struct{ in, when, content, want string }{
		"nothing uses it":        {"module.app.off_path", "true", `""`, ""},
		"the user is off":        {`""`, "var.on", "module.app.off_path", ""},
		"the user is off, call":  {`""`, "var.on", "module.off.path", ""},
		"an output":              {`""`, "true", "module.app.off_path", at + "module.app.file.off, which is disabled"},
		"a resource output":      {`""`, "true", "module.app.off.path", at + "module.app.file.off, which is disabled"},
		"through an input":       {"module.app.off_path", "true", "module.takes.in", at + "module.app.file.off, which is disabled"},
		"a resource, passed on":  {"file.off.path", "true", "module.takes.in", at + "file.off, which is disabled"},
		"a call":                 {`""`, "true", "module.off.path", at + "module.off, which is disabled"},
		"a call, passed on":      {"module.off.path", "true", "module.takes.in", at + "module.off, which is disabled"},
		"a copy":                 {`""`, "true", `module.some["b"].path`, `file.t refers to module.some["b"], which is disabled`},
		"a copy that is on":      {`""`, "true", `module.some["a"].path`, ""},
		"every copy that is on":  {`""`, "true", `jsonencode(module.some[*].path)`, ""},
		"an instance":            {`""`, "true", `file.many["b"].path`, `file.t refers to file.many["b"], which is disabled`},
		"an instance, passed on": {`file.many["b"].path`, "true", `module.takes.in`, at + `file.many["b"], which is disabled`},
		"not what is chosen":     {`""`, "true", `var.on ? module.some["b"].path : "x"`, ""},
		"in when":                {`""`, `file.off.path == "/x"`, `""`, "config/main.hcl:30,13-34: file.t refers to file.off, which is disabled"},
		"in when, not chosen":    {`""`, `var.on ? file.off.path == "/x" : false`, `""`, ""},
	} {
		files := map[string]string{"config/main.hcl": fmt.Sprintf(calls, c.in, c.when, c.content), "config/app/main.hcl": app, "config/takes/main.hcl": takes}
		if c.want == "" {
			loaded(t, files, Options{})
		} else if got := failed(t, files, Options{Facts: testFacts}); !strings.Contains(got, c.want) || strings.Contains(got, "\n") {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		// With everything on, there is no error.
		if got := failed(t, files, Options{Facts: testFacts, Vars: map[string]string{"on": "true"}}); got != "" {
			t.Errorf("%s, with everything on: %s", name, got)
		}
	}
}

// Which copy is read, evaluation finds: that another one has the output
// disabled is no error, also where the key is not known before.
func TestDisabledOutputOfACopy(t *testing.T) {
	const main = `
locals { sites = { a = true, b = false, c = false, h = true } }
module "site" {
  source   = "./site"
  for_each = local.sites
  name     = each.key
  tls      = each.value
}
file "t" {
  path    = module.site["b"].page
  content = %s
}
`
	const site = `
variable "name" {}
variable "tls" {}
file "page" { path = "/page/${var.name}" }
file "cert" {
  when = var.tls
  path = "/cert/${var.name}"
}
output "page" { value = file.page.path }
output "cert" { value = file.cert.path }
`
	const cert = `module.site["b"].file.cert`
	h := *testFacts
	h.Hostname = "h"
	const both = cert + `, module.site["c"].file.cert`
	for content, want := range map[string]struct{ content, disabled, other string }{
		`join(" ", [for k, tls in local.sites : module.site[k].cert if tls])`:         {content: "/cert/a /cert/h"},
		`module.site[host.hostname].cert`:                                             {content: "/cert/h"},
		`local.sites["b"] ? module.site["b"].cert : "none"`:                           {content: "none"},
		`join(" ", [for k in ["b", "a"] : local.sites[k] ? module.site[k].cert : k])`: {content: "b /cert/a"},
		`join(" ", [for k, tls in local.sites : module.site[k]["cert"] if tls])`:      {content: "/cert/a /cert/h"},
		`jsonencode([for k, tls in local.sites : module.site[k] if tls && k != "h"])`: {content: `[{"cert":"/cert/a","page":"/page/a"}]`},
		`join(" ", [for o in ["cert", "page"] : module.site[host.hostname][o]])`:      {content: "/cert/h /page/h"},
		// One read of a whole copy decides nothing about the others.
		`jsonencode([module.site["a"], module.site[*].page])`:                            {content: `[{"cert":"/cert/a","page":"/page/a"},["/page/a","/page/b","/page/c","/page/h"]]`},
		`jsonencode([module.site["a"].cert, module.site["b"].page, module.site["h"]])`:   {content: `["/cert/a","/page/b",{"cert":"/cert/h","page":"/page/h"}]`},
		`jsonencode([[for k in ["a"] : module.site[k]], length(module.site[*].page)])`:   {content: `[[{"cert":"/cert/a","page":"/page/a"}],4]`},
		`jsonencode([module.site["a"], local.sites["b"] ? module.site["b"].cert : "-"])`: {content: `[{"cert":"/cert/a","page":"/page/a"},"-"]`},
		`jsonencode([module.site["a"], local.sites["b"] ? module.site["b"] : null])`:     {content: `[{"cert":"/cert/a","page":"/page/a"},null]`},
		// What is read of a copy as a whole is not always all of it.
		`jsonencode(keys(module.site["b"]))`:                            {content: `["cert","page"]`},
		`module.site["b"].cert`:                                         {disabled: cert},
		`join(" ", [for k in ["a", "b"] : module.site[k].cert])`:        {disabled: cert},
		`join(" ", [for k in keys(local.sites) : module.site[k].cert])`: {disabled: both},
		`jsonencode([for k in ["a", "b"] : module.site[k]])`:            {disabled: cert},
		`jsonencode([module.site["b"], module.site[*].page])`:           {disabled: cert},
		`jsonencode([module.site["a"], module.site["b"].cert])`:         {disabled: cert},
		`jsonencode([module.site["b"]])`:                                {disabled: cert},
		// A function can return something unknown without the mark of what is.
		`lookup(module.site["b"], "cert", "none")`:                         {disabled: cert},
		`lookup(module.site["a"], "cert", "none")`:                         {content: "/cert/a"},
		`join(" ", [for k in ["b"] : lookup(module.site[k], "cert", "")])`: {disabled: both},
		`join(" ", module.site[*].cert)`:                                   {disabled: both},
		`join(" ", [for k in ["b", "z"] : module.site[k].cert])`:           {other: "Invalid index; The given key does not identify an element in this collection value."},
		`jsonencode(module.site)`:                                          {disabled: both},
	} {
		files := map[string]string{"config/main.hcl": fmt.Sprintf(main, content), "config/site/main.hcl": site}
		if want.disabled != "" {
			if got := failed(t, files, Options{Facts: &h}); !strings.HasSuffix(got, ": file.t refers to "+want.disabled+", which is disabled; ") {
				t.Errorf("%s: %q, want %s", content, got, want.disabled)
			}
			continue
		}
		if want.other != "" {
			if got := failed(t, files, Options{Facts: &h}); !strings.HasSuffix(got, want.other) || strings.Contains(got, "\n") {
				t.Errorf("%s: %q, want only %q", content, got, want.other)
			}
			continue
		}
		if got := spec(t, loaded(t, files, Options{Facts: &h}), "file.t")["content"]; got != want.content {
			t.Errorf("%s: %q, want %q", content, got, want.content)
		}
	}
}

// The for_each of a resource and that of a call say alike what the copies lack.
func TestForEachOfCopies(t *testing.T) {
	files := map[string]string{
		"config/site/main.hcl": "variable \"tls\" {}\nfile \"cert\" {\n when = var.tls\n path = \"/cert\"\n}\noutput \"page\" { value = \"p\" }\noutput \"cert\" { value = file.cert.path }",
		"config/m/main.hcl":    "variable \"in\" {}\nfile \"x\" {\n path = \"/x\"\n content = jsonencode(var.in)\n}",
	}
	const calls = "module \"site\" {\n source = \"./site\"\n for_each = { a = true, b = %s }\n tls = each.value\n}\n"
	for user, name := range map[string]string{
		"file \"x\" {\n for_each = module.site\n path = \"/x\"\n content = jsonencode(each.value)\n}": "file.x",
		"module \"m\" {\n source = \"./m\"\n for_each = module.site\n in = each.value\n}":             "module.m",
	} {
		files["config/main.hcl"] = fmt.Sprintf(calls, "false") + user
		if got := failed(t, files, Options{Facts: testFacts}); !strings.HasSuffix(got, ": "+name+` refers to module.site["b"].file.cert, which is disabled; `) {
			t.Errorf("%s: %q", name, got)
		}
		files["config/main.hcl"] = fmt.Sprintf(calls, "true") + user
		for _, r := range loaded(t, files, Options{}).Resources {
			if strings.Contains(r.Address(), name) && !strings.Contains(string(r.Spec), `{\"cert\":\"/cert\",\"page\":\"p\"}`) {
				t.Errorf("%s: %s", r.Address(), r.Spec)
			}
		}
	}
}

// What depends on a disabled output is not decided, whatever a function makes of
// it: nothing is enabled, or made for a key, because of that.
func TestDisabledInConditions(t *testing.T) {
	const when, forEach = `when = lookup(module.site["b"], "cert", "") != ""`, `for_each = toset([for s in module.site : s.cert])`
	for _, attr := range []string{when, forEach} {
		for user, name := range map[string]string{
			"file \"x\" {\n path = \"/x\"\n %s\n}":      "file.x",
			"module \"m\" {\n source = \"./m\"\n %s\n}": "module.m",
		} {
			files := map[string]string{
				"config/site/main.hcl": "variable \"tls\" {}\nfile \"cert\" {\n when = var.tls\n path = \"/cert\"\n}\noutput \"cert\" { value = file.cert.path }",
				"config/m/main.hcl":    "file \"y\" { path = \"/y\" }",
				"config/main.hcl":      "module \"site\" {\n source = \"./site\"\n for_each = { a = true, b = false }\n tls = each.value\n}\n" + fmt.Sprintf(user, attr),
			}
			if got := failed(t, files, Options{Facts: testFacts}); !strings.HasSuffix(got, ": "+name+` refers to module.site["b"].file.cert, which is disabled; `) {
				t.Errorf("%s, %s: %q", name, attr, got)
			}
		}
	}
}

// What is disabled in a value that is passed on has its name where it is used.
func TestDisabledInsidePassedValues(t *testing.T) {
	files := map[string]string{
		"config/main.hcl": `
module "m" { source = "./m" }
module "user" {
  source = "./user"
  each   = module.m.each
}
`,
		"config/m/main.hcl": `
file "each" {
  for_each = { on = true, off = false }
  when     = each.value
  path     = "/${each.key}"
}
output "each" { value = file.each }
`,
		"config/user/main.hcl": `
variable "each" { type = any }
locals { list = { it = var.each } }
file "x" { path = "${local.list.it["on"].path}/x" }
`,
	}
	if got := spec(t, loaded(t, files, Options{}), "module.user.file.x")["path"]; got != "/on/x" {
		t.Error(got)
	}
	files["config/user/main.hcl"] = strings.ReplaceAll(files["config/user/main.hcl"], `"on"`, `"off"`)
	want := `config/user/main.hcl:4,19-51: module.user.file.x refers to module.m.file.each["off"], which is disabled; `
	for _, facts := range []*facts.Facts{testFacts, nil} {
		if got := failed(t, files, Options{Facts: facts}); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// What uses a disabled value inside a module says where.
func TestDisabledInputs(t *testing.T) {
	got := failed(t, map[string]string{
		"config/main.hcl":   "file \"off\" {\n when = false\n path = \"/off\"\n}\nmodule \"m\" {\n source = \"./m\"\n for_each = [\"k\"]\n in = file.off.path\n}",
		"config/m/main.hcl": "variable \"in\" { type = string }\nfile \"in\" { path = var.in }",
	}, Options{Facts: testFacts})
	if want := `config/m/main.hcl:2,1-10: module.m["k"].file.in refers to file.off, which is disabled; `; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// What uses something with an error is not said to use something disabled, and
// what does not is checked all the same.
func TestUsersOfAnError(t *testing.T) {
	const mode = `: mode "9" must be four octal digits, such as "0644"`
	const module = `
variable "in" { default = "" }
file "x" {
  path    = "/x"
  mode    = "9"
  content = var.in
}
file "each" {
  for_each = { good = "0644", bad = "9" }
  path     = "/${each.key}"
  mode     = each.value
}
output "x" { value = file.x.path }
output "each" { value = file.each }
output "bad" { value = file.each["bad"].path }
output "good" { value = file.each["good"].path }
`
	const inModule = "config/m/main.hcl:3,1-9: module.m.file.x" + mode + "\nconfig/m/main.hcl:8,1-12: module.m.file.each" + mode
	for name, c := range map[string]struct{ src, want string }{
		"an attribute": {"file \"x\" {\n path = \"/x\"\n mode = \"9\"\n}\nfile \"t\" { path = \"${file.x.path}/t\" }\nfile \"u\" { path = file.t.path }",
			"config/main.hcl:1,1-9: file.x" + mode},
		"an instance": {"file \"x\" {\n for_each = [\"0644\", \"9\"]\n path = \"/x${each.key}\"\n mode = each.key\n}\nfile \"t\" { path = file.x[\"9\"].path }",
			"config/main.hcl:1,1-9: file.x" + mode},
		"for_each": {"file \"x\" {\n for_each = 1\n path = \"/x\"\n}\nfile \"t\" { path = file.x[\"9\"].path }\nfile \"u\" {\n for_each = file.x\n path = \"/u\"\n}",
			"config/main.hcl:2,13-14: for_each: must be a map, or a set or list of strings, not number"},
		"when": {"file \"x\" {\n path = \"/x\"\n mode = \"9\"\n}\nfile \"t\" {\n when = file.x.path == \"/x\"\n path = \"/t\"\n}",
			"config/main.hcl:1,1-9: file.x" + mode},
		"the for_each of a call": {"file \"x\" {\n path = \"/x\"\n mode = \"9\"\n}\nmodule \"n\" {\n source = \"./n\"\n for_each = [file.x.path]\n}",
			"config/main.hcl:1,1-9: file.x" + mode},
		"an output":             {"module \"m\" { source = \"./m\" }\nfile \"t\" { path = module.m.x }", inModule},
		"an output's attribute": {"module \"m\" { source = \"./m\" }\nfile \"t\" { path = module.m.each[\"bad\"].path }", inModule},
		"an output's instance":  {"module \"m\" { source = \"./m\" }\nfile \"t\" { path = module.m.bad }", inModule},
		"through an input": {"file \"x\" {\n path = \"/x\"\n mode = \"9\"\n}\nmodule \"n\" {\n source = \"./n\"\n in = file.x.path\n}\nfile \"t\" { path = module.n.in }",
			"config/main.hcl:1,1-9: file.x" + mode},
		"another error": {"module \"m\" { source = \"./m\" }\nfile \"t\" {\n path = module.m.good\n mode = \"8\"\n}",
			inModule + "\n" + strings.Replace("config/main.hcl:2,1-9: file.t"+mode, "9\"", "8\"", 1)},
		"and something disabled": {"file \"x\" {\n path = \"/x\"\n mode = \"9\"\n}\nfile \"off\" {\n when = false\n path = \"/off\"\n}\nfile \"t\" { path = \"${file.x.path}${file.off.path}\" }",
			"config/main.hcl:1,1-9: file.x" + mode + "\nconfig/main.hcl:9,1-9: file.t refers to file.off, which is disabled"},
	} {
		files := map[string]string{"config/main.hcl": c.src, "config/m/main.hcl": module,
			"config/n/main.hcl": "variable \"in\" { default = \"/in\" }\nfile \"in\" { path = var.in }\noutput \"in\" { value = var.in }"}
		for _, facts := range []*facts.Facts{testFacts, nil} {
			got := strings.Split(strings.ReplaceAll(failed(t, files, Options{Facts: facts})+"\n", "; \n", "\n"), "\n")
			slices.Sort(got)
			same(t, name, got[1:], strings.Split(c.want, "\n"))
		}
	}
}

func TestCycles(t *testing.T) {
	const module = `
variable "in" { default = "" }
file "a" {
  path    = "/a"
  content = var.in
}
file "b" { path = "/b" }
output "a" { value = file.a.path }
output "b" { value = file.b.path }
`
	for name, c := range map[string]struct{ src, want string }{
		"through a module": {"file \"x\" {\n path = module.m.a\n}\nmodule \"m\" {\n source = \"./m\"\n in = file.x.path\n}",
			"config/main.hcl:1,1-9: reference cycle: [file.x module.m.a module.m.file.a module.m.var.in file.x]"},
		"not through it": {"file \"x\" {\n path = module.m.b\n}\nmodule \"m\" {\n source = \"./m\"\n in = file.x.path\n}", ""},
		"its own output": {"module \"m\" {\n source = \"./m\"\n in = module.m.b\n}", ""},
		"when": {"file \"x\" {\n path = module.m.b\n}\nmodule \"m\" {\n source = \"./m\"\n when = file.x.path != \"\"\n}",
			"config/main.hcl:1,1-9: reference cycle: [file.x module.m file.x]"},
	} {
		got := failed(t, map[string]string{"config/main.hcl": c.src, "config/m/main.hcl": module}, Options{Facts: testFacts})
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// Only checking, the copies of a call can be unknown: what is in one is checked
// even so, and what names one is no error.
func TestUnknownCopies(t *testing.T) {
	const main = `
variable "sites" { type = map(string) }
module "site" {
  source   = "./site"
  for_each = var.sites
  name     = each.key
  port     = each.value
}
file "t" {
  path       = "/t"
  content    = "${module.site["blog"].path} ${join(" ", module.site[*].path)} ${jsonencode([for s in module.site : s.path])}"
  depends_on = [module.site["blog"], module.site.x, module.site]
}
import { to = module.site["blog"].file.x }
import { to = module.site.file.each["k"] }
removed {
  from      = module.site["gone"]
  on_remove = "delete"
}
module "maybe" {
  source = "./site"
  when   = host.arch == "arm64"
  name   = "x"
}
removed {
  from      = module.maybe
  on_remove = "delete"
}
`
	const site = `
variable "name" { type = string }
variable "port" { default = 1 }
file "x" { path = "/x/${var.name}" }
file "each" {
  for_each = ["k"]
  path     = "/each/${var.name}"
}
output "x" { value = file.x }
output "path" { value = file.x.path }
`
	if got := failed(t, map[string]string{"config/main.hcl": main, "config/site/main.hcl": site}, Options{}); got != "" {
		t.Error(got)
	}
	got := failed(t, map[string]string{"config/main.hcl": main, "config/site/main.hcl": site + "file \"y\" {\n path = \"/y\"\n mode = [var.port]\n}"}, Options{})
	if want := "config/site/main.hcl:13,9-19: mode: string required"; !strings.Contains(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
