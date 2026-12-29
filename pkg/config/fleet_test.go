package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// at is a place on a line of the fleet file.
func at(line int) hcl.Range {
	return hcl.Range{Filename: "fleet.hcl", Start: hcl.Pos{Line: line, Column: 5}, End: hcl.Pos{Line: line, Column: 9}}
}

// given is a value on a line of the fleet file.
func given(v cty.Value, line int) Input { return Input{Value: v, Range: at(line)} }

func TestFleetValues(t *testing.T) {
	list := cty.TupleVal([]cty.Value{cty.StringVal("a"), cty.NumberIntVal(5)})
	object := cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("x"), "port": cty.StringVal("80")})
	for name, c := range map[string]struct {
		variable string
		value    cty.Value
		want     string
	}{
		"string":              {`type = string`, cty.StringVal("3.10"), `"3.10"`},
		"number to string":    {`type = string`, cty.NumberIntVal(8080), `"8080"`},
		"number":              {`type = number`, cty.NumberIntVal(5), `5`},
		"bool":                {`type = bool`, cty.True, `true`},
		"list":                {`type = list(string)`, list, `["a","5"]`},
		"set":                 {`type = set(string)`, list, `["5","a"]`},
		"map":                 {`type = map(string)`, object, `{"name":"x","port":"80"}`},
		"object":              {`type = object({ name = string, port = number })`, object, `{"name":"x","port":80}`},
		"any":                 {`type = any`, list, `["a",5]`},
		"no type":             {``, object, `{"name":"x","port":"80"}`},
		"no type, a number":   {``, cty.NumberIntVal(5), `5`},
		"null":                {`type = string`, cty.NullVal(cty.DynamicPseudoType), `null`},
		"over the default":    {"type = number\n default = 1", cty.NumberIntVal(2), `2`},
		"none, but a default": {"type = number\n default = 1", cty.NilVal, `1`},
	} {
		dir := write(t, map[string]string{"main.hcl": "variable \"x\" {\n " + c.variable + "\n}\nfile \"out\" {\n path = \"/out\"\n content = jsonencode(var.x)\n}"})
		values := map[string]Input{"x": given(c.value, 3)}
		if c.value == cty.NilVal {
			values = nil
		}
		// What the command line and the environment say does not count.
		others := map[string]string{"x": "other", "y": "other"}
		g, err := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Vars: others, EnvVars: others, Fleet: &Fleet{Host: "web-1", Values: values}})
		if err != "" {
			t.Errorf("%s: %s", name, err)
			continue
		}
		if got := spec(t, g, "file.out")["content"]; got != c.want {
			t.Errorf("%s: %v, want %s", name, got, c.want)
		}
	}
}

func TestFleetValueErrors(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": "variable \"port\" {\n type = number\n}\nvariable \"name\" {}\n"})
	name := given(cty.StringVal("x"), 2)
	for what, c := range map[string]struct {
		values map[string]Input
		want   string
	}{
		"wrong type": {map[string]Input{"name": name, "port": given(cty.StringVal("many"), 7)},
			`fleet.hcl:7,5-9: web-1: variable "port" must be number: a number is required`},
		"undeclared": {map[string]Input{"name": name, "port": given(cty.NumberIntVal(1), 7), "prot": given(cty.NumberIntVal(1), 8)},
			`fleet.hcl:8,5-9: web-1: a value was given for variable "prot", which the host's config does not declare`},
		"missing": {map[string]Input{"port": given(cty.NumberIntVal(1), 7)},
			`main.hcl:4,1-16: web-1: variable "name" has no default, and the fleet file gives it no value: set it in vars of the host or of one of its groups`},
	} {
		others := map[string]string{"name": "x", "port": "1"}
		for _, opts := range []Options{{Facts: testFacts}, {}} { // only checking finds the same
			opts.Vars, opts.EnvVars, opts.Fleet = others, others, &Fleet{Host: "web-1", Values: c.values}
			if got := diags(t, dir, opts); !strings.HasPrefix(got, c.want+"; ") || strings.Contains(got, "\n") {
				t.Errorf("%s: %q, want %q", what, got, c.want)
			}
		}
	}
	// A value that is not known yet is no error when only checking.
	unknown := map[string]Input{"name": name, "port": given(cty.UnknownVal(cty.String), 7)}
	if got := diags(t, dir, Options{Fleet: &Fleet{Host: "web-1", Values: unknown}}); got != "" {
		t.Error(got)
	}
	// A bad default is the same error as without a fleet, for a variable
	// without a type too.
	dir = write(t, map[string]string{"main.hcl": "variable \"x\" {\n default = env(\"X\")\n}\n"})
	for _, opts := range []Options{{Facts: testFacts}, {}} {
		want := diags(t, dir, opts)
		opts.Fleet = &Fleet{Host: "web-1"}
		if got := diags(t, dir, opts); !strings.HasPrefix(got, "main.hcl:2,") || got != want {
			t.Errorf("default: %q, want %q", got, want)
		}
	}
}

