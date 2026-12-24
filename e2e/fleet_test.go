package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// onFleet runs fn with n containers of the first test image, in parallel with
// other tests: what a fleet does over single hosts depends on no distribution.
func onFleet(t *testing.T, n int, fn func(t *testing.T, h []*host)) {
	t.Helper()
	t.Parallel()
	images := testImages()
	if len(images) == 0 {
		t.Skip("a fleet of containers needs an image in TEND_E2E_IMAGES")
	}
	t.Run(imageName(images[0]), func(t *testing.T) {
		t.Parallel()
		var h []*host
		for range n {
			h = append(h, newHost(t, images[0]))
		}
		fn(t, h)
	})
}

// writeTree writes files, by their path in a new directory, and returns that.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// tend runs tend without a terminal, and returns what it prints and its exit
// code.
func tend(t *testing.T, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return output(t, env, exec.Command(agentBinary, args...))
}

// answer runs tend in a terminal, where it gets the line text. What is typed
// there and standard error are in the output too.
func answer(t *testing.T, text string, args ...string) (out string, code int) {
	t.Helper()
	command := quote(agentBinary)
	for _, a := range args {
		command += " " + quote(a)
	}
	cmd := exec.Command("script", "-qec", command, "/dev/null")
	cmd.Stdin = strings.NewReader(text + "\n")
	out, stderr, code := output(t, nil, cmd)
	return strings.ReplaceAll(out, "\r\n", "\n") + stderr, code
}

func output(t *testing.T, env []string, cmd *exec.Cmd) (stdout, stderr string, code int) {
	t.Helper()
	var out, errs bytes.Buffer
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Fatal(err)
		}
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// inContainer is a host block with more attributes.
func inContainer(name string, h *host, attrs string) string {
	return fmt.Sprintf("host %q {\n  container = %q\n  %s\n}\n", name, h.container(), attrs)
}

// unreachable is a host block whose ssh is refused at once.
const unreachable = `
host "gone" {
  ssh         = "127.0.0.1"
  ssh_options = ["-p", "1"]
  config      = ["./base"]
}
`

const fleetFile = "/srv/tend-fleet"

// fileConfig makes a file with the variable text in it.
const fileConfig = `
variable "text" { default = "x" }
file "x" {
  path    = "` + fleetFile + `"
  content = var.text
}
`

// has checks that each of texts is in out.
func has(t *testing.T, out string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(out, text) {
			t.Fatalf("no %q in:\n%s", text, out)
		}
	}
}

func TestFleetApply(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"db/main.hcl":   "variable \"port\" { type = number }\nfile \"db\" {\n  path = \"" + fleetFile + "-db\"\n  content = \"${var.port + 1}\"\n}",
			"fleet.hcl": inContainer("web-1", h[0], `config = ["./base"]`) +
				inContainer("db-1", h[2], "config = [\"./base\", \"./db\"]\n  vars = { text = \"db\", port = 5431 }") +
				inContainer("web-2", h[1], `config = ["./base"]`),
		}), "fleet.hcl")

		out, stderr, code := tend(t, nil, "plan", "-f", fleet)
		has(t, out, "web-1, web-2:\n  Changes:\n    + file.x ("+fleetFile+")\n", "\ndb-1:\n  Changes:\n", "\nFleet: 3 hosts to change.\n")
		if code != 0 || stderr != "" {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		if out, stderr, code := tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode"); code != 2 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		out, stderr, code = tend(t, nil, "apply", "-f", fleet)
		if code != 1 || !strings.Contains(stderr, "not applying without approval") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		for _, h := range h {
			if h.exists(fleetFile) {
				t.Fatal("applied without approval")
			}
		}

		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--on", "db-1", "-y")
		has(t, out, "db-1  file.db: create...\n", "db-1  Apply complete.\n\nFleet: 1 host applied.\n")
		if code != 0 || strings.Contains(out, "web-") || h[0].exists(fleetFile) || h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if got := h[2].sh("cat " + fleetFile + " " + fleetFile + "-db"); got != "db5432" {
			t.Fatalf("on db-1: %q", got)
		}

		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, "Fleet: 2 hosts to change, 1 matches its config.\n", "\nweb-1  file.x: create...\n", "\nweb-2  file.x: create...\n", "\nFleet: 2 hosts applied.\n")
		if code != 0 || strings.Contains(out, "db-1  ") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		for _, h := range h[:2] {
			if got := h.sh("cat " + fleetFile); got != "x" {
				t.Fatalf("on a web host: %q", got)
			}
		}

		out, stderr, code = tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode")
		const match = "web-1, db-1, web-2:\n  No changes: the host matches the config.\n\nFleet: 3 hosts match their config.\n"
		if code != 0 || out != match {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// What only updates tend's records is applied without a question.
		forget := strings.Replace(fileConfig, "content = var.text", "content = var.text\n  lifecycle { on_remove = \"forget\" }", 1)
		if err := os.WriteFile(filepath.Join(filepath.Dir(fleet), "base/main.hcl"), []byte(forget), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, code = tend(t, nil, "apply", "-f", fleet)
		has(t, out, "An apply records what the config now says about file.x.\n", "\nFleet: 3 hosts match their config.\n", "\nFleet: 3 hosts applied.\n")
		if code != 0 || strings.Contains(out, "Only 'yes'") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if out, stderr, code := tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode"); code != 0 || out != match {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

func TestFleetApproval(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl":     inContainer("a", h[0], `config = ["./base"]`) + inContainer("b", h[1], `config = ["./base"]`),
		}), "fleet.hcl")
		const question = "\nApply these changes on 2 hosts? Only 'yes' is accepted: "

		out, code := answer(t, "no", "apply", "-f", fleet)
		has(t, out, question, "Error: apply cancelled")
		if code != 1 || h[0].exists(fleetFile) || h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s", code, out)
		}
		out, code = answer(t, "yes", "apply", "-f", fleet)
		has(t, out, question, "Fleet: 2 hosts applied.\n")
		if code != 0 || strings.Count(out, "Only 'yes'") != 1 || !h[0].exists(fleetFile) || !h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s", code, out)
		}
	})
}

