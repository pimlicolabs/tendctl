package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/secret"
)

// hunter is the secret of these tests: no output may have it.
const hunter = "hunter2-Secret"

func resourceOf(t *testing.T, g *graph.Graph, addr string) graph.Resource {
	t.Helper()
	for _, r := range g.Resources {
		if r.Address() == addr {
			return r
		}
	}
	t.Fatalf("%s not in graph", addr)
	return graph.Resource{}
}

// printed loads a config and returns everything that a person sees of its
// errors, with the source lines.
func printed(t *testing.T, opts Options) string {
	t.Helper()
	opts.Registry = resources.Registry()
	res, diags := Load(opts)
	var out bytes.Buffer
	if err := hcl.NewDiagnosticTextWriter(&out, res.Files, 0, false).WriteDiagnostics(diags); err != nil {
		t.Fatal(err)
	}
	for _, d := range diags {
		out.WriteString(d.Error() + "\n")
	}
	return out.String()
}

// The mark follows the value through whatever an expression can do with it.
func TestSensitiveFollows(t *testing.T) {
	for name, expr := range map[string]string{
		"itself":              `var.s`,
		"template":            `"a ${var.s} b"`,
		"template with if":    `"%{ if true }${var.s}%{ endif }"`,
		"template with for":   `"%{ for x in [var.s] }${x}%{ endfor }"`,
		"heredoc":             "<<-EOT\n  a ${var.s}\n  EOT\n",
		"conditional":         `true ? var.s : "x"`,
		"conditional on it":   `var.s == "x" ? "yes" : "no"`,
		"for list":            `join(",", [for x in [var.s] : "${x}!"])`,
		"for object":          `jsonencode({ for k, v in { a = var.s } : k => v })`,
		"for with if":         `join(",", [for x in ["a"] : x if var.s != ""])`,
		"splat":               `join(",", [{ a = var.s }][*].a)`,
		"index":               `[var.s][0]`,
		"attribute":           `{ a = var.s }.a`,
		"by a sensitive key":  `{ "` + hunter + `" = "x" }[var.s]`,
		"local":               `local.s`,
		"local in an object":  `local.o.deep[0].s`,
		"list variable":       `var.list[0]`,
		"list, joined":        `join(",", var.list)`,
		"object variable":     `var.obj.password`,
		"set variable":        `join(",", var.set)`,
		"map variable":        `var.map["a"]`,
		"coalesce":            `coalesce(null, var.s)`,
		"base64decode":        `base64decode(base64encode(var.s))`,
		"base64encode":        `base64encode(var.s)`,
		"can":                 `can(regex("^x", var.s)) ? "yes" : "no"`,
		"can, of an index":    `can({ a = "x" }[var.s]) ? "yes" : "no"`,
		"concat":              `concat(["a"], [var.s])[1]`,
		"contains":            `contains(["a"], var.s) ? "yes" : "no"`,
		"distinct":            `distinct([var.s, var.s])[0]`,
		"flatten":             `flatten([["a"], [var.s]])[1]`,
		"format":              `format("%s!", var.s)`,
		"formatted with it":   `format(var.s)`,
		"indent":              `indent(2, var.s)`,
		"join":                `join(",", ["a", var.s])`,
		"jsondecode":          `jsondecode(var.json).password`,
		"jsonencode":          `jsonencode({ a = { b = [var.s] } })`,
		"one":                 `one([var.s])`,
		"one, of a list":      `one(var.list)`,
		"plistencode":         `plistencode({ a = { b = [var.s] } })`,
		"keys":                `keys({ (var.s) = 1 })[0]`,
		"length":              `"${length(split("-", var.s))}"`,
		"lookup":              `lookup({ a = var.s }, "a", "x")`,
		"lookup, default":     `lookup({ a = "x" }, "b", var.s)`,
		"lookup in sensitive": `lookup(var.map, "a", "x")`,
		"lower":               `lower(var.s)`,
		"merge":               `merge({ a = "x" }, { b = var.s }).b`,
		"merge sensitive":     `merge(var.map, { b = "x" }).a`,
		"range":               `"${range(length(split("-", var.s)))[1]}"`,
		"regex":               `regex("[a-z]+", var.s)`,
		"regex, group":        `regex("([a-z]+)", var.s)[0]`,
		"replace":             `replace(var.s, "2", "3")`,
		"replace a pattern":   `replace(var.s, "/[0-9]/", "3")`,
		"setsubtract":         `tolist(setsubtract([var.s], ["x"]))[0]`,
		"sort":                `sort(["a", var.s])[1]`,
		"split":               `split("-", var.s)[0]`,
		"templatefile":        `templatefile("x.tmpl", { s = var.s })`,
		"tolist":              `tolist([var.s])[0]`,
		"tomap":               `tomap({ a = var.s }).a`,
		"toset":               `tolist(toset([var.s]))[0]`,
		"trimprefix":          `trimprefix(var.s, "h")`,
		"trimspace":           `trimspace(" ${var.s} ")`,
		"trimsuffix":          `trimsuffix(var.s, "t")`,
		"try":                 `try(var.s, "x")`,
		"try, not the first":  `try({}.a, var.s)`,
		"try, a regex":        `try(regex("^x", var.s), "no")`,
		"try, an index":       `try({ a = "x" }[var.s], "no")`,
		"try, an attribute":   `try(var.obj.nope, "no")`,
		"try, a conversion":   `try(var.obj + 1, "no")`,
		"try, a function":     `try(jsondecode(sensitive("x")), "no")`,
		"try, a for":          `try([for x in var.set : x.a][0], "no")`,
		"try in try":          `try(try(regex("^x", var.s)), "no")`,
		"upper":               `upper(var.s)`,
		"urlencode":           `urlencode(var.s)`,
		"values":              `values({ a = var.s })[0]`,
		"yamldecode":          `yamldecode(var.json).password`,
		"yamlencode":          `yamlencode({ a = { b = [var.s] } })`,
		"file":                `sensitive(file("x.key"))`,
		"file by its path":    `file(var.path)`,
		"fileexists":          `fileexists(var.path) ? "yes" : "no"`,
		"filebase64":          `sensitive(filebase64("x.key"))`,
		"file, trimmed":       `trimspace(sensitive(file("x.key")))`,
		"function":            `sensitive("a")`,
		"function, twice":     `sensitive(sensitive("a"))`,
		"env":                 `sensitive(env("TEND_TEST_S"))`,
		"module":              `module.m.out`,
		"module, whole":       `jsonencode(module.m)`,
		"module's own":        `module.m.own`,
		"module's resource":   `module.m.path`,
		"resource":            `file.other.content`,
	} {
		t.Setenv("TEND_TEST_S", hunter)
		dir := write(t, map[string]string{
			"config/x.tmpl": "a ${upper(s)} b", "config/x.key": hunter + "\n",
			"config/main.hcl": `
variable "s" { sensitive = true }
variable "path" {
  sensitive = true
  default   = "x.key"
}
variable "json" {
  sensitive = true
  default   = "{\"password\": \"` + hunter + `\"}"
}
variable "list" {
  sensitive = true
  type      = list(string)
  default   = ["` + hunter + `"]
}
variable "set" {
  sensitive = true
  type      = set(string)
  default   = ["` + hunter + `"]
}
variable "map" {
  sensitive = true
  type      = map(string)
  default   = { a = "` + hunter + `" }
}
variable "obj" {
  sensitive = true
  type      = object({ password = string })
  default   = { password = "` + hunter + `" }
}
locals {
  s = var.s
  o = { deep = [{ s = var.s }] }
}
module "m" {
  source = "../m"
  s      = var.s
}
file "other" {
  path    = "/other"
  content = var.s
}
file "out" {
  path    = "/out"
  content = ` + expr + `
}
file "plain" {
  path    = "/plain"
  content = "x"
}
`,
			"m/main.hcl": `
variable "s" {}
variable "own" {
  sensitive = true
  default   = "x"
}
file "f" {
  path    = "/m"
  content = var.s
}
output "out" { value = var.s }
output "own" { value = var.own }
output "path" { value = file.f.content }
`,
		})
		g, errs := load(t, Options{Dirs: []string{dir + "/config"}, Facts: testFacts, Vars: map[string]string{"s": hunter}})
		if errs != "" {
			t.Errorf("%s: %s", name, errs)
			continue
		}
		if r := resourceOf(t, g, "file.out"); !slices.Equal(r.Sensitive, []string{"content"}) {
			t.Errorf("%s: sensitive is %v, spec %s", name, r.Sensitive, r.Spec)
		}
		if r := resourceOf(t, g, "file.plain"); r.Sensitive != nil || r.Secrets != nil {
			t.Errorf("%s: file.plain is sensitive: %v %q", name, r.Sensitive, r.Secrets)
		}
		if r := resourceOf(t, g, "module.m.file.f"); !slices.Equal(r.Sensitive, []string{"content"}) || !slices.Contains(append(secret.Of(r.Spec, r.Sensitive), r.Secrets...), hunter) {
			t.Errorf("%s: in the module: %v %q", name, r.Sensitive, r.Secrets)
		}
	}
}

