package resource

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"testing"
)

func TestCommandMissing(t *testing.T) {
	c := &Ctx{Context: context.Background()}
	for _, tc := range []struct {
		cmd  Command
		want bool
	}{
		{Command{Name: "tend-no-such-command"}, true},
		{Command{Name: "/nonexistent/tend"}, true},
		{Command{Name: "sh", Args: []string{"-c", "exit 1"}}, false},
		// It ran and failed, printing "No such file or directory".
		{Command{Name: "ls", Args: []string{"/nonexistent"}}, false},
	} {
		for name, run := range map[string]func(Command) (string, error){"Run": c.Run, "Output": c.Output} {
			_, err := run(tc.cmd)
			if err == nil {
				t.Fatalf("%s %s: no error", name, tc.cmd.Name)
			}
			if got := CommandMissing(err); got != tc.want {
				t.Errorf("%s %s %v: CommandMissing(%v) = %v, want %v", name, tc.cmd.Name, tc.cmd.Args, err, got, tc.want)
			}
		}
	}
	if CommandMissing(nil) {
		t.Error("CommandMissing(nil) = true")
	}
}

// sh is a Command running script with sh -c.
func sh(script string) Command { return Command{Name: "sh", Args: []string{"-c", script}} }

func TestRun(t *testing.T) {
	c := &Ctx{Context: context.Background()}

	// stdout and stderr in the order the command wrote them.
	out, err := c.Run(sh("echo a; echo b >&2; echo c"))
	if err != nil || out != "a\nb\nc\n" {
		t.Errorf("Run = %q, %v; want %q", out, err, "a\nb\nc\n")
	}

	out, err = c.Run(sh("echo a; echo b >&2; exit 3"))
	if out != "a\nb" {
		t.Errorf("failed Run's output = %q, want %q", out, "a\nb")
	}
	if err == nil || err.Error() != "sh: exit status 3\na\nb" {
		t.Errorf("failed Run's error = %v", err)
	}

	out, err = c.Run(Command{Name: "sh", Args: []string{"-c", "cat; echo $TEND_X"}, Stdin: "in\n", Env: []string{"TEND_X=x"}})
	if err != nil || out != "in\nx\n" {
		t.Errorf("Run with stdin and env = %q, %v", out, err)
	}
}

func TestOutput(t *testing.T) {
	c := &Ctx{Context: context.Background()}

	// Success: stdout alone, as printed; stderr dropped.
	out, err := c.Output(sh("echo out; echo err >&2"))
	if err != nil || out != "out\n" {
		t.Errorf("Output = %q, %v; want %q", out, err, "out\n")
	}
	out, err = c.Output(sh("echo err >&2"))
	if err != nil || out != "" {
		t.Errorf("Output of stderr alone = %q, %v; want \"\"", out, err)
	}

	// Failure: stdout returned; the error holds stderr, then stdout, each
	// trimmed, and wraps the exit error.
	for _, tc := range []struct {
		script, out, err string
	}{
		{"echo out; echo err >&2; exit 1", "out\n", "sh: exit status 1\nerr\nout"},
		{"echo err >&2; echo out; exit 1", "out\n", "sh: exit status 1\nerr\nout"},
		{"printf '\\n  e1\\ne2 \\n\\n' >&2; printf ' o1\\n\\no2\\n\\n'; exit 2", " o1\n\no2\n\n", "sh: exit status 2\ne1\ne2\no1\n\no2"},
		{"echo err >&2; exit 1", "", "sh: exit status 1\nerr"},
		{"echo out; exit 1", "out\n", "sh: exit status 1\nout"},
		{"echo; echo ' ' >&2; exit 1", "\n", "sh: exit status 1"},
		{"exit 4", "", "sh: exit status 4"},
	} {
		out, err := c.Output(sh(tc.script))
		if out != tc.out {
			t.Errorf("%s: output %q, want %q", tc.script, out, tc.out)
		}
		if err == nil || err.Error() != tc.err {
			t.Errorf("%s: error %q, want %q", tc.script, err, tc.err)
			continue
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Errorf("%s: errors.As finds no *exec.ExitError in %v", tc.script, err)
		}
		if CommandMissing(err) {
			t.Errorf("%s: CommandMissing(%v) = true", tc.script, err)
		}
	}
	_, err = c.Output(sh("echo out; echo err >&2; exit 1"))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("exit code of %v: want 1", err)
	}

	// A missing command: the start error, wrapped.
	out, err = c.Output(Command{Name: "tend-no-such-command"})
	if out != "" || !CommandMissing(err) || !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("missing command: %q, %v", out, err)
	}
	if err == nil || err.Error() != `tend-no-such-command: exec: "tend-no-such-command": executable file not found in $PATH` {
		t.Errorf("missing command's error = %q", err)
	}

	// Stdin and Env, as Run takes them.
	out, err = c.Output(Command{Name: "sh", Args: []string{"-c", "cat; echo $TEND_X; echo notice >&2"}, Stdin: "in\n", Env: []string{"TEND_X=x"}})
	if err != nil || out != "in\nx\n" {
		t.Errorf("Output with stdin and env = %q, %v", out, err)
	}

	// A user that does not exist: UserMissing, nothing run.
	_, err = c.Output(Command{Name: "true", User: "tend-no-such-user"})
	if !UserMissing(err) {
		t.Errorf("unknown user: %v is not UserMissing", err)
	}
}

// TestRunAsWithoutHome: a user whose home is not a directory, as a system
// account's /nonexistent, runs commands from /.
func TestRunAsWithoutHome(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	p := exec.Command("true")
	if err := runAs(p, cur.Username); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(cur.HomeDir); err == nil && fi.IsDir() && p.Dir != cur.HomeDir {
		t.Errorf("dir %q, want the home %q", p.Dir, cur.HomeDir)
	}
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skip(err)
	}
	if fi, err := os.Stat(nobody.HomeDir); err == nil && fi.IsDir() {
		t.Skipf("nobody's home %s exists", nobody.HomeDir)
	}
	p = exec.Command("true")
	if err := runAs(p, "nobody"); err != nil {
		t.Fatal(err)
	}
	if p.Dir != "/" {
		t.Errorf("dir %q, want /", p.Dir)
	}
}