func TestFleetUnreachable(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl":     inContainer("a", h[0], `config = ["./base"]`) + unreachable + inContainer("b", h[1], `config = ["./base"]`),
		}), "fleet.hcl")

		out, stderr, code := tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode")
		has(t, out, "a, b:\n", "\ngone:\n  Error: connect to 127.0.0.1: host unreachable: ", "\nFleet: 2 hosts to change, 1 failed.\n")
		if code != 3 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		out, code = answer(t, "yes", "apply", "-f", fleet)
		has(t, out, "\nLeft out, because they failed: gone.\n", "\nApply these changes on 2 hosts? ",
			"\nApplied: a, b\nFailed:\n  gone: connect to 127.0.0.1: ", "\nFleet: 2 hosts applied, 1 failed.\n")
		if code != 3 || !h[0].exists(fleetFile) || !h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s", code, out)
		}
	})
}

func TestFleetFailure(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": `
variable "command" { default = "touch ` + fleetFile + `" }
exec "x" {
  command = var.command
  creates = "` + fleetFile + `"
  undo    = "rm -f ` + fleetFile + `"
}`,
			"fleet.hcl": inContainer("a", h[0], `config = ["./base"]`) +
				inContainer("b", h[1], "config = [\"./base\"]\n  vars = { command = \"echo broken >&2; exit 3\" }") +
				inContainer("c", h[2], `config = ["./base"]`),
		}), "fleet.hcl")

		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y", "--parallel", "1")
		has(t, out, "\na  exec.x: create...\n", "\na  Apply complete.\nb  exec.x: create...\n", "\nb  Apply failed: exec.x: ", "\n\nApplied: a\nFailed:\n  b: exec.x: ", "broken",
			"\nNot started: c\n\nFleet: 1 host applied, 1 failed, 1 not started.\n")
		if code != 1 || !h[0].exists(fleetFile) || h[2].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "-y", "--parallel", "1", "--keep-going")
		has(t, out, "\nb  Apply failed: exec.x: ", "\nc  exec.x: create...\n", "\nApplied: c\nFailed:\n  b: exec.x: ", "\nFleet: 1 host applied, 1 failed.\n")
		if code != 1 || !h[2].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

func TestFleetCancel(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		hosts := ""
		for i, name := range []string{"a", "b", "c"} {
			h[i].sh("mkdir " + cancelDir)
			hosts += inContainer(name, h[i], `config = ["./base"]`)
		}
		fleet := filepath.Join(writeTree(t, map[string]string{"base/main.hcl": cancelConfig(slowCommand), "fleet.hcl": hosts}), "fleet.hcl")
		cmd, out := start(t, nil, "apply", "-f", fleet, "-y", "--parallel", "2")
		waitFor(t, out, "a  exec.wait: create...")
		waitFor(t, out, "b  exec.wait: create...")
		time.Sleep(time.Second)
		told := time.Now()
		ctrlC(t, cmd)
		cmd.Wait()
		stopsSoon(t, told)
		has(t, out.String(), "\nFailed:\n  a: cancelled: stopped in the middle of exec.wait", "\n  b: cancelled: stopped in the middle of exec.wait",
			"\nNot started: c\n\nFleet: 2 hosts failed, 1 not started.\n")
		if code := cmd.ProcessState.ExitCode(); code != 130 {
			t.Fatalf("exit %d: %s", code, out)
		}
		for _, h := range h {
			h.idle(2 * time.Second)
		}
		if h[2].exists(cancelDir + "/first") {
			t.Fatal("c was started")
		}

		// While it plans.
		fleet = filepath.Join(writeTree(t, map[string]string{"base/main.hcl": `
exec "guard" {
  command      = "true"
  unless       = "sleep 47"
  irreversible = true
}`, "fleet.hcl": hosts}), "fleet.hcl")
		cmd, out = start(t, nil, "apply", "-f", fleet, "-y")
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			if strings.Contains(h[0].agents(), "sleep 47") && strings.Contains(h[1].agents(), "sleep 47") && strings.Contains(h[2].agents(), "sleep 47") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the hosts do not plan: %s", out)
			}
		}
		told = time.Now()
		ctrlC(t, cmd)
		cmd.Wait()
		stopsSoon(t, told)
		has(t, out.String(), "Error: cancelled: nothing was changed\n")
		if code := cmd.ProcessState.ExitCode(); code != 130 || strings.Contains(out.String(), "Fleet:") || strings.Contains(out.String(), "Changes:") {
			t.Fatalf("exit %d: %s", code, out)
		}
		for _, h := range h {
			h.idle(2 * time.Second)
		}
	})
}

// A host that ssh reaches, with its own options and a sudo password from the
// environment, which wins over TEND_SUDO_PASSWORD and is never printed.
func TestFleetSSH(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		r := h[0].routes()["ssh"]
		s := r.transport().(*target.SSH)
		options, err := json.Marshal(s.Options)
		if err != nil {
			t.Fatal(err)
		}
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl": fmt.Sprintf(`
host "web-1" {
  ssh           = %q
  ssh_options   = %s
  sudo_password = env("WEB_PASSWORD")
  config        = ["./base"]
}`, s.Destination, options),
			"plain.hcl": fmt.Sprintf("host \"web-1\" {\n  ssh = %q\n  config = [\"./base\"]\n}\n", s.Destination),
		}), "fleet.hcl")
		all := ""
		run := func(env []string, want int, args ...string) string {
			t.Helper()
			out, stderr, code := tend(t, env, args...)
			if all += out + stderr; code != want {
				t.Fatalf("%q: exit %d: %s%s", args, code, out, stderr)
			}
			return out
		}
		given := []string{"TEND_SUDO_PASSWORD=wrong", "WEB_PASSWORD=" + r.password}
		run(given, 0, "facts", "-f", fleet)
		// The host's own options come first, and ssh takes those.
		has(t, run(given, 0, "apply", "-f", fleet, "-y", "--ssh-option=-oStrictHostKeyChecking=yes"), "web-1  file.x: create...\n", "\nFleet: 1 host applied.\n")
		has(t, run([]string{"TEND_SUDO_PASSWORD=" + r.password}, 1, "plan", "-f", fleet), "web-1:\n  Error: sudo_password needs the environment variable WEB_PASSWORD, which is not set\n")
		if !h[0].exists(fleetFile) {
			t.Fatal("not applied")
		}
		// A host without options and a password gets those of the command.
		plain := []string{"plan", "-f", filepath.Join(filepath.Dir(fleet), "plain.hcl")}
		for _, o := range s.Options {
			plain = append(plain, "--ssh-option="+o)
		}
		has(t, run([]string{"TEND_SUDO_PASSWORD=" + r.password}, 0, plain...), "\nFleet: 1 host matches its config.\n")
		if strings.Contains(all, r.password) {
			t.Fatalf("the password was printed: %s", all)
		}
	})
}

// The config of a host knows the providers given with --provider, and the host
// gets their binaries: it is the provider there that finds no server.
func TestFleetProvider(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": "provider \"postgres\" {}\npostgres_role \"app\" { name = \"app\" }\n",
			"fleet.hcl":     inContainer("a", h[0], `config = ["./base"]`),
		}), "fleet.hcl")
		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y", "--provider", "postgres="+providers["postgres"].Dir)
		has(t, out, "no PostgreSQL server answers")
		if code != 1 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

// Each host's config is evaluated with its own facts.
func TestFleetFacts(t *testing.T) {
	t.Parallel()
	images := testImages()
	if len(images) < 2 {
		t.Skip("needs two images in TEND_E2E_IMAGES")
	}
	a, b := newHost(t, images[0]), newHost(t, images[1])
	fleet := filepath.Join(writeTree(t, map[string]string{
		"base/main.hcl": "file \"os\" {\n  path = \"" + fleetFile + "\"\n  content = \"${host.os.id} ${host.os.version_id}\"\n}",
		"fleet.hcl":     inContainer("a", a, `config = ["./base"]`) + inContainer("b", b, `config = ["./base"]`) + unreachable,
	}), "fleet.hcl")

	out, stderr, code := tend(t, nil, "facts", "-f", fleet)
	var got map[string]facts.Facts
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if code != 3 || len(got) != 2 || got["a"].OS != a.os || got["b"].OS != b.os || a.os == b.os {
		t.Fatalf("exit %d: %s%s", code, out, stderr)
	}
	has(t, stderr, "gone:\n  Error: connect to 127.0.0.1: ", "\nError: 1 of 3 hosts failed: gone\n")

	if out, stderr, code := tend(t, nil, "apply", "-f", fleet, "--on", "a,b", "-y"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, stderr)
	}
	for _, h := range []*host{a, b} {
		if got, want := h.sh("cat "+fleetFile), h.os.ID+" "+h.os.VersionID; got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
