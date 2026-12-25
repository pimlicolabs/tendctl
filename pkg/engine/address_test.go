package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// execs is a host for execs: their commands write what they do to a log.
type execs struct {
	*watched
	user string
}

func newExecs(t *testing.T) execs {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return execs{watch(t), u.Username}
}

// exec is one whose command and undo log their name, and whose check is a file.
func (x execs) exec(name, done, more string) string {
	return fmt.Sprintf("exec %q {\n command = \"echo run %[2]s >> DIR/log; touch DIR/%[2]s\"\n undo = \"echo undo %[2]s >> DIR/log; rm -f DIR/%[2]s\"\n user = %[3]q\n %[4]s\n}\n", name, done, x.user, more)
}

func unless(done, words string) string { return "unless = \"test -e DIR/" + done + words + "\"" }

// ran returns what ran since it was asked last.
func (x execs) ran() string {
	x.t.Helper()
	log := filepath.Join(x.dir, "log")
	raw, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		x.t.Fatal(err)
	}
	os.Remove(log)
	return strings.ReplaceAll(strings.TrimSpace(string(raw)), "\n", ", ")
}

// step applies src and checks the plan, by action and address, and what ran. The
// plan after it is empty.
func (x execs) step(what, src, plan, ran string) *Plan {
	x.t.Helper()
	p := x.apply(what, src)
	if got := actions(p); got != plan {
		x.t.Errorf("%s: plan %s, want %s", what, got, plan)
	}
	if got := x.ran(); got != ran {
		x.t.Errorf("%s: ran %q, want %q", what, got, ran)
	}
	if after := x.plan(what+", again", src); !after.Done() || after.HasDrift() {
		x.t.Errorf("%s: not converged: %+v", what, after)
	}
	return p
}

// An exec is the same one whatever its attributes say: undo runs only when it
// leaves the config, and the command when the check that it has now fails.
func TestExecEdited(t *testing.T) {
	x := newExecs(t)
	x.step("new", x.exec("x", "a", unless("a", "")), "exec.x:create", "run a")
	p := x.step("the guard in other words", x.exec("x", "a", unless("a", " && true")), "exec.x:update", "")
	if ch := p.Changes[0]; !ch.Recorded || ch.ID != "exec.x" || len(ch.Diff) != 1 || ch.Diff[0].Attr != "unless" || !strings.HasSuffix(ch.Diff[0].New.(string), "&& true") {
		t.Errorf("%+v", ch)
	}
	x.step("from unless to creates", x.exec("x", "a", `creates = "DIR/a"`), "exec.x:update", "")
	p = x.step("another check, which fails", x.exec("x", "b", unless("b", "")), "exec.x:update", "run b")
	if ch := p.Changes[0]; ch.Recorded {
		t.Errorf("%+v", ch)
	}
	x.step("a variable", x.exec("x", "b", unless("b", "")+"\nenv = { A = \"1\" }"), "exec.x:update", "")
	x.step("undo and the command", x.exec("x", "c", unless("b", "")+"\nenv = { A = \"1\" }"), "exec.x:update", "")
	// The undo is that of the last apply.
	x.step("gone", "", "exec.x:delete", "undo c")
}

// A new check that fails while the old one does too runs the command once.
func TestExecEditedAndUndone(t *testing.T) {
	x := newExecs(t)
	x.step("new", x.exec("x", "a", unless("a", "")), "exec.x:create", "run a")
	os.Remove(filepath.Join(x.dir, "a"))
	p := x.step("both", x.exec("x", "b", unless("b", "")), "exec.x:create", "run b")
	if len(p.Drift) != 1 || len(p.Changes[0].Diff) != 3 {
		t.Errorf("%+v", p)
	}
}

// What changes on the host starts triggers; what tend only records does not.
func TestExecEditedTriggers(t *testing.T) {
	x := newExecs(t)
	after := x.exec("y", "y", unless("y", "")+"\ntriggered_by = exec.x")
	x.step("new", x.exec("x", "a", unless("a", ""))+after, "exec.x:create exec.y:create", "run a, run y")
	x.step("in other words", x.exec("x", "a", unless("a", " && true"))+after, "exec.x:update", "")
	x.step("another check", x.exec("x", "b", unless("b", ""))+after, "exec.x:update exec.y:trigger", "run b, run y")
}