// However the value is given, the variable marks it.
func TestSensitiveGiven(t *testing.T) {
	const main = `
variable "s" {
  type      = string
  sensitive = true
%s
}
exec "x" {
  command = "curl -H 'token: ${var.s}' x"
  unless  = "test ${var.s}"
  env     = { TOKEN = var.s, MODE = "fast" }
  irreversible = true
}
`
	given := map[string]string{"s": hunter}
	for name, c := range map[string]struct {
		def  string
		opts Options
	}{
		"--var":     {"", Options{Vars: given}},
		"TEND_VAR_": {"", Options{EnvVars: given}},
		"default":   {`  default = "` + hunter + `"`, Options{}},
		"fleet":     {"", Options{Fleet: &Fleet{Host: "a", Values: map[string]Input{"s": {Value: cty.StringVal(hunter)}}}}},
	} {
		c.opts.Dirs, c.opts.Facts = []string{write(t, map[string]string{"main.hcl": fmt.Sprintf(main, c.def)})}, testFacts
		g, errs := load(t, c.opts)
		if errs != "" {
			t.Errorf("%s: %s", name, errs)
			continue
		}
		r := resourceOf(t, g, "exec.x")
		if !slices.Equal(r.Sensitive, []string{"command", "env", "unless"}) || !slices.Equal(r.Secrets, []string{hunter}) {
			t.Errorf("%s: %v %q", name, r.Sensitive, r.Secrets)
		}
	}
	// One that comes marked from the fleet file, in a variable that is not.
	dir := write(t, map[string]string{"main.hcl": "variable \"s\" {}\nfile \"x\" {\n path = \"/x\"\n content = var.s\n}\nfile \"y\" {\n path = \"/y\"\n content = fleet.hosts.b.vars.s\n}\n"})
	host := func(s cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("x"), "groups": cty.ListValEmpty(cty.String), "vars": cty.ObjectVal(map[string]cty.Value{"s": s})})
	}
	object := cty.ObjectVal(map[string]cty.Value{"host": cty.StringVal("a"), "hosts": cty.ObjectVal(map[string]cty.Value{"b": host(Sensitive(cty.StringVal("other-secret")))}), "groups": cty.EmptyObjectVal})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Fleet: &Fleet{Host: "a", Object: object, Values: map[string]Input{"s": {Value: Sensitive(cty.StringVal(hunter))}}}})
	if errs != "" {
		t.Fatal(errs)
	}
	if r := resourceOf(t, g, "file.x"); !slices.Equal(r.Secrets, []string{hunter}) {
		t.Errorf("file.x: %v %q", r.Sensitive, r.Secrets)
	}
	if r := resourceOf(t, g, "file.y"); !slices.Equal(r.Secrets, []string{"other-secret"}) {
		t.Errorf("file.y: %v %q", r.Sensitive, r.Secrets)
	}
}

