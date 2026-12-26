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

		has(t, quiet(t, 1, on("apply", "ok", secondSecret, "--yes", "-c", filepath.Join(dir, "bad"))...), "exec.fails: sh: exit status 3 (output hidden)", "--show-sensitive")
		has(t, quiet(t, 1, on("apply", "ok", secondSecret, "--yes", "-c", filepath.Join(dir, "check"))...), "file.checked", "validate", "exit status 1 (output hidden)")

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

// Programs spell a secret in ways of their own. What they print for a resource with
// a sensitive value is hidden, and shown on a terminal when asked for.
func TestSensitiveOutput(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		h[0].install("git")
		dir := writeTree(t, map[string]string{
			"exec/main.hcl": `
variable "s" { sensitive = true }
exec "login" {
  command      = "echo $T | tr a-z A-Z; exit 3"
  creates      = "/srv/none"
  env          = { T = var.s }
  irreversible = true
}`,
			"unless/main.hcl": `
variable "s" { sensitive = true }
exec "probed" {
  command      = "touch /srv/tend-probed"
  unless       = "echo $T | tr a-z A-Z; test -e /srv/tend-probed"
  env          = { T = var.s }
  irreversible = true
}
exec "after" {
  command      = "echo shown; exit 4"
  creates      = "/srv/none"
  irreversible = true
  depends_on   = [exec.probed]
}`,
			"git/main.hcl": `
variable "s" { sensitive = true }
git_repo "app" {
  path = "/srv/tend-sensitive-app"
  url  = "https://127.0.0.1:1/${var.s}/app.git"
}`,
			// The exec is not given the value, which it reads in the file.
			"file/main.hcl": `
variable "s" { sensitive = true }
file "env" {
  path    = "/etc/tend-sensitive-token.env"
  content = "PORT=1\nTOKEN=${var.s}\n"
}
exec "reads" {
  command      = ". /etc/tend-sensitive-token.env; echo bad $TOKEN for $PORT; exit 5"
  creates      = "/srv/none"
  irreversible = true
  depends_on   = [file.env]
}`,
		})
		apply := func(config string, more ...string) []string {
			return append([]string{"apply", "-c", filepath.Join(dir, config), "--container", h[0].container(), "--var", "s=" + firstSecret, "--yes"}, more...)
		}
		upper := strings.ToUpper(firstSecret)
		for _, c := range []struct{ config, want, shown string }{
			{"exec", "exec.login: sh: exit status 3 (output hidden)", upper},
			{"git", "git_repo.app: git: exit status 128 (output hidden)", "https://127.0.0.1:1/" + firstSecret + "/app.git"},
		} {
			out := quiet(t, 1, apply(c.config)...)
			has(t, out, c.want, "The output is hidden, because the resource holds a sensitive value")
			if strings.Contains(out, upper) {
				t.Fatalf("%s: %s", c.config, out)
			}
			out, code := answer(t, "", apply(c.config, "--show-sensitive")...)
			has(t, out, c.shown)
			if code != 1 || strings.Contains(out, "hidden") {
				t.Fatalf("%s: exit %d: %s", c.config, code, out)
			}
		}
		// A resource without one shows everything, beside one that has it.
		out := quiet(t, 1, apply("unless")...)
		has(t, out, "exec.after: sh: exit status 4\nshown")
		if strings.Contains(out, upper) {
			t.Fatal(out)
		}
		has(t, quiet(t, 1, apply("file")...), "exec.reads: sh: exit status 5\nbad (sensitive) for 1")
	})
}

