package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

const owned = `
variable "name" {}
file "plain" { path = "/${var.name}/plain" }
file "each" {
  for_each = ["x", "y"]
  path     = "/${var.name}/${each.key}"
}
file "off" {
  when = false
  path = "/${var.name}/off"
}
file "data" {
  path = "/${var.name}/data"
  lifecycle { on_remove = "forget" }
}
cron_job "job" {
  name     = var.name
  user     = "root"
  schedule = "@daily"
  command  = "x"
}
`

const ownedCalls = `
module "one" {
  source = "./m"
  name   = "one"
}
module "site" {
  source   = "./m"
  for_each = ["a", "b"]
  name     = each.key
}
module "off" {
  source = "./m"
  when   = false
  name   = "off"
}
module "outer" { source = "./outer" }
`

func ownedFiles(src string) map[string]string {
	return map[string]string{
		"config/main.hcl":       ownedCalls + src,
		"config/m/main.hcl":     owned,
		"config/outer/main.hcl": "module \"in\" {\n source = \"../m\"\n for_each = [\"k\"]\n name = \"in\"\n}",
	}
}

func TestImportIntoModules(t *testing.T) {
	for to, want := range map[string]string{
		"module.one.file.plain":                  `module.one.file.plain`,
		"module.one.file.each":                   `module.one.file.each["x"] module.one.file.each["y"]`,
		`module.one.file.each["y"]`:              `module.one.file.each["y"]`,
		`module.site["b"].file.plain`:            `module.site["b"].file.plain`,
		"module.site.file.plain":                 `module.site["a"].file.plain module.site["b"].file.plain`,
		`module.site.file.each["x"]`:             `module.site["a"].file.each["x"] module.site["b"].file.each["x"]`,
		"module.outer.module.in.file.plain":      `module.outer.module.in["k"].file.plain`,
		`module.outer.module.in["k"].file.plain`: `module.outer.module.in["k"].file.plain`,
		"module.one.file.off":                    "",
		"module.off.file.plain":                  "",
	} {
		g := loaded(t, ownedFiles("import { to = "+to+" }"), Options{})
		var got []string
		for _, i := range g.Imports {
			got = append(got, i.To)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %s", to, got, want)
		}
	}
	g := loaded(t, ownedFiles("import {\n to = module.site[\"a\"].cron_job.job\n id = \"y\"\n}"), Options{})
	if raw, _ := json.Marshal(g.Imports); string(raw) != `[{"to":"module.site[\"a\"].cron_job.job","id":"y"}]` {
		t.Errorf("with an id: %s", raw)
	}

	const line = "config/main.hcl:17,15-" // of the import
	for src, want := range map[string]string{
		"import { to = module.one }":                                                            line + "25: module.one is a module: import its resources one by one, such as module.one.file.plain",
		`import { to = module.site["a"] }`:                                                      `module.site["a"] is a module: import its resources one by one, such as module.site.file.plain`,
		"import { to = module.outer }":                                                          "module.outer is a module: import its resources one by one, such as module.outer.module.in.file.plain",
		"import { to = module.nope.file.x }":                                                    line + "33: import of module.nope.file.x, but the config has no module.nope",
		"import { to = module.outer.module.nope.file.x }":                                       "the config has no module.outer.module.nope",
		"import { to = module.one.file.nope }":                                                  line + "35: import of undeclared resource module.one.file.nope",
		`import { to = module.site["z"].file.plain }`:                                           line + `42: import of module.site["z"].file.plain, which does not exist`,
		`import { to = module.site.file.each["z"] }`:                                            `import of module.site.file.each["z"], which does not exist`,
		`import { to = module.one["z"].file.plain }`:                                            `import of module.one["z"].file.plain, which does not exist`,
		"import { to = module.one.file.plain.path }":                                            "expected the address of a resource",
		"import { to = module.one.service }":                                                    `expected the address of a resource, such as file.caddyfile or module.site["blog"].file.vhost, not that of an output`,
		"import {\n to = module.site.cron_job.job\n id = \"y\"\n}":                              "config/main.hcl:19,7-10: module.site has for_each, and an id names one thing: import each instance by its own address",
		"import {\n to = module.outer.module.in.cron_job.job\n id = \"y\"\n}":                   "module.outer.module.in has for_each, and an id names one thing",
		"import { to = module.site.file.plain }\nimport { to = module.site[\"a\"].file.plain }": `config/main.hcl:18,1-7: module.site["a"].file.plain is imported twice`,
	} {
		if got := failed(t, ownedFiles(src), Options{Facts: testFacts}); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
}

func TestRemovedInModules(t *testing.T) {
	const how = "\n on_remove = \"delete\"\n}"
	for from, want := range map[string]string{
		// Gone: fine.
		"module.legacy_site":                 "",
		`module.legacy_site["x"]`:            "",
		"module.legacy_site.file.x":          "",
		"module.outer.module.gone":           "",
		`module.site["shop"]`:                "",
		`module.site["shop"].file.plain`:     "",
		"module.one.file.old":                "",
		"module.site.file.old":               "",
		`module.site["a"].file.old`:          "",
		`module.one.file.each["z"]`:          "",
		`module.site.file.each["z"]`:         "",
		`module.outer.module.in["z"]`:        "",
		"module.off":                         "",
		"module.off.file.plain":              "",
		"module.off.file.each":               "",
		`module.off.module.x["y"].file.each`: "",
		// Still there.
		"module.one":                   "config/main.hcl:18,9-19: module.one is still in the config, at config/main.hcl:2,1-13: delete it there, or set on_remove in the lifecycle of the module's resources",
		"module.site":                  "module.site is still in the config, at config/main.hcl:6,1-14",
		`module.site["a"]`:             `module.site["a"] is still in the config, at config/main.hcl:6,1-14`,
		"module.outer.module.in":       "module.outer.module.in is still in the config, at config/outer/main.hcl:1,1-12",
		`module.outer.module.in["k"]`:  `module.outer.module.in["k"] is still in the config`,
		"module.one.file.plain":        "module.one.file.plain is still in the config, at config/m/main.hcl:3,1-13: delete it there, or set on_remove in its lifecycle block",
		"module.site.file.plain":       "module.site.file.plain is still in the config",
		`module.site["b"].file.plain`:  `module.site["b"].file.plain is still in the config`,
		"module.one.file.off":          "module.one.file.off is still in the config",
		"module.one.file.each":         "module.one.file.each is still in the config",
		`module.one.file.each["x"]`:    `module.one.file.each["x"] is still in the config`,
		`module.site.file.each["x"]`:   `module.site.file.each["x"] is still in the config`,
		"module.one.nope.x":            `config/main.hcl:18,9-26: unknown resource type "nope"`,
		"module.legacy_site.file.x.id": "expected the address of a resource",
		"module.one.service":           `expected the address of a resource, such as file.caddyfile or module.site["blog"].file.vhost, not that of an output`,
	} {
		src := "removed {\n from = " + from + how
		if want == "" {
			loaded(t, ownedFiles(src), Options{})
		} else if got := failed(t, ownedFiles(src), Options{Facts: testFacts}); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", from, got, want)
		}
	}
	if got := failed(t, ownedFiles("removed {\n from = module.x"+how+"\nremoved {\n from = module.x"+how), Options{Facts: testFacts}); !strings.Contains(got, "module.x has two removed blocks") {
		t.Error(got)
	}

	// When only checking, when can turn out false on the host: only what is
	// there in any case is an error.
	const file = "file \"x\" {\n for_each = [\"a\"]\n when = %s\n path = \"/x\"\n}\n"
	for when, want := range map[string]string{`host.hostname == "web"`: "", `host.hostname != ""`: "", "true": `file.x["a"] is still in the config`} {
		src := fmt.Sprintf(file, when)
		for _, files := range []map[string]string{
			{"config/main.hcl": src + "removed {\n from = file.x[\"a\"]" + how},
			{"config/main.hcl": "module \"m\" { source = \"./m\" }\nremoved {\n from = module.m.file.x[\"a\"]" + how, "config/m/main.hcl": src},
		} {
			if got := failed(t, files, Options{}); !strings.Contains(got, want) || want == "" && got != "" {
				t.Errorf("when = %s: %q, want %q", when, got, want)
			}
		}
	}
}

