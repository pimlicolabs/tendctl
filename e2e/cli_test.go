package e2e

import (
	"slices"
	"testing"
)

// A second config that is to have a state of its own must not be applied to the
// host's: that would delete what the first one made.
func TestStateDirOfAnotherHost(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		const dir = "/srv/tend-state-dir"
		config := func(name string) string {
			return h.config(`
file "` + name + `" {
  path    = "` + dir + `/` + name + `"
  content = "x"
}`)
		}
		one, two := config("one"), config("two")
		for name, r := range h.routes() {
			t.Run(name, func(t *testing.T) {
				h.sh("rm -rf " + dir + " && mkdir " + dir)
				defer h.sh("rm -rf " + dir)
				run := func(want int, args ...string) string {
					t.Helper()
					out, stderr, code := tend(t, r.env, slices.Concat(args, r.flags)...)
					if code != want {
						t.Fatalf("%q: exit %d: %s%s", args, code, out, stderr)
					}
					return stderr
				}
				run(0, "apply", "-y", "-c", one)
				for _, args := range [][]string{{"plan"}, {"apply", "-y"}, {"import", "file.two"}} {
					has(t, run(1, append(args, "-c", two, "--state-dir", dir+"/state")...), "Error: --state-dir cannot be used with "+r.flags[0]+": ", "in /var/lib/tend\n")
				}
				if got := h.sh("ls -A " + dir); got != "one\n" {
					t.Fatalf("on the host: %q", got)
				}
				run(0, "plan", "--detailed-exitcode", "-c", one)
				run(0, "apply", "-y", "-c", h.config(""))
			})
		}
	})
}