// What is made of a secret is one too, and is looked for in its own form.
func TestSensitiveTextsOfWhatIsMade(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
variable "json" {
  sensitive = true
}
exec "x" {
  command = "login ${jsondecode(var.json).password} ${upper(jsondecode(var.json).user)}"
  creates = "/x"
  irreversible = true
}
`})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Vars: map[string]string{"json": `{"user": "somebody", "password": "` + hunter + `"}`}})
	if errs != "" {
		t.Fatal(errs)
	}
	if r := resourceOf(t, g, "exec.x"); !slices.Contains(r.Secrets, "SOMEBODY") || !slices.Contains(r.Secrets, hunter) {
		t.Errorf("%q", r.Secrets)
	}
}

// What a command prints of its text has nothing left of a secret when the texts
// of the resource are hidden: neither what a function in a template or format
// makes of it, nor the keys of a map that is sensitive as a whole. All of the
// command is hidden when something that it was made of is not in it as it was.
func TestSensitiveLeavesNothing(t *testing.T) {
	const head = `variable "s" {
  sensitive = true
  default   = "Kx9@Long/Secret44"
}
variable "m" {
  sensitive = true
  type      = map(string)
  default   = { alphaKey77 = "betaVal88" }
}
variable "deep" {
  sensitive = true
  default   = { alphaKey77 = { gammaKey99 = "betaVal88" } }
}
variable "sets" {
  sensitive = true
  type      = set(map(string))
  default   = [{ alphaKey77 = "betaVal88" }]
}
locals {
  apps = { web = sensitive({ alphaKey77 = "betaVal88" }) }
  by   = { alphaKey77 = "alphaKey77 opens it" }
  is   = { alphaKey77 = true }
}
exec "x" {
  command      = %s
  creates      = "/x"
  irreversible = true
}
`
	for name, tc := range map[string]struct{ expr, tmpl, want string }{
		"replaced in a template":    {`templatefile("t", { s = var.s })`, `a ${s} b ${replace(replace(s, "@", "%40"), "/", "%2f")} c`, secret.Shown},
		"upper in a template":       {`templatefile("t", { s = var.s })`, `a ${s} b ${upper(s)} c`, "a (sensitive) b (sensitive) c"},
		"split in a template":       {`templatefile("t", { s = var.s })`, `a ${s} b ${join("|", split("@", s))} c`, "a (sensitive) b (sensitive) c"},
		"cut in a template":         {`templatefile("t", { s = var.s })`, `a ${s} b ${format("%.6s", s)} c`, "a (sensitive) b (sensitive) c"},
		"in an object":              {`templatefile("t", { o = { s = var.s, port = 5432 } })`, `%{ for k, v in o }${k}=${v} ${upper(v)} %{ endfor }`, "port=5432 5432 s=(sensitive) (sensitive) "},
		"variables of a template":   {`templatefile("t", var.m)`, `a ${alphaKey77} ${upper(alphaKey77)}`, "a (sensitive) (sensitive)"},
		"a template in a template":  {`templatefile("t", { s = var.s })`, `a ${s} ${templatefile("u", { v = s })}`, "a (sensitive) (sensitive)!"},
		"cut next to the whole":     {`format("%s %.6s", var.s, var.s)`, "", "(sensitive)"},
		"keys in a for":             {`join(" ", [for k, v in var.m : "--user ${k}:${v}"])`, "", "--user (sensitive):(sensitive)"},
		"keys in a string":          {`"a%{ for k, v in var.m } ${k}=${v}%{ endfor }"`, "", "a (sensitive)=(sensitive)"},
		"keys in a template":        {`templatefile("t", { m = var.m })`, `a%{ for k, v in m } ${k}=${v}%{ endfor }`, "a (sensitive)=(sensitive)"},
		"keys, changed":             {`join(" ", [for k, v in var.m : "${upper(k)}:${v}"])`, "", secret.Shown},
		"keys as JSON":              {`jsonencode(var.m)`, "", `{"(sensitive)":"(sensitive)"}`},
		"keys in it as JSON":        {`jsonencode({ a = 1, m = var.m })`, "", `{"a":1,"m":{"(sensitive)":"(sensitive)"}}`},
		"keys as YAML":              {`yamlencode(var.m)`, "", "\"(sensitive)\": \"(sensitive)\"\n"},
		"keys as a property list":   {`plistencode(var.m)`, "", "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n\t<dict>\n\t\t<key>(sensitive)</key>\n\t\t<string>(sensitive)</string>\n\t</dict>\n</plist>\n"},
		"keys further in":           {`join(" ", flatten([for g, m in var.deep : [for k, v in m : "${g} ${k} ${v}"]]))`, "", "(sensitive) (sensitive) (sensitive)"},
		"keys further in alone":     {`join(" ", flatten([for m in var.deep : [for k, v in m : "x ${k} ${v}"]]))`, "", "x (sensitive) (sensitive)"},
		"keys in a set":             {`join(" ", flatten([for m in var.sets : [for k, v in m : "x ${k} ${v}"]]))`, "", "x (sensitive) (sensitive)"},
		"keys of a decoded text":    {`join(" ", [for k, v in jsondecode(sensitive("{\"alphaKey77\":\"betaVal88\"}")) : "x ${k} ${v}"])`, "", secret.Shown},
		"keys of an app":            {`join(" ", flatten([for a, m in local.apps : [for k, v in m : "${a} ${k} ${v}"]]))`, "", "web (sensitive) (sensitive)"},
		"keys function of an app":   {`join(" ", [for a, m in local.apps : "${a} ${join(",", keys(m))}"])`, "", "web (sensitive)"},
		"an app as JSON":            {`join(" ", [for a, m in local.apps : "${a} ${jsonencode(m)}"])`, "", `web {"(sensitive)":"(sensitive)"}`},
		"apps as JSON":              {`"${keys(local.apps)[0]} ${jsonencode(local.apps)}"`, "", `web {"web":{"(sensitive)":"(sensitive)"}}`},
		"apps in a template":        {`templatefile("t", { apps = local.apps })`, `a%{ for a, m in apps } ${a} ${jsonencode(m)}%{ endfor }`, `a web {"(sensitive)":"(sensitive)"}`},
		"keys made of a secret":     {`"a ${keys({ "${var.s}-more" = 1 })[0]}"`, "", "a (sensitive)"},
		"by a key":                  {`"a ${[for k, v in var.m : local.by[k]][0]}"`, "", secret.Shown},
		"a yes by a key":            {`join(" ", [for k, v in var.m : "${k} ${local.is[k] ? "yes" : "no"}"])`, "", secret.Shown},
		"by a key in a set of sets": {`"a ${[for s in toset([toset(keys(var.m))]) : [for k in s : local.by[k]]][0][0]}"`, "", secret.Shown},
		"keys function":             {`"a ${join(",", keys(var.m))} ${values(var.m)[0]}"`, "", "a (sensitive) (sensitive)"},
	} {
		dir := write(t, map[string]string{"main.hcl": fmt.Sprintf(head, tc.expr), "t": tc.tmpl, "u": "${v}!"})
		g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
		if errs != "" {
			t.Errorf("%s: %s", name, errs)
			continue
		}
		r := resourceOf(t, g, "exec.x")
		var spec struct{ Command string }
		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			t.Fatal(err)
		}
		if shown := secret.New(r.Secrets...).Hide(spec.Command); shown != tc.want {
			t.Errorf("%s: shows %q, want %q", name, shown, tc.want)
		}
	}
}

// What try and can say of a value that is not sensitive is not, also when there is
// one next to it.
func TestSensitiveNextToTry(t *testing.T) {
	for _, expr := range []string{
		`try(local.o.port, "80")`, `try(local.o.host, "x")`, `try(local.o, {}).host`, `try(local.o.host, var.s)`,
		`can(local.o.port) ? "yes" : "no"`, `try(regex("^x", "y"), "no")`,
	} {
		dir := write(t, map[string]string{"main.hcl": "variable \"s\" {\n sensitive = true\n default = \"" + hunter + "\"\n}\nlocals {\n o = { password = var.s, host = \"h\" }\n}\nfile \"x\" {\n path = \"/x\"\n content = " + expr + "\n}\n"})
		g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
		if errs != "" {
			t.Errorf("%s: %s", expr, errs)
			continue
		}
		if r := resourceOf(t, g, "file.x"); r.Sensitive != nil || r.Secrets != nil {
			t.Errorf("%s: %v %q", expr, r.Sensitive, r.Secrets)
		}
	}
}

// The names of the settings in a sensitive object are plain words, which one
// setting taken from it does not hide.
func TestSensitiveNamesAreNotHidden(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
variable "db" {
  sensitive = true
  default   = { user = "somebody", password = "` + hunter + `" }
}
exec "x" {
  command      = "login password ${var.db.password}"
  creates      = "/x"
  irreversible = true
}
`})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if r := resourceOf(t, g, "exec.x"); !slices.Equal(r.Secrets, []string{hunter}) {
		t.Errorf("%q", r.Secrets)
	}
}

