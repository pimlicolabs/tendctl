package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// The plan shows what a resource that leaves the config is to tend, and what
// happens to it and with it.
func TestRenderOwnership(t *testing.T) {
	p := &engine.Plan{Changes: []engine.Change{
		{Address: "file.a", ID: "/a", Action: engine.Delete, Ownership: state.Owned, Takes: []string{"/x", "/y"}},
		{Address: "file.b", ID: "/b", Action: engine.Forget, Ownership: state.Adopted},
		{Address: "file.c", ID: "/c", Action: engine.Undecided, Ownership: state.Adopted},
		{Address: "hostname.h", ID: "hostname", Action: engine.Delete, Setting: true},
		{Address: "file.d", ID: "/d2", OldID: "/d1", Action: engine.Replace, OldAction: engine.Undecided},
		{Address: "file.d", ID: "/d4", OldID: "/d3", Action: engine.Replace, OldAction: engine.Delete, Takes: []string{"/z"}},
		{Address: "file.e", ID: "/e", Action: engine.Create, Adopt: true, Diff: []engine.FieldDiff{{Attr: "mode", Old: "0600", New: "0644"}}},
		{Address: "file.f", ID: "/f", Action: engine.Create, Import: true},
		{Address: "file.g", ID: "/g", Action: engine.Import, Import: true},
		{Address: "directory.h", ID: "/h", Action: engine.Create, Setting: true, Absent: true, Diff: []engine.FieldDiff{{Attr: "mode", Old: "0755"}}, Takes: []string{"a", "b/"}},
		{Address: "file.i", ID: "/i", Action: engine.Create, Setting: true, Absent: true},
		{Address: "file.j", ID: "/j2", OldID: "/j1", Action: engine.Replace, OldAction: engine.Delete, Setting: true, Absent: true},
		{Address: "file.k", ID: "/k2", OldID: "/k1", Action: engine.Replace, OldAction: engine.Delete, OldSetting: true},
	}}
	var out strings.Builder
	renderPlan(&out, p)
	want := `Changes:
  - file.a (/a), owned: deleted
      takes along: /x, /y
  - file.b (/b), adopted: forgotten, left on the host
  ? file.c (/c), adopted: needs a decision
  - hostname.h (hostname): its value stays
  -/+ file.d (/d2, replacing /d1: needs a decision)
  -/+ file.d (/d4, replacing /d3: deleted)
      takes along: /z
  + file.e (/e), adopting what is there
      mode: "0600" → "0644"
  + file.f (/f), importing what is there
  > file.g (/g), importing what is there
  + directory.h (/h), deleting what is there
      takes along: a, b/
      mode: "0755" → (none)
  + file.i (/i), nothing is there
  -/+ file.j (/j2, replacing /j1: deleted), nothing is there
  -/+ file.k (/k2, replacing /k1: its value stays)

Plan: 4 to create, 4 to replace, 2 to delete, 1 to forget, 1 undecided, 1 to import.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// What tend calls absent is not always a thing that was deleted.
func TestRenderGone(t *testing.T) {
	var out strings.Builder
	renderPlan(&out, &engine.Plan{Drift: []engine.Drift{
		{Address: "file.a", ID: "/a", Gone: true},
		{Address: "exec.b", ID: "exec.b", Gone: true, Reason: "its creates path /b does not exist"},
		{Address: "exec.c", ID: "exec.c", Gone: true, Reason: "its unless fails", Printed: "quota is off\nmail too"},
		{Address: "postgres_role.d", ID: "app", Reason: "could not be read: no PostgreSQL server answers on the local socket"},
	}})
	want := `Changed outside tend since the last apply:
  - file.a (/a) was deleted
  ~ exec.b: its creates path /b does not exist
  ~ exec.c: its unless fails
      it printed:
        quota is off
        mail too
  ~ postgres_role.d (app): could not be read: no PostgreSQL server answers on the local socket

No changes: the host matches the config.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// One that is known by its address shows that alone, and which of its attributes the
// config changed, but not all those of a new one.
func TestRenderByAddress(t *testing.T) {
	script := "#!/bin/bash\nset -euo pipefail\nfor user in ann bob carol; do create $user; done\n"
	var out strings.Builder
	renderPlan(&out, &engine.Plan{Drift: []engine.Drift{{Address: "exec.d", ID: "exec.d", Gone: true, Reason: "its unless fails"}}, Changes: []engine.Change{
		{Address: "exec.new", ID: "exec.new", Action: engine.Create, Setting: true, Diff: []engine.FieldDiff{{Attr: "command", New: "x"}}},
		{Address: "exec.a", ID: "exec.a", Action: engine.Update, Recorded: true, Diff: []engine.FieldDiff{{Attr: "unless", Old: "test -e /a", New: "test -e /a && true"}, {Attr: "undo", New: "rm /a"}}},
		{Address: "exec.b", ID: "exec.b", Action: engine.Update, Diff: []engine.FieldDiff{{Attr: "command", Old: script + "echo one", New: script + "echo two"}}},
		{Address: "exec.c", ID: "exec.c", Action: engine.Update, Recorded: true, TriggeredBy: []string{"file.f"}, Diff: []engine.FieldDiff{{Attr: "undo", Old: "a", New: "b"}}},
		{Address: "exec.d", ID: "exec.d", Action: engine.Create, Diff: []engine.FieldDiff{{Attr: "env", New: map[string]any{"A": "b"}}}},
		{Address: "exec.e", ID: "exec.e", Action: engine.Delete, Ownership: state.Owned},
	}})
	want := `Changed outside tend since the last apply:
  ~ exec.d: its unless fails

Changes:
  + exec.new
  ~ exec.a, nothing to do on the host
      unless: "test -e /a" → "test -e /a && true"
      undo: (none) → "rm /a"
  ~ exec.b, runs its command
      command: "...e $user; done\necho one" → "...e $user; done\necho two"
  ~ exec.c, also triggered by file.f
      undo: "a" → "b"
  + exec.d
      env: (none) → {"A":"b"}
  - exec.e, owned: deleted

Plan: 2 to create, 3 to update, 1 to delete.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// Every name of a list is shown, since a purge deletes what is in one. Notes come
// last, also when nothing changes.
func TestRenderListsAndNotes(t *testing.T) {
	var names []any
	for range 30 {
		names = append(names, "tool")
	}
	p := &engine.Plan{
		Changes: []engine.Change{{Address: "homebrew.mac", ID: "homebrew", Action: engine.Update, Diff: []engine.FieldDiff{
			{Attr: "formulae", Old: names}, {Attr: "text", Old: strings.Repeat("x", 100), New: "y"}}}},
		Notes: []engine.Note{{Address: "homebrew.mac", Message: "a"}, {Address: "homebrew.mac", Message: "b"}},
	}
	const notes = "\nNotes:\n  homebrew.mac: a\n  homebrew.mac: b\n"
	want := "Changes:\n  ~ homebrew.mac (homebrew)\n      formulae: [" + strings.Repeat(`"tool",`, 29) + `"tool"] → (none)` +
		"\n      text: \"" + strings.Repeat("x", 66) + "... → \"y\"\n\nPlan: 1 to update.\n" + notes
	var out strings.Builder
	renderPlan(&out, p)
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
	p.Changes = nil
	out.Reset()
	renderPlan(&out, p)
	if want := "No changes: the host matches the config.\n" + notes; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

func TestLocalNamedState(t *testing.T) {
	project(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := tend(t, append(args, "-c", "config", "--state-dir", "root")...)
		if err != nil {
			t.Fatalf("%v: %s", args, out)
		}
		return out
	}
	for _, name := range []string{"", "apps", "other"} {
		saved := run("plan", "--state", "apps", "--json")
		if !strings.Contains(saved, `"state": "apps"`) {
			t.Fatalf("saved plan: %s", saved)
		}
		if err := os.WriteFile("saved.json", []byte(saved), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"apply", "--plan", "saved.json", "-c", "config", "--state-dir", "root"}
		if name != "" {
			args = append(args, "--state", name)
		}
		out, err := tend(t, args...)
		if name != "apps" {
			if !errors.Is(err, engine.ErrPlanChanged) || !strings.Contains(out, `plan is for state "apps"`) {
				t.Fatalf("state %q: %s", name, out)
			}
		} else if err != nil || !strings.Contains(out, "State: apps") {
			t.Fatalf("applying the saved plan: %s", out)
		}
	}
	run("plan", "--detailed-exitcode", "--state", "apps")
	if _, err := os.Stat("root/states/apps/state.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("root/state.json"); !os.IsNotExist(err) {
		t.Fatalf("wrote to the default state: %v", err)
	}
	if a, b := run("plan", "--json"), run("plan", "--json", "--state", "default"); a != b || !strings.Contains(a, `"adopt": true`) {
		t.Fatalf("default plans: %s vs %s", a, b)
	}
}

func TestInvalidState(t *testing.T) {
	for _, args := range [][]string{
		{"plan", "--state="},
		{"apply", "-f", "missing.hcl", "--state", "../apps"},
		{"import", "--host", "example", "--state", "/tmp", "file.x"},
	} {
		if out, err := tend(t, args...); err == nil || !strings.Contains(out, "invalid state name") {
			t.Errorf("%v: %s", args, out)
		}
	}
}

// A saved plan is read back as it was, by the kind of apply that it is for.
func TestReadSaved(t *testing.T) {
	const one = `{"drift": [], "changes": [{"address": "file.x", "type": "file", "id": "/x", "action": "create"}], "forgotten": ["file.old"]}`
	const all = `{"hosts": [{"name": "a", "plan": ` + one + `}, {"name": "b", "error": "host unreachable"}]}`
	path := filepath.Join(t.TempDir(), "plan.json")
	const not = " is not a plan saved by plan --json"
	field := func(name string) string { return not + ": json: unknown field \"" + name + "\"" }
	const isFleet = " has the plans of a fleet: apply it with -f and the fleet file"
	const isHost = " has the plan of one host, not of a fleet: apply it without -f"
	for _, c := range []struct{ text, one, all string }{
		{one, "", isHost},
		{all, isFleet, ""},
		{"{}", not, not},
		{"[]", not + ": json: cannot unmarshal array into Go value of type cli.plan", not + ": json: cannot unmarshal array into Go value of type cli.plan"},
		{`{"hosts": []}`, not, not},
		{`{"hosts": [], "drift": [], "changes": []}`, not, not},
		{`{"hosts": [{"name": "a", "error": "x"}], "changes": []}`, not, not},
		{`{"hosts": [{"name": "a"}]}`, not, not},
		{`{"hosts": [{"error": "x"}]}`, not, not},
		{`{"hosts": [{"name": "a", "error": "x"}, {"name": "a", "error": "x"}]}`, not, not},
		{`{"hosts": [{"name": "a", "error": "x", "plan": ` + one + `}]}`, not, not},
		{`{"hosts": [{"name": "a", "plan": {"changes": []}}]}`, not, not},
		{`{"hosts": [{"name": "a", "plan": {"changes": [], "drift": [], "more": 1}}]}`, field("more"), field("more")},
		{`{"changes": [], "drift": [], "more": 1}`, field("more"), field("more")},
	} {
		if err := os.WriteFile(path, []byte(c.text), 0o644); err != nil {
			t.Fatal(err)
		}
		check := func(kind string, err error, want string) {
			t.Helper()
			got := ""
			if err != nil {
				got = strings.TrimPrefix(err.Error(), path)
			}
			if got != want {
				t.Errorf("%s as that of %s: %q, want %q", c.text, kind, got, want)
			}
		}
		p, err := readPlan(path)
		check("a host", err, c.one)
		if err == nil && (len(p.Changes) != 1 || p.Changes[0].ID != "/x" || !slices.Equal(p.Forgotten, []string{"file.old"})) {
			t.Errorf("%+v", p)
		}
		fp, err := readFleetPlan(path)
		check("a fleet", err, c.all)
		if err == nil && (len(fp.Hosts) != 2 || fp.Hosts[0].Plan.Changes[0].ID != "/x" || !slices.Equal(fp.Hosts[0].Plan.Forgotten, []string{"file.old"}) || fp.Hosts[1].Error != "host unreachable") {
			t.Errorf("%+v", fp)
		}
	}
}

// What an apply forgot before it failed is said whether the plan has changes or
// not: it decides what a removal leaves, and the next apply has it to drop.
func TestRenderForgotten(t *testing.T) {
	const note = "An apply that failed forgot directory.a, file.b. Until one finishes, tend keeps a note of that, so that no removal takes it along.\n"
	forgotten := []string{"directory.a", "file.b"}
	for _, tc := range []struct {
		plan engine.Plan
		want string
	}{
		{engine.Plan{Forgotten: forgotten}, "No changes: the host matches the config.\n" + note},
		{engine.Plan{Forgotten: forgotten, Changes: []engine.Change{{Address: "directory.c", ID: "/c", Action: engine.Delete, Ownership: state.Owned}}},
			"Changes:\n  - directory.c (/c), owned: deleted\n\nPlan: 1 to delete.\n" + note},
	} {
		var out strings.Builder
		renderPlan(&out, &tc.plan)
		if out.String() != tc.want {
			t.Errorf("got\n%s\nwant\n%s", out.String(), tc.want)
		}
	}
}

// The plan names the action that a trigger runs, for a type with several.
func TestRenderTriggers(t *testing.T) {
	p := &engine.Plan{Changes: []engine.Change{
		{Address: "exec.a", ID: "a", Action: engine.Trigger, TriggeredBy: []string{"file.x"}},
		{Address: "systemd_service.b", ID: "b.service", Action: engine.Trigger, TriggeredBy: []string{"file.x", "file.y"}, TriggerAction: "reload"},
		{Address: "exec.c", ID: "c", Action: engine.Move, MovedFrom: "exec.d", TriggeredBy: []string{"file.x"}},
		{Address: "systemd_service.e", ID: "e.service", Action: engine.Update, TriggeredBy: []string{"file.x"}, TriggerAction: "restart"},
		{Address: "systemd_service.f", ID: "f.service", Action: engine.Trigger, TriggeredBy: []string{"file.x", "file.y"}, TriggerAction: "restart",
			Due: map[string]time.Time{"file.y": time.Date(2026, 12, 25, 14, 20, 5, 0, time.UTC)}},
		{Address: "systemd_service.g", ID: "g.service", Action: engine.Create, Adopt: true, TriggeredBy: []string{"file.x"}, TriggerAction: "reload"},
	}}
	var out strings.Builder
	renderPlan(&out, p)
	want := `Changes:
  ! exec.a (a), triggered by file.x
  ! systemd_service.b (b.service), reload, triggered by file.x, file.y
  > exec.c (c), moved from exec.d, also triggered by file.x
  ~ systemd_service.e (e.service), also restart, triggered by file.x
  ! systemd_service.f (f.service), restart, triggered by file.x, file.y (due since the apply of 2026-12-25 14:20 UTC)
  + systemd_service.g (g.service), adopting what is there, also reload, triggered by file.x

Plan: 1 to create, 1 to update, 3 to trigger, 1 to move.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// What is new in a file that is there shows the lines that it changes, and none of
// its attributes. The whole of a new file, and what replaces something, does not:
// the diff of the second is against a file that still has the old one.
func TestRenderEdits(t *testing.T) {
	const diff = "--- /f\n+++ /f\n@@ -1 +1,2 @@\n old\n+new\n"
	attrs := []engine.FieldDiff{{Attr: "sha256", New: "aa"}}
	p := &engine.Plan{Changes: []engine.Change{
		{Address: "file_block.a", ID: "/f: a", Action: engine.Create, Diff: attrs, TextDiff: diff, Edits: true},
		{Address: "file_block.b", ID: "/new: b", Action: engine.Create, Diff: attrs, TextDiff: "--- /new\n+++ /new\n@@ -0,0 +1 @@\n+new\n"},
		{Address: "file_block.c", ID: "/f: c", Action: engine.Create, Diff: attrs, Sensitive: true},
		{Address: "file_block.d", ID: "/f: d2", OldID: "/f: d1", Action: engine.Replace, OldAction: engine.Delete, Diff: attrs, TextDiff: diff, Edits: true},
		{Address: "file_block.e", ID: "/f: e", Action: engine.Create, Adopt: true, Diff: attrs, TextDiff: diff, Edits: true},
	}}
	var out strings.Builder
	renderPlan(&out, p)
	want := `Changes:
  + file_block.a (/f: a)
        @@ -1 +1,2 @@
         old
        +new
  + file_block.b (/new: b)
  + file_block.c (/f: c)
      content: (sensitive)
  -/+ file_block.d (/f: d2, replacing /f: d1: deleted)
  + file_block.e (/f: e), adopting what is there
      sha256: (none) → "aa"
        @@ -1 +1,2 @@
         old
        +new

Plan: 4 to create, 1 to replace.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

// A plan that stops at problems does not say that the host matches the config.
func TestRenderProblemsAlone(t *testing.T) {
	var out strings.Builder
	renderPlan(&out, &engine.Plan{Problems: []engine.Problem{{Address: "apt_package.x", Message: "does not work here"}}})
	if want := "Nothing is planned: the config first has to settle the problems below.\n"; out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}
