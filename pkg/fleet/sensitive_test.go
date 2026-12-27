package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

const hunter = "hunter2-Secret"

// A value of the fleet file that is sensitive is so in the config that is given
// it, and in the one of another host that reads it.
func TestSensitive(t *testing.T) {
	t.Setenv("TOKEN", hunter)
	write(t, map[string]string{
		"key":           hunter + "\n",
		"web/main.hcl":  "variable \"token\" {}\nvariable \"o\" { default = {} }\nfile \"x\" {\n path = \"/x\"\n content = var.token\n}\nfile \"o\" {\n path = \"/o\"\n content = jsonencode(var.o)\n}\n",
		"peer/main.hcl": "file \"y\" {\n path = \"/y\"\n content = \"t=${fleet.hosts[\"web-1\"].vars.token}\"\n}\nfile \"z\" {\n path = \"/z\"\n content = join(\",\", keys(fleet.hosts))\n}\n",
	})
	for name, c := range map[string]struct {
		token     string
		sensitive bool
		shown     string // by tend hosts
		clear     string // and with --show-sensitive
	}{
		"literal":       {`sensitive("` + hunter + `")`, true, "(sensitive)", `"` + hunter + `"`},
		"file":          {`sensitive(trimspace(file("key")))`, true, "(sensitive)", `"` + hunter + `"`},
		"file, trimmed": {`trimspace(sensitive(file("key")))`, true, "(sensitive)", `"` + hunter + `"`},
		"local":         {`local.token`, true, "(sensitive)", `"` + hunter + `"`},
		"in a text":     {`"a ${local.token}"`, true, "(sensitive)", `"a ` + hunter + `"`},
		"environment":   {`sensitive(env("TOKEN"))`, true, "(sensitive)", `"` + hunter + `"`},
		"only env":      {`env("TOKEN")`, false, "(from the environment)", "(from the environment)"},
		"plain":         {`"x"`, false, `"x"`, `"x"`},
	} {
		f := loaded(t, "locals {\n token = sensitive(\""+hunter+"\")\n}\nhost \"web-1\" {\n config = [\"./web\"]\n vars = { token = "+c.token+", o = { a = "+c.token+", b = \"b\" } }\n}\nhost \"peer\" {\n config = [\"./peer\"]\n}\n")
		v := f.Hosts[0].Values["token"]
		if v.Sensitive != c.sensitive || v.String() != c.shown || v.Clear() != c.clear {
			t.Errorf("%s: %t %s %s", name, v.Sensitive, v, v.Clear())
		}
		for i, addresses := range [][]string{{"file.x", "file.o"}, {"file.y"}} {
			res, diags := f.Hosts[i].Config(testFacts, nil)
			if diags.HasErrors() {
				t.Fatal(printed(t, res, diags))
			}
			for _, r := range res.Graph.Resources {
				want := c.sensitive && slices.Contains(addresses, r.Address())
				if slices.Contains(r.Sensitive, "content") != want {
					t.Errorf("%s: %s: %v, want %t", name, r.Address(), r.Sensitive, want)
				}
				if want && secret.New(append(secret.Of(r.Spec, r.Sensitive), r.Secrets...)...).Hide(hunter) != secret.Shown {
					t.Errorf("%s: %s: its secret is not known", name, r.Address())
				}
			}
		}
	}
}