func TestSensitiveKeys(t *testing.T) {
	const head = `variable "s" { sensitive = true }
variable "map" {
  sensitive = true
  type      = map(string)
  default   = {}
}
`
	const file = "file \"x\" {\n for_each = %s\n path = \"/${each.key}\"\n content = each.value\n}\n"
	for expr, wrong := range map[string]bool{
		`[var.s]`:                         true,
		`toset([var.s])`:                  true,
		`{ (var.s) = "x" }`:               true,
		`var.map`:                         true,
		`keys(var.map)`:                   true,
		`{ a = var.s }`:                   false,
		`keys({ a = var.s })`:             false,
		`{ for k in ["a"] : k => var.s }`: false,
		// What is around a sensitive map is not sensitive, and its keys are.
		`keys({ a = var.map })`:                               false,
		`{ for k, m in { a = var.map } : k => k }`:            false,
		`{ for k, m in { a = var.map } : k => { a = k }[k] }`: false,
		`flatten([for k, m in { a = var.map } : keys(m)])`:    true,
	} {
		opts := Options{Dirs: []string{write(t, map[string]string{"main.hcl": head + fmt.Sprintf(file, expr)})}, Vars: map[string]string{"s": hunter}}
		for _, opts.Facts = range []*facts.Facts{testFacts, nil} {
			if opts.Facts == nil {
				if opts.Vars = nil; strings.HasPrefix(expr, "{ (") { // tend validate
					continue // HCL says nothing of an object with an unknown key
				}
			}
			got := printed(t, opts)
			if strings.Contains(got, "a key is sensitive") != wrong || !wrong && got != "" || strings.Contains(got, hunter) {
				t.Errorf("for_each = %s (validate: %t):\n%s", expr, opts.Facts == nil, got)
			}
		}
	}
	// Whether a resource is there shows, so when can depend on one.
	g, errs := load(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": head + "file \"x\" {\n when = var.s != \"\"\n path = \"/x\"\n content = \"x\"\n}\n"})}, Facts: testFacts, Vars: map[string]string{"s": hunter}})
	if errs != "" || len(g.Resources) != 1 {
		t.Errorf("when: %s", errs)
	}
}

