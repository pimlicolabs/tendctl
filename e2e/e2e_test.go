// The tests run tend through the same SDK as the CLI. They use containers
// of every supported distribution, droplets and a Mac. Run with TEND_E2E=1.
// Containers need Docker.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/e2e/mac"
	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// agentBinary is tend for the containers and droplets, and agentBinaries is
// tend for each platform of the hosts, such as "darwin/arm64".
var (
	macID         string // for a direct run, which takes its own lock
	agentBinary   string
	agentBinaries map[string]string
)

// providers are the providers a test's config can declare, built from this
// repository in place of the releases that the config names.
var providers = &provider.Releases{Overrides: map[string]*provider.Release{}}

// provided declares one of them.
func provided(name string) string {
	return fmt.Sprintf("provider %q {\n  source = \"github.com/pimlicolabs/tend-providers/%s\"\n}\n", name, name)
}

func TestMain(m *testing.M) {
	if os.Getenv("TEND_E2E") != "1" {
		os.Exit(0)
	}
	// scripts/e2e starts a process per test: they share what the first builds.
	dir, shared := os.LookupEnv("TEND_E2E_BUILD")
	if !shared {
		var err error
		if dir, err = os.MkdirTemp("", "tend-e2e-"); err != nil {
			panic(err)
		}
	}
	agentBinary = filepath.Join(dir, "tend")
	_, err := os.Stat(agentBinary)
	built := err == nil
	if !built {
		build := exec.Command("go", "build", "-o", agentBinary, "../cmd/tend")
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if out, err := build.CombinedOutput(); err != nil {
			panic(string(out))
		}
	}
	for _, name := range []string{"docker", "postgres"} {
		release := filepath.Join(dir, name)
		if !built {
			build := exec.Command("../scripts/build-provider", name, release)
			build.Env = append(os.Environ(), "ARCHS="+runtime.GOARCH)
			if out, err := build.CombinedOutput(); err != nil {
				panic(string(out))
			}
		}
		if providers.Overrides[name], err = provider.OpenRelease(name, release); err != nil {
			panic(err)
		}
	}
	if dest := os.Getenv("TEND_E2E_MAC"); dest != "" && !shared {
		var arch string
		macID, arch, err = mac.Identify(context.Background(), dest)
		if err != nil {
			panic(err)
		}
		if err := mac.Build(context.Background(), "..", arch, dir); err != nil {
			panic(err)
		}
	}
	if agentBinaries, err = mac.Binaries(dir); err != nil {
		panic(err)
	}
	agentBinaries["linux/"+runtime.GOARCH] = agentBinary
	code := m.Run()
	if !shared {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

// images are the container images tests run on: one or two of each
// supported distribution, both families.
var images = []string{"ubuntu:22.04", "ubuntu:24.04", "debian:13", "fedora:45", "rockylinux/rockylinux:8", "rockylinux/rockylinux:9", "almalinux:10"}

// testImages are the images this run uses: TEND_E2E_IMAGES, a
// comma-separated list, or "none" to run on the droplet only; all of them by
// default.
func testImages() []string {
	v := os.Getenv("TEND_E2E_IMAGES")
	switch v {
	case "":
		return images
	case "none":
		return nil
	}
	return strings.Split(v, ",")
}

// hosts says which hosts a test can run on.
type hosts struct {
	// family limits the test to hosts of one family, "debian", "rhel" or
	// "macos".
	family string
	// droplet is set when the test needs a real host, such as for systemd,
	// the kernel or mounts, which containers do not have.
	droplet bool
	// dropletToo is set when a container leaves out a part of the test: the
	// labels of SELinux, a service that systemd runs, what the kernel lets
	// nobody do in a container. A full run of scripts/e2e takes such a test to
	// a droplet of each family too, and the other tests that can run in
	// containers only there.
	dropletToo bool
	// docker gives the test a container in which Docker is installed, and
	// runs. Such a test does not run on the droplet.
	docker bool
	// mac is set when the test runs on the Mac.
	mac bool
}

// andMac are the same Linux hosts, and the Mac.
func (w hosts) andMac() hosts {
	w.mac = true
	return w
}

var (
	anyHost        = hosts{}
	debianHosts    = hosts{family: "debian"}
	rhelHosts      = hosts{family: "rhel"}
	droplets       = hosts{droplet: true}
	dropletToo     = hosts{dropletToo: true}
	rhelDropletToo = hosts{family: "rhel", dropletToo: true}
	dockerHosts    = hosts{docker: true}
	macHosts       = hosts{family: "macos", mac: true}
)

// onHosts runs fn on every host the test can run on: a container of each
// test image, in parallel, the droplet in TEND_E2E_SSH and the Mac in
// TEND_E2E_MAC, when they are set. Each runs as a subtest named after the image,
// or "droplet" or "mac". A test that runs only in containers runs beside the
// others too, as every container is a host of its own: go test's -parallel is
// the number of containers at once.
func onHosts(t *testing.T, where hosts, fn func(t *testing.T, h *host)) {
	t.Helper()
	onDroplet := os.Getenv("TEND_E2E_SSH") != "" && !where.docker && where.family != "macos"
	onMac := os.Getenv("TEND_E2E_MAC") != "" && where.mac
	if !onDroplet && !onMac {
		t.Parallel()
	}
	ran := false
	if os.Getenv("TEND_E2E_LIST") == "1" {
		// scripts/e2e asks where the test can run, and does not run it.
		fmt.Printf("onHosts: %s family=%q droplet=%t dropletToo=%t docker=%t mac=%t\n", t.Name(), where.family, where.droplet, where.dropletToo, where.docker, where.mac)
		t.SkipNow()
	}
	if !where.droplet && where.family != "macos" {
		for _, image := range testImages() {
			ran = true
			t.Run(imageName(image), func(t *testing.T) {
				t.Parallel()
				var h *host
				if where.docker {
					h = newDockerHost(t, image)
				} else {
					h = newHost(t, image)
				}
				if where.family != "" && h.family != where.family {
					t.Skipf("needs a %s host; %s is %s", where.family, image, h.family)
				}
				fn(t, h)
			})
		}
	}
	if onDroplet {
		ran = true
		// Not parallel: tests on the droplet share its state.
		t.Run("droplet", func(t *testing.T) {
			h := newSSHHost(t)
			if where.family != "" && h.family != where.family {
				t.Skipf("needs a %s host; the droplet is %s", where.family, h.family)
			}
			fn(t, h)
		})
	}
	if onMac {
		ran = true
		t.Run("mac", func(t *testing.T) { fn(t, newMacHost(t)) })
	}
	if !ran {
		t.Skip("no host to run on: set TEND_E2E_SSH to a sandbox droplet, TEND_E2E_MAC to a Mac, or TEND_E2E_IMAGES")
	}
}

// imageName names a subtest after an image: "rockylinux/rockylinux:9" is
// "rockylinux-9".
func imageName(image string) string {
	return strings.ReplaceAll(path.Base(image), ":", "-")
}

// host is a host under test: a throwaway container, or a sandbox droplet or
// the Mac, reached over SSH.
type host struct {
	t      *testing.T
	target target.Target
	// facts is the snapshot for this test, refreshed after a reboot.
	facts facts.Facts
	// os is the host's distribution; family is os.Family.
	os     facts.OS
	family string
	// root builds a command that runs a shell command as root on the host.
	root func(command string) *exec.Cmd
	// freshSSH makes each droplet command prove that a new login can get in.
	freshSSH bool
	// login does so as the login user, on the Mac only.
	login func(command string) *exec.Cmd
	// shared is set for a droplet and the Mac, which outlive the test:
	// everything the test applied, and the fixtures it made, are removed
	// afterwards.
	shared bool
	// mac is set for the Mac.
	mac bool
	// undo holds the commands that remove fixtures, in the order made.
	undo []string
}

// newHost starts a container of image, with more arguments for docker run.
func newHost(t *testing.T, image string, args ...string) *host {
	t.Helper()
	var nonce [4]byte
	rand.Read(nonce[:])
	name := "tend-e2e-" + hex.EncodeToString(nonce[:])
	// scripts/e2e removes by the label what a killed test leaves.
	run := []string{"run", "-d", "--name", name, "--label", "tend-e2e-run=" + os.Getenv("TEND_E2E_RUN")}
	if out, err := exec.Command("docker", slices.Concat(run, args, []string{image, "sleep", "infinity"})...).CombinedOutput(); err != nil {
		t.Fatalf("start container: %v: %s", err, out)
	}
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", name).Run() })
	h := &host{
		t: t,
		target: &target.Remote{
			Transport: &target.Docker{Container: name},
			Binary:    target.SelfBinary(agentBinaries),
			Providers: providers,
		},
		root: func(command string) *exec.Cmd {
			return exec.Command("docker", "exec", name, "sh", "-c", command)
		},
	}
	h.readFacts()
	return h
}

// container is the name of the container that h is.
func (h *host) container() string {
	return h.target.(*target.Remote).Transport.(*target.Docker).Container
}

// fixtureSSH shares one connection for the test's shell commands. The Mac
// runner gives it a socket for the run. A droplet has one for this test,
// and so does a Mac outside the runner. tend always connects on its own.
func fixtureSSH(t *testing.T, dest, socket string) []string {
	t.Helper()
	if socket == "" {
		name, closeConn, err := FixtureSocket(dest)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeConn)
		socket = name
	}
	return []string{"-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-S", socket}
}

// newSSHHost reaches the host in TEND_E2E_SSH (an ssh destination) as a user
// whose sudo needs the password in TEND_E2E_SUDO_PASSWORD. Extra ssh
// arguments come from TEND_E2E_SSH_OPTIONS, separated by spaces. The host is
// shared: once the test ends, everything it applied is removed, then its
// fixtures.
func newSSHHost(t *testing.T) *host {
	t.Helper()
	dest := os.Getenv("TEND_E2E_SSH")
	if dest == "" {
		t.Skip("set TEND_E2E_SSH to run tests that need a real host")
	}
	opts := strings.Fields(os.Getenv("TEND_E2E_SSH_OPTIONS"))
	shared := fixtureSSH(t, dest, "")
	password := os.Getenv("TEND_E2E_SUDO_PASSWORD")
	h := &host{t: t, target: sshTarget(), shared: true}
	h.root = func(command string) *exec.Cmd {
		control := shared
		if h.freshSSH {
			control = []string{"-S", "none"}
		}
		// From /, as in a container: the login user's home may be
		// closed to the other users that commands switch to.
		args := slices.Concat(control, opts, []string{dest, "--", "sudo -k -S -p '' sh -c " + quote("cd / && "+command)})
		cmd := exec.Command("ssh", args...)
		cmd.Stdin = strings.NewReader(password + "\n")
		return cmd
	}
	t.Cleanup(func() {
		// h.target as it is now: reboot replaces the first one.
		defer h.target.Close()
		h.removeApplied()
		for _, cmd := range slices.Backward(h.undo) {
			if out, err := h.try(cmd); err != nil {
				t.Errorf("remove fixture: %s: %v: %s", cmd, err, out)
			}
		}
	})
	h.readFacts()
	return h
}

// removeApplied removes everything that the test applied and left.
func (h *host) removeApplied() {
	g := &graph.Graph{}
	p, err := h.target.Plan(context.Background(), g)
	if err == nil && len(p.Problems) > 0 {
		// What the test adopted is its fixtures': their undo removes it.
		for _, pr := range p.Problems {
			g.Removed = append(g.Removed, graph.Removed{From: pr.Address, OnRemove: graph.OnRemoveForget})
		}
		p, err = h.target.Plan(context.Background(), g)
	}
	if err == nil {
		err = p.Err()
	}
	if err == nil && !p.Done() {
		_, err = h.target.Apply(context.Background(), g, p, nil)
	}
	if err != nil {
		h.t.Errorf("remove what the test applied: %v", err)
	}
}

// sshTarget reaches the droplet in TEND_E2E_SSH, with the ssh options in
// TEND_E2E_SSH_OPTIONS and the sudo password in TEND_E2E_SUDO_PASSWORD.
func sshTarget() *target.Remote {
	return &target.Remote{
		Transport: &target.SSH{
			Destination: os.Getenv("TEND_E2E_SSH"),
			Options:     strings.Fields(os.Getenv("TEND_E2E_SSH_OPTIONS")),
		},
		Binary:       target.SelfBinary(agentBinaries),
		SudoPassword: os.Getenv("TEND_E2E_SUDO_PASSWORD"),
		Providers:    providers,
	}
}

func (h *host) readFacts() {
	h.t.Helper()
	fs, err := h.target.Facts(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	h.facts, h.os, h.family = fs, fs.OS, fs.OS.Family
}

// sh runs a shell command as root on the host and returns its output.
func (h *host) sh(cmd string) string {
	h.t.Helper()
	out, err := h.try(cmd)
	if err != nil {
		h.t.Fatalf("%s: %v: %s", cmd, err, out)
	}
	return out
}

// try runs a shell command as root on the host and returns its output,
// standard output and standard error in one. The host joins them, so that
// what sudo or ssh itself writes to standard error stays out of the output
// and goes into the error: sudo-rs writes a line break there after it has
// read the password.
func (h *host) try(cmd string) (string, error) {
	out, err := h.root("exec 2>&1; " + cmd).Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && len(ee.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(ee.Stderr))
	}
	return string(out), err
}

// fixture runs a shell command that prepares the host, and on a shared host
// runs undo, if not empty, once the test's resources are removed.
func (h *host) fixture(cmd, undo string) {
	h.t.Helper()
	if h.mac && undo != "" {
		cmd = h.macFixture(cmd, undo)
	} else if h.shared && undo != "" {
		h.undo = append(h.undo, undo)
	}
	h.sh(cmd)
}

// scratch makes an empty directory for the test, as a fixture, and returns its
// path. It and those above it are root's, and nobody else can write in them. A
// Mac has no /srv, and none can be made there.
func (h *host) scratch(name string) string {
	h.t.Helper()
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`).MatchString(name) {
		h.t.Fatalf("scratch directory %q: use lowercase letters, digits and dashes", name)
	}
	dir := "/srv/tend-" + name
	if h.mac {
		dir = macRoot + "/" + name
	}
	if h.exists(dir) {
		h.t.Fatalf("%s is there already, and is not this test's", dir)
	}
	h.fixture("mkdir -p "+path.Dir(dir)+" && mkdir "+dir, "rm -rf "+dir)
	return dir
}

// home is the home directory of root, or of a user that h.user made.
func (h *host) home(user string) string {
	switch {
	case user == "root" && h.mac:
		return "/var/root"
	case user == "root":
		return "/root"
	case h.mac:
		return "/Users/" + user
	}
	return "/home/" + user
}

// stateDir is where tend keeps its state on the host.
func (h *host) stateDir() string {
	if h.mac {
		return mac.StateDir
	}
	return state.DefaultDir
}

// user makes a login user with a home directory, as a fixture. A mailbox that
// an earlier user of that name left on a shared host goes first: userdel
// --remove fails on one that is not the user's. For a test that runs on the Mac
// the name starts with "tend-".
func (h *host) user(name string) {
	h.t.Helper()
	if h.mac {
		h.macUser(name)
		return
	}
	h.fixture("rm -f /var/mail/"+name+" && useradd --create-home --shell /bin/bash "+name, "userdel --remove "+name)
}

// group is the primary group of root, of daemon, or of a user that h.user made.
func (h *host) group(user string) string {
	switch {
	case !h.mac || user == "daemon":
		return user
	case user == "root":
		return "wheel"
	}
	return "staff"
}

// as runs a shell command as a user, in a login shell from their home, and
// returns its output. On the Mac it finds Homebrew's programs, after the system's,
// as the commands do that tend runs as such a user.
func (h *host) as(user, cmd string) string {
	h.t.Helper()
	return h.sh(h.su(user, cmd))
}

// su is the command by which root runs a shell command as as does.
func (h *host) su(user, cmd string) string {
	h.t.Helper()
	if h.mac {
		// The cd says to the check of commands whose directory it is. It is a
		// command of its own: a cmd that ends in & is alone in the background.
		in := "cd " + h.home(user) + " || exit\n"
		if user != "root" {
			in += "PATH=$PATH:/opt/homebrew/bin\n"
		}
		return "su -l " + user + " -c " + quote("exec /bin/sh -c "+quote(in+macTools+cmd))
	}
	if h.root("command -v su").Run() != nil {
		h.install("util-linux") // the fedora image has only util-linux-core
	}
	return "su -l -s /bin/sh " + user + " -c " + quote(cmd)
}

// allow lets the user daemon do more with path through an ACL: read a file, or
// write everything that is made in a directory from then on.
func (h *host) allow(path string, inherit bool) {
	h.t.Helper()
	switch {
	case h.mac && inherit:
		h.sh("chmod +a 'daemon allow read,write,execute,file_inherit,directory_inherit,only_inherit' " + path)
	case h.mac:
		h.sh("chmod +a 'daemon allow read' " + path)
	default:
		if h.root("command -v setfacl").Run() != nil {
			h.install("acl")
		}
		if inherit {
			h.sh("setfacl -d -m u:daemon:rwx " + path)
		} else {
			h.sh("setfacl -m u:daemon:r " + path)
		}
	}
}

// acl is the ACL of path, with a line that names daemon when allow gave it one.
func (h *host) acl(path string) string {
	h.t.Helper()
	if h.mac {
		return h.sh("ls -lde " + path + " | tail -n +2")
	}
	return h.sh("getfacl -cp " + path)
}

// quote quotes s for sh.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// macHas are the packages whose programs or files macOS brings itself, or Apple's
// command line tools.
var macHas = []string{"ca-certificates", "git"}

// install installs packages with the host's package manager, outside tend.
// They stay installed on a shared host. On the Mac it installs nothing: there a
// test can only ask for what macOS has.
func (h *host) install(pkgs ...string) {
	h.t.Helper()
	if h.mac {
		for _, p := range pkgs {
			if !slices.Contains(macHas, p) {
				h.t.Fatalf("no test installs %s on the Mac", p)
			}
		}
		return
	}
	list := strings.Join(pkgs, " ")
	switch h.family {
	case "debian":
		h.sh(aptWait + "w apt-get update -q && w apt-get install -y -q " + list)
	case "rhel":
		h.sh("dnf install -y -q " + list)
	default:
		h.t.Fatalf("no package manager for %s", h.os.ID)
	}
}

// findutils installs find for a test that runs it: EL8's container image has
// none, every droplet's has it.
func (h *host) findutils() {
	h.t.Helper()
	if !h.shared && h.root("command -v find").Run() != nil {
		h.install("findutils")
	}
}

// absent removes packages with the host's package manager, outside tend, and
// fails the test when one stays: for a test that needs a host without them,
// which another test may have installed on a shared host. Names are patterns
// for dpkg-query and rpm, and need not be packages of the host's family. What
// depends on a package goes with it, so a test installs all it needs itself.
func (h *host) absent(pkgs ...string) {
	h.t.Helper()
	var names []string
	for _, p := range pkgs {
		names = append(names, quote(p))
	}
	list, remove := "", ""
	switch h.family {
	case "debian":
		list = "dpkg-query -W -f='${db:Status-Status} ${Package}\n' " + strings.Join(names, " ") + " 2>/dev/null | sed -n 's/^installed //p'"
		remove = aptWait + "w apt-get remove -y -q "
	case "rhel":
		list = "rpm -qa --qf '%{NAME}\n' " + strings.Join(names, " ")
		remove = "dnf remove -y -q "
	default:
		h.t.Fatalf("no package manager for %s", h.os.ID)
	}
	installed := strings.Fields(h.sh(list))
	if len(installed) == 0 {
		return
	}
	h.sh(remove + strings.Join(installed, " "))
	if left := strings.Fields(h.sh(list)); len(left) > 0 {
		h.t.Fatalf("still installed after their removal: %q", left)
	}
}

// hide takes a program that root has on the PATH away from there, as a fixture,
// and returns what puts it back.
func (h *host) hide(program string) (show func()) {
	h.t.Helper()
	path := strings.TrimSpace(h.sh("command -v " + program))
	hidden := path + ".tend-hidden"
	back := "if [ -L " + hidden + " ] || [ -e " + hidden + " ]; then mv " + hidden + " " + path + "; fi"
	h.fixture("mv "+path+" "+hidden+" && ! command -v "+program, back)
	return func() {
		h.t.Helper()
		h.sh(back)
	}
}

// reboot reboots the droplet and waits until it is back: ssh answers with
// a new boot ID, cloud-init has finished, and the facts are read again.
// Containers do not boot: on one, reboot skips the test. The Mac is never
// rebooted. Fixtures made before it are still undone after the test.
func (h *host) reboot() {
	h.t.Helper()
	if h.mac {
		h.t.Fatal("no test reboots the Mac")
	}
	if !h.shared {
		h.t.Skip("rebooting needs a droplet")
	}
	before, err := h.bootID()
	if err != nil || before == "" {
		h.t.Fatalf("read the boot ID: %q: %v", before, err)
	}
	// The ssh control master would die with the connection: end it now,
	// which also removes its socket directory, so a new target is needed.
	// It connects when first used, after the droplet is back.
	h.target.Close()
	h.target = sshTarget()
	// systemd-run returns at once and PID 1 reboots 2 seconds later, so the
	// ssh session that asks for it ends normally instead of being cut.
	h.sh("systemd-run --on-active=2 systemctl reboot")
	for deadline := time.Now().Add(5 * time.Minute); ; {
		time.Sleep(5 * time.Second)
		if id, err := h.bootID(); err == nil && id != "" && id != before {
			break
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("the droplet did not come back within 5 minutes of rebooting")
		}
	}
	if h.root("command -v cloud-init").Run() == nil {
		out, err := h.try("cloud-init status --wait")
		if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 2 {
			// cloud-init 23.4 and later: done, with recoverable errors, such
			// as deprecated keys.
			h.t.Logf("cloud-init finished with recoverable errors: %s", out)
		} else if err != nil {
			h.t.Fatalf("cloud-init status --wait: %v: %s", err, out)
		}
	}
	h.readFacts()
}

// bootID reads the host's boot ID, which changes at every boot, from
// standard output alone: sudo's warnings on standard error, such as
// "unable to resolve host" after a rename, never count. A try is killed
// after 30 seconds, as an ssh connection can hang while the host shuts
// down.
func (h *host) bootID() (string, error) {
	cmd := h.root("cat /proc/sys/kernel/random/boot_id")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return "", err
	}
	timer := time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() })
	err := cmd.Wait()
	timer.Stop()
	return strings.TrimSpace(out.String()), err
}

// policyModule installs a CIL policy module for the test, as a fixture:
// semodule -r <name> removes it once the test's resources are removed.
// Register it before fixtures that use its types: undos run last-first,
// so it is removed after them. semodule names a CIL module after its file,
// and installing one again replaces it. Names are "tend" and lowercase
// letters and digits, such as "tendbool".
func (h *host) policyModule(name, cil string) {
	h.t.Helper()
	if !regexp.MustCompile(`^tend[a-z0-9]*$`).MatchString(name) {
		h.t.Fatalf("policy module name %q: use tend and lowercase letters and digits", name)
	}
	file := "/var/tmp/" + name + ".cil"
	h.fixture("printf '%s' "+quote(cil)+" > "+file+" && semodule -i "+file+" && rm -f "+file, "semodule -r "+name)
}

// daemon starts a service a test needs: systemctl enable --now unit on a
// host booted with systemd, as a fixture whose undo puts back whether the
// unit was enabled and whether it ran (packages such as Debian's
// supervisor and cron leave theirs both); elsewhere (a container, which
// runs no init), cmd in the background. A container needs no undo: it goes
// with the test. It does not wait for the daemon to be ready: callers wait
// for what they use.
func (h *host) daemon(unit, cmd string) {
	h.t.Helper()
	if h.mac {
		h.t.Fatal("a Mac has no systemd: h.daemon is for Linux")
	}
	if h.root("test -d /run/systemd/system").Run() == nil {
		var undo []string
		if h.root("systemctl -q is-enabled "+unit).Run() != nil {
			undo = append(undo, "systemctl disable "+unit)
		}
		if h.root("systemctl -q is-active "+unit).Run() != nil {
			undo = append(undo, "systemctl stop "+unit)
		}
		h.fixture("systemctl enable --now "+unit, strings.Join(undo, " && "))
		return
	}
	// The daemon holds none of sh's output, so sh returns at once, and
	// docker exec with it.
	h.sh("(" + cmd + ") </dev/null >/dev/null 2>&1 &")
}

// selinux reports whether the host runs SELinux.
func (h *host) selinux() bool {
	return h.root("test -e /sys/fs/selinux/enforce").Run() == nil
}

// exists reports whether a path exists on the host.
func (h *host) exists(path string) bool {
	return h.root("test -e "+path).Run() == nil
}

// config writes a config to a new directory, which it returns: src, and extra
// files, each a path in that directory and a content.
func (h *host) config(src string, extra ...string) string {
	h.t.Helper()
	dir := h.t.TempDir()
	files := append([]string{"main.hcl", src}, extra...)
	for i := 0; i+1 < len(files); i += 2 {
		name := filepath.Join(dir, files[i])
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(files[i+1]), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	return dir
}

// graph uses the facts of the host at the start of the test or after its
// last reboot. A test that changes a fact itself can call h.readFacts().
func (h *host) graph(src string, extra ...string) *graph.Graph {
	h.t.Helper()
	dir := h.config(src, extra...)
	res, diags := config.Load(config.Options{Dirs: []string{dir}, Facts: &h.facts, Registry: resources.Registry(), Providers: providers.Types(context.Background())})
	if diags.HasErrors() {
		h.t.Fatal(diags.Error())
	}
	return res.Graph
}

func (h *host) plan(g *graph.Graph) *engine.Plan {
	h.t.Helper()
	p, err := h.target.Plan(context.Background(), g)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

// apply plans, applies that plan, and checks the host then converged.
func (h *host) apply(g *graph.Graph) *engine.Plan {
	h.t.Helper()
	p := h.plan(g)
	if err := p.Err(); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.target.Apply(context.Background(), g, p, nil); err != nil {
		h.t.Fatal(err)
	}
	if again := h.plan(g); !again.Empty() || again.HasDrift() {
		h.t.Fatalf("not converged after apply: %+v", again)
	}
	return p
}

// undecided plans g, which must need a decision about exactly the resources
// at addrs, in plan order, and checks that an apply refuses it.
func (h *host) undecided(g *graph.Graph, addrs ...string) *engine.Plan {
	h.t.Helper()
	p := h.plan(g)
	var got []string
	for _, pr := range p.Problems {
		got = append(got, pr.Address)
	}
	if !slices.Equal(got, addrs) {
		h.t.Fatalf("the plan needs decisions about %q, want %q: %+v", got, addrs, p)
	}
	if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), engine.ErrUndecided.Error()) {
		h.t.Fatalf("applied a plan that needs decisions: %v", err)
	}
	return p
}

// unread checks that the plan of g says of the resources at addrs that they could
// not be read, for why, and not that they were deleted, and that it creates them.
func (h *host) unread(g *graph.Graph, why string, addrs ...string) {
	h.t.Helper()
	p := h.plan(g)
	for _, addr := range addrs {
		drift := slices.DeleteFunc(slices.Clone(p.Drift), func(d engine.Drift) bool { return d.Address != addr })
		if len(drift) != 1 || drift[0].Gone || drift[0].Reason != "could not be read: "+why {
			h.t.Errorf("%s: drift %+v, want that %s", addr, drift, why)
		}
		if !strings.Contains(" "+summary(p)+" ", " "+addr+":create ") {
			h.t.Errorf("%s: planned %s", addr, summary(p))
		}
	}
}

// stays reports whether the plan says that the value of the resource at addr
// stays when it is removed, or its old one's when it is replaced, and not that it
// is deleted.
func stays(t *testing.T, p *engine.Plan, addr string) bool {
	t.Helper()
	for _, c := range p.Changes {
		switch {
		case c.Address != addr:
		case c.Action == engine.Delete:
			return c.Setting
		case c.Action == engine.Replace && c.OldAction == engine.Delete:
			return c.OldSetting
		}
	}
	t.Fatalf("the plan does not remove %s: %+v", addr, p.Changes)
	return false
}

// removed is a removed block: h.graph(removed("file.x", "forget")).
func removed(from, onRemove string) string {
	return fmt.Sprintf("\nremoved {\n  from      = %s\n  on_remove = %q\n}\n", from, onRemove)
}

// imported is an import block.
func imported(to string) string { return fmt.Sprintf("\nimport {\n  to = %s\n}\n", to) }

func summary(p *engine.Plan) string {
	var out []string
	for _, c := range p.Changes {
		s := c.Address + ":" + string(c.Action)
		if c.Adopt {
			s += "(adopt)"
		}
		if c.Import {
			s += "(import)"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestFileLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cfg := func(content, mode string) *graph.Graph {
			return h.graph(`
file "f" {
  path    = "/etc/tend-test"
  content = "` + content + `"
  mode    = "` + mode + `"
  owner   = "daemon"
  group   = "daemon"
}`)
		}
		if got := summary(h.apply(cfg("one", "0640"))); got != "file.f:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c '%a %U %G' /etc/tend-test; cat /etc/tend-test"); got != "640 daemon daemon\none" {
			t.Fatalf("file: %q", got)
		}
		if got := summary(h.apply(cfg("two", "0600"))); got != "file.f:update" {
			t.Fatalf("got %s", got)
		}

		// A change by hand is reported as drift and overwritten.
		h.sh("echo edited > /etc/tend-test")
		p := h.plan(cfg("two", "0600"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "sha256" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("two", "0600"))
		if got := h.sh("cat /etc/tend-test"); got != "two" {
			t.Fatalf("content: %q", got)
		}

		// Removing an owned file deletes it.
		h.apply(h.graph(""))
		if h.exists("/etc/tend-test") {
			t.Fatal("file not deleted")
		}
	})
}

func TestAdoptedFile(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		h.fixture("printf original > /etc/tend-adopted && chmod 0604 /etc/tend-adopted", "rm -f /etc/tend-adopted")
		if h.selinux() {
			h.sh("chcon -t net_conf_t /etc/tend-adopted")
		}
		g := h.graph(`
file "f" {
  path    = "/etc/tend-adopted"
  content = "managed"
}`)
		if got := summary(h.apply(g)); got != "file.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		managed := func() {
			t.Helper()
			if got := h.sh("stat -c %a /etc/tend-adopted; cat /etc/tend-adopted"); got != "644\nmanaged" {
				t.Fatalf("file: %q", got)
			}
			// The file keeps its own SELinux label, not its directory's.
			if h.selinux() && !strings.Contains(h.sh("stat -c %C /etc/tend-adopted"), ":net_conf_t:") {
				t.Fatalf("label lost: %s", h.sh("stat -c %C /etc/tend-adopted"))
			}
		}
		managed()

		// Removing it needs a decision: forget leaves it, delete deletes it.
		h.undecided(h.graph(""), "file.f")
		managed()
		if got := summary(h.apply(h.graph(removed("file.f", "forget")))); got != "file.f:forget" {
			t.Fatalf("got %s", got)
		}
		managed()
		if got := summary(h.apply(g)); got != "file.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(removed("file.f", "delete")))); got != "file.f:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists("/etc/tend-adopted") {
			t.Fatal("not deleted")
		}
	})
}

func TestAdoptedDirectory(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("adopted")
		h.sh("mkdir " + dir + "/sub && chmod 0700 " + dir + " && touch " + dir + "/sub/f")
		g := h.graph(`
directory "d" {
  path = "` + dir + `"
}`)
		if got := summary(h.apply(g)); got != "directory.d:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(""), "directory.d")
		h.apply(h.graph(removed("directory.d", "forget")))
		if got := h.sh("stat -c %a " + dir + "; ls " + dir + "/sub"); got != "755\nf\n" {
			t.Fatalf("forgotten: %q", got)
		}
		h.apply(g)
		// What another resource manages in it stays.
		kept := `
file "kept" {
  path    = "` + dir + `/kept"
  content = "x"
}`
		h.apply(h.graph(kept + `
directory "d" {
  path = "` + dir + `"
}`))
		if got := summary(h.apply(h.graph(kept + removed("directory.d", "delete")))); got != "directory.d:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("ls -A " + dir); got != "kept\n" {
			t.Fatalf("left: %q", got)
		}
	})
}

func TestDirectoryLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		app := h.scratch("directory") + "/app"
		g := h.graph(`
directory "app" {
  path            = "` + app + `"
  purge_unmanaged = true
}
directory "sub" {
  path = "` + app + `/sub"
}
file "conf" {
  path    = "` + app + `/sub/conf"
  content = "x"
}`)
		h.apply(g)
		h.sh("touch " + app + "/stray && mkdir " + app + "/straydir && touch " + app + "/sub/kept")
		p := h.plan(g)
		if got := summary(p); got != "directory.app:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		if h.exists(app+"/stray") || h.exists(app+"/straydir") {
			t.Fatal("unmanaged entries not purged")
		}
		if !h.exists(app+"/sub/kept") || !h.exists(app+"/sub/conf") {
			t.Fatal("purge reached into a managed directory")
		}

		// Removing everything deletes in dependency order, recursively.
		h.apply(h.graph(""))
		if h.exists(app) {
			t.Fatal("directory not deleted")
		}
	})
}

func TestDataDirectoryIsForgotten(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		data := h.scratch("forgotten") + "/data"
		h.apply(h.graph(`
directory "data" {
  path = "` + data + `"
  lifecycle {
    on_remove = "forget"
  }
}`))
		h.sh("touch " + data + "/precious")
		if got := summary(h.apply(h.graph(""))); got != "directory.data:forget" {
			t.Fatalf("got %s", got)
		}
		if !h.exists(data + "/precious") {
			t.Fatal("forgotten directory was deleted")
		}
	})
}

func TestSymlinkLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("ln -s /etc/hosts /etc/tend-linked", "rm -rf /etc/tend-linked")
		g := h.graph(`
symlink "l" {
  path   = "/etc/tend-linked"
  target = "/etc/hostname"
}`)
		if got := summary(h.apply(g)); got != "symlink.l:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(""), "symlink.l")
		h.apply(h.graph(removed("symlink.l", "forget")))
		if got := h.sh("readlink /etc/tend-linked"); got != "/etc/hostname\n" {
			t.Fatalf("forgotten: %q", got)
		}
		h.apply(g)

		// Retargeted by hand: drift, which the next apply fixes.
		h.sh("ln -sfn /etc/hosts /etc/tend-linked")
		if p := h.plan(g); !p.HasDrift() || summary(p) != "symlink.l:update" {
			t.Fatalf("drift not noticed: %+v", p)
		}
		h.apply(g)
		h.apply(h.graph(removed("symlink.l", "delete")))
		if h.root("test -L /etc/tend-linked").Run() == nil {
			t.Fatal("not deleted")
		}

		// Anything but a link there is refused, and stays.
		for make, check := range map[string]string{
			"printf real > /etc/tend-linked":                             "cat /etc/tend-linked",
			"mkdir /etc/tend-linked && printf real > /etc/tend-linked/f": "cat /etc/tend-linked/f",
		} {
			h.sh(make)
			if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), "/etc/tend-linked exists but is not a symbolic link") {
				t.Fatalf("%s: err = %v", make, err)
			}
			if got := h.sh(check); got != "real" {
				t.Fatalf("%s: %q", make, got)
			}
			h.sh("rm -rf /etc/tend-linked")
		}
	})
}

// TestRemovalKeepsWhatTookItsPlace puts something else by hand where tend
// made a link, a file and a directory: removing those leaves it.
func TestRemovalKeepsWhatTookItsPlace(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("place")
		h.apply(h.graph(`
symlink "l" {
  path   = "` + dir + `/l"
  target = "/etc"
}
file "f" {
  path    = "` + dir + `/f"
  content = "f"
}
directory "d" {
  path = "` + dir + `/d"
}`))
		h.sh("cd " + dir + " && rm -r l f d && printf mine > l && mkdir f && printf mine > f/x && mkdir moved && printf mine > moved/x && ln -s moved d")
		h.apply(h.graph(""))
		if got := h.sh("cd " + dir + " && cat l f/x d/x"); got != "mineminemine" {
			t.Fatalf("got %q", got)
		}
	})
}

// TestDirectoryDeletesNoMount (droplets) removes a directory in which
// someone mounted a file system: it fails and deletes nothing, until that is
// unmounted.
func TestDirectoryDeletesNoMount(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir = "/srv/tend-mounted"
		g := h.graph(`
directory "d" {
  path = "` + dir + `"
}`)
		h.apply(g)
		h.fixture("mkdir "+dir+"/disk && touch "+dir+"/a && mount -t tmpfs -o size=1m tmpfs "+dir+"/disk && printf precious > "+dir+"/disk/x",
			"umount "+dir+"/disk; rm -rf "+dir)
		empty := h.graph("")
		if _, err := h.target.Apply(context.Background(), empty, h.plan(empty), nil); err == nil || !strings.Contains(err.Error(), "tmpfs is mounted at "+dir+"/disk: unmount it first") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls " + dir + " && cat " + dir + "/disk/x"); got != "a\ndisk\nprecious" {
			t.Fatalf("got %q", got)
		}
		h.sh("umount " + dir + "/disk")
		h.apply(empty)
		if h.exists(dir) {
			t.Fatal("not deleted")
		}
	})
}

// TestSymlinkKeepsTheLinkLabel: a link tend puts in place of another keeps
// the replaced link's SELinux label, which restorecon would otherwise flag.
func TestSymlinkKeepsTheLinkLabel(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("needs SELinux")
		}
		h.fixture("ln -s /etc/hosts /etc/tend-link && chcon -h -t locale_t /etc/tend-link", "rm -f /etc/tend-link")
		label := func() string {
			t.Helper()
			return strings.TrimSpace(h.sh("stat -c %C /etc/tend-link"))
		}
		if got := label(); !strings.Contains(got, ":locale_t:") {
			t.Fatalf("fixture's label: %s", got)
		}
		g := h.graph(`
symlink "l" {
  path   = "/etc/tend-link"
  target = "/etc/hostname"
}`)
		if got := summary(h.apply(g)); got != "symlink.l:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /etc/tend-link"); got != "/etc/hostname\n" {
			t.Fatalf("link: %q", got)
		}
		if got := label(); !strings.Contains(got, ":locale_t:") {
			t.Fatalf("label after apply: %s", got)
		}
	})
}

func TestReplaceByTypeAtTheSamePath(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.apply(h.graph(`
file "x" {
  path    = "/etc/tend-swap"
  content = "file"
}`))
		if got := summary(h.apply(h.graph(`
symlink "x" {
  path   = "/etc/tend-swap"
  target = "/etc/hostname"
}`))); got != "file.x:delete symlink.x:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /etc/tend-swap"); got != "/etc/hostname\n" {
			t.Fatalf("link: %q", got)
		}
	})
}

func installed(h *host, pkg string) bool {
	return h.root("dpkg-query -W -f='${db:Status-Abbrev}' "+pkg+" | grep -q '^ii'").Run() == nil
}

// TestAptWaitsForLocks holds the package-list and archive locks the way
// apt-daily does on a new machine, which apt does not wait for itself.
func TestAptWaitsForLocks(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		// apt takes fcntl locks. Each is held until its file is removed,
		// once tend logs that it waits for it, so that each is waited for
		// once, however long the steps take.
		h.fixture(`rm -f /tmp/locked-*; mkdir -p /var/cache/apt/archives; nohup perl -MFcntl -e '
sub hold { open(my $f, ">>", $_[0]) or die; my $l = pack("ssx4qqix4", F_WRLCK, 0, 0, 0, 0); fcntl($f, F_SETLK, $l) or die "$_[0]: $!"; $f }
my %held = (lists => hold("/var/lib/apt/lists/lock"), archives => hold("/var/cache/apt/archives/lock"));
for (sort keys %held) { open(my $m, ">", "/tmp/locked-$_"); close($m) }
for (1..6000) { -e "/tmp/locked-$_" or delete $held{$_} for keys %held; last unless %held; select(undef, undef, undef, 0.1) }' >/tmp/hold.log 2>&1 &
for i in $(seq 50); do test -e /tmp/locked-lists && exit; sleep 0.1; done; cat /tmp/hold.log; exit 1`,
			"pkill -f 'perl -[M]Fcntl'; rm -f /tmp/locked-* /tmp/hold.log")
		// hello is on no image, so apt has to install it.
		g := h.graph(`
apt_package "hello" {
  name = "hello"
}`)
		var waits []string
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
			if e.Kind == "log" && strings.HasPrefix(e.Message, "waiting: ") {
				waits = append(waits, e.Message)
				for _, lock := range []string{"lists", "archives"} {
					if strings.Contains(e.Message, "/"+lock+"/lock") {
						h.sh("rm -f /tmp/locked-" + lock)
					}
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		if !installed(h, "hello") {
			t.Fatal("hello not installed")
		}
		want := []string{"/var/lib/apt/lists/lock", "/var/cache/apt/archives/lock"}
		if len(waits) != len(want) {
			t.Fatalf("waits: %q", waits)
		}
		for i, lock := range want {
			if !strings.Contains(waits[i], lock) {
				t.Fatalf("waits: %q", waits)
			}
		}
	})
}

func TestAptPackage(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		g := h.graph(`
apt_package "hello" {
  name = "hello"
}
apt_package "coreutils" {
  name = "coreutils"
}`)
		if got := summary(h.apply(g)); got != "apt_package.hello:create apt_package.coreutils:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if !installed(h, "hello") {
			t.Fatal("hello not installed")
		}
		h.apply(h.graph(removed("apt_package.coreutils", "forget")))
		if installed(h, "hello") {
			t.Fatal("hello, which tend installed, was not removed")
		}
		if !installed(h, "coreutils") {
			t.Fatal("coreutils, which was forgotten, was removed")
		}
	})
}

func TestExecLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		marker := h.home("tend-tester") + "/marker"
		g := h.graph(`
exec "marker" {
  command = "echo $GREETING > ~/marker"
  creates = "~/marker"
  undo    = "rm ~/marker"
  user    = "tend-tester"
  env     = { GREETING = "hi" }
}`)
		if got := summary(h.apply(g)); got != "exec.marker:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U " + marker + "; cat " + marker); got != "tend-tester\nhi\n" {
			t.Fatalf("marker: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(marker) {
			t.Fatal("undo did not run")
		}
	})
}

// TestAgentEnvironment: every command the agent runs gets systemd's default
// PATH, which sudo's secure_path on the RHEL family lacks /usr/local/bin
// from, and the C locale without LANGUAGE, whatever ssh and sudo pass on.
func TestAgentEnvironment(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /tmp/tend-env")
		g := h.graph(`
exec "env" {
  command = "printf '%s|%s|%s' \"$LC_ALL\" \"$${LANGUAGE-unset}\" \"$PATH\" > /tmp/tend-env"
  creates = "/tmp/tend-env"
  undo    = "rm -f /tmp/tend-env"
}`)
		h.apply(g)
		if got := h.sh("cat /tmp/tend-env"); got != "C|unset|/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
			t.Fatalf("environment: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists("/tmp/tend-env") {
			t.Fatal("undo did not run")
		}
	})
}

// TestLocalEnvironment: a run on the host itself gives its commands the
// environment that the agent does, while the config sees what the person who
// started it has set. It knows the login user's group.
func TestLocalEnvironment(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("mkdir -p /tmp/tend-local/config", "rm -rf /tmp/tend-local")
		h.sh(`cat > /tmp/tend-local/config/main.hcl <<'EOF'
exec "env" {
  command = "printf '%s|%s|%s|%s|${env("HOME")}|${host.user}:${host.group}' \"$LC_ALL\" \"$${LANGUAGE-unset}\" \"$PATH\" \"$(umask)\" > /tmp/tend-local/env"
  creates = "/tmp/tend-local/env"
  undo    = "rm -f /tmp/tend-local/env"
}
file "checked" {
  path     = "/tmp/tend-local/config/checked"
  content  = "x"
  validate = "echo \"$HOME|$LC_ALL|$${LANGUAGE-unset}|$PATH|$(umask)\" > /tmp/tend-local/own; true %s"
}
EOF`)
		// The binary that found the host's facts.
		h.sh(`tend=$(ls -t /root/.cache/tend/tend-* /home/*/.cache/tend/tend-* 2>/dev/null | head -n 1)
umask 027
HOME=/nowhere LC_ALL=de_DE.UTF-8 LANGUAGE=de PATH=/usr/bin:/bin "$tend" apply -c /tmp/tend-local/config --state-dir /tmp/tend-local/state --yes`)
		login := strings.TrimSpace(h.sh("echo ${SUDO_USER:-root}"))
		want := "C|unset|/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin|0022|/nowhere|" + login + ":" + strings.TrimSpace(h.sh("id -gn "+login))
		if got := h.sh("cat /tmp/tend-local/env"); got != want {
			t.Fatalf("environment: %q, want %q", got, want)
		}
		// What tend runs as itself has the environment of tend, where that of an
		// exec is made anew.
		want = h.home("root") + "|C|unset|/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin|0022\n"
		if got := h.sh("cat /tmp/tend-local/own"); got != want {
			t.Fatalf("tend's own environment: %q, want %q", got, want)
		}
	})
}

// TestExecCleanEnvironment: a command run as a user, root included, gets
// exactly HOME, USER, LOGNAME, PATH and LC_ALL=C, then its own variables,
// and starts in the user's home: nothing of what sudo or the session set
// (SUDO_USER on droplets) reaches it.
func TestExecCleanEnvironment(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		h.fixture("true", "rm -f /tmp/tend-env-root /tmp/tend-env-tester")
		g := h.graph(`
exec "root" {
  command = "{ pwd; env | grep -v -e '^PWD=' -e '^OLDPWD=' -e '^SHLVL=' -e '^_=' | sort; } > /tmp/tend-env-root"
  creates = "/tmp/tend-env-root"
  undo    = "rm -f /tmp/tend-env-root"
  env     = { TEND_X = "1" }
}

exec "tester" {
  command = "{ pwd; env | grep -v -e '^PWD=' -e '^OLDPWD=' -e '^SHLVL=' -e '^_=' | sort; } > /tmp/tend-env-tester"
  creates = "/tmp/tend-env-tester"
  undo    = "rm -f /tmp/tend-env-tester"
  user    = "tend-tester"
}`)
		h.apply(g)
		root, home := h.home("root"), h.home("tend-tester")
		path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
		userPath := path
		if h.mac {
			// Homebrew's directories are another user's: root looks in none of
			// them, and this user in them last.
			path = "/usr/bin:/bin:/usr/sbin:/sbin"
			userPath = "/usr/local/bin:/usr/local/sbin:" + path + ":/opt/homebrew/bin:/opt/homebrew/sbin"
			// Where only root can put programs, and somebody made it.
			for _, dir := range []string{"/usr/local/sbin", "/usr/local/bin"} {
				if h.exists(dir) && h.sh("stat -c %U "+dir) == "root\n" {
					path = dir + ":" + path
				}
			}
		}
		physical := strings.TrimSpace(h.sh("cd " + root + " && pwd -P"))
		if got, want := h.sh("cat /tmp/tend-env-root"), physical+"\nHOME="+root+"\nLC_ALL=C\nLOGNAME=root\nPATH="+path+"\nTEND_X=1\nUSER=root\n"; got != want {
			t.Fatalf("root's environment: %q, want %q", got, want)
		}
		if got, want := h.sh("cat /tmp/tend-env-tester"), home+"\nHOME="+home+"\nLC_ALL=C\nLOGNAME=tend-tester\nPATH="+userPath+"\nUSER=tend-tester\n"; got != want {
			t.Fatalf("tester's environment: %q, want %q", got, want)
		}
		h.apply(h.graph(""))
		if h.exists("/tmp/tend-env-root") || h.exists("/tmp/tend-env-tester") {
			t.Fatal("undo did not run")
		}
	})
}

func TestExecGuardFailingAfterRunIsAnError(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		g := h.graph(`
exec "broken" {
  command      = "true"
  creates      = "/never-created"
  irreversible = true
}`)
		p := h.plan(g)
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "exec.broken: the command succeeded, but it did not create /never-created") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestExecTriggers(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /var/log/tend-reloads")
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-app.conf"
  content = "` + content + `"
}
exec "reload" {
  command      = "cat /etc/tend-app.conf >> /var/log/tend-reloads"
  unless       = "test -f /var/log/tend-reloads"
  irreversible = true
  triggered_by = [file.conf]
}`)
		}
		h.apply(cfg("v1"))
		if got := summary(h.apply(cfg("v2"))); got != "file.conf:update exec.reload:trigger" {
			t.Fatalf("got %s", got)
		}
		h.apply(cfg("v2"))
		if got := h.sh("cat /var/log/tend-reloads"); got != "v1v2" {
			t.Fatalf("reload log: %q", got)
		}
	})
}

// TestExecTriggeredFromFile: a file that lists an exec in triggers runs it
// when it is created, changed and removed, though the exec does not name it.
func TestExecTriggeredFromFile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /var/log/tend-pushed")
		// The exec comes first: the trigger orders it after the file.
		const reload = `
exec "reload" {
  command      = "cat /etc/tend-pushed.conf >> /var/log/tend-pushed || printf gone >> /var/log/tend-pushed"
  unless       = "test -f /var/log/tend-pushed"
  irreversible = true
}`
		conf := func(content string) string {
			return `
file "conf" {
  path     = "/etc/tend-pushed.conf"
  content  = "` + content + ` "
  triggers = [exec.reload]
}`
		}
		h.sh("touch /var/log/tend-pushed")
		h.apply(h.graph(reload))
		for _, step := range []struct{ cfg, want string }{
			{reload + conf("v1"), "file.conf:create exec.reload:trigger"},
			{reload + conf("v2"), "file.conf:update exec.reload:trigger"},
			{reload + conf("v2"), ""},
			{reload, "file.conf:delete exec.reload:trigger"},
			{reload, ""},
		} {
			if got := summary(h.apply(h.graph(step.cfg))); got != step.want {
				t.Fatalf("got %q, want %q", got, step.want)
			}
		}
		if got := h.sh("cat /var/log/tend-pushed"); got != "v1 v2 gone" {
			t.Fatalf("log: %q", got)
		}
	})
}

// TestExecTriggerDropped: a file that changes in the apply in which an exec
// stops listing it still triggers it, after the change, whichever of the two the
// config has first.
func TestExecTriggerDropped(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /var/log/tend-dropped")
		exec := func(triggers string) string {
			return `
exec "reload" {
  command      = "cat /etc/tend-dropped.conf >> /var/log/tend-dropped"
  unless       = "test -f /var/log/tend-dropped"
  irreversible = true
` + triggers + `}`
		}
		file := func(content string) string {
			return `
file "conf" {
  path    = "/etc/tend-dropped.conf"
  content = "` + content + `"
}`
		}
		listed := exec("  triggered_by = [file.conf]\n")
		h.apply(h.graph(file("v1") + listed))
		if got := summary(h.apply(h.graph(file("v2") + exec("")))); got != "file.conf:update exec.reload:trigger" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(file("v2") + listed))
		if got := summary(h.apply(h.graph(exec("") + file("v3")))); got != "file.conf:update exec.reload:trigger" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat /var/log/tend-dropped"); got != "v1v2v3" {
			t.Fatalf("log: %q", got)
		}
	})
}

// TestExecTriggerPathChangesType: a file that gives way to a directory at its
// path triggers the exec that listed it until now, once the directory is there.
func TestExecTriggerPathChangesType(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /var/log/tend-typed")
		cfg := func(triggers, conf string) *graph.Graph {
			return h.graph(conf + `
exec "reload" {
  command      = "test -d /etc/tend-typed && echo directory >> /var/log/tend-typed || echo file >> /var/log/tend-typed"
  unless       = "test -f /var/log/tend-typed"
  irreversible = true
` + triggers + `}`)
		}
		h.apply(cfg("  triggered_by = [file.conf]\n", `
file "conf" {
  path    = "/etc/tend-typed"
  content = "v"
}`))
		if got := summary(h.apply(cfg("", `
directory "conf" {
  path = "/etc/tend-typed"
}`))); got != "file.conf:delete directory.conf:create exec.reload:trigger" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat /var/log/tend-typed"); got != "file\ndirectory\n" {
			t.Fatalf("log: %q", got)
		}
	})
}