func TestSensitiveWhereTendPrints(t *testing.T) {
	write(t, map[string]string{hunter + "/main.hcl": "", "web/main.hcl": ""})
	for src, want := range map[string]string{
		"hosts {\n for_each = [local.s]\n}":                                      "a key is sensitive",
		"hosts {\n for_each = { (local.s) = 1 }\n}":                              "a key is sensitive",
		"host \"a\" {\n groups = [local.s]\n}":                                   "groups is sensitive",
		"host \"a\" {\n config = [\"./${local.s}\"]\n}":                          "config is sensitive",
		"host \"a\" {\n vars = { (local.s) = 1 }\n}":                             "the name of a variable is sensitive",
		"host \"a\" {\n vars = { a = file(local.s) }\n}":                         "an argument is sensitive",
		"host \"a\" {\n vars = { a = [for x in toset([local.s]) : file(x)] }\n}": "details are not shown",
		"host \"a\" {\n vars = { a = local.s + 1 }\n}":                           "details are not shown",
		"host \"a\" {\n vars = { a = jsondecode(sensitive(\"{h2x\")) }\n}":       "an argument is sensitive",

		"host \"a\" {\n vars = { (local.s) = 1, (local.s) = 2 }\n}":                       "this key is the same as the one at",
		"locals {\n a = sensitive({ \"" + hunter + "\" = 1, \"" + hunter + "\" = 2 })\n}": "this key is the same as the one at",
	} {
		_, got := load(t, "locals {\n s = sensitive(\""+hunter+"\")\n}\n"+src)
		if !strings.Contains(got, want) || strings.Contains(got, hunter) || strings.Contains(got, "h2x") {
			t.Errorf("%s:\n%s", src, got)
		}
	}
	// Values of a map of hosts can be: its keys are the names.
	f := loaded(t, "hosts {\n for_each = { a = sensitive(\""+hunter+"\") }\n vars = { s = each.value }\n config = [\"./web\"]\n}")
	if v := f.Hosts[0].Values["s"]; !v.Sensitive {
		t.Errorf("%#v", v)
	}
	// Groups that disagree are told without the value, and a value that one of
	// them marks is marked.
	const groups = "group \"x\" { vars = { a = sensitive(\"%s\") } }\ngroup \"y\" { vars = { a = \"%s\" } }\nhost \"a\" {\n groups = [\"y\", \"x\"]\n config = [\"./web\"]\n}"
	res, diags := loaded(t, fmt.Sprintf(groups, hunter, "other")).Hosts[0].Config(testFacts, nil)
	if got := printed(t, res, diags); !strings.Contains(got, "(sensitive)") || strings.Contains(got, hunter) {
		t.Error(got)
	}
	if v := loaded(t, fmt.Sprintf(groups, hunter, hunter)).Hosts[0].Values["a"]; !v.Sensitive {
		t.Errorf("%#v", v)
	}
}

// A value for a variable that only the config marks is as one that the fleet file
// marks: also when the config has an error, and in what another host reads.
func TestSensitiveByConfig(t *testing.T) {
	write(t, map[string]string{
		"db/main.hcl":     "variable \"pw\" {\n sensitive = true\n}\nvariable \"plain\" { default = 1 }\nfile \"x\" {\n path = \"/x\"\n content = fleet.host.vars.pw\n}",
		"web/main.hcl":    "file \"x\" {\n path = \"/x\"\n content = fleet.hosts[\"db-1\"].vars.pw\n}\nfile \"y\" {\n path = \"/y\"\n content = \"${fleet.groups.g[\"db-1\"].vars.plain}\"\n}",
		"lacks/main.hcl":  "variable \"pw\" { sensitive = true }\nvariable \"other\" {}",
		"broken/main.hcl": "variable \"pw\" {\n sensitive = true\n}\nfile \"x\" {{",
	})
	const db = "group \"g\" { vars = { pw = \"" + hunter + "\", plain = 2 } }\nhost \"db-1\" {\n config = [\"./db\"]\n groups = [\"g\"]\n}\nhost \"web-1\" { config = [\"./web\"] }\n"
	for i, h := range loaded(t, db).Hosts {
		res, diags := h.Config(testFacts, nil)
		if diags.HasErrors() {
			t.Fatal(printed(t, res, diags))
		}
		for _, r := range res.Graph.Resources {
			if got, want := slices.Contains(r.Sensitive, "content"), r.Name == "x"; got != want {
				t.Errorf("host %d: %s: %v", i, r.Address(), r.Sensitive)
			}
		}
		if v := h.Values["pw"]; i == 0 && (v.String() != "(sensitive)" || h.Values["plain"].String() != "2") {
			t.Errorf("%v", h.Values)
		}
	}
	for _, dir := range []string{"lacks", "broken"} {
		h := loaded(t, "host \"a\" {\n config = [\"./"+dir+"\"]\n vars = { pw = \""+hunter+"\" }\n}").Hosts[0]
		res, diags := h.Config(testFacts, nil)
		if got := printed(t, res, diags); !diags.HasErrors() || strings.Contains(got, hunter) || h.Values["pw"].String() != "(sensitive)" {
			t.Errorf("%s: %s, %s", dir, h.Values["pw"], got)
		}
	}
	h := loaded(t, "group \"x\" { vars = { pw = \""+hunter+"\" } }\ngroup \"y\" { vars = { pw = \"hunter3\" } }\nhost \"a\" {\n groups = [\"y\", \"x\"]\n config = [\"./db\"]\n}").Hosts[0]
	res, diags := h.Config(testFacts, nil)
	if got := printed(t, res, diags); !strings.Contains(got, "from two groups") || strings.Contains(got, "hunter") {
		t.Error(got)
	}
}