// A module gets its values from its call, which a fleet file does not change.
func TestFleetValuesAndModules(t *testing.T) {
	const call = "variable \"n\" {}\nmodule \"m\" {\n source = \"./m\"\n"
	const declared = "variable \"port\" { type = number }\nvariable \"url\" { default = \"\" }"
	n := given(cty.StringVal("80"), 2)
	for src, want := range map[string]string{
		call + " port = var.n\n}":            "",
		call + "}":                           `config/main.hcl:2,1-11: module.m must set the variable "port", which has no default`,
		call + " port = 1\n prot = 2\n}":     `config/main.hcl:5,2-6: module.m has no variable "prot": its variables are port, url`,
		call + " port = \"${var.n}x\"\n}":    `config/main.hcl:4,9-20: variable "port" must be number: a number is required`,
		call + " port = 1\n url = var.no\n}": `config/main.hcl:5,8-14: reference to undeclared variable "no"`,
	} {
		files := map[string]string{"config/main.hcl": src, "config/m/main.hcl": declared}
		for _, facts := range []Options{{Facts: testFacts}, {}} {
			byFleet, byFlag := facts, facts
			byFleet.Fleet = &Fleet{Host: "web-1", Values: map[string]Input{"n": n}}
			byFlag.Vars = map[string]string{"n": "80"}
			got := failed(t, files, byFleet)
			if !strings.HasPrefix(got, want) || want == "" && got != "" || strings.Contains(got, "\n") || got != failed(t, files, byFlag) {
				t.Errorf("%q: %q, want only %q", src, got, want)
			}
		}
	}
	// Like --var, the file sets no variable of a module.
	files := map[string]string{"config/main.hcl": call + " port = 1\n}", "config/m/main.hcl": declared}
	got := failed(t, files, Options{Fleet: &Fleet{Host: "web-1", Values: map[string]Input{"n": n, "url": given(cty.StringVal("/"), 7)}}})
	if want := `fleet.hcl:7,5-9: web-1: a value was given for variable "url" of module.m: set it in the call, since vars are for the variables of the config that is run; `; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// What was read from the environment shows in no error about giving a variable
// its value.
func TestFleetValuesFromTheEnvironment(t *testing.T) {
	const secret = "s3cret"
	dir := write(t, map[string]string{"main.hcl": "variable \"x\" {\n type = map(object({ port = number }))\n}\nvariable \"set\" {\n type = set(object({ port = number, token = string }))\n default = []\n}"})
	site := func(key string, port cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{key: cty.ObjectVal(map[string]cty.Value{"port": port})})
	}
	set := func(token cty.Value) cty.Value {
		return cty.SetVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"port": cty.StringVal("many"), "token": token})})
	}
	right := site("a", cty.NumberIntVal(1))
	const hidden = "its value was read from the environment, and is not shown; "
	for what, c := range map[string]struct {
		name string
		in   Input
		want string
	}{
		"written":    {"x", Input{Value: site("blog", cty.StringVal("many"))}, `variable "x" must be map(object({port=number})): ["blog"].port: a number is required; `},
		"a key":      {"x", Input{Value: site(secret, cty.StringVal("many")), Env: true}, `variable "x" must be map(object({port=number})): ` + hidden},
		"its type":   {"x", Input{Value: site(secret, cty.EmptyTupleVal), Env: true}, `variable "x" must be map(object({port=number})): ` + hidden},
		"in a set":   {"set", Input{Value: set(cty.StringVal(secret)), Env: true}, `variable "set" must be set(object({port=number,token=string})): ` + hidden},
		"unset":      {"set", Input{Value: set(cty.UnknownVal(cty.String)), Env: true}, `variable "set" must be set(object({port=number,token=string})): ` + hidden},
		"undeclared": {"y", Input{Value: right, Env: true}, `a value was given for variable "y", which the host's config does not declare; `},
	} {
		c.in.Range = at(7)
		values := map[string]Input{"x": {Value: right}, c.name: c.in}
		got := diags(t, dir, Options{Fleet: &Fleet{Host: "web-1", Values: values}})
		if c.want != "" {
			c.want = "fleet.hcl:7,5-9: web-1: " + c.want
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", what, got, c.want)
		}
	}
}

