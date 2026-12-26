package e2e

import (
	"strings"
	"testing"
)

// TestExecAdopted: a command whose guard says it has run already is adopted:
// it does not run again, and undo runs only when the config decides so. One
// that cannot be undone is a setting: its removal needs no decision.
func TestExecAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("exec-adopted")
		marker, kept := dir+"/marker", dir+"/kept"
		h.fixture("echo before > "+marker+" && echo before > "+kept, "rm -f "+marker+" "+kept)
		g := h.graph(`
exec "undone" {
  command = "echo tend > ` + marker + `"
  creates = "` + marker + `"
  undo    = "rm -f ` + marker + `"
}`)
		if got := summary(h.apply(g)); got != "exec.undone:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(""), "exec.undone")
		h.apply(h.graph(removed("exec.undone", "forget")))
		if got := h.sh("cat " + marker); got != "before\n" {
			t.Fatalf("marker %q", got)
		}
		h.apply(g)
		h.apply(h.graph(removed("exec.undone", "delete")))
		if h.exists(marker) {
			t.Fatal("undo did not run")
		}

		if got := summary(h.apply(h.graph(`
exec "kept" {
  command      = "echo tend > ` + kept + `"
  unless       = "test -e ` + kept + `"
  irreversible = true
}`))); got != "exec.kept:create" {
			t.Fatalf("got %s", got)
		}
		// Given an undo, it is a command that ran before tend could undo it:
		// adopted. Irreversible again, it needs no decision, and undo is not
		// run.
		undoable := h.graph(`
exec "kept" {
  command = "echo tend > ` + kept + `"
  unless  = "test -e ` + kept + `"
  undo    = "rm -f ` + kept + `"
}`)
		h.apply(undoable)
		h.undecided(h.graph(""), "exec.kept")
		h.apply(h.graph(`
exec "kept" {
  command      = "echo tend > ` + kept + `"
  unless       = "test -e ` + kept + `"
  irreversible = true
}`))
		h.apply(h.graph(""))
		if got := h.sh("cat " + kept); got != "before\n" {
			t.Fatalf("kept %q", got)
		}

		// Undone by hand and run again by tend, it is tend's own.
		h.apply(undoable)
		h.sh("rm " + kept)
		if got := summary(h.apply(undoable)); got != "exec.kept:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(kept) {
			t.Fatal("undo did not run")
		}
	})
}

// TestExecScript: a script from a file next to the config is run by the
// interpreter its first line names, as the user, also for unless and undo, and
// leaves no copy.
func TestExecScript(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-tester")
		h.user("tend-tester")
		setup := `#!/bin/bash
set -euo pipefail
words=(from "$GREETING")
[[ ${#words[@]} == 2 ]]
echo "$(id -un) ${words[*]} $PWD" >> ~/ran
touch ~/done
`
		cfg := h.graph(`
exec "setup" {
  command = file("setup.sh")
  unless  = "#!/bin/bash\n[[ -e ~/done ]]"
  undo    = file("undo.sh")
  user    = "tend-tester"
  env     = { GREETING = "tend" }
}`, "setup.sh", setup, "undo.sh", "#!/bin/bash\nfiles=(~/ran ~/done)\nrm -f \"${files[@]}\"\n")
		if got := summary(h.apply(cfg)); got != "exec.setup:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + home + "/ran"); got != "tend-tester from tend "+home+"\n" {
			t.Fatalf("the script wrote %q", got)
		}
		if got := h.sh("ls /tmp"); strings.Contains(got, "tend-exec-") {
			t.Fatalf("left in /tmp: %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(home+"/ran") || h.exists(home+"/done") {
			t.Fatal("undo did not run")
		}
	})
}