// What a config says about a value of the fleet file does not show it.
func TestSensitiveInErrorsOfConfigs(t *testing.T) {
	write(t, map[string]string{
		"type/main.hcl":  "variable \"a\" {\n type = number\n}",
		"key/main.hcl":   "variable \"a\" {\n type = map(object({ port = number }))\n}",
		"path/main.hcl":  "variable \"a\" {}\nfile \"x\" {\n path = var.a\n content = \"\"\n}",
		"other/main.hcl": "variable \"a\" { default = \"\" }\nfile \"x\" {\n path = \"/x\"\n content = file(fleet.host.vars.a)\n}",
	})
	for _, c := range []struct{ dir, value string }{
		{"type", `sensitive("` + hunter + `")`},
		{"key", `sensitive({ "` + hunter + `" = { port = "many" } })`},
		{"path", `sensitive("` + hunter + `")`},
		{"other", `sensitive("` + hunter + `")`},
	} {
		f := loaded(t, "host \"web-1\" {\n config = [\"./"+c.dir+"\"]\n vars = { a = "+c.value+" }\n}")
		res, diags := f.Hosts[0].Config(testFacts, nil)
		if got := printed(t, res, diags); !diags.HasErrors() || strings.Contains(got, hunter) {
			t.Errorf("%s: %s", c.dir, got)
		}
	}
}

