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
