package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// onFleet runs fn with n containers of each test image: the one of onHosts, and
// more like it. It skips on a droplet, which is one host only, so fn needs no
// undo for what it makes on them.
func onFleet(t *testing.T, n int, fn func(t *testing.T, h []*host)) {
	t.Helper()
	onHosts(t, anyHost, func(t *testing.T, first *host) {
		if first.shared {
			t.Skip("needs containers for the hosts of its fleet; a droplet is one host")
		}
		h := []*host{first}
		for len(h) < n {
			h = append(h, newHost(t, first.image()))
		}
		fn(t, h)
	})
}

// image is the image of the container that h is.
func (h *host) image() string {
	h.t.Helper()
	out, err := exec.Command("docker", "inspect", "-f", "{{.Config.Image}}", h.container()).Output()
	if err != nil {
		h.t.Fatalf("read the image of %s: %v", h.container(), err)
	}
	return strings.TrimSpace(string(out))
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

		// With nothing to do there is nothing to ask, and nothing to add.
		if out, stderr, code := tend(t, nil, "apply", "-f", fleet); code != 0 || out != match || stderr != "" {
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
		// Without a host to apply to, an apply ends where the plan does.
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--on", "gone")
		if code != 3 || stderr != "" || !strings.HasPrefix(out, "gone:\n  Error: ") || !strings.HasSuffix(out, "\n\nFleet: 1 host failed.\n") ||
			strings.Count(out, "Fleet:") != 1 || strings.Contains(out, "Left out") {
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
			h[i].sh("mkdir -p " + cancelDir)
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

		// While it plans, and nothing of what it had by then is printed.
		fleet = filepath.Join(writeTree(t, map[string]string{"base/main.hcl": `
exec "guard" {
  command      = "true"
  unless       = "sleep 47"
  irreversible = true
}`, "fleet.hcl": hosts}), "fleet.hcl")
		const stopping = "\nStopping. Press Ctrl-C again to quit without waiting for that.\n"
		interrupt := func(busy func() bool, left string, args ...string) {
			t.Helper()
			cmd, out := start(t, nil, args...)
			for deadline := time.Now().Add(time.Minute); !busy(); time.Sleep(100 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%q does not come to the hosts: %s", args, out)
				}
			}
			told := time.Now()
			ctrlC(t, cmd)
			cmd.Wait()
			stopsSoon(t, told)
			if code := cmd.ProcessState.ExitCode(); code != 130 || strings.TrimPrefix(out.String(), stopping) != "Not finished: "+left+"\nError: cancelled: nothing was changed\n" {
				t.Fatalf("%q: exit %d: %s", args, code, out)
			}
			for _, h := range h {
				h.idle(2 * time.Second)
			}
		}
		planning := func() bool {
			return !slices.ContainsFunc(h, func(h *host) bool { return !strings.Contains(h.agents(), "sleep 47") })
		}
		interrupt(planning, "a, b, c", "apply", "-f", fleet, "-y")
		interrupt(planning, "a, b, c", "plan", "-f", fleet)

		// While one host does not answer, after the others did.
		connecting := filepath.Join(filepath.Dir(fleet), "connecting")
		slow := fmt.Sprintf("host \"slow\" {\n  config = [\"./base\"]\n  ssh_options = [\"-o\", %q]\n}\n", "ProxyCommand=sh -c 'touch "+connecting+"; exec sleep 47'")
		if err := os.WriteFile(fleet, []byte(hosts+slow), 0o644); err != nil {
			t.Fatal(err)
		}
		interrupt(func() bool { _, err := os.Stat(connecting); return err == nil }, "slow", "facts", "-f", fleet, "--parallel", "1")
	})
}

// TestFleetMac has the Mac in a fleet, beside a host that --on leaves out. The
// flag that names its tend is for a platform, not for a host.
func TestFleetMac(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("fleet")
		r := h.route()
		tree := writeTree(t, map[string]string{
			"base/main.hcl": `
variable "text" {}
file "x" {
  path    = "` + dir + `/x"
  content = "${fleet.host.name}: ${var.text} on ${host.os.family}"
}
apt_package "tree" {
  when = host.os.family == "debian"
  name = "tree"
}`,
			"empty/main.hcl": "",
			"fleet.hcl": fmt.Sprintf(`
group "macs" {
  config = ["./base"]
  vars   = { text = "hello" }
}
host "mac-1" {
  ssh    = %q
  groups = ["macs"]
}`, os.Getenv("TEND_E2E_MAC")) + unreachable,
			"left.hcl": fmt.Sprintf("host \"mac-1\" {\n  ssh    = %q\n  config = [\"./empty\"]\n}\n", os.Getenv("TEND_E2E_MAC")),
		})
		// Without --host and the host, which the fleet file has.
		flags := r.flags[2:]
		run := func(want int, file string, args ...string) string {
			t.Helper()
			out, stderr, code := tend(t, nil, slices.Concat(args, []string{"-f", filepath.Join(tree, file)}, flags)...)
			if code != want {
				t.Fatalf("%q: exit %d, want %d: %s%s", args, code, want, out, stderr)
			}
			return out
		}
		has(t, run(2, "fleet.hcl", "plan", "--on", "macs", "--detailed-exitcode"), "mac-1:\n  Changes:\n    + file.x ("+dir+"/x)\n", "\nFleet: 1 host to change.\n")
		if h.exists(dir + "/x") {
			t.Fatal("a plan applied")
		}
		// The other host fails, and the Mac is planned all the same.
		has(t, run(3, "fleet.hcl", "plan"), "+ file.x ("+dir+"/x)\n", "\ngone:\n  Error: connect to 127.0.0.1: host unreachable: ", "\nFleet: 1 host to change, 1 failed.\n")
		has(t, run(0, "fleet.hcl", "apply", "--on", "macs", "-y"), "mac-1  file.x: create...\n", "\nFleet: 1 host applied.\n")
		if got := h.sh("cat " + dir + "/x"); got != "mac-1: hello on macos" {
			t.Fatalf("applied: %q", got)
		}
		has(t, run(0, "fleet.hcl", "plan", "--on", "macs", "--detailed-exitcode"), "\nFleet: 1 host matches its config.\n")
		run(0, "left.hcl", "apply", "-y")
		if h.exists(dir + "/x") {
			t.Fatal("not deleted")
		}
	})
}