// No error shows a sensitive value, also not one of HCL, a function or a type.
func TestSensitiveErrors(t *testing.T) {
	const s = "variable \"s\" { sensitive = true }\n"
	out := func(expr string) string { return s + "file \"x\" {\n path = \"/x\"\n content = " + expr + "\n}\n" }
	for name, c := range map[string]struct {
		main string
		want string // is in what is printed
	}{
		"duplicate key":       {out(`jsonencode({ for x in [var.s, var.s] : x => 1 })`), "details are not shown"},
		"missing file":        {out(`file(var.s)`), "an argument is sensitive"},
		"missing file in it":  {out(`file("/no/${var.s}")`), "an argument is sensitive"},
		"json":                {out(`jsondecode(var.s)`), "an argument is sensitive"},
		"format":              {out(`format("%d", var.s)`), "an argument is sensitive"},
		"yaml":                {out(`yamldecode("${var.s}: 1\n${var.s}: 2\n")`), "an argument is sensitive"},
		"try":                 {out(`try(file(var.s), jsonencode({ (var.s) = 1, (var.s) = 2 }))`), "an argument is sensitive"},
		"try in a for":        {out(`join(",", [for x in toset([var.s]) : try(file(x))])`), "details are not shown"},
		"number":              {out(`var.s + 1`), "details are not shown"},
		"template file":       {out(`templatefile("x.tmpl", { s = var.s })`), "an argument is sensitive"},
		"missing env":         {out(`env(var.s)`), "an argument is sensitive"},
		"literal":             {out(`file(sensitive("` + hunter + `"))`), "an argument is sensitive"},
		"literal, later line": {out("join(sensitive(\"" + hunter + "\"),\n [nope])"), "nope"},
		"undeclared":          {out(`"${var.s}${nope.x}"`), "nope"},
		"path of a file":      {s + "file \"x\" {\n path = var.s\n content = \"\"\n}\n", "path"},
		"mode of a file":      {s + "file \"x\" {\n path = \"/x\"\n content = \"\"\n mode = var.s\n}\n", "mode"},
		"plain mistake":       {s + "file \"x\" {\n path = \"x\"\n content = var.s\n}\n", "absolute"},
		"list for a string":   {s + "file \"x\" {\n path = \"/x\"\n content = { (var.s) = 1 }\n}\n", "content must be string"},
		"type":                {"variable \"s\" {\n type = number\n sensitive = true\n}\n", "must be number"},
		"type, a default":     {"variable \"s\" { default = \"\" }\nvariable \"t\" {\n type = number\n sensitive = true\n default = \"" + hunter + "\"\n}\n", "must be number"},
		"type, in a list":     {"variable \"s\" { default = \"\" }\nvariable \"t\" {\n sensitive = true\n default = [\n \"" + hunter + "\",\n 1\n ]\n type = list(object({ a = string }))\n}\n", "must be"},
		"unknown attribute":   {"variable \"s\" {\n sensitive = true\n default = \"" + hunter + "\"\n nope = 1\n}\n", "nope"},
		"syntax":              {s + "locals {\n a = sensitive(\"" + hunter + "\") b\n}\n", ""},
		"syntax in a default": {"variable \"s\" {\n sensitive = true\n default = \"" + hunter + "\" b\n}\n", ""},
		"when":                {s + "file \"x\" {\n path = \"/x\"\n content = \"\"\n when = var.s\n}\n", "when must be true or false"},
		"module input": {s + "module \"m\" {\n source = \"./m\"\n t = \"" + hunter + "\"\n}\n",
			"must be number"},
		"module input, unused": {s + "module \"m\" {\n source = \"./m\"\n t = [\"" + hunter + "\", nope.x]\n}\n", "nope"},
	} {
		dir := write(t, map[string]string{"main.hcl": c.main, "x.tmpl": "${file(s)}", "m/main.hcl": "variable \"t\" {\n type = number\n sensitive = true\n}\n"})
		for _, given := range []map[string]string{{"s": hunter}, nil} {
			got := printed(t, Options{Dirs: []string{dir}, Facts: testFacts, Vars: given})
			if strings.Contains(got, hunter) || got == "" {
				t.Errorf("%s:\n%s", name, got)
			}
			if given != nil && !strings.Contains(got, c.want) {
				t.Errorf("%s: no %q in\n%s", name, c.want, got)
			}
		}
	}
	// Without a sensitive value the reason is there.
	if got := printed(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": strings.ReplaceAll(out(`file(var.s)`), "sensitive = true", "")})}, Facts: testFacts, Vars: map[string]string{"s": "nope"}}); !strings.Contains(got, "nope") {
		t.Errorf("not sensitive:\n%s", got)
	}
}