// What the graph says about records that left the config.
func TestOnRemoveInModules(t *testing.T) {
	const module = `
file "data" {
  path = "/data"
  lifecycle { on_remove = "forget" }
}
file "gone" {
  path = "/gone"
  lifecycle { on_remove = "delete" }
}
file "plain" { path = "/plain" }
file "optional" {
  when = false
  path = "/optional"
  lifecycle { on_remove = "forget" }
}
`
	const calls = `
module "site" {
  source   = "./m"
  for_each = {}
}
module "off" {
  source = "./m"
  when   = false
}
module "on" { source = "./m" }
file "top" {
  when = false
  path = "/top"
  lifecycle { on_remove = "forget" }
}
`
	files := map[string]string{"config/main.hcl": calls, "config/m/main.hcl": module}
	g := loaded(t, files, Options{})
	raw, _ := json.Marshal(g.Removed)
	if want := `[{"from":"file.top","on_remove":"forget"},` +
		`{"from":"module.site.file.data","on_remove":"forget","declared":true},{"from":"module.site.file.gone","on_remove":"delete","declared":true},{"from":"module.site.file.optional","on_remove":"forget","declared":true},` +
		`{"from":"module.off.file.data","on_remove":"forget","declared":true},{"from":"module.off.file.gone","on_remove":"delete","declared":true},{"from":"module.off.file.optional","on_remove":"forget","declared":true},` +
		`{"from":"module.on.file.optional","on_remove":"forget","declared":true}]`; string(raw) != want {
		t.Errorf("removed:\n%s\nwant:\n%s", raw, want)
	}

	files["config/main.hcl"] += `
removed {
  from      = module.off
  on_remove = "delete"
}
removed {
  from      = module.site["shop"]
  on_remove = "delete"
}
removed {
  from      = module.site["blog"]
  on_remove = "forget"
}
removed {
  from      = module.site["shop"].file.data
  on_remove = "delete"
}
removed {
  from      = module.legacy
  on_remove = "delete"
}
removed {
  from      = module.legacy.module.db
  on_remove = "forget"
}
`
	rules := loaded(t, files, Options{}).RemovalRules()
	const forget, del = graph.OnRemoveForget, graph.OnRemoveDelete
	for _, c := range []struct{ addr, last, want string }{
		// The block for the call decides, but for data that the author marked.
		{"module.off.file.plain", "", del},
		{"module.off.file.data", "", forget},
		{"module.off.file.gone", "", del},
		// The config's lifecycle goes before the one of the last apply.
		{"module.off.file.plain", forget, del},
		{"module.off.file.gone", forget, del},
		{"module.off.file.data", del, forget},
		// Not in the module anymore: the recorded one is all there is.
		{"module.off.file.old", forget, forget},
		{"module.off.file.old", "", del},
		// One that names the resource itself goes first.
		{`module.site["shop"].file.data`, "", del},
		{`module.site["shop"].file.plain`, "", del},
		{`module.site["blog"].file.gone`, "", forget},
		{`module.site["else"].file.data`, "", forget},
		{`module.site["else"].file.gone`, "", del},
		{`module.site["else"].file.plain`, "", ""},
		{`module.site["else"].file.plain`, forget, forget},
		// The innermost module goes first.
		{"module.legacy.file.x", "", del},
		{"module.legacy.file.x", forget, forget},
		{"module.legacy.module.db.file.x", "", forget},
		{"module.legacy.module.db.file.x", del, forget},
	} {
		if got := rules.OnRemove(c.addr, c.last); got != c.want {
			t.Errorf("%s, last %q: %q, want %q", c.addr, c.last, got, c.want)
		}
	}
}

// A type of a provider that a module declares can be named in removed.
func TestRemovedTypeOfAModulesProvider(t *testing.T) {
	loaded(t, map[string]string{
		"config/main.hcl":   "provider \"acme\" { source = \"github.com/acme/tend-acme\" }\nmodule \"m\" { source = \"./m\" }\nremoved {\n from = module.m.acme_thing.old\n on_remove = \"forget\"\n}",
		"config/m/main.hcl": "provider \"acme\" { source = \"github.com/acme/tend-acme\" }",
	}, Options{Facts: &facts.Facts{}, Providers: testProviders(t)})
}