// The check is asked again when the exec has its turn, as that of a new one is: an
// earlier resource can have changed what it looks at.
func TestExecEditedAsksAgain(t *testing.T) {
	x := newExecs(t)
	src := func(clean, check string) string {
		return x.exec("clean", clean, unless(clean, "")+"\n") + x.exec("x", "a", check+"\ndepends_on = [exec.clean]")
	}
	first := strings.Replace(src("one", unless("a", "")), "touch DIR/one", "touch DIR/one; rm -f DIR/a", 1)
	x.step("new", first, "exec.clean:create exec.x:create", "run one, run a")
	second := strings.Replace(src("two", unless("a", " && true")), "touch DIR/two", "touch DIR/two; rm -f DIR/a", 1)
	x.step("again", second, "exec.clean:update exec.x:update", "run two, run a")

	// But not when only the command changed: that of an exec that did not change is
	// not asked either.
	third := strings.NewReplacer("touch DIR/two", "touch DIR/three; rm -f DIR/a", "/two", "/three", "undo a", "undo a twice").Replace(src("two", unless("a", " && true")))
	p := x.apply("only its undo", third)
	if got := actions(p); got != "exec.clean:update exec.x:update" || !p.Changes[1].Recorded {
		t.Errorf("plan %s", got)
	}
	if got := x.ran(); got != "run two" {
		t.Errorf("ran %q", got)
	}
}

// Two execs can have the same check, as those that only run when triggered have.
func TestExecsOfOneCheck(t *testing.T) {
	x := newExecs(t)
	src := x.exec("a", "a", `unless = "true"`) + x.exec("b", "b", `unless = "true"`)
	x.step("both", src, "exec.a:create(adopt) exec.b:create(adopt)", "")
}

// A renamed exec is known by its check, with the variables that this has: nothing
// runs. Of two with the same one, that with the same undo is meant.
func TestExecRenamed(t *testing.T) {
	x := newExecs(t)
	x.step("new", x.exec("a", "a", unless("a", "")), "exec.a:create", "run a")
	p := x.step("renamed", x.exec("b", "a", unless("a", "")), "exec.b:move", "")
	if p.Changes[0].MovedFrom != "exec.a" {
		t.Errorf("%+v", p.Changes[0])
	}
	x.step("renamed, with another command", x.exec("c", "c", unless("a", "")), "exec.c:update", "")
	x.step("gone", "", "exec.c:delete", "undo c")

	users := func(names string) string {
		return "exec \"user\" {\n for_each = toset([" + names + "])\n command = \"echo run $U >> DIR/log; touch DIR/$U\"\n undo = \"echo undo $U >> DIR/log; rm DIR/$U\"\n unless = \"test -e DIR/$U\"\n env = { U = each.key }\n user = \"" + x.user + "\"\n}\n"
	}
	x.step("users", users(`"ann", "bob"`), `exec.user["ann"]:create exec.user["bob"]:create`, "run ann, run bob")
	x.step("one for another", users(`"ann", "dan"`), `exec.user["bob"]:delete exec.user["dan"]:create`, "undo bob, run dan")
	x.step("no users", "", `exec.user["dan"]:delete exec.user["ann"]:delete`, "undo dan, undo ann")

	both := `unless = "true"` + "\nlifecycle { on_remove = \"delete\" }"
	x.step("two", x.exec("a", "a", both)+x.exec("b", "b", both), "exec.a:create(adopt) exec.b:create(adopt)", "")
	x.step("the second renamed", x.exec("c", "b", both), "exec.a:delete exec.c:move", "undo a")
}

// A name that the config had already goes on with its own exec, whatever that is
// now: the undo of the name that is gone runs, which the plan says.
func TestExecNameTaken(t *testing.T) {
	x := newExecs(t)
	x.step("new", x.exec("x", "a", unless("a", ""))+x.exec("y", "b", unless("b", "")), "exec.x:create exec.y:create", "run a, run b")
	p := x.step("the first goes, the second gets its name", x.exec("x", "b", unless("b", "")), "exec.y:delete exec.x:update", "undo b, run b")
	if p.Changes[1].Recorded {
		t.Error("the plan says that nothing runs")
	}
}

// What is owed to an exec follows it to its new name.
func TestExecRenamedWhileDue(t *testing.T) {
	x := newExecs(t)
	file := func(text string) string {
		return "file \"f\" {\n path = \"DIR/f\"\n content = \"" + text + "\"\n OWN}\n"
	}
	src := func(name, text, command string) string {
		return file(text) + strings.Replace(x.exec(name, "a", unless("a", "")+"\ntriggered_by = file.f"), "echo run", command+"; echo run", 1)
	}
	x.step("new", src("a", "1", "true"), "file.f:create exec.a:create", "run a")
	if _, err := x.e.Apply(context.Background(), x.graph(src("a", "2", "exit 3")), nil); err == nil {
		t.Fatal("the command did not fail")
	}
	x.step("renamed", src("b", "2", "true"), "exec.b:update", "run a")
}

