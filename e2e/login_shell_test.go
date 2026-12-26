package e2e

import (
	"context"
	"strings"
	"testing"
)

// TestLoginShells reaches a host as a user whose login shell is not sh: one
// that reads quotes in its own way, and one after which every command counts as
// successful, as with Tailscale SSH on macOS.
func TestLoginShells(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("it changes the shell of the login user")
		}
		r := h.routes()["ssh"]
		h.install("fish", "tcsh", "zsh")
		h.sh(`printf '#!/bin/sh\n/bin/sh "$@"\nexit 0\n' > /usr/local/bin/tend-blind && chmod 755 /usr/local/bin/tend-blind`)
		g := h.graph(`
file "f" {
  path    = "/srv/tend-shell"
  content = "x"
}`)
		bad := h.graph(`
exec "bad" {
  command = "echo \"it's broken\" >&2; exit 7"
  creates = "/srv/tend-shell-never"
  undo    = "true"
}`)
		for _, shell := range []string{"/usr/bin/fish", "/usr/bin/tcsh", "/usr/bin/zsh", "/usr/local/bin/tend-blind"} {
			t.Run(shell[strings.LastIndex(shell, "/")+1:], func(t *testing.T) {
				sub := *h
				sub.t = t
				sub.sh("usermod --shell " + shell + " op && rm -rf ~op/.cache/tend")
				remote := r.remote()
				defer remote.Close()
				ctx := context.Background()
				if fs, err := remote.Facts(ctx); err != nil || fs.User != "op" {
					t.Fatalf("facts of %q, err = %v", fs.User, err)
				}
				if _, err := remote.Apply(ctx, g, nil, nil); err != nil {
					t.Fatal(err)
				}
				if p, err := remote.Plan(ctx, g); err != nil || !p.Done() {
					t.Fatalf("next plan: %+v, err = %v", p, err)
				}
				if _, err := remote.Apply(ctx, bad, nil, nil); err == nil || !strings.Contains(err.Error(), "exit status 7\nit's broken") {
					t.Errorf("err = %v", err)
				}
				if sub.exists("/srv/tend-shell") {
					t.Error("not deleted")
				}
				wrongPassword(t, &sub, r)
				if got := sub.sh("ls ~op/.cache/tend"); strings.Count(got, "\n") != 1 {
					t.Errorf("more than the agent stays: %s", got)
				}
			})
		}
	})
}