// A host that ssh reaches, with its own options and a sudo password from the
// environment, which wins over TEND_SUDO_PASSWORD and is never printed. No
// command leaves its connection open.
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
			// The processes of a session have the user in their title. ssh
			// itself would keep the connection for two minutes.
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
				left := h[0].sh(`for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done | grep -E '^sshd[^ ]*: op' || true`)
				if left == "" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%q leaves its connection open:\n%s", args, left)
				}
			}
			return out
		}
		given := []string{"TEND_SUDO_PASSWORD=wrong", "WEB_PASSWORD=" + r.password}
		run(given, 0, "facts", "-f", fleet)
		// The host's own options come first, and ssh takes those.
		has(t, run(given, 0, "apply", "-f", fleet, "-y", "--ssh-option=-oStrictHostKeyChecking=yes"), "web-1  file.x: create...\n", "\nFleet: 1 host applied.\n")
		has(t, run([]string{"TEND_SUDO_PASSWORD=" + r.password}, 1, "plan", "-f", fleet), "web-1:\n  Error: "+fleet+":5: sudo_password needs the environment variable WEB_PASSWORD, which is not set\n")
		if !h[0].exists(fleetFile) {
			t.Fatal("not applied")
		}
		// A host without options and a password gets those of the command.
		plain := []string{"-f", filepath.Join(filepath.Dir(fleet), "plain.hcl")}
		for _, o := range s.Options {
			plain = append(plain, "--ssh-option="+o)
		}
		sudo := []string{"TEND_SUDO_PASSWORD=" + r.password}
		has(t, run(sudo, 0, append([]string{"plan"}, plain...)...), "\nFleet: 1 host matches its config.\n")
		if out := run(sudo, 0, append([]string{"import", "--on", "web-1", "file.x"}, plain...)...); out != "file.x: tend's own now\n" {
			t.Fatal(out)
		}
		if strings.Contains(all, r.password) {
			t.Fatalf("the password was printed: %s", all)
		}
	})
}

// A group gives an ssh config next to the fleet file, by a relative path, and so
// are the paths in that. The host adds an option of its own. tend runs in
// another directory.
func TestFleetSSHConfig(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		r := h[0].routes()["ssh"]
		s := r.transport().(*target.SSH)
		_, address, _ := strings.Cut(s.Destination, "@")
		i := slices.Index(s.Options, "-i")
		key, err := os.ReadFile(s.Options[i+1])
		if err != nil {
			t.Fatal(err)
		}
		dir := writeTree(t, map[string]string{
			"infra/base/main.hcl": fileConfig,
			"infra/fleet.hcl": `
group "all" {
  config      = ["./base"]
  ssh_options = ["-F", "ssh_config"]
}
host "web-1" { ssh_options = ["-l", "op"] }
`,
			// The host's own option comes before this User.
			"infra/ssh_config": fmt.Sprintf(`Host web-1
  HostName %s
  User nobody
  IdentityFile keys/op
  IdentitiesOnly yes
  UserKnownHostsFile known_hosts
  StrictHostKeyChecking accept-new
`, address),
			"infra/keys/op": string(key),
			"work/here":     "",
		})
		if err := os.Chmod(filepath.Join(dir, "infra/keys/op"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../infra", filepath.Join(dir, "work/link")); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ fleet, want string }{
			{"../infra/fleet.hcl", "\nFleet: 1 host applied.\n"},
			{"link/fleet.hcl", "\nFleet: 1 host matches its config.\n"},
		} {
			cmd := exec.Command(agentBinary, "apply", "-f", c.fleet, "-y")
			cmd.Dir = filepath.Join(dir, "work")
			out, stderr, code := output(t, []string{"TEND_SUDO_PASSWORD=" + r.password}, cmd)
			if code != 0 || !strings.HasSuffix("\n"+out, c.want) {
				t.Fatalf("%s: exit %d: %s%s", c.fleet, code, out, stderr)
			}
		}
		if got := h[0].sh("cat " + fleetFile); got != "x" {
			t.Fatalf("on the host: %q", got)
		}
		// A path in the ssh config starts there too.
		if known, err := os.ReadFile(filepath.Join(dir, "infra/known_hosts")); err != nil || len(known) == 0 {
			t.Fatalf("known_hosts: %v %q", err, known)
		}
	})
}