// How a host is reached can be sensitive too, and ssh quotes what it is given.
func TestSensitiveDestination(t *testing.T) {
	t.Setenv("DEST", "me@"+hunter)
	for src, want := range map[string]struct{ shown, clear, err string }{
		"ssh = sensitive(\"me@" + hunter + "\")":         {"(sensitive)", "me@" + hunter, "ssh (sensitive): no (sensitive)"},
		"ssh = sensitive(\"ssh://me@" + hunter + ":2\")": {"(sensitive)", "ssh://me@" + hunter + ":2", "ssh (sensitive): no (sensitive)"},
		"ssh = env(\"DEST\")":                            {"(from the environment)", "(from the environment)", "ssh (sensitive): no (sensitive)"},
		"container = sensitive(\"" + hunter + "\")":      {"(sensitive)", "container " + hunter, "ssh me@(sensitive): no (sensitive)"},
		"sudo_password = sensitive(\"" + hunter + "\")":  {"web-1", "web-1", "ssh me@(sensitive): no (sensitive)"},
		"sudo_password = sensitive(\"\")":                {"web-1", "web-1", "ssh me@" + hunter + ": no " + hunter},
	} {
		write(t, map[string]string{"web/main.hcl": ""})
		h := loaded(t, "host \"web-1\" {\n config = [\"./web\"]\n "+src+"\n}").Hosts[0]
		if got := h.Reached(false); got != want.shown {
			t.Errorf("%s: reached %s", src, got)
		}
		if got := h.Reached(true); got != want.clear {
			t.Errorf("%s: reached %s", src, got)
		}
		if got := h.Hide(errors.New("ssh me@" + hunter + ": no " + hunter)); got.Error() != want.err {
			t.Errorf("%s: %s", src, got)
		}
	}
	// ssh writes a host in lower case.
	h := loaded(t, "host \"web-1\" {\n config = [\"./web\"]\n ssh = sensitive(\"me@Hunter2.Example\")\n}").Hosts[0]
	if got := h.Hide(errors.New("ssh hunter2.example: no")).Error(); got != "ssh (sensitive): no" {
		t.Error(got)
	}
	// What ssh writes is hidden when an option is, and shown when asked for.
	t.Setenv("KEY", "/k")
	for src, hidden := range map[string]bool{
		`ssh_options = ["-p", "2"]`:                   false,
		`ssh_options = ["-i", sensitive("~/.ssh/k")]`: true,
		`ssh_options = ["-i", env("KEY")]`:            true,
		`ssh_options = ["-oHostName=${env("KEY")}"]`:  true,
		`ssh_options = sensitive(["-i", "~/.ssh/k"])`: true,
	} {
		h := loaded(t, "host \"web-1\" {\n config = [\"./web\"]\n ssh = \"me@h\"\n "+src+"\n}").Hosts[0]
		for _, reveal := range []bool{false, true} {
			r, err := h.Target(Options{Reveal: reveal})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.(*target.Remote).HideClient; got != (hidden && !reveal) {
				t.Errorf("%s, reveal %v: hides %v", src, reveal, got)
			}
		}
	}
	// Each phase hides them.
	r, hosts := run(t, 1, Options{})
	r.results[0].Host.secrets = []string{hunter}
	hosts[0].factsErr = errors.New("no " + hunter)
	for name, phase := range map[string]func() []*Result{
		"facts": func() []*Result { return r.Facts(context.Background()) },
		"plan":  func() []*Result { return r.Plan(context.Background()) },
	} {
		if err := phase()[0].Err; err == nil || err.Error() != "no (sensitive)" {
			t.Errorf("%s: %v", name, err)
		}
	}
	hosts[0].factsErr = nil
	r.Plan(context.Background())
	hosts[0].apply = func(context.Context) error { return errors.New("no " + hunter) }
	if err := r.Apply(context.Background(), ignoreEvent, ignoreDone)[0].Err; err == nil || err.Error() != "no (sensitive)" {
		t.Errorf("apply: %v", err)
	}
}

// shapes are sensitive values with hunter in them, marked as a whole and inside.
var shapes = []string{
	`sensitive("` + hunter + `")`,
	`sensitive({ id = "` + hunter + `" })`,
	`sensitive({ "` + hunter + `" = "a" })`,
	`sensitive({ in = { id = "` + hunter + `" } })`,
	`sensitive(["` + hunter + `"])`,
	`sensitive([{ id = "` + hunter + `" }])`,
	`sensitive(toset(["` + hunter + `"]))`,
	`sensitive(tomap({ id = "` + hunter + `" }))`,
	`{ id = sensitive("` + hunter + `"), in = sensitive({ id = "` + hunter + `" }) }`,
	`[sensitive({ id = "` + hunter + `" })]`,
	`toset([sensitive("` + hunter + `")])`,
}

// around returns a fleet with the hosts a and b, which a group gives value for
// the variable key, and the host c. All have the config directory c.
func around(value string) string {
	return "group \"web\" {\n vars = { key = " + value + " }\n}\nhosts {\n for_each = [\"a\", \"b\"]\n groups = [\"web\"]\n config = [\"./c\"]\n}\nhost \"c\" {\n config = [\"./c\"]\n vars = { key = 1 }\n}"
}