// The error of a number that is written otherwise than it reads quotes it.
func TestSensitiveNumbers(t *testing.T) {
	for _, main := range []string{
		"variable \"pin\" {\n sensitive = true\n default = 007391\n}\n",
		"locals {\n pin = sensitive(007391)\n}\n",
	} {
		if got := printed(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": main})}, Facts: testFacts}); strings.Contains(got, "7391") || got == "" {
			t.Errorf("%s:\n%s", main, got)
		}
	}
}

func TestMaskSource(t *testing.T) {
	block := func(line string) string {
		return "variable \"v\" {\n  " + line + "\n  sensitive = true\n}\nx = \"y\"\n"
	}
	for in, want := range map[string]string{
		`a = sensitive("abc")`:                                        `a = sensitive("***")`,
		`a = sensitive(trimspace(file("abc")))`:                       `a = sensitive(trimspace(file("abc")))`,
		`a = sensitive(jsonencode({ k = "abc", n = 12 }))`:            `a = sensitive(jsonencode({ k = "***", n = ** }))`,
		`a = [sensitive("a${x}b"), "abc"]`:                            `a = [sensitive("*${*}*"), "***"]`,
		"a = sensitive(<<EOT\nabc\nde\nEOT\n)":                        "a = sensitive(<<EOT\n***\n**\nEOT\n)",
		"variable \"v\" {\n default = \"abc\"\n}":                     "variable \"v\" {\n default = \"abc\"\n}",
		"variable \"v\" {\n default = \"abc\"\n sensitive = true\n}":  "variable \"v\" {\n default = \"***\"\n sensitive = true\n}",
		"variable \"v\" {\n sensitive = false\n default = \"abc\"\n}": "variable \"v\" {\n sensitive = false\n default = \"abc\"\n}",
		"variable \"v\" {\n sensitive = true\n description = \"d\"\n default = { a = [\"abc\",\n 1] }\n}\nx = \"y\"": "variable \"v\" {\n sensitive = true\n description = \"*\"\n default = { * = [\"***\",\n *] }\n}\nx = \"y\"",
		"variable \"v\" {\n sensitive = true\n default = \"abc":                                                      "variable \"v\" {\n sensitive = true\n default = \"***",
		`a = sensitive(abc)`:                        `a = sensitive(***)`,
		`a = sensitive('abc')`:                      `a = sensitive('***')`,
		`a = sensitive("x"abc")`:                    `a = sensitive("*"***"*`,
		`a = sensitive(ab)cd)`:                      `a = sensitive(**)**)`,
		`a = "x${sensitive(var.a)}"`:                `a = "x${sensitive(var.a)}"`,
		"a = sensitive(\"abc\")\nb = c.d":           "a = sensitive(\"***\")\nb = c.d",
		block("default = 'abc'"):                    block("default = *****"),
		block("default = abc"):                      block("default = ***"),
		block("default = 9abc"):                     block("default = ****"),
		block("default = \"ab\"cde\""):              strings.Replace(block("default = \"**\"***\""), `"y"`, `"*"`, 1),
		block("default = \"ab${cde\""):              strings.Replace(block("default = \"***{***\""), `"y"`, `"*"`, 1),
		block("default = ab}cd"):                    block("default = **}**"),
		block("defualt = \"abc\""):                  block("defualt = \"***\""),
		block("default: \"abc\""):                   block("******** \"***\""),
		block("default \"abc\""):                    block("default \"***\""),
		block("default = <<EOT\n{\n}\nabc=\nEOT\n"): block("default = *****\n{\n}\n***=\n***\n"),
	} {
		if got := string(maskSource([]byte(in), "x.hcl", nil)); got != want {
			t.Errorf("%s\ngot  %s\nwant %s", in, got, want)
		}
	}
}