// The result says what every variable got and where that is written, also when a
// later phase fails, and nothing when one got no value.
func TestVariables(t *testing.T) {
	const vars = "variable \"port\" {\n type = number\n default = 80\n}\nvariable \"name\" {}\n"
	list := func(src string, opts Options) string {
		t.Helper()
		opts.Dirs, opts.Registry = []string{write(t, map[string]string{"main.hcl": src})}, resources.Registry()
		res, _ := Load(opts)
		if res.Variables == nil {
			return "none"
		}
		out := ""
		for _, v := range res.Variables {
			out += fmt.Sprintf("%s %#v %s:%d\n", v.Name, v.Value, filepath.Base(v.Range.Filename), v.Range.Start.Line)
		}
		return out
	}
	name, port := given(cty.StringVal("x"), 2), given(cty.StringVal("81"), 3)
	const byDefault = "name cty.StringVal(\"x\") fleet.hcl:2\nport cty.NumberIntVal(80) main.hcl:3\n"
	for what, c := range map[string]struct {
		src    string
		values map[string]Input
		want   string
	}{
		"a default":     {vars, map[string]Input{"name": name}, byDefault},
		"converted":     {vars, map[string]Input{"name": name, "port": port}, "name cty.StringVal(\"x\") fleet.hcl:2\nport cty.NumberIntVal(81) fleet.hcl:3\n"},
		"a later error": {vars + "file \"a\" {\n path = local.none\n}", map[string]Input{"name": name}, byDefault},
		"a cycle":       {vars + "locals {\n a = local.b\n b = local.a\n}", map[string]Input{"name": name}, byDefault},
		"no variables":  {"", nil, ""},
		"missing":       {vars, nil, "none"},
		"wrong type":    {vars, map[string]Input{"name": name, "port": name}, "none"},
		"undeclared":    {vars, map[string]Input{"name": name, "x": name}, "none"},
		"not read":      {vars + "x", map[string]Input{"name": name}, "none"},
	} {
		if got := list(c.src, Options{Fleet: &Fleet{Host: "web-1", Values: c.values}}); got != c.want {
			t.Errorf("%s: %s, want %s", what, got, c.want)
		}
	}
	if got, want := list(vars, Options{Vars: map[string]string{"name": "x"}}), "name cty.StringVal(\"x\") .:0\nport cty.NumberIntVal(80) main.hcl:3\n"; got != want {
		t.Errorf("without a fleet: %s, want %s", got, want)
	}
}

// fleetOf is what a fleet file with two hosts gives the config of web-1. There
// is something wrong with db-1.
func fleetOf(t *testing.T) *Fleet {
	t.Helper()
	host := func(name, ip string, groups ...string) cty.Value {
		all := []cty.Value{cty.StringVal("all")}
		for _, g := range groups {
			all = append(all, cty.StringVal(g))
		}
		vars := map[string]cty.Value{"ip": cty.StringVal(ip)}
		if name == "db-1" { // so that the hosts have different types
			vars["port"] = cty.NumberIntVal(5432)
		}
		return cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(name), "groups": cty.ListVal(all), "vars": cty.ObjectVal(vars)})
	}
	web, db := host("web-1", "10.0.0.1", "web"), host("db-1", "10.0.0.2", "db")
	hosts := cty.ObjectVal(map[string]cty.Value{"web-1": web, "db-1": db})
	return &Fleet{Host: "web-1", Object: cty.ObjectVal(map[string]cty.Value{
		"hosts": hosts,
		"groups": cty.ObjectVal(map[string]cty.Value{
			"all": hosts, "web": cty.ObjectVal(map[string]cty.Value{"web-1": web}), "db": cty.ObjectVal(map[string]cty.Value{"db-1": db}), "empty": cty.EmptyObjectVal,
		}),
		"host": web,
	})}
}