// The state of a tend that knew an exec by the text of its check: nothing changes
// and nothing runs, also when the name in the config is another one now, and what
// was due still is.
func TestExecStateFromBefore(t *testing.T) {
	for _, name := range []string{"x", "renamed"} {
		x := newExecs(t)
		src := x.exec("x", "a", unless("a", "")+"\ntriggered_by = file.f") + "file \"f\" {\n path = \"DIR/f\"\n content = \"1\"\n OWN}\n"
		x.step("new", src, "file.f:create exec.x:create", "run a")
		st, err := x.e.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		old := "unless test -e " + x.dir + "/a"
		st.Resources["exec.x"].ID = old
		if err := x.e.Store.Save(st); err != nil {
			t.Fatal(err)
		}
		if p := x.plan("after the upgrade", src); !p.Done() || p.HasDrift() {
			t.Errorf("%+v", p)
		}
		st.Owe("exec "+old, "exec.x", "file.f", state.Owed{Since: time.Now().UTC()})
		if err := x.e.Store.Save(st); err != nil {
			t.Fatal(err)
		}
		src = strings.Replace(src, `exec "x"`, `exec "`+name+`"`, 1)
		p := x.plan("due", src)
		if len(p.Changes) != 1 || len(p.Changes[0].Due) != 1 {
			t.Errorf("%s: %+v", name, p)
		}
		x.apply("due", src)
		if got := x.ran(); got != "run a" {
			t.Errorf("%s: ran %q", name, got)
		}
		st, err = x.e.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if rec := st.Resources["exec."+name]; rec == nil || rec.ID != "exec."+name || len(st.Due) != 0 || len(st.Resources) != 2 {
			t.Errorf("%s: %+v, due %+v", name, st.Resources, st.Due)
		}
	}
}

// The old exec that an interrupted apply of such a tend left to be undone is the same
// one now: it is forgotten.
func TestExecDeposedBefore(t *testing.T) {
	x := newExecs(t)
	src := x.exec("x", "a", unless("a", ""))
	x.step("new", src, "exec.x:create", "run a")
	st, err := x.e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	old := *st.Resources["exec.x"]
	old.ID = "unless true"
	st.Deposed = append(st.Deposed, &old)
	if err := x.e.Store.Save(st); err != nil {
		t.Fatal(err)
	}
	x.step("after the upgrade", src, "exec.x:forget", "")
}

// An import finds the record of an exec by its address, or by its check when it
// was renamed.
func TestExecImported(t *testing.T) {
	for _, name := range []string{"x", "renamed"} {
		x := newExecs(t)
		os.WriteFile(filepath.Join(x.dir, "a"), nil, 0o600)
		x.step("there", x.exec("x", "a", unless("a", "")), "exec.x:create(adopt)", "")
		out, err := x.e.Import(context.Background(), x.graph(x.exec(name, "a", unless("a", ""))), graph.Import{To: "exec." + name})
		if err != nil || len(out) != 1 || out[0].Pending {
			t.Fatalf("%+v, %v", out, err)
		}
		x.apply("gone", "")
		if got := x.ran(); got != "undo a" {
			t.Errorf("%s: ran %q", name, got)
		}
	}
}

// A plan has what a new exec runs: one that was approved for another command or
// check is not this one. What is sensitive is in it as a digest.
func TestExecApproval(t *testing.T) {
	x := newExecs(t)
	src := x.exec("x", "a", unless("a", "")+"\nenv = { S = var.s }")
	raw, err := json.Marshal(x.plan("saved", src))
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{x.exec("x", "b", unless("a", "")+"\nenv = { S = var.s }"), x.exec("x", "a", unless("b", "")+"\nenv = { S = var.s }")} {
		var p Plan
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if _, err := x.e.Apply(context.Background(), x.graph(other), &p); err == nil || !strings.Contains(err.Error(), "the host changed since") {
			t.Errorf("err = %v", err)
		}
	}
	x.vars["s"] = hunter3
	var p Plan
	json.Unmarshal(raw, &p)
	if i := slices.IndexFunc(p.Changes[0].Diff, func(d FieldDiff) bool { return d.Attr == "env" }); i < 0 || !strings.HasPrefix(p.Changes[0].Diff[i].New.(string), "hmac:") {
		t.Errorf("%+v", p.Changes[0])
	}
	if _, err := x.e.Apply(context.Background(), x.graph(src), &p); err == nil {
		t.Error("applied for another secret")
	}
}