// A secret that is written wrong is in no error.
func TestSensitiveTypo(t *testing.T) {
	for _, line := range []string{
		"default = 'hunter2'", "default = hunter2", `default = "ab"hunter2"`, `default = "ab${hunter2"`, "default = 9hunter2",
		`defualt = "hunter2"`, `default: "hunter2"`, `default "hunter2"`, `default = "a\hunter2"`,
	} {
		for _, src := range []string{"variable \"s\" {\n  " + line + "\n  sensitive = true\n}\n", "variable \"s\" {\n  sensitive = true\n  " + line + "\n}\n"} {
			dir := write(t, map[string]string{"main.hcl": src})
			if text := printed(t, Options{Dirs: []string{dir}, Facts: testFacts}); text == "" || strings.Contains(text, "hunter2") {
				t.Errorf("%s:\n%s", src, text)
			}
		}
	}
	for _, arg := range []string{"hunter2", "'hunter2'", `"a"hunter2"`, `"a${hunter2}"`, "hunter2)x", "9hunter2"} {
		dir := write(t, map[string]string{"main.hcl": "locals {\n  s = sensitive(" + arg + ")\n}\noutput \"o\" { value = local.s }\n"})
		if text := printed(t, Options{Dirs: []string{dir}, Facts: testFacts}); text == "" || strings.Contains(text, "hunter2") {
			t.Errorf("%s:\n%s", arg, text)
		}
	}
}

// HCL takes the marks off a collection that a for goes through, and its errors
// list the values of the variables around them.
func TestSensitiveLoops(t *testing.T) {
	const head = `variable "set" {
  type      = set(string)
  sensitive = true
  default   = ["hunter2"]
}
variable "m" {
  sensitive = true
  default   = { hunter2 = "a" }
}
variable "s" {
  sensitive = true
  default   = "hunter2"
}
locals { t = { hunter2 = "one" } }
file "x" {
  path    = "/x"
  content = %s
}
`
	for _, expr := range []string{
		`join(",", [for x in var.set : file(x)])`,
		`join(",", [for k, v in var.m : file(k)])`,
		`join(",", [for x in toset([var.s]) : file(x)])`,
		`join(",", [for x in var.set : x + 1])`,
		`join(",", [for y in [1] : join(",", [for x in var.set : file(x)])])`,
		`"%{ for x in var.set }${file(x)}%{ endfor }"`,
		`join(",", [for x in var.set : {}[x]])`,
		`join(",", [for x in var.set : env(x)])`,
		`join(",", [for x in var.set : templatefile(x, {})])`,
	} {
		dir := write(t, map[string]string{"main.hcl": fmt.Sprintf(head, expr)})
		if text := printed(t, Options{Dirs: []string{dir}, Facts: testFacts}); text == "" || strings.Contains(text, "hunter2") {
			t.Errorf("%s:\n%s", expr, text)
		}
	}
	for _, expr := range []string{
		`join(",", [for k in [var.s] : local.t[k]])`,
		`join(",", [for k in var.set : local.t[k]])`,
		`join(",", [for k, v in var.m : local.t[k]])`,
		`join(",", values({ for k in var.set : "a" => local.t[k] }))`,
		`"%{ for k in var.set }${local.t[k]}%{ endfor }"`,
		`join(",", [for a in [var.set] : join(",", [for k in a : local.t[k]])])`,
		`join(",", [for a in toset([var.set]) : join(",", [for k in a : local.t[k]])])`,
		`join(",", [for n, a in { x = var.m } : local.t[keys(a)[0]]])`,
		`join(",", flatten([for n, a in { x = var.m } : [for k, v in a : local.t[k]]]))`,
		`join(",", [for n, a in { x = var.s } : local.t[a]])`,
		`join(",", [for n, a in { hunter2 = var.s } : local.t["${a}"]])`,
	} {
		g, errs := load(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": fmt.Sprintf(head, expr)})}, Facts: testFacts})
		if errs != "" {
			t.Errorf("%s: %s", expr, errs)
		} else if r := resourceOf(t, g, "file.x"); !slices.Contains(r.Sensitive, "content") {
			t.Errorf("%s is not sensitive", expr)
		}
	}
}

// What a call gives a sensitive variable is not marked where it is written.
func TestSensitiveInput(t *testing.T) {
	for _, expr := range []string{`local.pw + 1`, `file(local.pw)`, `{ a = local.pw }.b[local.pw]`} {
		dir := write(t, map[string]string{
			"main.hcl":   "locals {\n  pw = \"" + hunter + "\"\n}\nmodule \"m\" {\n  source = \"./m\"\n  x      = " + expr + "\n}\n",
			"m/main.hcl": "variable \"x\" { sensitive = true }\n",
		})
		if text := printed(t, Options{Dirs: []string{dir}, Facts: testFacts}); text == "" || strings.Contains(text, hunter) {
			t.Errorf("%s:\n%s", expr, text)
		}
	}
}

// A default of the type that is also a line of a sensitive text is not made of it.
func TestSensitiveLineIsADefault(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
variable "s" { sensitive = true }
mount "x" {
  path   = "/mnt/x"
  source = split("\n", var.s)[0]
  fstype = "ext4"
}
`})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Vars: map[string]string{"s": "/dev/" + hunter + "\ndefaults\n"}})
	if errs != "" {
		t.Fatal(errs)
	}
	if r := resourceOf(t, g, "mount.x"); !slices.Equal(r.Sensitive, []string{"source"}) || !strings.Contains(string(r.Spec), `"defaults"`) {
		t.Errorf("%v: %s", r.Sensitive, r.Spec)
	}
}

// What the type makes of a value that is one line of a sensitive text is.
func TestSensitiveLineMovedByTheType(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
variable "s" { sensitive = true }
git_config "x" {
  user  = "root"
  key   = "http.extraheader"
  value = split("\n", var.s)[1]
}
`})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Vars: map[string]string{"s": "one\n" + hunter + "\n"}})
	if errs != "" {
		t.Fatal(errs)
	}
	if r := resourceOf(t, g, "git_config.x"); !slices.Contains(r.Sensitive, "values") {
		t.Errorf("%v: %s", r.Sensitive, r.Spec)
	}
}