// What a config makes of the hosts of a fleet, and that nothing in it depends on
// anything else because of that.
func TestReadingTheFleet(t *testing.T) {
	const peer = "module \"peer\" {\n source = \"./peer\"\n peers = fleet.hosts\n}\n"
	files := map[string]string{
		"config/main.hcl": `
locals { ips = [for h in fleet.hosts : h.vars.ip] }
file "host" {
  for_each = fleet.hosts
  path     = "/${each.key}"
  content  = "${each.value.name} ${join(",", each.value.groups)} ${each.value.vars.ip}"
}
file "web" {
  for_each = fleet.groups.web
  path     = "/web/${each.key}"
  content  = each.value.vars.ip
}
file "none" {
  for_each = fleet.groups.empty
  path     = "/none/${each.key}"
  content  = ""
}
file "all" {
  path    = "/all"
  content = "${join(",", local.ips)} ${join(",", [for name, h in fleet.groups["db"] : "${name}:${h.vars.port}"])} ${length(keys(fleet.groups.all))}"
}
file "this" {
  when    = contains(fleet.host.groups, "web")
  path    = "/this"
  content = "${fleet.host.name} ${fleet["host"].vars.ip} ${fleet.hosts["db-1"].name}"
}
file "not" {
  when    = contains(fleet.host.groups, "db")
  path    = "/not"
  content = ""
}
` + peer,
		"config/peer/main.hcl": "variable \"peers\" {}\nfile \"peers\" {\n path = \"/peers\"\n content = join(\",\", keys(var.peers))\n}",
	}
	dir := write(t, files)
	g, err := load(t, Options{Dirs: []string{filepath.Join(dir, "config")}, Facts: testFacts, Fleet: fleetOf(t)})
	if err != "" {
		t.Fatal(err)
	}
	want := map[string]string{
		`file.host["web-1"]`: "web-1 all,web 10.0.0.1", `file.host["db-1"]`: "db-1 all,db 10.0.0.2", `file.web["web-1"]`: "10.0.0.1",
		"file.all": "10.0.0.2,10.0.0.1 db-1:5432 2", "file.this": "web-1 10.0.0.1 db-1", "module.peer.file.peers": "db-1,web-1",
	}
	for addr, content := range want {
		if got := spec(t, g, addr)["content"]; got != content {
			t.Errorf("%s: %v, want %s", addr, got, content)
		}
	}
	if len(g.Resources) != len(want) {
		t.Errorf("%v", addresses(g))
	}
	same(t, "dependencies", edges(g), nil)
}