// A sensitive value, whatever its shape, leaves the rest of the fleet object as it
// is: tend prints the names of hosts, and a for_each takes them.
func TestSensitiveValueLeavesNames(t *testing.T) {
	for _, value := range shapes {
		for _, expr := range []string{
			`fleet.groups.web`,
			`{ for n, h in fleet.groups.web : n => n }`,
			`{ for n, h in fleet.groups.web : n => { name = n, key = h.vars.key } }`,
			`{ for n, h in fleet.hosts : n => n if n != "c" && contains(h.groups, "web") }`,
			`{ for h in fleet.groups.web : h.name => h.vars.key }`,
			`toset([for n, h in fleet.groups.web : n])`,
			`values(fleet.groups.web)[*].name`,
			`keys(fleet.groups.web)`,
			`setsubtract(keys(fleet.hosts), ["c"])`,
			`split(" ", trimspace("%{ for n, h in fleet.groups.web }${n} %{ endfor }"))`,
			`flatten([for g, hosts in fleet.groups : [for n, h in hosts : n] if g == "web"])`,
			`flatten([for g, hosts in fleet.groups : keys(hosts) if g != "all"])`,
			`length(keys(fleet.groups.web)) == 2 ? fleet.groups.web : {}`,
			`lookup(fleet.groups, "web", {})`,
			// A name takes a host out of the object.
			`{ for n, h in fleet.groups.web : n => fleet.hosts[n].vars.key }`,
			`[for h in fleet.groups.web : fleet.hosts[h.name].name]`,
			`[for n in keys(fleet.groups.web) : fleet.hosts[n].name]`,
		} {
			write(t, map[string]string{"c/main.hcl": "variable \"key\" {}\nfile \"x\" {\n for_each = " + expr + "\n when = fleet.hosts[each.key].name == each.key\n path = \"/tmp/${each.key}\"\n content = fleet.hosts[each.key].name\n}\n"})
			for _, known := range []*facts.Facts{testFacts, nil} { // nil as for tend validate
				res, diags := loaded(t, around(value)).Hosts[0].Config(known, nil)
				if diags.HasErrors() {
					t.Errorf("%s, for_each = %s:\n%s", value, expr, printed(t, res, diags))
					continue
				}
				var got []string
				for _, r := range res.Graph.Resources {
					if got = append(got, r.Address()); r.Sensitive != nil || r.Secrets != nil {
						t.Errorf("%s, for_each = %s: %s: %v %q", value, expr, r.Address(), r.Sensitive, r.Secrets)
					}
				}
				if slices.Sort(got); !slices.Equal(got, []string{`file.x["a"]`, `file.x["b"]`}) {
					t.Errorf("%s, for_each = %s: %v", value, expr, got)
				}
			}
		}
	}
}

