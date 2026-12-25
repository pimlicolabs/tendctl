package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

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