// Every host gets the config and the values of its groups, and --on picks hosts
// by group.
func TestFleetGroups(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"web/main.hcl":  "file \"web\" {\n  path = \"" + fleetFile + "-web\"\n  content = var.text\n}\n",
			"db/main.hcl":   "file \"db\" {\n  path = \"" + fleetFile + "-db\"\n  content = var.text\n}\n",
			"fleet.hcl": `
group "all" {
  config = ["./base"]
  vars   = { text = "all" }
}
group "web" {
  config = ["./web"]
  vars   = { text = "web" }
}
group "db" { config = ["./db"] }
` + inContainer("web-1", h[0], `groups = ["web"]`) +
				inContainer("web-2", h[1], "groups = [\"web\", \"db\"]\n  vars = { text = \"own\" }") +
				inContainer("db-1", h[2], `groups = ["db"]`),
		}), "fleet.hcl")

		out, stderr, code := tend(t, nil, "hosts", "-f", fleet)
		if lines := strings.Split(out, "\n"); code != 0 || len(lines) != 4 || !strings.HasPrefix(lines[1], "web-2  container "+h[1].container()) || !strings.HasSuffix(lines[1], "  all, web, db") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		out, stderr, code = tend(t, nil, "hosts", "-f", fleet, "--on", "web-2")
		has(t, out, "\n  groups  all, web, db\n", "/web/    web\n", "\n  vars    text = \"own\"\n            web-2, "+fleet+":")
		if code != 0 || stderr != "" || strings.Contains(out, "web-1") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// A union, in the order of the file.
		out, stderr, code = tend(t, nil, "plan", "-f", fleet, "--on", "db-1,web")
		has(t, out, "\nFleet: 3 hosts to change.\n")
		if code != 0 || !strings.HasPrefix(out, "web-1:\n") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--on", "web", "-y")
		has(t, out, "\nFleet: 2 hosts applied.\n")
		if code != 0 || h[2].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, "\nFleet: 1 host to change, 2 match their config.\n", "\nFleet: 1 host applied.\n")
		if code != 0 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		for i, want := range []string{"web web", "own own own", "all all"} {
			files := []string{fleetFile + " " + fleetFile + "-web", fleetFile + " " + fleetFile + "-web " + fleetFile + "-db", fleetFile + " " + fleetFile + "-db"}[i]
			if got := strings.TrimSpace(h[i].sh("for f in " + files + "; do cat $f; echo -n ' '; done")); got != want {
				t.Errorf("on host %d: %q, want %q", i, got, want)
			}
		}
		if h[0].exists(fleetFile+"-db") || h[2].exists(fleetFile+"-web") {
			t.Error("a host got the config of a group that it is not in")
		}
	})
}

// A host that leaves a group loses what that group's config made there.
func TestFleetLeavesGroup(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		const groups = "group \"all\" { config = [\"./base\"] }\ngroup \"web\" { config = [\"./web\"] }\n"
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"web/main.hcl":  "file \"web\" {\n  path = \"" + fleetFile + "-web\"\n  content = \"x\"\n}\n",
			"fleet.hcl":     groups + inContainer("web-1", h[0], `groups = ["web"]`) + inContainer("web-2", h[1], `groups = ["web"]`),
		}), "fleet.hcl")
		if out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y"); code != 0 || !h[1].exists(fleetFile+"-web") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		left := groups + inContainer("web-1", h[0], `groups = ["web"]`) + inContainer("web-2", h[1], `groups = []`)
		if err := os.WriteFile(fleet, []byte(left), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, "\nweb-2:\n  Changes:\n    - file.web ("+fleetFile+"-web), owned: deleted\n\n  Plan: 1 to delete.\n",
			"\nFleet: 1 host to change, 1 matches its config.\n", "\nFleet: 1 host applied.\n")
		if code != 0 || h[1].exists(fleetFile+"-web") || !h[1].exists(fleetFile) || !h[0].exists(fleetFile+"-web") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