// And it is hidden wherever it comes out itself, on the host that is given it and
// on another.
func TestSensitiveValueOfAnyShape(t *testing.T) {
	for _, value := range shapes {
		for _, expr := range []string{
			`jsonencode(fleet.hosts.a.vars.key)`,
			`jsonencode(fleet.hosts)`,
			`jsonencode(fleet.groups)`,
			`jsonencode([for n, h in fleet.hosts : h])`,
			`jsonencode({ for n, h in fleet.groups.web : n => { (n) = h.vars.key } })`,
			`join(" ", [for n, h in fleet.hosts : "${n} ${jsonencode(h)}"])`,
			`join(" ", [for n in keys(fleet.groups.web) : "${n} ${jsonencode(fleet.hosts[n].vars.key)}"])`,
			`"%{ for n, h in fleet.hosts }${n} ${jsonencode(h.vars)} %{ endfor }"`,
			`templatefile("t", { hosts = fleet.hosts })`,
			`format("%v", fleet.hosts.b)`,
		} {
			write(t, map[string]string{"c/main.hcl": "variable \"key\" {}\nfile \"x\" {\n path = \"/x\"\n content = " + expr + "\n}\n",
				"c/t": "%{ for n, h in hosts }${n} ${jsonencode(h.vars.key)} %{ endfor }"})
			f := loaded(t, around(value))
			if v := f.Hosts[0].Values["key"]; v.String() != secret.Shown || !strings.Contains(v.Clear(), hunter) {
				t.Errorf("%s: tend hosts shows %s, and %s", value, v, v.Clear())
			}
			for _, h := range []*Host{f.Hosts[0], f.Hosts[2]} {
				res, diags := h.Config(testFacts, nil)
				if diags.HasErrors() {
					t.Fatal(printed(t, res, diags))
				}
				r := res.Graph.Resources[0]
				if texts := append(secret.Of(r.Spec, r.Sensitive), r.Secrets...); !slices.Equal(r.Sensitive, []string{"content"}) || !slices.Contains(r.Secrets, hunter) || strings.Contains(secret.New(texts...).Hide(string(r.Spec)), hunter) {
					t.Errorf("%s in %s on %s: %v %q", value, expr, h.Name, r.Sensitive, r.Secrets)
				}
			}
		}
		for expr, want := range map[string]string{
			`{ for n, h in fleet.groups.web : jsonencode(h.vars.key) => n... }`:                      "a key is sensitive",
			`[for n, h in fleet.groups.web : "${n} ${jsonencode(h.vars.key)}"]`:                      "a key is sensitive",
			`{ for n, h in fleet.groups.web : n => file(jsonencode(h.vars.key)) }`:                   "an argument is sensitive",
			`{ for n, h in fleet.groups.web : n => jsonencode(h.vars.key) + 1 }`:                     "details are not shown",
			`{ for n, h in fleet.groups.web : n => { a = 1 }[jsonencode(fleet.hosts[n].vars.key)] }`: "details are not shown",
		} {
			write(t, map[string]string{"c/main.hcl": "variable \"key\" {}\nfile \"x\" {\n for_each = " + expr + "\n path = \"/x\"\n content = \"\"\n}\n"})
			res, diags := loaded(t, around(value)).Hosts[0].Config(testFacts, nil)
			if got := printed(t, res, diags); !strings.Contains(got, want) || strings.Contains(got, hunter) {
				t.Errorf("%s, for_each = %s:\n%s", value, expr, got)
			}
		}
		// Groups that disagree.
		write(t, map[string]string{"c/main.hcl": "variable \"key\" {}\n"})
		res, diags := loaded(t, "group \"y\" { vars = { key = 2 } }\n"+strings.Replace(around(value), `["web"]`, `["web", "y"]`, 1)).Hosts[0].Config(testFacts, nil)
		if got := printed(t, res, diags); !strings.Contains(got, secret.Shown) || strings.Contains(got, hunter) {
			t.Errorf("%s: %s", value, got)
		}
	}
}

// The same for what hosts get from a for_each with sensitive values, in a module
// that is given all hosts.
func TestSensitiveEachValueInModule(t *testing.T) {
	write(t, map[string]string{
		"c/main.hcl": "variable \"key\" {}\nmodule \"m\" {\n source = \"../m\"\n hosts = fleet.hosts\n}\n",
		"m/main.hcl": `variable "hosts" {}
file "x" {
  for_each = { for n, h in var.hosts : n => var.hosts[n].vars.key }
  path     = "/tmp/${each.key}"
  content  = "%{ for k, v in each.value }${k} ${v}%{ endfor }"
}
`})
	f := loaded(t, `hosts {
  for_each = { a = sensitive({ secretName99 = "`+hunter+`" }), b = { plain = sensitive("`+hunter+`") } }
  config   = ["./c"]
  vars     = { key = each.value }
}`)
	for _, h := range f.Hosts {
		if v := h.Values["key"]; v.String() != secret.Shown {
			t.Errorf("tend hosts shows %s", v)
		}
		res, diags := h.Config(testFacts, nil)
		if diags.HasErrors() {
			t.Fatal(printed(t, res, diags))
		}
		got := map[string]string{}
		for _, r := range res.Graph.Resources {
			got[r.Address()] = secret.New(r.Secrets...).Hide(string(r.Spec))
			if !slices.Equal(r.Sensitive, []string{"content"}) {
				t.Errorf("%s: %v", r.Address(), r.Sensitive)
			}
		}
		a, b := got[`module.m.file.x["a"]`], got[`module.m.file.x["b"]`]
		if len(got) != 2 || !strings.Contains(a, `"/tmp/a"`) || !strings.Contains(a, `"(sensitive) (sensitive)"`) || !strings.Contains(b, `"plain (sensitive)"`) {
			t.Errorf("%s: %q", h.Name, got)
		}
	}
}