// Where fleet cannot be read, and what is known of it where it is only checked.
func TestReferencesToTheFleet(t *testing.T) {
	const (
		noFleet  = "fleet is known only in a run with a fleet file, given with -f"
		inModule = "fleet cannot be used in a module: pass what it needs in from the call, such as peers = fleet.hosts"
		call     = "module \"m\" {\n source = \"./m\"\n"
	)
	file := func(content string) string { return "file \"a\" {\n path = \"/a\"\n content = " + content + "\n}\n" }
	never := "file \"a\" {\n when = false\n path = \"/a\"\n content = fleet.host.name\n}\n"
	for what, c := range map[string]struct {
		config, module string
		// What is wrong in a run and when checking, both without a fleet file,
		// and in a run with one.
		run, checked, fleet string
	}{
		"read":              {file("fleet.host.name"), "", "config/main.hcl:3,12-27: " + noFleet, "", ""},
		"for_each":          {"file \"a\" {\n for_each = fleet.hosts\n path = \"/${each.key}\"\n content = each.value.vars.ip\n}", "", "config/main.hcl:2,13-24: " + noFleet, "", ""},
		"in a disabled one": {never, "", "config/main.hcl:4,12-27: " + noFleet, "", ""},
		"in a local":        {"locals { x = fleet.groups.web }", "", "config/main.hcl:1,14-30: " + noFleet, "", ""},
		"in an output":      {"output \"x\" { value = fleet }", "", "config/main.hcl:1,22-27: " + noFleet, "", ""},
		"misspelt":          {file("jsonencode(fleet.hsots)"), "", noFleet, "config/main.hcl:3,28-34: Unsupported attribute", "config/main.hcl:3,28-34: Unsupported attribute"},
		"misspelt host":     {file("fleet.host.nmae"), "", noFleet, "config/main.hcl:3,22-27: Unsupported attribute", "config/main.hcl:3,22-27: Unsupported attribute"},
		"no such group":     {file("jsonencode(fleet.groups.wbe)"), "", noFleet, "", "config/main.hcl:3,35-39: Unsupported attribute"},
		"another fleet":     {file(`join(",", [for fleet in ["x"] : fleet])`), "", "", "", ""},
		"in a module":       {call + "}", file("fleet.host.name"), "config/m/main.hcl:3,12-27: " + inModule, "config/m/main.hcl:3,12-27: " + inModule, "config/m/main.hcl:3,12-27: " + inModule},
		"disabled there":    {call + "}", never, "config/m/main.hcl:4,12-27: " + inModule, "config/m/main.hcl:4,12-27: " + inModule, "config/m/main.hcl:4,12-27: " + inModule},
		"in its disabled call": {call + " when = false\n}", file("fleet.host.name"),
			"config/m/main.hcl:3,12-27: " + inModule, "config/m/main.hcl:3,12-27: " + inModule, "config/m/main.hcl:3,12-27: " + inModule},
		"passed to a module": {call + " peers = fleet.hosts\n}", "variable \"peers\" {}\n" + file("jsonencode(var.peers)"), "config/main.hcl:3,10-21: " + noFleet, "", ""},
	} {
		files := map[string]string{"config/main.hcl": c.config, "config/m/main.hcl": c.module}
		for _, run := range []struct {
			opts Options
			want string
		}{{Options{Facts: testFacts}, c.run}, {Options{}, c.checked}, {Options{Facts: testFacts, Fleet: fleetOf(t)}, c.fleet}, {Options{Fleet: fleetOf(t)}, c.fleet}} {
			got := failed(t, files, run.opts)
			if !strings.Contains(got, run.want) || run.want == "" && got != "" || strings.Contains(got, "\n") {
				t.Errorf("%s, run %v, fleet %v: %q, want only %q", what, run.opts.Facts != nil, run.opts.Fleet != nil, got, run.want)
			}
		}
	}
}

// What is wrong with a host is an error of a config that can read its values.
func TestErrorsOfTheFleet(t *testing.T) {
	for expr, reads := range map[string]bool{
		`fleet.host.vars.ip`:                                   false,
		`fleet["host"].vars["ip"]`:                             false,
		`jsonencode(fleet.host)`:                               false,
		`join(",", keys(fleet.groups.web))`:                    false,
		`join(",", keys(fleet.groups["web"]))`:                 false,
		`join(",", keys(fleet.groups.empty))`:                  false,
		`join(",", keys(fleet.groups.db))`:                     true,
		`join(",", keys(fleet.groups.all))`:                    true,
		`join(",", [for g in ["web"] : fleet.groups[g].name])`: true, // it can be any
		`join(",", keys(fleet.groups))`:                        true,
		`join(",", [for p in ["hosts"] : keys(fleet[p])[0]])`:  true,
		`fleet.hosts["web-1"].name`:                            true,
		`join(",", keys(fleet))`:                               true,
	} {
		dir := write(t, map[string]string{"main.hcl": "file \"a\" {\n path = \"/a\"\n content = " + expr + "\n}\noutput \"again\" { value = " + expr + "}"})
		fleet := fleetOf(t)
		wrong := hcl.Diagnostics{errDiag("db-1 is wrong", nil)}
		fleet.Errors = map[string]hcl.Diagnostics{"all": wrong, "db": wrong}
		for _, facts := range []Options{{Facts: testFacts}, {}} {
			facts.Fleet = fleet
			want := ""
			if reads {
				want = "<nil>: db-1 is wrong; "
			}
			if got := diags(t, dir, facts); got != want {
				t.Errorf("%s: %q, want %q", expr, got, want)
			}
		}
	}
}