// A sensitive text of several lines hides the file that it is written to, and not
// another one that has a line of it. Of a file that a command wrote with it, only
// what the config has in clear shows.
func TestSensitiveLines(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		const secret = "[global]\nprocess-max=4\npin=12\nrepo-key=" + firstSecret + "\n"
		dir := writeTree(t, map[string]string{"main.hcl": `
variable "s" { sensitive = true }
variable "n" {}
file "key" {
  path    = "/etc/tend-lines-key.conf"
  content = var.s
}
file "conf" {
  path    = "/etc/tend-lines.conf"
  content = "[global]\nbucket=${var.n}\n"
}
exec "env" {
  command      = "printf '%sport=1\\n' \"$S\" > /etc/tend-lines.env"
  creates      = "/etc/tend-lines.env"
  env          = { S = var.s }
  irreversible = true
}
file_line "port" {
  path       = "/etc/tend-lines.env"
  regexp     = "^port="
  line       = "port=${var.n}"
  depends_on = [exec.env]
}`})
		h[0].fixture("true", "rm -f /etc/tend-lines.env")
		on := func(n, command string, more ...string) []string {
			return append([]string{command, "-c", dir, "--container", h[0].container(), "--var", "s=" + secret, "--var", "n=" + n}, more...)
		}
		quiet(t, 0, on("1", "apply", "--yes")...)
		h[0].sh("sed -i s/12/13/ /etc/tend-lines-key.conf")
		out := quiet(t, 0, on("2", "plan")...)
		has(t, out, "~ file.key (/etc/tend-lines-key.conf)", "content: (sensitive)",
			"         [global]\n        -bucket=1\n        +bucket=2\n",
			"         (sensitive)\n         (sensitive)\n         (sensitive)\n        -(sensitive)\n        +port=2\n")
		saved := filepath.Join(dir, "plan.json")
		if err := os.WriteFile(saved, []byte(quiet(t, 0, on("2", "plan", "--json")...)), 0o600); err != nil {
			t.Fatal(err)
		}
		has(t, quiet(t, 0, on("2", "import", "file.conf")...), "file.conf: tend's own now")
		has(t, quiet(t, 0, on("2", "apply", "--plan", saved)...), "Apply complete")
		if got := h[0].sh("cat /etc/tend-lines-key.conf /etc/tend-lines.conf /etc/tend-lines.env"); got != secret+"[global]\nbucket=2\n"+secret+"port=2\n" {
			t.Fatalf("on the host: %q", got)
		}
		has(t, quiet(t, 0, on("2", "plan", "--detailed-exitcode")...), "No changes")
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
		// ssh writes a host in lower case, and the option can come from the environment.
		options := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl":     "host \"gone\" {\n  ssh = \"127.0.0.1\"\n  ssh_options = [sensitive(\"-oHostName=Hunter2-Host.invalid\")]\n  config = [\"./base\"]\n}\n",
		}), "fleet.hcl")
		has(t, quiet(t, 3, "plan", "-f", options), "exit status 255: what ssh printed is hidden", "--show-sensitive")
		shown, _ := answer(t, "", "plan", "-f", options, "--show-sensitive")
		has(t, shown, "hunter2-host.invalid")

		out, code := answer(t, "no", "apply", "-f", fleet, "--show-sensitive")
		has(t, out, " db "+firstSecret, " web "+firstSecret, "-more", "apply cancelled")
		if code != 1 {
			t.Fatalf("exit %d: %s", code, out)
		}
	})
}

// An object that is sensitive as a whole hides itself on every host, and not the
// names of the hosts: a config still makes a resource for each.
func TestFleetSensitiveObject(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{
			"c/main.hcl": `
variable "key" {}
file "peer" {
  for_each = { for n, h in fleet.groups.all : n => fleet.hosts[n].vars.key if n != fleet.host.name }
  path     = "` + fleetFile + `-${each.key}"
  content  = "${each.value.id} of ${each.key}\n"
}
file "names" {
  path    = "` + fleetFile + `"
  content = "${join(" ", keys(fleet.hosts))}\n"
}
`,
			"fleet.hcl": "group \"all\" {\n  config = [\"./c\"]\n  vars = { key = sensitive({ id = \"" + firstSecret + "\" }) }\n}\n" +
				inContainer("db", h[0], "") + inContainer("web", h[1], ""),
		})
		fleet := filepath.Join(dir, "fleet.hcl")
		quiet(t, 0, "validate", "-f", fleet)
		has(t, quiet(t, 0, "hosts", "-f", fleet, "--on", "db"), "key = (sensitive)")
		has(t, quiet(t, 0, "plan", "-f", fleet), `file.peer["db"]`, `file.peer["web"]`, "content: (sensitive)", "Fleet: 2 hosts to change.")
		quiet(t, 0, "plan", "-f", fleet, "--json")
		has(t, quiet(t, 0, "apply", "-f", fleet, "--yes"), "Fleet: 2 hosts applied.")
		for i, peer := range []string{"web", "db"} {
			if got, want := h[i].sh("cat "+fleetFile+"-"+peer+" "+fleetFile), firstSecret+" of "+peer+"\ndb web\n"; got != want {
				t.Fatalf("host %d: %q, want %q", i, got, want)
			}
		}
		has(t, quiet(t, 0, "plan", "-f", fleet, "--detailed-exitcode"), "No changes")
		h[0].sh("echo by hand > " + fleetFile)
		has(t, quiet(t, 0, "plan", "-f", fleet), "-by hand", "+db web")
	})
}
