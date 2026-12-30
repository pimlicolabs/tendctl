package fleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/provider"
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

		"container = \"c\"\n sudo_password = env(\"UNSET\")":    {"container c", "container c"},
		"container = \"c\"\n sudo_password = env(\"SET\")":      {"container c", "container c"},
		`ssh = "${env("UNSET")}${env("SET")}${env("NONE")}"`:    {"(from the environment)", "fleet.hcl:3: ssh needs the environment variables NONE, UNSET, which are not set"},
		"ssh = env(\"UNSET\")\n sudo_password = env(\"UNSET\")": {"(from the environment)", "fleet.hcl:3: ssh needs the environment variable UNSET, which is not set; fleet.hcl:4: sudo_password needs the environment variable UNSET, which is not set"},
	} {
		f := loaded(t, "host \"web-1\" {\n config = [\"./base\"]\n "+attrs+"\n}\nhost \"web-2\" {\n config = [\"./base\"]\n}")
		binary := func(goos, goarch string) (string, error) { return goos + "-" + goarch, nil }
		o := Options{State: "apps", Binary: binary, Providers: &provider.Releases{}, SSHOptions: []string{"-v"}, SudoPassword: "fallback"}
		got := ""
		if at, err := f.Hosts[0].Target(o); err != nil {
			got = err.Error()
		} else {
			r := at.(*target.Remote)
			if r.State != o.State {
				t.Errorf("%s: state %q", attrs, r.State)
			}
			if r.Providers != o.Providers {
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
		if got := f.Hosts[0].Reached(false); got != c.reached {
			t.Errorf("%s: reached %s, want %s", attrs, got, c.reached)
		}
		if _, err := f.Hosts[1].Target(o); err != nil {
			t.Errorf("%s: the other host: %v", attrs, err)
		}
	}
}

// ssh gets the options of the host, then those of its groups in the order in
// which it names them, then those of all, then those of the command.
func TestSSHOptionsOfGroups(t *testing.T) {
	const secret = "s3cret"
	t.Setenv("SET", secret)
	t.Setenv("UNSET", "")
	os.Unsetenv("UNSET")
	write(t, map[string]string{"base/main.hcl": ""})
	const groups = `group "one" { ssh_options = ["-o", "One=1"] }
group "two" { ssh_options = ["-p", 2] }
group "none" {}
group "null" { ssh_options = null }
group "set" { ssh_options = ["-J", env("SET")] }
group "unset" { ssh_options = ["-J", env("UNSET")] }
group "all" {
  config      = ["./base"]
  ssh_options = ["-F", "ssh_config"]
}
`
	const lacks = "fleet.hcl:6: ssh_options needs the environment variable UNSET, which is not set"
	for attrs, want := range map[string]string{
		``:                          "-F ssh_config -v",
		`ssh_options = ["-p", "1"]`: "-p 1 -F ssh_config -v",
		`ssh_options = []`:          "-F ssh_config -v",
		`groups = ["none", "null"]`: "-F ssh_config -v",
		`groups = ["one"]`:          "-o One=1 -F ssh_config -v",
		`groups = ["one", "two"]`:   "-o One=1 -p 2 -F ssh_config -v",
		`groups = ["two", "one"]`:   "-p 2 -o One=1 -F ssh_config -v",
		"groups = [\"two\", \"one\"]\n ssh_options = [\"-p\", \"1\"]": "-p 1 -p 2 -o One=1 -F ssh_config -v",
		`groups = ["set"]`: "-J s3cret -F ssh_config -v",
		// Only the hosts of the group need it, and of those not a container.
		`groups = ["one", "unset"]`:                             lacks,
		"groups = [\"unset\"]\n ssh_options = [env(\"UNSET\")]": "fleet.hcl:13: ssh_options needs the environment variable UNSET, which is not set; " + lacks,
		"groups = [\"unset\"]\n container = \"c\"":              "container c",
		"container = \"c\"\n ssh_options = [env(\"UNSET\")]":    "container c",
	} {
		// A hosts block takes them as a host block does.
		for _, block := range []string{"host \"a\" {\n", "hosts {\n for_each = [\"a\"]\n"} {
			want := want
			if strings.HasPrefix(block, "hosts") {
				want = strings.Replace(want, "fleet.hcl:13", "fleet.hcl:14", 1) // for_each is a line
			}
			f := loaded(t, groups+block+" "+attrs+"\n}")
			got := ""
			if at, err := f.Hosts[0].Target(Options{SSHOptions: []string{"-v"}}); err != nil {
				got = err.Error()
			} else if ssh, ok := at.(*target.Remote).Transport.(*target.SSH); ok {
				got = strings.Join(ssh.Options, " ")
			} else {
				got = f.Hosts[0].Reached(false)
			}
			if got != want {
				t.Errorf("%s%s: %s, want %s", block, attrs, got, want)
			}
		}
	}
}

// Each host of a hosts block is reached in its own way.
func TestTargetOfMadeHosts(t *testing.T) {
	write(t, map[string]string{"base/main.hcl": "", "hosts.json": `{
		"a": {"ip": "10.0.0.1", "port": 22, "password": "pass-a"},
		"b": {"ip": "10.0.0.2", "port": 2222, "password": null}
	}`})
	f := loaded(t, `hosts {
  for_each      = jsondecode(file("hosts.json"))
  config        = ["./base"]
  ssh           = "root@${each.value.ip}"
  ssh_options   = ["-p", each.value.port]
  sudo_password = each.value.password
}`)
	for i, want := range []string{"root@10.0.0.1 -p 22 pass-a", "root@10.0.0.2 -p 2222 fallback"} {
		at, err := f.Hosts[i].Target(Options{SudoPassword: "fallback"})
		if err != nil {
			t.Fatal(err)
		}
		r := at.(*target.Remote)
		ssh := r.Transport.(*target.SSH)
		if got := ssh.Destination + " " + strings.Join(ssh.Options, " ") + " " + r.SudoPassword; got != want {
			t.Errorf("%s: %s, want %s", f.Hosts[i].Name, got, want)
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
		wrong   = "Error: fleet.hcl:16: web-3: a value was given for variable \"prot\", which the host's config does not declare\n\nError: fleet.hcl:15: web-3: variable \"port\" must be number: a number is required\n\n"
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

// A config sees of every host what the file declares, without marks, and nothing
// of how one is reached.
func TestObject(t *testing.T) {
	t.Setenv("TOKEN", "t0ken")
	const secret = "s3cret"
	t.Setenv("PASSWORD", secret)
	write(t, map[string]string{"base/main.hcl": ""})
	f := loaded(t, `
group "all" {
  config      = ["./base"]
  vars        = { domain = "example.com", tags = ["a", 1] }
  ssh_options = ["-J", "s3cret"]
}
group "web" { vars = { domain = "web.example.com" } }
group "empty" {}
host "web-1" {
  ssh           = "s3cret@203.0.113.11"
  ssh_options   = ["-J", "s3cret"]
  sudo_password = env("PASSWORD")
  groups        = ["web"]
  vars          = { token = env("TOKEN"), nested = { token = ["x-${env("TOKEN")}"] } }
}
host "db-1" { container = "s3cret" }`)
	const (
		web = `{"groups":["all","web"],"name":"web-1","vars":{"domain":"web.example.com","nested":{"token":["x-t0ken"]},"tags":["a",1],"token":"t0ken"}}`
		db  = `{"groups":["all"],"name":"db-1","vars":{"domain":"example.com","tags":["a",1]}}`
		all = `{"db-1":` + db + `,"web-1":` + web + `}`
	)
	for i, own := range []string{web, db} {
		object := f.object(f.Hosts[i])
		if object.ContainsMarked() {
			t.Fatalf("%s: marks: %#v", f.Hosts[i].Name, object)
		}
		want := `{"groups":{"all":` + all + `,"empty":{},"web":{"web-1":` + web + `}},"host":` + own + `,"hosts":` + all + `}`
		if got := (Value{Value: object}).json(); got != want || strings.Contains(got, secret) {
			t.Errorf("%s: %s, want %s", f.Hosts[i].Name, got, want)
		}
	}
}

// A config sees no difference between hosts that are written and those that a
// hosts block makes.
func TestObjectOfMadeHosts(t *testing.T) {
	write(t, map[string]string{
		"base/main.hcl": "variable \"ip\" {}\nfile \"peers\" {\n for_each = fleet.groups.web\n path = \"/${each.key}\"\n content = \"${fleet.host.name} ${var.ip} ${each.value.vars.ip} ${join(\" \", keys(fleet.hosts))}\"\n}",
		"hosts.json":    `{"web-1": {"ip": "10.0.0.1", "groups": ["web"]}, "web-2": {"ip": "10.0.0.2", "groups": ["web"]}}`,
	})
	const groups = "group \"all\" { config = [\"./base\"] }\ngroup \"web\" {}\nhost \"db-1\" { vars = { ip = \"10.0.0.3\" } }\n"
	written := loaded(t, groups+`host "web-1" {
  groups = ["web"]
  vars   = { ip = "10.0.0.1" }
}
host "web-2" {
  groups = ["web"]
  vars   = { ip = "10.0.0.2" }
}`)
	made := loaded(t, groups+`hosts {
  for_each = jsondecode(file("hosts.json"))
  groups   = each.value.groups
  vars     = { ip = each.value.ip }
}`)
	for i, h := range made.Hosts {
		if got, want := (Value{Value: made.object(h)}).json(), (Value{Value: written.object(written.Hosts[i])}).json(); got != want {
			t.Errorf("%s: %s, want %s", h.Name, got, want)
		}
		for _, fs := range []*facts.Facts{testFacts, nil} {
			res, diags := h.Config(fs, nil)
			if diags.HasErrors() {
				t.Fatalf("%s: %s", h.Name, printed(t, res, diags))
			}
			var paths []string
			for _, r := range res.Graph.Resources {
				paths = append(paths, r.Address())
			}
			if got := strings.Join(paths, " "); got != `file.peers["web-1"] file.peers["web-2"]` {
				t.Errorf("%s: %s", h.Name, got)
			}
		}
	}
	if hosts, err := made.Select([]string{"web"}); err != nil || len(hosts) != 2 || hosts[0].Name != "web-1" {
		t.Errorf("--on web: %v %v", hosts, err)
	}
}

// What is wrong with the values of a host is an error of its own config, and of
// those of others that read them.
func TestReadingOtherHosts(t *testing.T) {
	t.Setenv("VERSION", "")
	os.Unsetenv("VERSION")
	t.Setenv("TOKEN", "t0ken")
	read := func(expr string) string {
		return "file \"a\" {\n path = \"/a\"\n content = jsonencode(" + expr + ")\n}"
	}
	write(t, map[string]string{
		"host/main.hcl":   read("fleet.host.name"),
		"web/main.hcl":    read("[for h in fleet.groups.web : h.vars.token]"),
		"stage/main.hcl":  read("keys(fleet.groups.staging)"),
		"beta/main.hcl":   read("keys(fleet.groups.beta)"),
		"db/main.hcl":     read("keys(fleet.groups.db)"),
		"hosts/main.hcl":  read("keys(fleet.hosts)"),
		"wrong/main.hcl":  read(`tolist(fleet.hosts["web-1"].vars.token)`),
		"module/main.hcl": "module \"m\" {\n source = \"./m\"\n peers = fleet.hosts\n}", "module/m/main.hcl": "variable \"peers\" {}\n" + read("keys(var.peers)"),
	})
	const (
		conflict = "Error: stage-1 gets token from two groups:\n  (from the environment)  web      fleet.hcl:2\n  \"b\"                     staging  fleet.hcl:3\nset it on the host, or in one group\n\nThis config reads the values of stage-1 through fleet.\n\n"
		unset    = "Error: fleet.hcl:15: beta-1: vars.version needs the environment variable VERSION, which is not set\n\nThis config reads the values of beta-1 through fleet.\n\n"
	)
	for dir, c := range map[string]struct{ checked, run string }{
		"host":   {"", ""},
		"db":     {"", ""},
		"beta":   {"", unset},
		"stage":  {conflict, conflict},
		"web":    {conflict, conflict},
		"hosts":  {conflict, conflict + unset},
		"module": {conflict, conflict + unset},
	} {
		f := loaded(t, `
group "web" { vars = { token = env("TOKEN") } }
group "staging" { vars = { token = "b" } }
group "beta" {}
group "db" {}
host "db-1" {
  config = ["./`+dir+`"]
  groups = ["db"]
}
host "stage-1" {
  config = ["./host"]
  groups = ["web", "staging"]
}
host "beta-1" {
  vars   = { version = env("VERSION") }
  config = ["./host"]
  groups = ["beta"]
}
host "db-2" { # cannot be reached, which does not concern who reads it
  ssh           = env("VERSION")
  ssh_options   = [env("VERSION")]
  sudo_password = env("VERSION")
  config        = ["./host"]
  groups        = ["db"]
}`)
		for _, run := range []struct {
			fs   *facts.Facts
			want string
		}{{nil, c.checked}, {testFacts, c.run}} {
			res, diags := f.Hosts[0].Config(run.fs, nil)
			if got := printed(t, res, diags); got != run.want {
				t.Errorf("%s, run %v: %s, want %s", dir, run.fs != nil, got, run.want)
			}
			if !diags.HasErrors() && res.Graph == nil {
				t.Errorf("%s: no graph", dir)
			}
			// Its own errors do not say that its config reads them.
			_, diags = f.Hosts[1].Config(run.fs, nil)
			if got, want := printed(t, nil, diags), strings.Split(conflict, "This config")[0]; got != want {
				t.Errorf("%s: %q, want %q", f.Hosts[1].Name, got, want)
			}
		}
	}

	// A value from the environment is passed on. An error about an expression
	// that uses it does not list it.
	f := loaded(t, `
group "web" { vars = { token = env("TOKEN") } }
host "web-1" {
  config = ["./host"]
  groups = ["web"]
}
host "right" { config = ["./web"] }
host "wrong" { config = ["./wrong"] }`)
	if res, diags := f.Hosts[1].Config(testFacts, nil); diags.HasErrors() || !strings.Contains(string(res.Graph.Resources[0].Spec), "t0ken") {
		t.Errorf("%v %+v", diags, res.Graph)
	}
	res, diags := f.Hosts[2].Config(testFacts, nil)
	if got := printed(t, res, diags); !strings.Contains(got, "Error: Invalid function argument") || strings.Contains(got, "t0ken") {
		t.Error(got)
	}
}

// An error in a config lists the variables in its expression with their values,
// unless they come from a fleet file, of which it shows no line either.
func TestValuesAreNotShown(t *testing.T) {
	const secret = "s3cret"
	t.Setenv("TOKEN", secret)
	const variable = "variable \"token\" {}\n"
	write(t, map[string]string{
		"expr/main.hcl":   variable + "file \"a\" {\n path = \"/a\"\n content = \"x${tolist(var.token)}\"\n}",
		"type/main.hcl":   "variable \"token\" {\n type = number\n}",
		"key/main.hcl":    "variable \"token\" {\n type = map(object({ port = number }))\n}",
		"module/main.hcl": variable + "module \"m\" {\n source = \"../\"\n}",
	})
	for _, c := range []struct{ dir, token, want string }{
		{"expr", `env("TOKEN")`, "Invalid function argument"},
		{"type", `env("TOKEN")`, "its value was read from the environment, and is not shown"},
		// This error would name the key.
		{"key", `{ (env("TOKEN")) = { port = "many" } }`, "its value was read from the environment, and is not shown"},
	} {
		f := loaded(t, "host \"web-1\" {\n config = [\"./"+c.dir+"\"]\n vars = { token = "+c.token+" }\n sudo_password = \"s3cret\"\n}")
		for _, fs := range []*facts.Facts{testFacts, nil} {
			res, diags := f.Hosts[0].Config(fs, nil)
			if got := printed(t, res, diags); !strings.Contains(got, c.want) || strings.Contains(got, secret) {
				t.Errorf("%s: %s", c.dir, got)
			}
		}
	}
	// A module that is the directory of the fleet file reads that as a config,
	// under a name of its own.
	src := "host \"web-1\" { sudo_password = \"s3cret\" }\ngroup \"all\" {\n config = [\"./module\"]\n vars = { token = env(\"TOKEN\") }\n}"
	loaded(t, src)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"fleet.hcl", "./fleet.hcl", filepath.Join(dir, "fleet.hcl")} {
		f, diags := Load(path)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		for _, fs := range []*facts.Facts{testFacts, nil} {
			res, diags := f.Hosts[0].Config(fs, nil)
			got := printed(t, res, diags)
			if !strings.Contains(got, "fleet.hcl:1: ") || strings.Contains(got, secret) || strings.Contains(got, "sudo_password") {
				t.Errorf("%s: %s", path, got)
			}
		}
	}
}
