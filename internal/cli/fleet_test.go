package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// plan creates the files it is given.
func plan(paths ...string) *engine.Plan {
	p := &engine.Plan{}
	for _, path := range paths {
		p.Changes = append(p.Changes, engine.Change{Address: "file.x", ID: path, Action: engine.Create})
	}
	return p
}

// result is that of a planned host. Its plan is nil when it failed before it
// had one.
func result(name string, p *engine.Plan, err error) *fleet.Result {
	return &fleet.Result{Host: &fleet.Host{Name: name}, Plan: p, Err: err}
}

func applied(name string) *fleet.Result {
	res := result(name, plan("/x"), nil)
	res.Applied = true
	return res
}

var (
	errUnreachable = fmt.Errorf("connect to db-2: %w: ssh db-2: exit status 255: No route to host", target.ErrUnreachable)
	errCancelled   = fmt.Errorf("%w: stopped in the middle of exec.wait", cancelled{syscall.SIGINT})
	errChanged     = fmt.Errorf("%w:\n  file.x differs", engine.ErrPlanChanged)
	errWaiting     = fmt.Errorf("%w: %w", fleet.ErrNotStarted, cancelled{syscall.SIGINT})
)

func TestRenderPlans(t *testing.T) {
	warning := &hcl.Diagnostic{Severity: hcl.DiagWarning, Summary: "careful"}
	misconfigured := result("stage-1", nil, fleet.ErrConfig)
	src := []byte("file \"x\" {\n  paht = \"/x\"\n}\n")
	misconfigured.Files = map[string]*hcl.File{"base/main.hcl": {Bytes: src}}
	misconfigured.Diags = hcl.Diagnostics{warning, {
		Severity: hcl.DiagError, Summary: "Unsupported argument", Detail: "Did you mean \"path\"?",
		Subject: &hcl.Range{Filename: "base/main.hcl", Start: hcl.Pos{Line: 2, Column: 3, Byte: 13}, End: hcl.Pos{Line: 2, Column: 7, Byte: 17}},
	}}
	undecided := plan("/x")
	undecided.Problems = []engine.Problem{{Address: "file.old", Message: "tend adopted it"}}
	warned := result("web-3", plan("/x"), nil)
	warned.Diags = hcl.Diagnostics{warning}

	var out strings.Builder
	renderPlans(&out, []*fleet.Result{
		result("web-1", plan("/x"), nil),
		result("db-1", plan(), nil),
		result("web-2", plan("/x"), nil),
		warned,
		result("db-2", nil, errUnreachable),
		misconfigured,
		result("mon-1", undecided, undecided.Err()),
		result("rec-1", &engine.Plan{Unrecorded: []string{"file.x"}}, nil),
		result("rec-2", &engine.Plan{Forgotten: []string{"file.x"}}, nil),
	}, 100)
	want := `web-1, web-2:
  Changes:
    + file.x (/x)

  Plan: 1 to create.

db-1:
  No changes: the host matches the config.

web-3:
  Warning: careful

  Changes:
    + file.x (/x)

  Plan: 1 to create.

db-2:
  Error: connect to db-2: host unreachable: ssh db-2: exit status 255: No route to host

stage-1:
  Warning: careful

  Error: Unsupported argument

    on base/main.hcl line 2:
     2:   paht = "/x"

  Did you mean "path"?

mon-1:
  Changes:
    + file.x (/x)

  Plan: 1 to create.

  Error: ` + strings.ReplaceAll(undecided.Err().Error(), "\n\n", "\n\n  ") + `

rec-1:
  No changes: the host matches the config.
  An apply records what the config now says about file.x.

rec-2:
  No changes: the host matches the config.
  An apply that failed forgot file.x. Until one finishes, tend keeps a note of that, so that no removal takes it along.

Fleet: 3 hosts to change, 3 match their config, 3 failed.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// The last lines of a plan and of an apply, and the question between them, for
// one host and for several.
func TestFleetSummaries(t *testing.T) {
	change, match, bad := result("a", plan("/x"), nil), result("b", plan(), nil), result("c", nil, errUnreachable)
	for want, results := range map[string][]*fleet.Result{
		"Fleet: 1 host to change.":                                 {change},
		"Fleet: 2 hosts to change, 1 matches its config.":          {change, match, change},
		"Fleet: 1 host matches its config.":                        {match},
		"Fleet: 3 hosts match their config.":                       {match, match, match},
		"Fleet: 1 host matches its config, 1 failed.":              {match, bad},
		"Fleet: 2 hosts failed.":                                   {bad, bad},
		"Fleet: 1 host to change, 2 match their config, 1 failed.": {bad, match, change, match},
	} {
		var out strings.Builder
		renderPlans(&out, results, 100)
		if _, last, _ := strings.Cut(out.String(), "Fleet:"); "Fleet:"+last != want+"\n" {
			t.Errorf("got %q, want %q", "Fleet:"+last, want)
		}
	}

	records := result("d", &engine.Plan{Unrecorded: []string{"file.x"}}, nil)
	undecided := result("e", plan("/x"), errors.New("undecided"))
	forgot := result("f", &engine.Plan{Forgotten: []string{"file.x"}}, nil)
	for _, c := range []struct {
		results []*fleet.Result
		apply   string
		changes int
	}{
		{[]*fleet.Result{match, bad, undecided}, "", 0},
		{[]*fleet.Result{records, match}, "d", 0},
		{[]*fleet.Result{match, forgot}, "f", 0},
		{[]*fleet.Result{records, change, bad, undecided}, "d, a", 1},
		{[]*fleet.Result{change, change}, "a, a", 2},
	} {
		if todo := toApply(c.results); names(todo) != c.apply || changing(todo) != c.changes {
			t.Errorf("applies %q with %d changes, want %q with %d", names(todo), changing(todo), c.apply, c.changes)
		}
	}
	if got := question(1) + question(2); got != "Apply these changes on 1 host?Apply these changes on 2 hosts?" {
		t.Error(got)
	}
}

func TestRenderApplied(t *testing.T) {
	for _, c := range []struct {
		results []*fleet.Result
		want    string
	}{
		{[]*fleet.Result{applied("a")}, "\nFleet: 1 host applied.\n"},
		{[]*fleet.Result{applied("a"), result("b", plan(), nil), applied("c")}, "\nFleet: 2 hosts applied.\n"},
		{[]*fleet.Result{applied("a"), result("b", nil, fleet.ErrConfig), result("c", plan("/x"), errChanged), applied("d"), result("e", plan("/x"), fleet.ErrNotStarted)}, `
Applied: a, d
Failed:
  b: the config has errors
  c: the host changed since the plan was made; run plan again:
      file.x differs
Not started: e

Fleet: 2 hosts applied, 2 failed, 1 not started.
`},
		{[]*fleet.Result{result("a", plan("/x"), errCancelled), result("b", plan("/x"), errWaiting), result("c", plan("/x"), errWaiting)}, `
Failed:
  a: cancelled: stopped in the middle of exec.wait
Not started: b, c

Fleet: 1 host failed, 2 not started.
`},
		{[]*fleet.Result{result("a", plan("/x"), errWaiting)}, "\nNot started: a\n\nFleet: 1 host not started.\n"},
	} {
		var out strings.Builder
		renderApplied(&out, c.results)
		if out.String() != c.want {
			t.Errorf("got\n%s\nwant\n%s", out.String(), c.want)
		}
	}
}

func TestExitCode(t *testing.T) {
	change, match := result("a", plan("/x"), nil), result("b", plan(), nil)
	records := result("c", &engine.Plan{Unrecorded: []string{"file.x"}}, nil)
	unreachable, moved := result("d", nil, errUnreachable), result("e", plan("/x"), errChanged)
	other, waiting := result("f", nil, fleet.ErrConfig), result("g", plan("/x"), fleet.ErrNotStarted)
	for _, c := range []struct {
		name           string
		results        []*fleet.Result
		code, detailed int
	}{
		{"match", []*fleet.Result{match, match}, 0, 0},
		{"to change", []*fleet.Result{match, change}, 0, 2},
		{"records", []*fleet.Result{records}, 0, 2},
		{"forgotten", []*fleet.Result{result("h", &engine.Plan{Forgotten: []string{"file.x"}}, nil)}, 0, 2},
		{"unreachable", []*fleet.Result{change, unreachable, unreachable}, 3, 3},
		{"changed", []*fleet.Result{applied("a"), moved, waiting}, 4, 4},
		{"failed", []*fleet.Result{other}, 1, 1},
		{"unreachable and changed", []*fleet.Result{unreachable, moved}, 1, 1},
		{"unreachable and failed", []*fleet.Result{unreachable, other}, 1, 1},
		{"cancelled", []*fleet.Result{unreachable, result("a", plan("/x"), errCancelled)}, 130, 130},
		{"cancelled before it started", []*fleet.Result{applied("a"), result("b", plan("/x"), errWaiting)}, 130, 130},
		{"terminated", []*fleet.Result{result("a", nil, cancelled{syscall.SIGTERM})}, 143, 143},
	} {
		if code, detailed := exitCode(c.results, false), exitCode(c.results, true); code != c.code || detailed != c.detailed {
			t.Errorf("%s: %d, detailed %d, want %d and %d", c.name, code, detailed, c.code, c.detailed)
		}
	}
}

// A run that was cut short before it changed anything says only that, and which
// hosts it was not through with.
func TestCutShort(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(cancelled{syscall.SIGINT})
	done, bad := result("a", plan("/x"), nil), result("b", nil, errUnreachable)
	for _, c := range []struct {
		results    []*fleet.Result
		left, want string
	}{
		{[]*fleet.Result{done, bad, result("c", nil, fleet.ErrNotStarted)}, "", "<nil>"}, // it was through when the signal came
		{[]*fleet.Result{done, result("c", nil, errCancelled)}, "Not finished: c\n", "cancelled: nothing was changed"},
		{[]*fleet.Result{result("d", nil, errCancelled), bad, result("c", nil, errWaiting)}, "Not finished: d, c\n", "cancelled: nothing was changed"},
	} {
		var out strings.Builder
		if err := cutShort(ctx, &out, c.results); fmt.Sprint(err) != c.want || out.String() != c.left {
			t.Errorf("%s: %q, %v, want %q, %s", names(c.results), out.String(), err, c.left, c.want)
		}
	}
}

func TestAgentBinary(t *testing.T) {
	binary, err := (&flags{agentBins: []string{"linux/arm64=./tend-arm64", "linux/riscv64=/x=y"}}).agentBinary()
	if err != nil {
		t.Fatal(err)
	}
	for arch, want := range map[string]string{"arm64": "./tend-arm64", "riscv64": "/x=y"} {
		if got, err := binary("linux", arch); err != nil || got != want {
			t.Errorf("%s: %q, %v", arch, got, err)
		}
	}
	if _, err := (&flags{agentBins: []string{"./tend-arm64"}}).agentBinary(); err == nil || err.Error() != `--agent-binary "./tend-arm64": expected os/arch=path` {
		t.Errorf("without a platform: %v", err)
	}
}

func TestApprove(t *testing.T) {
	never, _ := io.Pipe()
	defer never.Close()
	ended, cancel := context.WithCancelCause(t.Context())
	cancel(cancelled{syscall.SIGINT})
	const asked = "\nApply these changes on 2 hosts? Only 'yes' is accepted: "
	for _, c := range []struct {
		name     string
		ctx      context.Context
		in       io.Reader
		terminal bool
		out, err string
	}{
		{"yes", t.Context(), strings.NewReader("yes\n"), true, asked, "<nil>"},
		{"another answer", t.Context(), strings.NewReader("y\n"), true, asked, "apply cancelled"},
		{"end of input", t.Context(), strings.NewReader(""), true, asked, "apply cancelled"},
		{"cancel", ended, never, true, asked, "cancelled: nothing was changed"},
		{"no terminal", t.Context(), strings.NewReader("yes\n"), false, "", "not applying without approval: pass --yes, or run in a terminal"},
	} {
		var out strings.Builder
		if err := approve(c.ctx, c.in, &out, c.terminal, question(2)); fmt.Sprint(err) != c.err || out.String() != c.out {
			t.Errorf("%s: %q, err = %v", c.name, out.String(), err)
		}
	}
}

// Every line about a host has its name in front, also those of a log message.
func TestFleetEvents(t *testing.T) {
	a, b := applied("web-1"), applied("db")
	prefix := prefixes([]*fleet.Result{a, b})
	var out strings.Builder
	for _, ev := range []engine.Event{{Kind: "start", Address: "exec.x", Action: engine.Create}, {Kind: "log", Address: "exec.x", Message: "one\ntwo"}} {
		var text strings.Builder
		renderEvent(&text, ev)
		renderLines(&out, prefix[b.Host], text.String())
	}
	renderDone(&out, prefix[a.Host], a)
	b.Applied, b.Err = false, errChanged
	renderDone(&out, prefix[b.Host], b)
	if want := `db     exec.x: create...
db     exec.x: one
db     two
web-1  Apply complete.
db     Apply failed: the host changed since the plan was made; run plan again:
db       file.x differs
`; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

func TestCheckFleet(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "none.hcl"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	none := filepath.Join(dir, "none.hcl")
	missing := filepath.Join(dir, "missing.hcl")
	one := inFleet(t, "host \"a\" { config = [\"./base\"] }")
	const with = " cannot be used with -f: "
	const picks = with + "pick hosts of the fleet file with --on"
	const config = "--config" + with + "set config in the fleet file, on a host or a group"
	const vars = "--var" + with + "set vars in the fleet file, on a host or a group"
	const state = "--state-dir" + with + "each host of a fleet has its state in /var/lib/tend"
	const onHost = "--state-dir cannot be used with --host: the state of such a run is on that host, in /var/lib/tend"
	const inContainer = "--state-dir cannot be used with --container: the state of such a run is in that container, in /var/lib/tend"
	for args, want := range map[string]string{
		"plan --host h --state-dir /x":               onHost,
		"plan --host h --state-dir=":                 onHost,
		"plan --container c --state-dir /x":          inContainer,
		"apply --host h --state-dir /x -y":           onHost,
		"apply --container c --state-dir /x -y":      inContainer,
		"facts --host h --state-dir /x":              onHost,
		"facts --container c --state-dir /x":         inContainer,
		"import --host h --state-dir /x file.x":      onHost,
		"import --container c --state-dir /x file.x": inContainer,

		"plan -f F -c .":                    config,
		"plan -f F --var a=b":               vars,
		"apply -f F --host h":               "--host" + picks,
		"facts -f F --container c":          "--container" + picks,
		"plan -f F --state-dir /x":          state,
		"validate -f F -c .":                config,
		"validate -f F --var a=b":           vars,
		"validate --fleet=":                 "-f names no fleet file",
		"validate -f M":                     "the fleet file has errors",
		"validate -f F":                     none + " has no hosts",
		"test -f F -c .":                    config,
		"test -f F --var a=b":               vars,
		"test --on a":                       "--on needs a fleet file, given with -f",
		"test --fleet=":                     "-f names no fleet file",
		"test -f M --on a":                  "the fleet file has errors",
		"test -f O":                         "name one host with --on",
		"test -f O --on=":                   "--on names no host or group",
		"test -f O --on b":                  one + " has no host or group \"b\"",
		"import -f F -c . file.x":           config,
		"import -f F --var a=b file.x":      vars,
		"import -f F --host h file.x":       "--host" + picks,
		"import -f F --container c file.x":  "--container" + picks,
		"import -f F --state-dir /x file.x": state,
		"import --on a file.x":              "--on needs a fleet file, given with -f",
		"import --fleet= file.x":            "-f names no fleet file",
		"import -f O file.x":                "name one host with --on",
		"import -f O --on b file.x":         one + " has no host or group \"b\"",
		"fmt --fleet=":                      "-f names no fleet file",
		"apply -f F -y --plan=":             "--plan names no file",
		"apply -f F --plan F":               none + " is not a plan saved by plan --json: EOF",
		"plan --on a":                       "--on needs a fleet file, given with -f",
		"facts --parallel 2":                "--parallel needs a fleet file, given with -f",
		"apply --keep-going":                "--keep-going needs a fleet file, given with -f",
		"plan -f F --parallel 0":            "--parallel must be at least 1",
		"plan -f F --on=":                   "--on names no host or group",
		"facts --fleet=":                    "-f names no fleet file",
		"plan -f M":                         "the fleet file has errors",
		"hosts":                             "required flag(s) \"fleet\" not set",
		"hosts --fleet=":                    "-f names no fleet file",
		"hosts -f F --on=":                  "--on names no host or group",
		"hosts -f M":                        "the fleet file has errors",
		"hosts -f F":                        none + " has no hosts",
		"plan -f F":                         none + " has no hosts",
		"apply -f F --on a,b --parallel 1 --keep-going --ssh-option=-v --agent-binary linux/arm64=x -y": none + " has no hosts",
	} {
		cmd := Root("")
		argv := strings.Fields(args)
		for i, a := range argv {
			if path := map[string]string{"F": none, "M": missing, "O": one}[a]; path != "" {
				argv[i] = path
			}
		}
		cmd.SetArgs(argv)
		if err := cmd.ExecuteContext(t.Context()); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", args, err, want)
		}
	}
}

// What is wrong with a fleet file is printed with its line, before the error
// that ends the command.
func TestFleetFileErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fleet.hcl")
	if err := os.WriteFile(path, []byte("\nhots \"a\" {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, got, err := runTend(t, "plan", "-f", path)
	if err == nil || err.Error() != "the fleet file has errors" {
		t.Errorf("err = %v", err)
	}
	if want := "Error: " + path + ":2: Unsupported block type\n"; !strings.HasPrefix(got, want) || strings.Count(got, "Error: ") != 1 {
		t.Errorf("%s\nwant\n%s", got, want)
	}
}

func TestHosts(t *testing.T) {
	t.Setenv("DB_PASSWORD", "s3cret")
	t.Setenv("VERSION", "")
	os.Unsetenv("VERSION")
	files := map[string]string{
		"infra/fleet.hcl": `group "all" {
  config = ["./base"]
  vars   = { admin_email = "ops@example.com" }
}
group "web" {
  config = ["./web"]
  vars   = { domain = "example.com" }
}
group "staging" { vars = { domain = "staging.example.com" } }
host "web-1" {
  ssh           = "deploy@203.0.113.11"
  sudo_password = "hunter2"
  groups        = ["web"]
  vars = {
    port     = "8080"
    url      = "/?a=<b>&c"
    password = env("DB_PASSWORD")
    version  = "v${env("VERSION")}"
  }
}
host "try-1" {
  container = "tend-try-1"
  config    = ["../plain"]
  vars      = { admin_email = null }
}
host "stage-1" { groups = ["web", "staging"] }
host "db-1" {
  groups = ["web"]
  vars   = { port = "many" }
}`,
		"infra/base/main.hcl": "variable \"admin_email\" {}\n",
		// What is wrong after the variables does not matter here.
		"infra/web/app.hcl": `variable "domain" {}
variable "port" { type = number }
variable "url" { default = "/" }
variable "password" { default = "" }
variable "version" { default = "1" }
variable "workers" {
  type    = map(number)
  default = { b = 2, a = "1" }
}
file "x" { path = var.none }
output "peers" { value = keys(fleet.hosts) } # stage-1 is torn
`,
		"plain/main.hcl": "",
	}
	dir := t.TempDir()
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	f, diags := fleet.Load("infra/fleet.hcl")
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	var out strings.Builder
	renderHosts(&out, f.Hosts, false)
	if want := `web-1    deploy@203.0.113.11   all, web
try-1    container tend-try-1  all
stage-1  stage-1               all, web, staging
db-1     db-1                  all, web
`; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}

	out.Reset()
	results, vars := variablesOf(f.Hosts, nil)
	renderDetails(&out, results, vars, false, 100)
	if got := someFailed(failed(results), len(results)); got != "2 of 4 hosts failed: stage-1, db-1" {
		t.Error(got)
	}
	if want := `web-1  deploy@203.0.113.11
  groups  all, web

  config  infra/base/   all
          infra/web/    web

  vars    admin_email = "ops@example.com"
            all, infra/fleet.hcl:3
          domain = "example.com"
            web, infra/fleet.hcl:7
          password = (from the environment)
            web-1, infra/fleet.hcl:17
          port = 8080
            web-1, infra/fleet.hcl:15
          url = "/?a=<b>&c"
            web-1, infra/fleet.hcl:16
          version = (from the environment)
            web-1, infra/fleet.hcl:18
          workers = {"a":1,"b":2}
            default, infra/web/app.hcl:8

try-1  container tend-try-1
  groups  all

  config  infra/base/   all
          plain/        try-1

  vars    admin_email = null
            try-1, infra/fleet.hcl:24

stage-1  stage-1
  groups  all, web, staging

  config  infra/base/   all
          infra/web/    web

  vars    admin_email = "ops@example.com"
            all, infra/fleet.hcl:3

  Error: stage-1 gets domain from two groups:
    "example.com"          web      infra/fleet.hcl:7
    "staging.example.com"  staging  infra/fleet.hcl:9
  set it on the host, or in one group

db-1  db-1
  groups  all, web

  config  infra/base/   all
          infra/web/    web

  vars    admin_email = "ops@example.com"
            all, infra/fleet.hcl:3
          domain = "example.com"
            web, infra/fleet.hcl:7
          port = "many"
            db-1, infra/fleet.hcl:29

  Error: infra/fleet.hcl:29: db-1: variable "port" must be number: a number is required
`; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}

	// A variable without a value, a default that JSON cannot write, and values
	// that the environment chooses, one for a name that no config has.
	if err := os.WriteFile("plain/main.hcl", []byte("variable \"x\" { default = [1/0] }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("fleet.hcl", []byte("host \"a\" { config = [\"./infra/base\"] }\nhost \"b\" { config = [\"./plain\"] }\nhost \"c\" {\n config = [\"./plain\"]\n vars = env(\"DB_PASSWORD\") == \"\" ? { x = 1, nmae = \"a\" } : { x = 2, nmae = \"b\" }\n}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, diags = fleet.Load("fleet.hcl"); diags.HasErrors() {
		t.Fatal(diags)
	}
	out.Reset()
	results, vars = variablesOf(f.Hosts, nil)
	renderDetails(&out, results, vars, false, 100)
	if want := `a  a
  groups  all

  config  infra/base/   a

  Error: a: variable "admin_email" has no default, and the fleet file gives it no value: set it in vars of the host or of one of its groups

    on infra/base/main.hcl line 1, in variable "admin_email":
     1: variable "admin_email" {}

b  b
  groups  all

  config  plain/   b

  vars    x = (not finite)
            default, plain/main.hcl:1

c  c
  groups  all

  config  plain/   c

  vars    nmae = (from the environment)
            c, fleet.hcl:5
          x = (from the environment)
            c, fleet.hcl:5

  Error: fleet.hcl:5: c: a value was given for variable "nmae", which the host's config does not declare
`; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}

	// The error of the command is apart from the last host.
	const last = "            default, plain/main.hcl:1\n"
	if stdout, _, err := runTend(t, "hosts", "-f", "fleet.hcl", "--on", "a,b"); err == nil || err.Error() != "1 of 2 hosts failed: a" || !strings.HasSuffix(stdout, last+"\n") {
		t.Errorf("%v: %s", err, stdout)
	}
	if stdout, _, err := runTend(t, "hosts", "-f", "fleet.hcl", "--on", "b"); err != nil || !strings.HasSuffix(stdout, last) {
		t.Errorf("%v: %s", err, stdout)
	}
}

// The commands take the hosts that a hosts block makes as they take others.
func TestMadeHosts(t *testing.T) {
	t.Setenv("TOKENS", `{"web-1": "s3cret-1", "web-2": "s3cret-2"}`)
	const ugly = `group "web" {}
hosts {
  for_each = jsondecode(file("hosts.json"))
  ssh = "root@${each.value.ip}"
  sudo_password = each.value.password
  groups = each.value.groups
  config = ["./base"]
  vars = { text = each.value.ip }
}
hosts {
  for_each = jsondecode(env("TOKENS"))
  ssh = each.value
  config = ["./base"]
  vars = { text = each.value }
}`
	path := inFleet(t, strings.ReplaceAll(ugly, `"TOKENS"`, `"TEND_TEST_UNSET"`))
	t.Chdir(filepath.Dir(path))
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("hosts.json", `{"db-2": {"ip": "10.0.0.2", "password": "hunter2", "groups": []}, "db-1": {"ip": "10.0.0.1", "password": "hunter2", "groups": ["web"]}}`)
	run := func(want, wantErr string, args ...string) {
		t.Helper()
		out, stderr, err := runTend(t, args...)
		if err != nil {
			stderr += err.Error()
		}
		if out != want || stderr != wantErr {
			t.Errorf("%s:\n%s%s\nwant\n%s%s", args, out, stderr, want, wantErr)
		}
	}
	run("", "Error: fleet.hcl:11: for_each needs the environment variable TEND_TEST_UNSET, which is not set\n\nthe fleet file has errors", "hosts", "-f", "fleet.hcl")
	write("fleet.hcl", ugly)
	run("fleet.hcl\n", "", "fmt", "-f", "fleet.hcl")
	if got, err := os.ReadFile("fleet.hcl"); err != nil || !strings.Contains(string(got), "\n  for_each      = jsondecode(file(\"hosts.json\"))\n  ssh           = \"root@${each.value.ip}\"\n") {
		t.Errorf("formatted: %v\n%s", err, got)
	}
	run(`db-1   root@10.0.0.1           all, web
db-2   root@10.0.0.2           all
web-1  (from the environment)  all
web-2  (from the environment)  all
`, "", "hosts", "-f", "fleet.hcl")
	run(`db-1  root@10.0.0.1
  groups  all, web

  config  base/   db-1

  vars    text = "10.0.0.1"
            db-1, fleet.hcl:8

web-2  (from the environment)
  groups  all

  config  base/   web-2

  vars    text = (from the environment)
            web-2, fleet.hcl:14
`, "", "hosts", "-f", "fleet.hcl", "--on", "web-2,web")
	run("The fleet is valid: 4 hosts.\n", "", "validate", "-f", "fleet.hcl")
	write("base/main.hcl", "variable \"text\" { type = number }\n")
	const wrong = ": variable \"text\" must be number: a number is required\n\n"
	const hidden = ": variable \"text\" must be number: its value was read from the environment, and is not shown\n\n"
	run("", "db-1:\n  Error: fleet.hcl:8: db-1"+wrong+"db-2:\n  Error: fleet.hcl:8: db-2"+wrong+
		"web-1:\n  Error: fleet.hcl:14: web-1"+hidden+"web-2:\n  Error: fleet.hcl:14: web-2"+hidden+
		"4 of 4 hosts failed: db-1, db-2, web-1, web-2", "validate", "-f", "fleet.hcl")
}

// inFleet writes a fleet file with a base directory next to it, and returns its
// path.
func inFleet(t *testing.T, hosts string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "base"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fleet.hcl")
	for name, text := range map[string]string{path: hosts, filepath.Join(dir, "base/main.hcl"): "variable \"text\" { default = \"x\" }\n"} {
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// runTend runs the command line args and returns what it prints.
func runTend(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	dir := t.TempDir()
	var files [2]*os.File
	for i, name := range []string{"stdout", "stderr"} {
		var err error
		if files[i], err = os.Create(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		defer files[i].Close()
	}
	was := [2]*os.File{os.Stdout, os.Stderr}
	defer func() { os.Stdout, os.Stderr = was[0], was[1] }()
	os.Stdout, os.Stderr = files[0], files[1]
	cmd := Root("")
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	var texts [2]string
	for i, f := range files {
		raw, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		texts[i] = string(raw)
	}
	return texts[0], texts[1], err
}

// A list as tend prints it can be given to --on, and so can a file with a name
// on each line. No name is dropped.
func TestOnSplitsNames(t *testing.T) {
	path := inFleet(t, "group \"web\" {}\nhost \"web-1\" {\n config = [\"./base\"]\n groups = [\"web\"]\n}\nhost \"db-1\" { config = [\"./base\"] }\nhost \"db-2\" { config = [\"./base\"] }\n")
	for on, want := range map[string]string{
		"web-1, db-1":    "web-1 db-1",
		" db-2 ,\tweb ":  "web-1 db-2",
		"web-1\ndb-1\n":  "web-1 db-1",
		"db-2,\r\nweb-1": "web-1 db-2",
		"web-1 db-1":     "web-1 db-1",
		"web-1\nnone":    path + ` has no host or group "none"`,
		"web-1, ":        path + ` has no host or group ""`,
		"web-1,,db-1":    path + ` has no host or group ""`,
		"\"web-1\",db-1": path + ` has no host or group "\"web-1\""`,
	} {
		hosts, err := (&flags{fleet: path, on: []string{on}}).hosts(nil)
		var got []string
		for _, h := range hosts {
			got = append(got, h.Name)
		}
		if text := strings.Join(got, " "); err == nil && text != want || err != nil && err.Error() != want {
			t.Errorf("%q: %s, %v, want %s", on, text, err, want)
		}
	}
	if _, _, err := runTend(t, "hosts", "-f", path, "--on", "web-1", "--on", ""); err == nil || err.Error() != path+` has no host or group ""` {
		t.Errorf("an empty name: %v", err)
	}
	out, _, err := runTend(t, "hosts", "-f", path, "--on", "web-1\ndb-1")
	if err != nil || !strings.Contains(out, "web-1  web-1\n") || !strings.Contains(out, "\ndb-1  db-1\n") || strings.Contains(out, "db-2") {
		t.Errorf("%v:\n%s", err, out)
	}
}

// The JSON of a fleet's plan has the error of a host without a plan. Of a config
// with errors it says only that: their text goes to standard error.
func TestFleetPlanJSON(t *testing.T) {
	t.Setenv("PORT", "1")
	path := inFleet(t, `group "a" { vars = { text = "s3cret-a" } }
group "b" { vars = { text = "s3cret-b" } }
host "web-1" {
  ssh         = "127.0.0.1"
  ssh_options = ["-o", "ProxyCommand=false", "-p", env("PORT")]
  config      = ["./base"]
}
host "stage-1" {
  container = "none"
  groups    = ["a", "b"]
  config    = ["./base"]
}
host "db-1" {
  config        = ["./base"]
  sudo_password = env("TEND_TEST_UNSET")
}`)
	// stage-1 comes to its config only once it is reached.
	f, diags := fleet.Load(path)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	stage := result("stage-1", nil, fleet.ErrConfig)
	_, stage.Diags = f.Hosts[1].Config(nil, nil)
	raw, err := json.Marshal(fleet.Save([]*fleet.Result{stage}))
	if want := `{"hosts":[{"name":"stage-1","error":"the config has errors"}]}`; err != nil || string(raw) != want {
		t.Errorf("%s, %v, want %s", raw, err, want)
	}
	var trouble strings.Builder
	renderTrouble(&trouble, []*fleet.Result{result("a", plan("/x"), nil), stage}, 100)
	if got := trouble.String(); !strings.HasPrefix(got, "stage-1:\n  Error: stage-1 gets text from two groups:\n") || !strings.Contains(got, "s3cret-a") {
		t.Error(got)
	}

	out, stderr, err := runTend(t, "plan", "-f", path, "--json", "--on", "web-1,db-1")
	if err == nil || err.Error() != "2 of 2 hosts failed: web-1, db-1" {
		t.Errorf("err = %v", err)
	}
	unset := path + ":15: sudo_password needs the environment variable TEND_TEST_UNSET, which is not set"
	var saved fleet.SavedPlan
	if err := json.Unmarshal([]byte(out), &saved); err != nil || len(saved.Hosts) != 2 {
		t.Fatalf("%v: %s", err, out)
	}
	unreachable := saved.Hosts[0].Error
	if !strings.HasPrefix(unreachable, "connect to 127.0.0.1: host unreachable: ") || !reflect.DeepEqual(saved.Hosts, []fleet.SavedHost{{Name: "web-1", Error: unreachable}, {Name: "db-1", Error: unset}}) {
		t.Error(out)
	}
	if !strings.HasPrefix(stderr, "web-1:\n  Error: "+strings.Split(unreachable, "\n")[0]) || !strings.Contains(stderr, "\ndb-1:\n  Error: "+unset+"\n") {
		t.Error(stderr)
	}
}

// Warnings and problems of a host are shown without its plan.
func TestRenderTrouble(t *testing.T) {
	warned := result("a", plan("/x"), nil)
	warned.Diags = hcl.Diagnostics{{Severity: hcl.DiagWarning, Summary: "careful"}}
	undecided := plan("/x")
	undecided.Problems = []engine.Problem{{Address: "file.old", Message: "tend adopted it"}}
	var out strings.Builder
	renderTrouble(&out, []*fleet.Result{warned, result("b", plan("/x"), nil), result("c", undecided, undecided.Err())}, 100)
	if want := "a:\n  Warning: careful\n\nc:\n  Error: " + strings.ReplaceAll(undecided.Err().Error(), "\n\n", "\n\n  ") + "\n\n"; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// An apply of a saved plan visits the hosts in it, in the order of the fleet
// file, or those that --on picks.
func TestApplySavedHosts(t *testing.T) {
	path := inFleet(t, "group \"db\" {}\nhost \"a\" { config = [\"./base\"] }\nhost \"b\" { config = [\"./base\"] }\nhost \"c\" { config = [\"./base\"] }\n")
	save := func(text string) string {
		file := filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return file
	}
	const same = `"plan": {"drift": [], "changes": []}`
	both := save(`{"hosts": [{"name": "c", ` + same + `}, {"name": "a", ` + same + `}]}`)
	out, _, err := runTend(t, "apply", "-f", path, "--plan", both)
	if want := "a, c:\n  No changes: the host matches the config.\n\nFleet: 2 hosts match their config.\n"; err != nil || out != want {
		t.Errorf("%v: %s", err, out)
	}
	// Even a plan with nothing to do belongs to the state it was made for.
	apps := save(`{"hosts": [{"name": "a", "plan": {"state": "apps", "drift": [], "changes": []}}]}`)
	out, _, err = runTend(t, "apply", "-f", path, "--plan", apps)
	if e, ok := errors.AsType[*exitError](err); !ok || e.code != exitPlanChanged || !strings.Contains(out, `plan is for state "apps"`) {
		t.Errorf("%v: %s", err, out)
	}
	out, _, err = runTend(t, "apply", "-f", path, "--plan", apps, "--state", "apps")
	if err != nil || !strings.Contains(out, "State: apps") {
		t.Errorf("%v: %s", err, out)
	}
	out, _, err = runTend(t, "apply", "-f", path, "--plan", both, "--on", "a, b")
	ee, ok := errors.AsType[*exitError](err)
	if want := "a:\n  No changes: the host matches the config.\n\nb:\n  Error: it is not in the saved plan\n\nFleet: 1 host matches its config, 1 failed.\n"; !ok || ee.code != 1 || out != want {
		t.Errorf("%v: %s", err, out)
	}
	// A group is not the host that had its name.
	out, _, err = runTend(t, "apply", "-f", path, "--plan", save(`{"hosts": [{"name": "a", `+same+`}, {"name": "db", `+same+`}]}`))
	if want := path + ` has no host "db", which the saved plan has`; err == nil || err.Error() != want || out != "" {
		t.Errorf("%v: %s", err, out)
	}
}

// validate checks the config of every host with its values, and shows what is
// wrong as plan does. What only a run needs, or a connection, is no error.
func TestFleetValidate(t *testing.T) {
	path := inFleet(t, `group "a" { vars = { text = "1" } }
group "b" { vars = { text = "2" } }
host "web-1" { config = ["./base"] }
host "ci-1" {
  ssh           = env("TEND_TEST_UNSET")
  ssh_options   = ["-p", env("TEND_TEST_UNSET")]
  sudo_password = env("TEND_TEST_UNSET")
  config        = ["./base"]
  vars          = { text = "v${env("TEND_TEST_UNSET")}" }
}
host "torn-1" {
  groups = ["a", "b"]
  config = ["./base"]
}
host "typo-1" {
  config = ["./base"]
  vars   = { txet = "x" }
}
host "broken-1" { config = ["./broken"] }
host "broken-2" { config = ["./broken"] }`)
	dir := filepath.Dir(path)
	if err := os.Mkdir(filepath.Join(dir, "broken"), 0o755); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken/main.hcl")
	if err := os.WriteFile(broken, []byte("file \"x\" { paht = host.hostname }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An error names a config's file by where links lead: a Mac's temporary
	// directory is reached through one.
	broken, err := filepath.EvalSymlinks(broken)
	if err != nil {
		t.Fatal(err)
	}

	out, stderr, err := runTend(t, "validate", "-f", path)
	ee, ok := errors.AsType[*exitError](err)
	if !ok || ee.code != 1 || ee.msg != "4 of 6 hosts failed: torn-1, typo-1, broken-1, broken-2" || out != "" {
		t.Errorf("%v: %s", err, out)
	}
	for _, want := range []string{
		"torn-1:\n  Error: torn-1 gets text from two groups:\n    \"1\"  a  " + path + ":1\n",
		"\n\ntypo-1:\n  Error: " + path + ":17: typo-1: a value was given for variable \"txet\", which the host's config does not declare\n",
		"\n\nbroken-1, broken-2:\n  Error: ",
		"    on " + broken + " line 1, in file \"x\":\n",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("no %q in\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "web-1") || strings.Contains(stderr, "ci-1") {
		t.Errorf("hosts without errors in\n%s", stderr)
	}

	out, stderr, err = runTend(t, "validate", "-f", inFleet(t, "host \"a\" { config = [\"./base\"] }"))
	if err != nil || out != "The fleet is valid: 1 host.\n" || stderr != "" {
		t.Errorf("%v: %s%s", err, out, stderr)
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(cancelled{syscall.SIGINT})
	cmd := Root("")
	cmd.SetArgs([]string{"validate", "-f", path})
	if c, ok := errors.AsType[cancelled](cmd.ExecuteContext(ctx)); !ok || c.signal != syscall.SIGINT {
		t.Error("Ctrl-C did not end it")
	}
}

// test and import work on one host, and reach nothing before they know which.
func TestFleetOneHost(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	script := "#!/bin/sh\necho \"$(basename \"$0\") $*\" >> " + ran + "\nexit 255\n"
	for _, name := range []string{"docker", "ssh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const one = "host \"a\" {\n config = [\"./base\"]\n ssh_options = [\"-p\", \"2222\"]\n}\n"
	single, several := inFleet(t, one), inFleet(t, "group \"web\" {}\ngroup \"db\" {}\n"+one+`
host "b" {
  config = ["./base"]
  groups = ["web"]
}
host "c" {
  ssh    = env("TEND_TEST_UNSET")
  config = ["./base"]
  groups = ["web", "db"]
}`)
	for _, c := range []struct {
		file string
		on   []string
		err  string // before anything is reached
	}{
		{several, nil, "name one host with --on"},
		{several, []string{"--on", "a,b"}, "name one host with --on, not 2 hosts"},
		{several, []string{"--on", "web"}, "name one host with --on, not 2 hosts"},
		{several, []string{"--on", "a"}, ""},
		{several, []string{"--on", "db"}, ""},
		{single, nil, "name one host with --on"},
		{single, []string{"--on", "a"}, ""},
	} {
		for _, command := range [][]string{{"test"}, {"import", "file.x", "--ssh-option=-v"}} {
			os.Remove(ran)
			_, _, err := runTend(t, append(append(command, "-f", c.file), c.on...)...)
			log, _ := os.ReadFile(ran)
			want, wantErr := "docker run ", c.err // test leaves the host itself alone
			switch {
			case c.err != "":
				want = ""
			case command[0] == "import" && slices.Contains(c.on, "db"):
				want, wantErr = "", "c: "+c.file+":13: ssh needs the environment variable TEND_TEST_UNSET, which is not set"
			case command[0] == "import":
				// The host's own options come first, and ssh takes those.
				if want = "ssh "; !strings.Contains(string(log), " -p 2222 -v ") {
					t.Errorf("%s %s: ran %q", command[0], c.on, log)
				}
			}
			if err == nil || wantErr != "" && err.Error() != wantErr || want == "" && len(log) > 0 || !strings.HasPrefix(string(log), want) {
				t.Errorf("%s %s: err = %v, ran %q", command[0], c.on, err, log)
			}
		}
	}
}

// With a fleet file ssh runs in its directory, however that is reached, for
// every command. Without one it runs where tend does.
func TestSSHDirectory(t *testing.T) {
	path := inFleet(t, "group \"all\" {\n config = [\"./base\"]\n ssh_options = [\"-F\", \"ssh_config\"]\n}\nhost \"a\" { ssh_options = [\"-p\", \"2222\"] }\n")
	infra, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	if err := os.Symlink(infra, "link"); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho \"$(pwd -P) $*\" >> "+ran+"\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, c := range []struct{ args, dir, options string }{
		{"plan -f " + path, infra, " -p 2222 -F ssh_config -v "},
		{"plan -f link/fleet.hcl", infra, " -p 2222 -F ssh_config -v "},
		{"apply -y -f link/fleet.hcl", infra, " -p 2222 -F ssh_config -v "},
		{"facts -f link/fleet.hcl", infra, " -p 2222 -F ssh_config -v "},
		{"import file.x -f link/fleet.hcl --on a", infra, " -p 2222 -F ssh_config -v "},
		{"facts --host a", work, " -v "},
		{"plan --host a -c link/base", work, " -v "},
	} {
		os.Remove(ran)
		if _, _, err := runTend(t, append(strings.Fields(c.args), "--ssh-option=-v")...); err == nil {
			t.Errorf("%s: no error", c.args)
		}
		log, err := os.ReadFile(ran)
		if err != nil {
			t.Errorf("%s: %v", c.args, err)
		}
		// The last is the one that closes the connection.
		lines := strings.Split(strings.TrimSpace(string(log)), "\n")
		if len(lines) < 2 || !strings.HasSuffix(lines[len(lines)-1], " -O exit a") {
			t.Errorf("%s: ran %q", c.args, lines)
		}
		for _, line := range lines {
			if !strings.HasPrefix(line, c.dir+" ") || !strings.Contains(line, c.options) {
				t.Errorf("%s: ran %q, want it in %s with %q", c.args, line, c.dir, c.options)
			}
		}
	}
}

// tend hosts shows of the ssh options nothing, of a host or of a group, and
// needs none of what they read from the environment.
func TestHostsWithSSHOptions(t *testing.T) {
	t.Setenv("JUMP", "s3cret")
	path := inFleet(t, `group "all" {
  config      = ["./base"]
  ssh_options = ["-J", env("JUMP")]
}
group "web" { ssh_options = ["-p", env("TEND_TEST_UNSET")] }
host "web-1" {
  groups      = ["web"]
  ssh_options = ["-l", "hunter2"]
}`)
	t.Chdir(filepath.Dir(path))
	out, stderr, err := runTend(t, "hosts", "-f", "fleet.hcl", "--on", "web-1")
	const want = `web-1  web-1
  groups  all, web

  config  base/   all

  vars    text = "x"
            default, base/main.hcl:1
`
	if err != nil || out != want || stderr != "" {
		t.Errorf("%v\n%s%s\nwant\n%s", err, out, stderr, want)
	}
}

// fmt formats the fleet file along with the configs, once when it is in one of
// their directories.
func TestFmtFleet(t *testing.T) {
	const ugly, pretty = "host \"a\" {\nssh=\"b\"\n}\n", "host \"a\" {\n  ssh = \"b\"\n}\n"
	dir := t.TempDir()
	t.Chdir(dir)
	write := func() {
		t.Helper()
		if err := os.MkdirAll("infra", 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"fleet.hcl", "infra/fleet.hcl"} {
			if err := os.WriteFile(name, []byte(ugly), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		fleet, want string
	}{
		{filepath.Join(dir, "fleet.hcl"), "fleet.hcl\n"},
		{"infra/fleet.hcl", "fleet.hcl\ninfra/fleet.hcl\n"},
	} {
		write()
		out, _, err := runTend(t, "fmt", "--check", "-f", c.fleet)
		if err == nil || err.Error() != "these files are not formatted; run tend fmt" || out != c.want {
			t.Errorf("--check %s: %v: %s", c.fleet, err, out)
		}
		if out, _, err := runTend(t, "fmt", "-f", c.fleet); err != nil || out != c.want {
			t.Errorf("%s: %v: %s", c.fleet, err, out)
		}
		if got, _ := os.ReadFile(c.fleet); string(got) != pretty {
			t.Errorf("%s is %s", c.fleet, got)
		}
		if info, err := os.Stat(c.fleet); err != nil || info.Mode().Perm() != 0o600 { // it can have passwords
			t.Errorf("%s: %v, %v", c.fleet, info.Mode(), err)
		}
	}
	// Nothing is formatted when the fleet file is not there.
	write()
	if out, _, err := runTend(t, "fmt", "-f", "missing.hcl"); !errors.Is(err, os.ErrNotExist) || out != "" {
		t.Errorf("a missing file: %v: %s", err, out)
	}
	if got, _ := os.ReadFile("fleet.hcl"); string(got) != ugly {
		t.Errorf("a missing file: fleet.hcl is %s", got)
	}
}
