package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// A plan without the key, applied over both transports, including sudo
// reading its password from the same pipe. A subsequent apply and removal
// need neither input.
func TestExecEphemeral(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("exec-ephemeral")
		cfg := h.config(`
exec "login" {
  command = "cat > $OUT && printf %s \"$PASS\" >> $OUT"
  stdin   = ephemeral(file("key"))
  env     = { PASS = ephemeral(env("TEND_TEST_PASSWORD")), OUT = "` + dir + `/out" }
  unless  = "test -z \"$PASS\" && ! read line && test -s $OUT"
  undo    = "test -z \"$PASS\" && ! read line && rm $OUT"
}`)
		key, saved := filepath.Join(cfg, "key"), filepath.Join(cfg, "plan.json")
		for name, r := range h.routes() {
			t.Run(name, func(t *testing.T) {
				run := func(code int, input, command, config string, flags ...string) string {
					t.Helper()
					env := r.env
					if input != "" {
						env = append(env, "TEND_TEST_PASSWORD="+input)
					}
					out, stderr, got := tend(t, env, slices.Concat([]string{command, "-c", config}, flags, r.flags)...)
					if got != code || strings.Contains(out+stderr, "hunter2") {
						t.Fatalf("exit %d, want %d: %s%s", got, code, out, stderr)
					}
					return out
				}
				doc := run(0, "", "plan", cfg, "--json")
				if err := os.WriteFile(saved, []byte(doc), 0600); err != nil {
					t.Fatal(err)
				}
				run(1, firstSecret, "apply", cfg, "--plan", saved) // still no key
				// More than the size of a pipe or the default buffer of a scanner.
				text := strings.Repeat(firstSecret+"\n", 8000)
				if err := os.WriteFile(key, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
				run(0, secondSecret, "apply", cfg, "--plan", saved)
				if err := os.Remove(key); err != nil {
					t.Fatal(err)
				}
				if h.sh("cat "+dir+"/out") != text+secondSecret {
					t.Fatal("command got the wrong inputs")
				}
				if strings.Contains(h.sh("cat "+h.stateDir()+"/state.*"), "hunter2") {
					t.Fatal("input in state")
				}
				run(0, "", "plan", cfg, "--detailed-exitcode")
				run(0, "", "apply", cfg, "--yes")
				run(0, "", "apply", h.config(""), "--yes")
				if h.exists(dir + "/out") {
					t.Fatal("undo did not run")
				}
			})
		}
	})
}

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

// TestExecCheckFails: the plan of an exec whose check fails after its command has
// run says that, and not that it was deleted, with what the check printed. So does
// the apply when the check still fails after the command.
func TestExecCheckFails(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{"main.hcl": `
variable "command" { default = "echo 5 > /srv/tend-quota; touch /srv/tend-done" }
exec "quota" {
  command      = var.command
  unless       = "echo quota is $(cat /srv/tend-quota), not 5; grep -qx 5 /srv/tend-quota"
  irreversible = true
}
exec "done" {
  command      = "touch /srv/tend-done"
  creates      = "/srv/tend-done"
  irreversible = true
  depends_on   = [exec.quota]
}`})
		h[0].sh("mkdir -p /srv")
		run := func(code int, args ...string) string {
			t.Helper()
			out, stderr, got := tend(t, nil, append(args, "-c", dir, "--container", h[0].container())...)
			if got != code {
				t.Fatalf("tend %v: exit %d: %s%s", args, got, out, stderr)
			}
			return out + stderr
		}
		run(0, "apply", "-y")
		h[0].sh("echo 9 > /srv/tend-quota; rm /srv/tend-done")
		out := run(2, "plan", "--detailed-exitcode")
		has(t, out, "~ exec.quota: its unless fails\n      it printed:\n        quota is 9, not 5\n", "~ exec.done: its creates path /srv/tend-done does not exist\n")
		if strings.Contains(out, "was deleted") {
			t.Fatal(out)
		}
		has(t, run(1, "apply", "-y", "--var", "command=true"), "exec.quota: the command succeeded, but its unless still fails:\nquota is 9, not 5\n")
		run(0, "apply", "-y")
		has(t, run(0, "plan", "--detailed-exitcode"), "No changes")
	})
}

// TestExecEdited: an exec whose guard is written in other words is the same one:
// neither undo nor the command runs. The command runs when the new guard fails, and
// undo, the one of the last apply, when the exec leaves the config.
func TestExecEdited(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/srv/tend-edited"
		h.fixture("mkdir "+dir, "rm -rf "+dir)
		cfg := func(name, user, unless string) *graph.Graph {
			return h.graph(`
exec "` + name + `" {
  command = "echo enable $U >> ` + dir + `/log; touch ` + dir + `/$U"
  unless  = "` + unless + `"
  undo    = "echo disable $U >> ` + dir + `/log; rm -f ` + dir + `/$U"
  env     = { U = "` + user + `" }
}`)
		}
		for _, s := range []struct{ name, user, unless, plan, log string }{
			{"user", "ann", "test -e " + dir + "/$U", "exec.user:create", "enable ann\n"},
			{"user", "ann", "test -f " + dir + "/$U # enabled", "exec.user:update", "enable ann\n"},
			{"user", "bob", "test -f " + dir + "/$U # enabled", "exec.user:update", "enable ann\nenable bob\n"},
			{"account", "bob", "test -f " + dir + "/$U # enabled", "exec.account:move", "enable ann\nenable bob\n"},
		} {
			if got := summary(h.apply(cfg(s.name, s.user, s.unless))); got != s.plan {
				t.Fatalf("%+v: plan %s", s, got)
			}
			want(t, "what ran", h.sh("cat "+dir+"/log"), s.log)
		}
		h.apply(h.graph(""))
		want(t, "what ran", h.sh("cat "+dir+"/log"), "enable ann\nenable bob\ndisable bob\n")
	})
}