// A host whose groups disagree fails, and the others are applied.
func TestFleetConflict(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl": `group "all" { config = ["./base"] }
group "web" { vars = { text = "example.com" } }
group "staging" { vars = { text = "staging.example.com" } }
` + inContainer("web-1", h[0], `groups = ["web"]`) + inContainer("stage-1", h[1], `groups = ["web", "staging"]`) + inContainer("stage-2", h[2], `groups = ["staging"]`),
		}), "fleet.hcl")
		out, stderr, code := tend(t, nil, "hosts", "-f", fleet, "--on", "web")
		has(t, out, "web-1  container ", "  Error: stage-1 gets text from two groups:\n")
		if code != 1 || stderr != "Error: 1 of 2 hosts failed: stage-1\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, "\nstage-1:\n  Error: stage-1 gets text from two groups:\n"+
			"    \"example.com\"          web      "+fleet+":2\n"+
			"    \"staging.example.com\"  staging  "+fleet+":3\n"+
			"  set it on the host, or in one group\n",
			"\nLeft out, because they failed: stage-1.\n", "\nFailed:\n  stage-1: the config has errors\n", "\nFleet: 2 hosts applied, 1 failed.\n")
		if code != 1 || h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if a, b := h[0].sh("cat "+fleetFile), h[2].sh("cat "+fleetFile); a != "example.com" || b != "staging.example.com" {
			t.Fatalf("%q and %q", a, b)
		}
	})
}

// Every host knows the names of all others, whatever --on says. A host that is
// added or removed changes the others, and one that is removed is left alone.
func TestFleetReads(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		web1 := inContainer("web-1", h[0], "groups = [\"web\"]\n  vars = { ip = \"10.0.0.1\" }")
		db1 := inContainer("db-1", h[1], `vars = { ip = env("DB_IP") }`)
		web2 := inContainer("web-2", h[2], "groups = [\"web\"]\n  vars = { ip = \"10.0.0.3\" }")
		const groups = "group \"all\" { config = [\"./base\"] }\ngroup \"web\" {}\n"
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": `
variable "ip" {}
hosts_entry "peer" {
  for_each = fleet.hosts
  address  = each.value.vars.ip
  names    = ["${each.key}.tend.test"]
}
file "web" {
  path    = "` + fleetFile + `"
  content = "${fleet.host.name} ${var.ip}: ${join(" ", [for name, h in fleet.groups.web : "${name}=${h.vars.ip}"])}"
}
`,
			"fleet.hcl": groups + web1 + db1,
		}), "fleet.hcl")
		env := []string{"DB_IP=10.0.0.2"}
		apply := func(want int, args ...string) string {
			t.Helper()
			out, stderr, code := tend(t, env, append([]string{"apply", "-f", fleet, "-y"}, args...)...)
			if code != want {
				t.Fatalf("exit %d: %s%s", code, out, stderr)
			}
			return out
		}
		// on checks what a host has: the lines of all hosts, and the file.
		on := func(h *host, file string, lines ...string) {
			t.Helper()
			if got := heLines(h, heHosts); !slices.Equal(got, lines) {
				t.Fatalf("entries %q, want %q", got, lines)
			}
			if got := h.sh("cat " + fleetFile); got != file {
				t.Fatalf("file %q, want %q", got, file)
			}
		}
		const web1Line, db1Line, web2Line = "10.0.0.1 web-1.tend.test", "10.0.0.2 db-1.tend.test", "10.0.0.3 web-2.tend.test"

		// A value that another host lacks is an error of a config that reads it.
		out, stderr, code := tend(t, nil, "plan", "-f", fleet, "--on", "web-1")
		has(t, out, "web-1:\n  Error: "+fleet+":", ": db-1: vars.ip needs the environment variable DB_IP, which is not set\n", "This config reads the values of db-1 through fleet.\n")
		if code != 1 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		has(t, apply(0, "--on", "web-1"), "\nFleet: 1 host applied.\n")
		on(h[0], "web-1 10.0.0.1: web-1=10.0.0.1", web1Line, db1Line)
		if h[1].exists(fleetFile) || heLines(h[1], heHosts) != nil {
			t.Fatal("db-1 was touched")
		}
		has(t, apply(0), "\nFleet: 1 host to change, 1 matches its config.\n")
		on(h[1], "db-1 10.0.0.2: web-1=10.0.0.1", web1Line, db1Line)

		// A new host.
		if err := os.WriteFile(fleet, []byte(groups+web1+db1+web2), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, code = tend(t, env, "plan", "-f", fleet, "--on", "web-1,db-1")
		has(t, out, "    + hosts_entry.peer[\"web-2\"] (", "    ~ file.web ("+fleetFile+")\n", "\n  Plan: 1 to create, 1 to update.\n", "\nFleet: 2 hosts to change.\n")
		if code != 0 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		apply(0)
		const webs = ": web-1=10.0.0.1 web-2=10.0.0.3"
		on(h[0], "web-1 10.0.0.1"+webs, web1Line, db1Line, web2Line)
		on(h[1], "db-1 10.0.0.2"+webs, web1Line, db1Line, web2Line)
		on(h[2], "web-2 10.0.0.3"+webs, web1Line, db1Line, web2Line)

		// It leaves the file again, but nothing of it goes on its host.
		h[2].findutils()
		records := func() string { return h[2].sh("cd /var/lib/tend && find . -type f | sort | xargs sha256sum") }
		before := records()
		if err := os.WriteFile(fleet, []byte(groups+web1+db1), 0o644); err != nil {
			t.Fatal(err)
		}
		out = apply(0)
		has(t, out, "    - hosts_entry.peer[\"web-2\"] (", "\nFleet: 2 hosts applied.\n")
		on(h[0], "web-1 10.0.0.1: web-1=10.0.0.1", web1Line, db1Line)
		on(h[1], "db-1 10.0.0.2: web-1=10.0.0.1", web1Line, db1Line)
		on(h[2], "web-2 10.0.0.3"+webs, web1Line, db1Line, web2Line)
		if after := records(); after != before || !strings.Contains(before, "state.json") {
			t.Fatalf("the records of the removed host were %s and are %s", before, after)
		}
	})
}

// The hosts come from a file that another tool writes, and a host that it adds
// or drops there is one that the fleet has or no longer has.
func TestFleetFromData(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		type node struct {
			Container string            `json:"container"`
			Groups    []string          `json:"groups"`
			Vars      map[string]string `json:"vars"`
		}
		web1 := node{h[0].container(), []string{"web"}, map[string]string{"text": `a "quote" and ${local.x}`}}
		web2 := node{h[1].container(), []string{"web"}, map[string]string{"text": "two"}}
		data := func(nodes map[string]node) string {
			t.Helper()
			raw, err := json.Marshal(map[string]any{"nodes": nodes, "domain": "tend.test"})
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}
		dir := writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"web/main.hcl":  "variable \"domain\" {}\nfile \"web\" {\n  path = \"" + fleetFile + "-web\"\n  content = \"${fleet.host.name}.${var.domain}: ${join(\" \", keys(fleet.groups.web))}\"\n}\n",
			"hosts.json":    data(map[string]node{"web-1": web1, "web-2": web2}),
			"fleet.hcl": `
locals { data = jsondecode(file("hosts.json")) }
group "all" { config = ["./base"] }
group "web" {
  config = ["./web"]
  vars   = { domain = local.data.domain }
}
hosts {
  for_each  = local.data.nodes
  container = each.value.container
  groups    = each.value.groups
  vars      = each.value.vars
}
` + inContainer("db-1", h[2], ""),
		})
		fleet := filepath.Join(dir, "fleet.hcl")

		out, stderr, code := tend(t, nil, "hosts", "-f", fleet)
		if lines := strings.Split(out, "\n"); code != 0 || len(lines) != 4 || !strings.HasPrefix(lines[1], "web-2  container "+h[1].container()) || !strings.HasSuffix(lines[1], "  all, web") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		apply := func(want string, args ...string) {
			t.Helper()
			out, stderr, code := tend(t, nil, append([]string{"apply", "-f", fleet, "-y"}, args...)...)
			if has(t, out+stderr, want); code != 0 {
				t.Fatalf("exit %d: %s%s", code, out, stderr)
			}
		}
		on := func(h *host, text, web string) {
			t.Helper()
			if got := h.sh("cat " + fleetFile); got != text {
				t.Fatalf("text %q, want %q", got, text)
			}
			if got := h.sh("cat " + fleetFile + "-web"); got != web {
				t.Fatalf("web %q, want %q", got, web)
			}
		}
		apply("\nFleet: 1 host applied.\n", "--on", "web-2")
		on(h[1], "two", "web-2.tend.test: web-1 web-2")
		if h[0].exists(fleetFile) || h[2].exists(fleetFile) {
			t.Fatal("another host was touched")
		}
		apply("\nFleet: 2 hosts applied.\n")
		on(h[0], `a "quote" and ${local.x}`, "web-1.tend.test: web-1 web-2")
		if got := h[2].sh("cat " + fleetFile); got != "x" || h[2].exists(fleetFile+"-web") {
			t.Fatalf("on db-1: %q", got)
		}
		out, stderr, code = tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode")
		if code != 0 || out != "web-1, web-2, db-1:\n  No changes: the host matches the config.\n\nFleet: 3 hosts match their config.\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// The data drops a host.
		if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(data(map[string]node{"web-1": web1})), 0o644); err != nil {
			t.Fatal(err)
		}
		apply("\nFleet: 1 host to change, 1 matches its config.\n")
		on(h[0], `a "quote" and ${local.x}`, "web-1.tend.test: web-1")
		on(h[1], "two", "web-2.tend.test: web-1 web-2")
	})
}

// A plan that was saved as JSON is applied without asking, on each host that
// still produces it.
func TestFleetSavedPlan(t *testing.T) {
	onFleet(t, 3, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl": "group \"all\" { config = [\"./base\"] }\ngroup \"x\" { vars = { text = \"s3cret-x\" } }\ngroup \"y\" { vars = { text = \"s3cret-y\" } }\n" +
				inContainer("a", h[0], "") + inContainer("b", h[1], "") + inContainer("c", h[2], "") +
				inContainer("torn", h[0], `groups = ["x", "y"]`) + unreachable,
			"one/main.hcl": fileConfig,
		})
		fleet, file := filepath.Join(dir, "fleet.hcl"), filepath.Join(dir, "plan.json")
		save := func(want int, args ...string) (stdout, stderr string) {
			t.Helper()
			stdout, stderr, code := tend(t, nil, append([]string{"plan", "-f", fleet, "--json"}, args...)...)
			if code != want {
				t.Fatalf("%q: exit %d: %s%s", args, code, stdout, stderr)
			}
			if err := os.WriteFile(file, []byte(stdout), 0o644); err != nil {
				t.Fatal(err)
			}
			return stdout, stderr
		}
		text := func(h *host) string { return h.sh("cat " + fleetFile + " 2>/dev/null || true") }

		// Hosts without a plan are in the document, without the values that are
		// in the errors, and fail its apply.
		out, stderr := save(1)
		var doc struct {
			Hosts []struct {
				Name  string
				Plan  *engine.Plan
				Error string
			}
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Hosts) != 5 {
			t.Fatalf("%v: %s", err, out)
		}
		for i, name := range []string{"a", "b", "c"} {
			if got := doc.Hosts[i]; got.Name != name || got.Error != "" || got.Plan == nil || len(got.Plan.Changes) != 1 || got.Plan.Changes[0].Address != "file.x" {
				t.Fatalf("%s: %+v", name, got)
			}
		}
		if torn, gone := doc.Hosts[3], doc.Hosts[4]; torn.Name != "torn" || torn.Error != "the config has errors" || gone.Name != "gone" || !strings.HasPrefix(gone.Error, "connect to 127.0.0.1: host unreachable: ") {
			t.Fatalf("%s", out)
		}
		if strings.Contains(out, "s3cret") {
			t.Fatalf("the document has values of the error: %s", out)
		}
		has(t, stderr, "torn:\n  Error: torn gets text from two groups:\n", "s3cret-x", "\ngone:\n  Error: connect to 127.0.0.1: ", "\nError: 2 of 5 hosts failed: torn, gone\n")
		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "--plan", file, "--on", "a, torn")
		has(t, out, "torn:\n  Error: it has no saved plan, because planning it failed: the config has errors\n", "\nLeft out, because they failed: torn.\n", "\nFleet: 1 host applied, 1 failed.\n")
		if code != 1 || text(h[0]) != "x" || h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// The plan of one host is no plan of a fleet, nor the other way round.
		if out, stderr, code := tend(t, nil, "apply", "-c", filepath.Join(dir, "one"), "--container", h[1].container(), "--plan", file); code != 1 || !strings.Contains(stderr, "has the plans of a fleet: apply it with -f") {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		single, stderr, code := tend(t, nil, "plan", "-c", filepath.Join(dir, "one"), "--container", h[1].container(), "--json")
		if code != 0 {
			t.Fatalf("exit %d: %s%s", code, single, stderr)
		}
		if err := os.WriteFile(file, []byte(single), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, stderr, code := tend(t, nil, "apply", "-f", fleet, "--plan", file); code != 1 || !strings.Contains(stderr, "has the plan of one host") || h[1].exists(fleetFile) {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// The one that changed since gets nothing. a matches already, and has
		// nothing to do.
		_, stderr = save(2, "--on", "a,b,c", "--detailed-exitcode")
		if stderr != "" {
			t.Fatal(stderr)
		}
		h[1].sh("echo by hand > " + fleetFile)
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--plan", file, "--parallel", "1", "--keep-going")
		has(t, out, "a:\n  No changes: the host matches the config.\n", "\nb, c:\n  Changes:\n    + file.x ("+fleetFile+")\n", "\nFleet: 2 hosts to change, 1 matches its config.\n",
			"\nb  Apply failed: the host changed since the plan was made; run plan again:\n", "\nc  Apply complete.\n", "\nApplied: c\nFailed:\n  b: the host changed", "\nFleet: 1 host applied, 1 failed.\n")
		if code != 4 || stderr != "" || strings.Contains(out, "Only 'yes'") || strings.TrimSpace(text(h[1])) != "by hand" || text(h[2]) != "x" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// A new plan is one that it produces.
		save(0, "--on", "b")
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--plan", file)
		has(t, out, "\nFleet: 1 host applied.\n")
		if code != 0 || text(h[1]) != "x" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

// What an apply forgot before it failed is all that the next one has to do on a
// host: it drops the note of that, without a question, also from a saved plan.
func TestFleetForgotten(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl":     inContainer("a", h[0], `config = ["./base"]`) + inContainer("b", h[1], `config = ["./base"]`),
		})
		fleet, file := filepath.Join(dir, "fleet.hcl"), filepath.Join(dir, "plan.json")
		config := func(text string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, "base/main.hcl"), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y"); code != 0 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		config("exec \"x\" {\n  command = \"exit 3\"\n  creates = \"/nowhere\"\n  undo = \"true\"\n}\n" + removed("file.x", "forget"))
		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, "    - file.x ("+fleetFile+"), owned: forgotten, left on the host\n", "\nFleet: 2 hosts failed.\n")
		if code != 1 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		config("")
		const same = "  No changes: the host matches the config.\n"
		const note = same + "  An apply that failed forgot file.x. Until one finishes, tend keeps a note of that, so that no removal takes it along.\n"
		const planned = "a, b:\n" + note + "\nFleet: 2 hosts match their config.\n"
		if out, stderr, code := tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode"); code != 2 || out != planned || stderr != "" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		saved, stderr, code := tend(t, nil, "plan", "-f", fleet, "--json")
		if code != 0 || strings.Count(saved, `"forgotten": [`) != 2 {
			t.Fatalf("exit %d: %s%s", code, saved, stderr)
		}
		if err := os.WriteFile(file, []byte(saved), 0o644); err != nil {
			t.Fatal(err)
		}

		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--on", "a")
		if code != 0 || out != "a:\n"+note+"\nFleet: 1 host matches its config.\n\na  Apply complete.\n\nFleet: 1 host applied.\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		// The saved plan is that of b still, but no longer that of a.
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "--plan", file, "--keep-going")
		has(t, out, planned, "\na  Apply failed: the host changed since the plan was made", "\nb  Apply complete.\n", "\nFleet: 1 host applied, 1 failed.\n")
		if code != 4 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if out, stderr, code := tend(t, nil, "plan", "-f", fleet, "--detailed-exitcode"); code != 0 || out != "a, b:\n"+same+"\nFleet: 2 hosts match their config.\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if !h[0].exists(fleetFile) || !h[1].exists(fleetFile) {
			t.Fatal("what was forgotten is gone")
		}
	})
}

// validate finds what is wrong with the config of a host without connecting to
// any, so this test uses none of the host it gets.
func TestFleetValidate(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, _ *host) {
		bin := t.TempDir()
		ran := filepath.Join(bin, "ran")
		for _, name := range []string{"ssh", "docker"} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho \"$0 $*\" >> "+ran+"\nexit 255\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
		const hosts = `
group "all" { config = ["./base"] }
host "web-1" {
  ssh           = env("TEND_E2E_UNSET")
  sudo_password = env("TEND_E2E_UNSET")
  vars          = { text = env("TEND_E2E_UNSET") }
}
host "try-1" { container = "none" }
`
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": fileConfig + "file \"facts\" {\n  path = \"/srv/${host.hostname}\"\n  content = join(\",\", keys(fleet.hosts))\n}\n",
			"fleet.hcl":     hosts,
		}), "fleet.hcl")
		out, stderr, code := tend(t, env, "validate", "-f", fleet)
		if code != 0 || out != "The fleet is valid: 2 hosts.\n" || stderr != "" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		if err := os.WriteFile(fleet, []byte(hosts+"host \"db-1\" { vars = { txet = \"x\" } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, code = tend(t, env, "validate", "-f", fleet)
		if want := "db-1:\n  Error: " + fleet + ":9: db-1: a value was given for variable \"txet\", which the host's config does not declare\n\nError: 1 of 3 hosts failed: db-1\n"; code != 1 || out != "" || stderr != want {
			t.Fatalf("exit %d: %s%s\nwant %s", code, out, stderr, want)
		}

		// The configs are not read when the fleet file has errors.
		if err := os.WriteFile(fleet, []byte(hosts+"hots \"db-1\" {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, code = tend(t, env, "validate", "-f", fleet)
		has(t, stderr, "Error: "+fleet+":9: Unsupported block type\n", "\nError: the fleet file has errors\n")
		if code != 1 || out != "" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if log, err := os.ReadFile(ran); err == nil {
			t.Fatalf("it ran %s", log)
		}
	})
}

// import takes over what is on one host, and leaves the others as they are.
func TestFleetImport(t *testing.T) {
	onFleet(t, 2, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"fleet.hcl":     "group \"all\" { config = [\"./base\"] }\n" + inContainer("a", h[0], `vars = { text = "a" }`) + inContainer("b", h[1], `vars = { text = "b" }`),
		})
		fleet := filepath.Join(dir, "fleet.hcl")
		for _, h := range h {
			h.sh("echo mine > " + fleetFile)
		}
		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, ", adopting what is there\n", "\nFleet: 2 hosts applied.\n")
		if code != 0 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		for _, on := range [][]string{nil, {"--on", "a,b"}, {"--on", "all"}} {
			out, stderr, code := tend(t, nil, append([]string{"import", "-f", fleet, "file.x"}, on...)...)
			if code != 1 || out != "" || !strings.HasPrefix(stderr, "Error: name one host with --on") {
				t.Fatalf("%s: exit %d: %s%s", on, code, out, stderr)
			}
		}
		if out, stderr, code := tend(t, nil, "import", "-f", fleet, "--on", "a", "file.x"); code != 0 || out != "file.x: tend's own now\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}

		// What is a's own goes with its block, and b still needs a decision.
		if err := os.WriteFile(filepath.Join(dir, "base/main.hcl"), []byte("variable \"text\" {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, code = tend(t, nil, "apply", "-f", fleet, "-y")
		has(t, out, "a:\n  Changes:\n    - file.x ("+fleetFile+")", "b:\n  Changes:\n    ? file.x ("+fleetFile+")", "\nFleet: 1 host applied, 1 failed.\n")
		if code != 1 || h[0].exists(fleetFile) || h[1].sh("cat "+fleetFile) != "b" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

// test applies the config of one host, with its values, in a container of its
// own.
func TestFleetTest(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		dir := writeTree(t, map[string]string{
			"base/main.hcl": fileConfig,
			"web/main.hcl":  "file \"web\" {\n  path = \"" + fleetFile + "-web\"\n  content = \"${host.os.id} for ${fleet.host.name} of ${join(\",\", keys(fleet.hosts))}\"\n}",
			"bad/main.hcl":  "exec \"bad\" {\n  command = \"exit 7\"\n  creates = \"/none\"\n  irreversible = true\n}",
			"fleet.hcl": "group \"all\" { config = [\"./base\"] }\n" +
				inContainer("web-1", h[0], "config = [\"./web\"]\n  vars = { text = \"for web-1\" }") +
				"host \"bad-1\" { config = [\"./bad\"] }\n",
			"wrong.hcl": `group "all" { config = ["./base"] }
host "typo-1" { vars = { txet = "x" } }
host "unset-1" { vars = { text = env("TEND_E2E_UNSET") } }
`,
		})
		fleet, wrong := filepath.Join(dir, "fleet.hcl"), filepath.Join(dir, "wrong.hcl")
		run := tendTest(t, h[0])
		inTest := func(fleet string, args ...string) (container, out string, code int) {
			t.Helper()
			return run(append([]string{"-f", fleet}, args...)...)
		}
		// failed checks a test that failed after it started its container.
		failed := func(container, out string, code int) {
			t.Helper()
			if code != 1 || container == "" {
				t.Fatalf("exit %d: %s", code, out)
			}
			if err := exec.Command("docker", "inspect", container).Run(); err == nil {
				t.Fatalf("it left %s", container)
			}
		}

		if container, out, code := inTest(fleet); code != 1 || container != "" || out != "Error: name one host with --on\n" {
			t.Fatalf("exit %d: %s", code, out)
		}

		container, out, code := inTest(fleet, "--on", "web-1", "--keep")
		has(t, out, "\nPass: applied, and a second plan is empty.\n", "\nKept container "+container+".\n")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
		got, err := exec.Command("docker", "exec", container, "cat", fleetFile, fleetFile+"-web").CombinedOutput()
		if err != nil || string(got) != "for web-1"+h[0].os.ID+" for web-1 of bad-1,web-1" {
			t.Fatalf("%v: %s", err, got)
		}
		if h[0].exists(fleetFile) || h[0].exists("/var/lib/tend") {
			t.Fatal("web-1 itself was touched")
		}

		container, out, code = inTest(fleet, "--on", "bad-1")
		has(t, out, "\nError: apply failed: ")
		failed(container, out, code)

		// What is wrong with a config is said, and of which host it is. That a
		// value is missing is so only in a run.
		for host, reason := range map[string]string{
			"typo-1":  ":2: typo-1: a value was given for variable \"txet\", which the host's config does not declare",
			"unset-1": ":3: unset-1: vars.text needs the environment variable TEND_E2E_UNSET, which is not set",
		} {
			container, out, code := inTest(wrong, "--on", host)
			if want := "Error: " + wrong + reason + "\n\nError: " + host + ": the config has errors\n"; out != want {
				t.Fatalf("got\n%s\nwant\n%s", out, want)
			}
			if host == "unset-1" {
				failed(container, out, code)
			} else if code != 1 || container != "" {
				t.Fatalf("%s: exit %d, container %q", host, code, container)
			}
		}
	})
}

// The config of a host knows the providers given with --provider, in every
// command that reads it, and the host gets their binaries: it is the provider
// there that finds no server.
func TestFleetProvider(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		fleet := filepath.Join(writeTree(t, map[string]string{
			"base/main.hcl": provided("postgres") + "postgres_role \"app\" { name = \"app\" }\n",
			"fleet.hcl":     inContainer("a", h[0], `config = ["./base"]`),
		}), "fleet.hcl")
		provider := "postgres=" + providers.Overrides["postgres"].Dir
		if out, stderr, code := tend(t, nil, "hosts", "-f", fleet, "--on", "a", "--provider", provider); code != 0 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if out, stderr, code := tend(t, nil, "validate", "-f", fleet, "--provider", provider); code != 0 || out != "The fleet is valid: 1 host.\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		out, stderr, code := tend(t, nil, "apply", "-f", fleet, "-y", "--provider", provider)
		has(t, out, "no PostgreSQL server answers")
		if code != 1 {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
		if out, stderr, code := tend(t, nil, "import", "-f", fleet, "--on", "a", "postgres_role.app", "--provider", provider); code != 0 || out != "postgres_role.app: the next apply takes it over\n" {
			t.Fatalf("exit %d: %s%s", code, out, stderr)
		}
	})
}

// Each host's config is evaluated with its own facts: the second one is of
// another distribution, or of another version.
func TestFleetFacts(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		a, other := h[0], images[0]
		if other == a.image() {
			other = images[1]
		}
		b := newHost(t, other)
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
	})
}
