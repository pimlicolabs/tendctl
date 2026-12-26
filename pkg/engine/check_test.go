package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// checked is an exec that counts as done by check, for who runs the test.
func checked(t *testing.T, command, check, more string) string {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("exec \"x\" {\n command = %q\n %s\n user = %q\n irreversible = true\n%s\n}\n", command, check, u.Username, more)
}

// The check of an exec that still fails after its command: the error says so,
// with the end of what the check printed.
func TestCheckFailsAfterApply(t *testing.T) {
	for name, c := range map[string]struct{ check, more, want string }{
		"creates":      {`creates = "/none/x"`, "", "exec.x: the command succeeded, but it did not create /none/x"},
		"unless":       {`unless = "echo quota is off; echo and so is mail >&2; false"`, "", "exec.x: the command succeeded, but its unless still fails:\nquota is off\nand so is mail"},
		"quiet":        {`unless = "false"`, "", "exec.x: the command succeeded, but its unless still fails"},
		"many lines":   {`unless = "seq 1 30; false"`, "", "exec.x: the command succeeded, but its unless still fails:\n...\n21\n22\n23\n24\n25\n26\n27\n28\n29\n30"},
		"a long line":  {`unless = "printf %0500d 7; false"`, "", "exec.x: the command succeeded, but its unless still fails:\n" + strings.Repeat("0", 200) + "..."},
		"a script":     {`unless = "#!/none/python3\n"`, "", "exec.x: the command succeeded, but its unless cannot run without /none/python3"},
		"sensitive":    {`unless = "echo $S | rev; false"`, "env = { S = var.s }", "exec.x: the command succeeded, but its unless still fails" + hiddenOutput},
		"quiet secret": {`unless = "test -z \"$S\""`, "env = { S = var.s }", "exec.x: the command succeeded, but its unless still fails"},
	} {
		w := watch(t)
		w.what = name
		_, err := w.e.Apply(context.Background(), w.graph(checked(t, "true", c.check, c.more)), nil)
		if w.said(nil, err); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v\nwant %s", name, err, c.want)
		}
	}

	// What it reads of another resource's secret is taken out before the text is
	// cut, which could leave a part of it.
	w := watch(t)
	src := "file \"env\" {\n path = \"DIR/env\"\n content = \"${var.s}\\n\"\n OWN}\n"
	_, err := w.e.Apply(context.Background(), w.graph(src+checked(t, "true", `unless = "printf %0195d 7; cat DIR/env; false"`, "depends_on = [file.env]")), nil)
	if w.said(nil, err); err == nil || !strings.HasSuffix(err.Error(), "7(sens...") {
		t.Errorf("err = %v", err)
	}
}

// The check of an exec that fails since: the plan says that, and does not call
// the exec deleted.
func TestCheckDrift(t *testing.T) {
	for name, c := range map[string]struct{ check, more, reason, printed string }{
		"creates":   {`creates = "DIR/made"`, "", "its creates path DIR/made does not exist", ""},
		"unless":    {`unless = "echo no DIR/made; test -e DIR/made"`, "", "its unless fails", "no DIR/made"},
		"quiet":     {`unless = "test -e DIR/made"`, "", "its unless fails", ""},
		"sensitive": {`unless = "echo $S | rev; test -e DIR/made"`, "env = { S = var.s }", "its unless fails", "(output hidden)"},
	} {
		w := watch(t)
		src := checked(t, "touch DIR/made", c.check, c.more)
		w.apply(name, src)
		if p := w.plan(name, src); !p.Done() || p.HasDrift() {
			t.Errorf("%s: %+v", name, p)
		}
		if err := os.Remove(filepath.Join(w.dir, "made")); err != nil {
			t.Fatal(err)
		}
		p := w.plan(name, src)
		if len(p.Drift) != 1 || !p.Drift[0].Gone || p.Drift[0].Reason != strings.ReplaceAll(c.reason, "DIR", w.dir) || p.Drift[0].Printed != strings.ReplaceAll(c.printed, "DIR", w.dir) {
			t.Errorf("%s: %+v", name, p.Drift)
		}
	}

	// Who asks to see what is hidden sees it, in the plan that nothing saves.
	w := watch(t)
	src := checked(t, "touch DIR/made", `unless = "echo $S | rev; test -e DIR/made"`, "env = { S = var.s }")
	w.apply("reveal", src)
	os.Remove(filepath.Join(w.dir, "made"))
	w.e.Reveal = true
	if p := w.plan("reveal", src); p.Drift[0].Printed != "(output hidden)" || p.Clear.Drift[0].Printed != "terceS-2retnuh" {
		t.Errorf("%+v, clear %+v", p.Drift, p.Clear.Drift)
	}
	os.Mkdir(filepath.Join(w.dir, "made"), 0o700)
	src = checked(t, "rmdir DIR/made", `unless = "echo $S | rev; test ! -e DIR/made"`, "env = { S = var.s }")
	if _, err := w.e.Apply(context.Background(), w.graph(strings.Replace(src, "rmdir", "true", 1)), nil); err == nil || !strings.HasSuffix(err.Error(), "still fails:\nterceS-2retnuh") {
		t.Errorf("err = %v", err)
	}

	// The check is that of the last apply, whose environment it had.
	w = watch(t)
	src = checked(t, "touch DIR/made", `unless = "echo $S; test -e DIR/made"`, `env = { S = "before" }`)
	w.apply("changed", src)
	os.Remove(filepath.Join(w.dir, "made"))
	if p := w.plan("changed", strings.Replace(src, "before", "now", 1)); p.Drift[0].Printed != "before" {
		t.Errorf("%+v", p.Drift)
	}
}

// A check that never passed did not stop to: the plan after the apply that failed
// says no more than that it fails.
func TestCheckNeverPassed(t *testing.T) {
	for check, want := range map[string]string{`unless = "false"`: "its unless fails", `creates = "/none/x"`: "its creates path /none/x does not exist"} {
		w := watch(t)
		src := checked(t, "true", check, "")
		if _, err := w.e.Apply(context.Background(), w.graph(src), nil); err == nil {
			t.Fatal("no error")
		}
		if p := w.plan(check, src); len(p.Drift) != 1 || p.Drift[0].Reason != want {
			t.Errorf("%s: %+v", check, p.Drift)
		}
	}
}

// A check can print another text each time, such as one with the time: that
// makes no other plan.
func TestCheckPrintsAnother(t *testing.T) {
	w := watch(t)
	src := checked(t, "touch DIR/made", `unless = "date +%N; test -e DIR/made"`, "")
	w.apply("made", src)
	os.Remove(filepath.Join(w.dir, "made"))
	p := w.plan("gone", src)
	if len(p.Drift) != 1 || p.Drift[0].Printed == "" {
		t.Fatalf("%+v", p.Drift)
	}
	if _, err := w.e.Apply(context.Background(), w.graph(src), p); err != nil {
		t.Fatal(err)
	}
	// Another change is the only one that is named.
	if _, err := w.e.Apply(context.Background(), w.graph(src), p); !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), "drift exec.x: in the approved plan") {
		t.Errorf("err = %v", err)
	}
	os.Remove(filepath.Join(w.dir, "made"))
	p.Changes = nil
	if _, err := w.e.Apply(context.Background(), w.graph(src), p); !errors.Is(err, ErrPlanChanged) || strings.Contains(err.Error(), "drift") {
		t.Errorf("err = %v", err)
	}
}
