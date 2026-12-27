package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

const hunter = "hunter2-Secret"

// tend runs a command and returns everything that it prints, and its error.
func tend(t *testing.T, args ...string) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	root := Root("test")
	root.SetArgs(args)
	err = root.ExecuteContext(context.Background())
	os.Stdout, os.Stderr = stdout, stderr
	w.Close()
	text := <-out
	if err != nil {
		text += "Error: " + err.Error()
	}
	return text, err
}

// onTerminal makes the output one, as far as tend can tell.
func onTerminal(t *testing.T, is bool) {
	was := isTerminal
	isTerminal = func(*os.File) bool { return is }
	t.Cleanup(func() { isTerminal = was })
}

// project writes a config and a fleet file with a secret and works there.
func project(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(u.Gid)
	if err != nil {
		t.Fatal(err)
	}
	own := " owner = \"" + u.Username + "\"\n group = \"" + g.Name + "\"\n"
	for name, content := range map[string]string{
		"config/main.hcl": "variable \"s\" { sensitive = true }\nvariable \"n\" { default = \"plain\" }\nfile \"x\" {\n path = \"" + dir + "/x\"\n content = \"a\\nT=${var.s}\\n\"\n" + own + "}\n",
		"wrong/main.hcl":  "variable \"s\" {\n type = number\n sensitive = true\n}\n",
		"fleet.hcl": "locals {\n s = sensitive(\"" + hunter + "\")\n}\nhost \"web-1\" {\n ssh = sensitive(\"me@" + hunter + "\")\n config = [\"./config\"]\n vars = { s = local.s }\n}\n" +
			"host \"db-1\" {\n config = [\"./config\"]\n vars = { s = sensitive(env(\"S_FROM_ENV\")), n = env(\"S_FROM_ENV\") }\n}\n" +
			"host \"bad\" {\n config = [\"./wrong\"]\n vars = { s = local.s }\n}\n",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("S_FROM_ENV", hunter)
	t.Setenv("TEND_VAR_s", hunter)
}

// No command prints a sensitive value: from the plan, over a saved one, to the
// drift, and what is wrong with a value.
func TestNoCommandShowsSensitive(t *testing.T) {
	project(t)
	onTerminal(t, true) // which alone shows nothing
	for _, name := range []string{"SHOW_SENSITIVE", "TEND_SHOW_SENSITIVE", "TEND_VAR_show_sensitive", "TEND_REVEAL"} {
		t.Setenv(name, "true")
	}
	run := func(want string, args ...string) string {
		t.Helper()
		out, _ := tend(t, args...)
		if strings.Contains(out, hunter) || !strings.Contains(out, want) {
			t.Errorf("tend %s, want %q:\n%s", strings.Join(args, " "), want, out)
		}
		return out
	}
	one := []string{"-c", "config", "--state-dir", "state"}
	with := func(command string, more ...string) []string {
		return append(append([]string{command}, one...), more...)
	}
	run("content: (sensitive)", with("plan")...)
	saved := run(`"sensitive": true`, with("plan", "--json")...)
	if err := os.WriteFile("plan.json", []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	run("the host changed since the plan was made", with("apply", "--plan", "plan.json", "--var", "s=another")...)
	run("Apply complete", with("apply", "--plan", "plan.json")...)
	run("No changes", with("plan")...)
	if err := os.WriteFile("x", []byte("a\nT="+hunter+"\nmore\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("Changed outside tend", with("plan")...)
	run("content: (sensitive)", with("apply", "--yes")...)
	run("is valid", "validate", "-c", "config")
	run("must be number", "validate", "-c", "wrong")
	run("must be number", "plan", "-c", "wrong", "--state-dir", "state")
	run("must be number", "import", "-c", "wrong", "--state-dir", "state", "file.x")
	run("tend's own now", with("import", "file.x")...)
	run("expected name=value", "plan", "-c", "config", "--var", hunter)
	run("must be number", "validate", "-f", "fleet.hcl")
	run("(sensitive)", "hosts", "-f", "fleet.hcl")
	run("s = (sensitive)", "hosts", "-f", "fleet.hcl", "--on", "web-1,db-1")
	run("must be number", "hosts", "-f", "fleet.hcl", "--on", "bad")
}

// What a program printed for a resource with a sensitive value is shown by an
// apply with --show-sensitive, of a host as of a fleet's, and by nothing else.
func TestShowSensitiveOutput(t *testing.T) {
	project(t)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("fails", 0o755); err != nil {
		t.Fatal(err)
	}
	config := "variable \"s\" { sensitive = true }\nexec \"x\" {\n command = \"echo $S | rev; exit 3\"\n creates = \"/none/x\"\n user = \"" + u.Username + "\"\n env = { S = var.s }\n irreversible = true\n}\n"
	if err := os.WriteFile("fails/main.hcl", []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	const reversed = "terceS-2retnuh"
	apply := []string{"apply", "-c", "fails", "--state-dir", "state", "--yes"}
	onTerminal(t, true)
	out, err := tend(t, apply...)
	if err == nil || strings.Contains(out, reversed) || !strings.Contains(out, "exit status 3 (output hidden)") || strings.Count(out, "--show-sensitive") != 1 {
		t.Errorf("without the flag: %s", out)
	}
	if out, err := tend(t, append(apply, "--show-sensitive")...); err == nil || !strings.Contains(out, reversed) || strings.Contains(out, "hidden") {
		t.Errorf("with it: %s", out)
	}
	// Errors go to stderr: that has to be a terminal as well.
	isTerminal = func(f *os.File) bool { return f != os.Stderr }
	stderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	os.Stderr = w
	err = (&flags{reveal: true}).checkReveal(false, false)
	os.Stderr = stderr
	if err == nil || !strings.Contains(err.Error(), "only on a terminal") {
		t.Errorf("errors to a file: %v", err)
	}
}

// ssh writes a HostName of its options in lower case, and expands the ~ of a key.
func TestSSHOptionsHidden(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho no such identity: /root/.ssh/deploy-secret >&2\necho connect to host secret-host.example port 22: refused >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(t.TempDir())
	t.Setenv("KEY", "~/.ssh/deploy-secret")
	if err := os.Mkdir("config", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("config/main.hcl", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	onTerminal(t, true)
	for _, options := range []string{`["-o", sensitive("HostName=Secret-Host.Example"), "-i", "~/.ssh/other"]`, `["-i", env("KEY")]`} {
		if err := os.WriteFile("fleet.hcl", []byte("host \"web-1\" {\n ssh = \"me@h\"\n config = [\"./config\"]\n ssh_options = "+options+"\n}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, command := range []string{"plan", "apply"} {
			out, err := tend(t, command, "-f", "fleet.hcl")
			if err == nil || strings.Contains(out, "secret") || !strings.Contains(out, "exit status 255") || !strings.Contains(out, "--show-sensitive") {
				t.Errorf("%s with %s: %s", command, options, out)
			}
			if out, _ := tend(t, command, "-f", "fleet.hcl", "--show-sensitive"); !strings.Contains(out, "secret-host.example") || !strings.Contains(out, "deploy-secret") {
				t.Errorf("%s with %s, shown: %s", command, options, out)
			}
		}
		if out, err := tend(t, "import", "-f", "fleet.hcl", "--on", "web-1", "file.x"); err == nil || strings.Contains(out, "secret") {
			t.Errorf("import with %s: %s", options, out)
		}
	}
}

func TestShowSensitive(t *testing.T) {
	project(t)
	plan := []string{"plan", "-c", "config", "--state-dir", "state", "--show-sensitive"}
	apply := []string{"apply", "-c", "config", "--state-dir", "state", "--show-sensitive", "--yes"}
	hosts := []string{"hosts", "-f", "fleet.hcl", "--show-sensitive"}
	details := append(hosts, "--on", "web-1,db-1")

	onTerminal(t, false)
	for _, args := range [][]string{plan, apply, hosts, details, {"plan", "-f", "fleet.hcl", "--show-sensitive"}, {"apply", "-f", "fleet.hcl", "--show-sensitive"}} {
		if out, err := tend(t, args...); err == nil || !strings.Contains(err.Error(), "only on a terminal") || strings.Contains(out, hunter) {
			t.Errorf("%v: %s", args, out)
		}
	}
	onTerminal(t, true)
	for _, args := range [][]string{append(plan, "--json"), {"plan", "-f", "fleet.hcl", "--show-sensitive", "--json"}, append(apply, "--plan", "x"), append(apply, "--plan", "")} {
		if out, err := tend(t, args...); err == nil || !strings.Contains(err.Error(), "--show-sensitive cannot be used with") || strings.Contains(out, hunter) {
			t.Errorf("%v: %s", args, out)
		}
	}
	for _, c := range []struct {
		args []string
		want []string
	}{
		{plan, []string{"+T=" + hunter}},
		{apply, []string{"+T=" + hunter, "Apply complete"}},
		{hosts, []string{"me@" + hunter}},
		{details, []string{"me@" + hunter, "s = \"" + hunter + "\"", "n = (from the environment)"}},
	} {
		out, err := tend(t, c.args...)
		if err != nil {
			t.Errorf("%v: %s", c.args, out)
		}
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("%v: no %q in\n%s", c.args, want, out)
			}
		}
	}
	// What is saved has none.
	out, err := tend(t, "plan", "-c", "config", "--state-dir", "state", "--json", "--var", "s=other")
	if err != nil || !json.Valid([]byte(out)) || strings.Contains(out, hunter) {
		t.Errorf("%v: %s", err, out)
	}
	// It is no flag of what else prints.
	for _, command := range []string{"import", "validate", "test", "facts", "schema"} {
		if _, err := tend(t, command, "--show-sensitive"); err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Errorf("%s: %v", command, err)
		}
	}
}
