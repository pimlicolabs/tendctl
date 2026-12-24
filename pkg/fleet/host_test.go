package fleet

import (
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

func TestTarget(t *testing.T) {
	t.Setenv("SET", "s3cret")
	t.Setenv("EMPTY", "")
	t.Setenv("UNSET", "")
	os.Unsetenv("UNSET")
	t.Setenv("NONE", "")
	os.Unsetenv("NONE")
	write(t, map[string]string{"base/main.hcl": ""})
	// How a host is reached, its ssh options and its password, or the error.
	for attrs, c := range map[string]struct{ reached, want string }{
		``:                                {"web-1", "ssh web-1 [-v] fallback"},
		`ssh = "deploy@203.0.113.11"`:     {"deploy@203.0.113.11", "ssh deploy@203.0.113.11 [-v] fallback"},
		`container = "c"`:                 {"container c", "container c"},
		`ssh_options = ["-p", 2222]`:      {"web-1", "ssh web-1 [-p 2222 -v] fallback"},
		`sudo_password = env("SET")`:      {"web-1", "ssh web-1 [-v] s3cret"},
		`sudo_password = ""`:              {"web-1", "ssh web-1 [-v] "},
		`sudo_password = null`:            {"web-1", "ssh web-1 [-v] fallback"},
		`ssh = "deploy@${env("SET")}"`:    {"(from the environment)", "ssh deploy@s3cret [-v] fallback"},
		`ssh = env("UNSET")`:              {"(from the environment)", "fleet.hcl:3: ssh needs the environment variable UNSET, which is not set"},
		`container = env("UNSET")`:        {"(from the environment)", "fleet.hcl:3: container needs the environment variable UNSET, which is not set"},
		`ssh = { a = "b" }[env("UNSET")]`: {"(from the environment)", "fleet.hcl:3: ssh needs an environment variable that is not set"},
		`ssh_options = [env("UNSET")]`:    {"web-1", "fleet.hcl:3: ssh_options needs the environment variable UNSET, which is not set"},
		`sudo_password = env("UNSET")`:    {"web-1", "fleet.hcl:3: sudo_password needs the environment variable UNSET, which is not set"},
		`ssh = env("EMPTY")`:              {"(from the environment)", "fleet.hcl:3: ssh is empty"},
		`container = env("EMPTY")`:        {"(from the environment)", "fleet.hcl:3: container is empty"},

		`ssh = "${env("UNSET")}${env("SET")}${env("NONE")}"`:    {"(from the environment)", "fleet.hcl:3: ssh needs the environment variables NONE, UNSET, which are not set"},
		"ssh = env(\"UNSET\")\n sudo_password = env(\"UNSET\")": {"(from the environment)", "fleet.hcl:3: ssh needs the environment variable UNSET, which is not set; fleet.hcl:4: sudo_password needs the environment variable UNSET, which is not set"},
	} {
		f := loaded(t, "host \"web-1\" {\n config = [\"./base\"]\n "+attrs+"\n}\nhost \"web-2\" {\n config = [\"./base\"]\n}")
		binary := func(goos, goarch string) (string, error) { return goos + "-" + goarch, nil }
		o := Options{Binary: binary, Providers: target.Providers{"acme": nil}, SSHOptions: []string{"-v"}, SudoPassword: "fallback"}
		got := ""
		if at, err := f.Hosts[0].Target(o); err != nil {
			got = err.Error()
		} else {
			r := at.(*target.Remote)
			if !maps.Equal(r.Providers, o.Providers) {
				t.Errorf("%s: providers %v", attrs, r.Providers)
			}
			if r.Binary == nil {
				t.Errorf("%s: no binary", attrs)
			} else if path, _ := r.Binary("linux", "arm64"); path != "linux-arm64" {
				t.Errorf("%s: binary %s", attrs, path)
			}
			switch tr := r.Transport.(type) {
			case *target.SSH:
				got = "ssh " + tr.Destination + " [" + strings.Join(tr.Options, " ") + "] " + r.SudoPassword
			case *target.Docker:
				got = "container " + tr.Container + r.SudoPassword
			}
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", attrs, got, c.want)
		}
		if got := f.Hosts[0].Reached(); got != c.reached {
			t.Errorf("%s: reached %s, want %s", attrs, got, c.reached)
		}
		if _, err := f.Hosts[1].Target(o); err != nil {
			t.Errorf("%s: the other host: %v", attrs, err)
		}
	}
}

func TestConfig(t *testing.T) {
	t.Setenv("VERSION", "")
	os.Unsetenv("VERSION")
	write(t, map[string]string{
		"base/main.hcl": "variable \"port\" {\n type = number\n}\nvariable \"version\" { default = \"1\" }\nfile \"a\" {\n path = \"/a\"\n content = \"${var.port} ${var.version}\"\n}",
		"web/main.hcl":  "variable \"domain\" { default = \"example.com\" }\nfile \"b\" {\n path = \"/b\"\n content = var.domain\n}",
	})
	f := loaded(t, `host "web-1" {
  config = ["./base", "./web"]
  vars   = { port = 80 }
}
host "web-2" {
  config = ["./base"]
  vars   = {
    port    = 80
    version = env("VERSION")
  }
}
host "web-3" {
  config = ["./base"]
  vars = {
    port = "many"
    prot = 1
  }
}
host "web-4" {
  config = ["./base"]
}`)
	const (
		unset   = "Error: fleet.hcl:9: web-2: vars.version needs the environment variable VERSION, which is not set\n\n"
		wrong   = "Error: fleet.hcl:16: web-3: a value was given for variable \"prot\", which no config declares\n\nError: fleet.hcl:15: web-3: variable \"port\" must be number: a number is required\n\n"
		missing = "Error: web-4: variable \"port\" has no default, and the fleet file gives it no value: set it in vars of the host or of one of its groups\n\n  on base/main.hcl line 1, in variable \"port\":\n   1: variable \"port\" {\n\n"
	)
	for i, c := range []struct{ checked, run string }{{"", ""}, {"", unset}, {wrong, wrong}, {missing, missing}} {
		check := func(want string, fs *facts.Facts) {
			t.Helper()
			res, diags := f.Hosts[i].Config(fs, nil)
			if got := printed(t, res, diags); got != want {
				t.Errorf("%s: %q, want %q", f.Hosts[i].Name, got, want)
			}
			if !diags.HasErrors() && res.Graph == nil {
				t.Errorf("%s: no graph", f.Hosts[i].Name)
			}
		}
		check(c.checked, nil)
		check(c.run, testFacts)
	}
}

// The inputs of a module are checked for a host as they are without a fleet,
// and can come from its values.
func TestConfigWithModules(t *testing.T) {
	write(t, map[string]string{
		"base/main.hcl":        "variable \"port\" {}\nmodule \"site\" {\n source = \"./site\"\n port = var.port\n}",
		"base/site/main.hcl":   "variable \"port\" { type = number }\nfile \"vhost\" {\n path = \"/vhost\"\n content = \"listen ${var.port}\"\n}",
		"misspelt/main.hcl":    "module \"site\" {\n source = \"../base/site\"\n port = 80\n prot = 80\n}",
		"incomplete/main.hcl":  "module \"site\" {\n source = \"../base/site\"\n}",
		"incomplete/other.hcl": "variable \"port\" { default = 1 }",
	})
	f := loaded(t, `host "right" {
  config = ["./base"]
  vars   = { port = "8080" }
}
host "wrong" {
  config = ["./base"]
  vars   = { port = "many" }
}
host "misspelt" { config = ["./misspelt"] }
host "incomplete" { config = ["./incomplete"] }`)
	for i, want := range []string{
		"",
		`Error: variable "port" must be number: a number is required`,
		`Error: module.site has no variable "prot": its variables are port`,
		`Error: module.site must set the variable "port", which has no default`,
	} {
		for _, fs := range []*facts.Facts{testFacts, nil} {
			res, diags := f.Hosts[i].Config(fs, nil)
			got := printed(t, res, diags)
			if !strings.HasPrefix(got, want) || strings.Count(got, "Error: ") != min(i, 1) || want != "" && !strings.Contains(got, "main.hcl line ") {
				t.Errorf("%s: %q, want %q", f.Hosts[i].Name, got, want)
			}
			if i == 0 && (len(res.Graph.Resources) != 1 || !strings.Contains(string(res.Graph.Resources[0].Spec), `"listen 8080"`)) {
				t.Errorf("%s: %+v", f.Hosts[i].Name, res.Graph.Resources)
			}
		}
	}
}

// An error in a config shows the values of the variables in its expression,
// unless they come from a fleet file.
func TestValuesAreNotShown(t *testing.T) {
	const secret = "s3cret"
	t.Setenv("TOKEN", secret)
	const variable = "variable \"token\" {}\n"
	// A module that is the directory of the fleet file reads that as a config.
	write(t, map[string]string{
		"expr/main.hcl":   variable + "file \"a\" {\n path = \"/a\"\n content = \"x${tolist(var.token)}\"\n}",
		"type/main.hcl":   "variable \"token\" {\n type = number\n}",
		"module/main.hcl": variable + "module \"m\" {\n source = \"../\"\n}",
	})
	for _, dir := range []string{"expr", "type", "module"} {
		f := loaded(t, "host \"web-1\" {\n config = [\"./"+dir+"\"]\n vars = { token = env(\"TOKEN\") }\n sudo_password = \"s3cret\"\n}")
		for _, fs := range []*facts.Facts{testFacts, nil} {
			res, diags := f.Hosts[0].Config(fs, nil)
			if got := printed(t, res, diags); !strings.Contains(got, "Error: ") || strings.Contains(got, secret) {
				t.Errorf("%s: %s", dir, got)
			}
		}
	}
}