// A URL that is refused for its password is in no error, also when the password
// makes it no URL, or when it is refused for something else and a token is in its
// query. The reason is, also when the URL is sensitive.
func TestURLWithPassword(t *testing.T) {
	const login = " holds a password or token, which plans and logs would show"
	for typ, c := range map[string]struct{ spec, attr, form string }{
		"pip_package":    {"name = \"x\"\n venv = \"/v\"", "source", " must be an absolute path or a URL"},
		"pipx_package":   {`name = "x"`, "source", " must be an absolute path or a URL"},
		"uv_tool":        {`name = "x"`, "source", " must be an absolute path or a URL"},
		"npm_package":    {`name = "x"`, "source", " must be the absolute path of a tarball"},
		"cargo_package":  {`name = "x"`, "git", " must be an http, https, ssh, git or file URL"},
		"dnf_repository": {"name = \"x\"\n key = \"\"", "url", " must be an http, https, ftp or file URL"},
		"flatpak_remote": {"name = \"x\"\n key = \"\"", "url", " must be an http, https or file URL"},
		"brew_tap":       {`name = "a/b"`, "url", " must be a URL that git clones from"},
		"gem_package":    {"name = \"x\"\n version = \"1.0\"", "source", " must be the absolute path of a .gem file"},
	} {
		wants := map[string]string{
			"https://bot:" + hunter + "@h.example/x": login,
			"https://" + hunter + "@h.example/x":     login,
			"HTTPS://bot:hunter2 x@h.example/x":      c.form,
			"https://bot:hunter2/%x@h.example/x":     c.form,
			"https://bot:hunter2 x@h.example/x":      c.form,
			"https://h.example/x?token=hunter2 x":    c.form,
		}
		switch typ {
		case "gem_package": // takes no URL at all
			wants["https://bot:"+hunter+"@h.example/x"] = c.form
			wants["https://"+hunter+"@h.example/x"] = c.form
		case "dnf_repository":
			delete(wants, "https://bot:hunter2/%x@h.example/x") // accepted: only the host part is checked, since it can hold ${var}
			wants["https://bot:hunter2 x@h.example/x"] = " must not contain whitespace"
			wants["https://h.example/x?token=hunter2 x"] = " must not contain whitespace"
		case "flatpak_remote", "brew_tap":
			wants["https://bot:hunter2/%x@h.example/x"] = " cannot be parsed as a URL"
		}
		for url, want := range wants {
			for _, value := range []string{`"` + url + `"`, "var.s"} {
				src := "variable \"s\" { sensitive = true }\n" + typ + " \"x\" {\n " + c.spec + "\n " + c.attr + " = " + value + "\n}\n"
				text := printed(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": src})}, Facts: testFacts, Vars: map[string]string{"s": url}})
				if !strings.Contains(text, typ+".x: "+c.attr+want) || strings.Contains(text, "hunter2") {
					t.Errorf("%s = %s: want %q\n%s", c.attr, url, c.attr+want, text)
				}
			}
		}
	}
}