func TestLocals(t *testing.T) {
	fns := Functions(t.TempDir(), true)
	read := func(src string) (map[string]cty.Value, string) {
		t.Helper()
		f, diags := hclsyntax.ParseConfig([]byte(src), "fleet.hcl", hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		content, diags := f.Body.Content(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "locals"}}})
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		values, diags := Locals(f, content.Blocks, fns)
		var msgs []string
		for _, d := range diags {
			msgs = append(msgs, d.Error())
		}
		return values, strings.Join(msgs, "\n")
	}
	got, err := read("locals {\n a = \"${local.b}!\"\n}\nlocals {\n b = upper(local.c)\n c = \"x\"\n}")
	if err != "" || len(got) != 3 || got["a"] != cty.StringVal("X!") {
		t.Errorf("%v %s", got, err)
	}
	if got, err := read(""); err != "" || got == nil || len(got) != 0 {
		t.Errorf("no locals: %v %s", got, err)
	}
	// The marks of what the functions return stay, known or not.
	const mark = "from the environment"
	fns["marked"] = function.New(&function.Spec{
		VarParam: &function.Parameter{Name: "x", Type: cty.String},
		Type:     function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if len(args) == 0 {
				return cty.UnknownVal(cty.String).Mark(mark), nil
			}
			return args[0].Mark(mark), nil
		},
	})
	got, err = read("locals {\n a = [\"x\", marked(\"y\")]\n b = local.a\n c = marked()\n d = { x = local.c }\n e = [\"z\"]\n}")
	if err != "" {
		t.Fatal(err)
	}
	for name, marked := range map[string]cty.Value{"a": got["a"].Index(cty.NumberIntVal(1)), "b": got["b"].Index(cty.NumberIntVal(1)), "c": got["c"], "d": got["d"].GetAttr("x")} {
		if !marked.HasMark(mark) || marked.IsKnown() != (name < "c") {
			t.Errorf("%s: %#v", name, got[name])
		}
	}
	if got["e"].ContainsMarked() || got["a"].Index(cty.NumberIntVal(0)).IsMarked() {
		t.Errorf("%#v", got)
	}
	for src, want := range map[string]string{
		"locals {\n a = local.b\n b = local.a\n}":       "fleet.hcl:2,2-13: local reference cycle: [local.a local.b local.a]",
		"locals {\n a = local.x\n}":                     `fleet.hcl:2,6-13: reference to undeclared local "x"`,
		"locals {\n a = 1\n}\nlocals {\n a = 2\n}":      `fleet.hcl:5,2-7: local "a" is already declared at fleet.hcl:2,2-7`,
		"locals {\n a = upper(\"x\", \"y\")\n b = 1\n}": "fleet.hcl:2,",
	} {
		if got, err := read(src); got != nil || !strings.HasPrefix(err, want) {
			t.Errorf("%q: %v %q, want %q", src, got, err, want)
		}
	}
}

// A mark that a function in a template sets stays on the text, also when that is
// not known.
func TestTemplateKeepsMarks(t *testing.T) {
	const mark = "from the environment"
	dir := write(t, map[string]string{"x.tmpl": `x ${env("X")}`})
	for _, v := range []cty.Value{cty.StringVal("a"), cty.UnknownVal(cty.String)} {
		fns := Functions(dir, true)
		fns["env"] = function.New(&function.Spec{
			Params: []function.Parameter{{Name: "name", Type: cty.String}},
			Type:   function.StaticReturnType(cty.String),
			Impl:   func([]cty.Value, cty.Type) (cty.Value, error) { return v.Mark(mark), nil },
		})
		out, err := fns["templatefile"].Call([]cty.Value{cty.StringVal("x.tmpl"), cty.EmptyObjectVal})
		if err != nil || !out.HasMark(mark) || out.IsKnown() != v.IsKnown() {
			t.Errorf("%#v: %#v %v", v, out, err)
		}
	}
}
