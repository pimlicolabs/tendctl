package e2e

import "testing"

// TestExecAdopted: a command whose guard says it has run already is adopted:
// it does not run again, and undo runs only when the config decides so. One
// that cannot be undone is a setting: its removal needs no decision.
func TestExecAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const marker, kept = "/var/lib/tend-exec-marker", "/var/lib/tend-exec-kept"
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
		h.apply(h.graph(""))
		if got := h.sh("cat " + kept); got != "before\n" {
			t.Fatalf("kept %q", got)
		}
	})
}
