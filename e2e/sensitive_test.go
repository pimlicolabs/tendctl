package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The secrets of the sensitive values in these tests.
const (
	firstSecret  = "hunter2-One"
	secondSecret = "hunter2-Two"
)

// quiet runs tend, whose output shows no secret, and returns the output.
func quiet(t *testing.T, code int, args ...string) string {
	t.Helper()
	out, stderr, got := tend(t, nil, args...)
	if out += stderr; strings.Contains(out, "hunter2") {
		t.Fatalf("%q shows a secret:\n%s", args, out)
	}
	if got != code {
		t.Fatalf("%q: exit %d, want %d:\n%s", args, got, code, out)
	}
	return out
}

// A file and an exec with a sensitive value: planned, applied, saved, changed by
// hand and given another value, and a command that fails with it.
func TestSensitiveValues(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		if h.shared && !h.mac {
			t.Skip("the containers test this family")
		}
		const path = "/etc/tend-sensitive.env"
		// tend test has the container of its image, with no directory of ours.
		const said = "/var/tmp/tend-sensitive"
		h.fixture("rm -f "+said, "rm -f "+said)
		dir := writeTree(t, map[string]string{
			"ok/main.hcl": `
variable "s" { sensitive = true }
file "env" {
  path    = "` + path + `"
  content = "PORT=1\nTOKEN=${var.s}\n"
  mode    = "0600"
}
exec "login" {
  command      = "printf %s '${var.s}' > ` + said + `; echo $T >> ` + said + `"
  unless       = "grep -q '${var.s}' ` + said + `"
  env          = { T = "env ${var.s}" }
  irreversible = true
}`,
			"bad/main.hcl": `
exec "fails" {
  command      = "echo out ${var.s}; echo err $T >&2; echo '\"${var.s}\"'; exit 3"
  creates      = "/var/tmp/tend-none-${var.s}"
  env          = { T = var.s }
  irreversible = true
}`,
			"check/main.hcl": `
file "checked" {
  path     = "/etc/tend-sensitive-checked"
  content  = "TOKEN=${var.s}\n"
  validate = "cat %s; echo no ${var.s} >&2; false"
}`,
		})
		on := func(command, config, secret string, more ...string) []string {
			return slices.Concat([]string{command, "-c", filepath.Join(dir, config), "--var", "s=" + secret}, h.route().flags, more)
		}

		out := quiet(t, 0, on("plan", "ok", firstSecret)...)
		has(t, out, "+ file.env ("+path+")", "content: (sensitive)", "+ exec.login (unless (sensitive))")
		saved := filepath.Join(dir, "plan.json")
		doc := quiet(t, 0, on("plan", "ok", firstSecret, "--json")...)
		if err := os.WriteFile(saved, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		has(t, quiet(t, 4, on("apply", "ok", secondSecret, "--plan", saved)...), "the host changed since the plan was made")
		has(t, quiet(t, 0, on("apply", "ok", firstSecret, "--plan", saved)...), "Apply complete")
		if got := h.sh("cat " + path + " " + said); got != "PORT=1\nTOKEN="+firstSecret+"\n"+firstSecret+"env "+firstSecret+"\n" {
			t.Fatalf("on the host: %q", got)
		}
		has(t, quiet(t, 0, on("plan", "ok", firstSecret, "--detailed-exitcode")...), "No changes")

		h.sh("echo MORE=1 >> " + path)
		has(t, quiet(t, 2, on("plan", "ok", firstSecret, "--detailed-exitcode")...), "Changed outside tend", "content: (sensitive)")
		has(t, quiet(t, 0, on("apply", "ok", secondSecret, "--yes")...), "Apply complete")
		if got := h.sh("cat " + path); got != "PORT=1\nTOKEN="+secondSecret+"\n" {
			t.Fatalf("on the host: %q", got)
		}

		has(t, quiet(t, 1, on("apply", "ok", secondSecret, "--yes", "-c", filepath.Join(dir, "bad"))...), "out (sensitive)", "err (sensitive)", `"(sensitive)"`)
		has(t, quiet(t, 1, on("apply", "ok", secondSecret, "--yes", "-c", filepath.Join(dir, "check"))...), "file.checked", "validate")

		if !h.mac {
			// tend test makes a container of its own.
			out = quiet(t, 0, "test", "-c", filepath.Join(dir, "ok"), "--image", h.image(), "--var", "s="+firstSecret)
			has(t, out, "content: (sensitive)", "Pass: applied")
		}

		// On a terminal, and only when asked.
		plan := on("plan", "ok", firstSecret)
		if shown, code := answer(t, "", plan...); code != 0 || strings.Contains(shown, "hunter2") {
			t.Fatalf("exit %d: %s", code, shown)
		}
		shown, code := answer(t, "", append(plan, "--show-sensitive")...)
		has(t, shown, "-TOKEN="+secondSecret, "+TOKEN="+firstSecret)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, shown)
		}
		has(t, quiet(t, 1, append(plan, "--show-sensitive")...), "only on a terminal")
	})
}

// A value that the fleet file marks is hidden on every host that gets or reads
// it, also where the config does not say that it is sensitive.
func TestFleetSensitive(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{
			"db/main.hcl":  strings.ReplaceAll(fileConfig, "content = var.text", `content = "db ${var.text}\n"`),
			"web/main.hcl": "file \"x\" {\n  path = \"" + fleetFile + "\"\n  content = \"web ${fleet.hosts[\"db\"].vars.text}\\n\"\n}\n",
			"fleet.hcl": "locals { s = sensitive(\"" + firstSecret + "\") }\n" +
				inContainer("db", h[0], "config = [\"./db\"]\n  vars = { text = local.s }") +
				inContainer("web", h[1], `config = ["./web"]`),
		})
		fleet := filepath.Join(dir, "fleet.hcl")
		has(t, quiet(t, 0, "hosts", "-f", fleet, "--on", "db"), "text = (sensitive)")
		has(t, quiet(t, 0, "plan", "-f", fleet), "content: (sensitive)", "Fleet: 2 hosts to change.")
		quiet(t, 0, "plan", "-f", fleet, "--json")
		has(t, quiet(t, 0, "apply", "-f", fleet, "--yes"), "Fleet: 2 hosts applied.")
		for i, want := range []string{"db " + firstSecret + "\n", "web " + firstSecret + "\n"} {
			if got := h[i].sh("cat " + fleetFile); got != want {
				t.Fatalf("host %d: %q", i, got)
			}
			h[i].sh("echo more >> " + fleetFile)
		}
		has(t, quiet(t, 0, "plan", "-f", fleet), "Changed outside tend")
		out, code := answer(t, "no", "apply", "-f", fleet, "--show-sensitive")
		has(t, out, " db "+firstSecret, " web "+firstSecret, "-more", "apply cancelled")
		if code != 1 {
			t.Fatalf("exit %d: %s", code, out)
		}
	})
}
