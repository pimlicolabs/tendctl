package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/e2e/mac"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

const (
	// macRoot holds the scratch directories of the tests on the Mac.
	macRoot = "/opt/tend-e2e"
	// macTest is there while a test runs on the Mac, and lets the next one clean
	// up when that was killed. It holds the undos of the fixtures, each in a file,
	// and the state that tend had before, or "none". With "began" in it, the state
	// in macState is the test's.
	macTest  = macRoot + "/.test"
	macState = "/var/lib/tend"
)

// macTools let the tests' commands say "stat -c" and "sed -i" as on Linux, which
// a Mac's own tools do not know. Of the formats of stat they know those that the
// tests use and that say the same on both.
const macTools = `stat() {
	links=
	case $1 in -L) links=-L; shift ;; -Lc) links=-L; shift; set -- -c "$@" ;; esac
	[ "$1" = -c ] || { command stat $links "$@"; return; }
	case $(printf %s "$2" | sed 's/%[aUGughisnY]//g') in *%*) echo "stat on the Mac: no format $2" >&2; return 1 ;; esac
	format=$(printf %s "$2" | sed 's/%s/%z/g; s/%h/%l/g; s/%n/%N/g; s/%Y/%m/g; s/%U/%Su/g; s/%G/%Sg/g; s/%a/@%Mp%Lp/g')
	shift 2
	said=$(command stat $links -f "$format" "$@") || return
	printf '%s\n' "$said" | command sed 's/@0\{0,1\}//g'
}
sed() {
	[ "$1" = -i ] || { command sed "$@"; return; }
	shift
	command sed -i '' "$@"
}
`

// newMacHost reaches the Mac in TEND_E2E_MAC (an ssh destination), as a user
// whose sudo asks for no password. People use that Mac too: the test has it
// alone while it runs, and leaves it as it was, but for tend's own binary in the
// cache of the login user.
func newMacHost(t *testing.T) *host {
	t.Helper()
	lockMac(t)
	h := &host{
		t: t,
		target: &target.Remote{
			Transport: &target.SSH{Destination: os.Getenv("TEND_E2E_MAC")},
			Binary:    target.SelfBinary(agentBinaries),
			Providers: providers,
		},
		login:  macSSH(t),
		shared: true,
		mac:    true,
	}
	h.root = func(command string) *exec.Cmd {
		if err := mac.Careful(command); err != nil {
			t.Fatal(err)
		}
		return h.login("sudo -n -H /bin/sh -c " + quote(macTools+"cd / && "+command))
	}
	t.Cleanup(func() { h.target.Close() })
	h.beginMac()
	t.Cleanup(h.leaveMac)
	h.readOS()
	return h
}

// beginMac removes what a test that was killed left on the Mac, and puts tend's
// state there aside, so that the test starts without any.
func (h *host) beginMac() {
	h.t.Helper()
	if h.exists(macTest) {
		h.t.Log("the test before this one was killed: removing what it left")
		h.leaveMac()
		if h.t.Failed() {
			h.t.FailNow()
		}
	}
	h.undo = nil
	h.sh("umask 022 && mkdir -p " + macRoot + " && mkdir -m 700 " + macTest + ` &&
if test -e ` + macState + `; then mv ` + macState + ` ` + macTest + `/state; else touch ` + macTest + `/none; fi && touch ` + macTest + `/began`)
}

// lockMac waits until no other test runs on the Mac, and keeps them off it until
// t ends. scripts/e2e has locked it before it started this process, which
// inherits the lock.
func lockMac(t *testing.T) {
	t.Helper()
	if os.Getenv("TEND_E2E_MAC_LOCKED") != "" {
		// An ssh that outlives the test would keep the Mac locked.
		syscall.CloseOnExec(mac.LockFD)
		return
	}
	lock, err := mac.Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
}

// macSSH returns a function that builds a command which runs a shell command as
// the login user of the Mac, over one connection for the whole test. It is run by
// sh, whatever the user's shell. How it ended comes back as text, as the exit
// code does not arrive through Tailscale SSH.
func macSSH(t *testing.T) func(command string) *exec.Cmd {
	t.Helper()
	dest := os.Getenv("TEND_E2E_MAC")
	// In /tmp, as a socket's path has at most 104 bytes.
	dir, err := os.MkdirTemp("/tmp", "tend-e2e-mac-")
	if err != nil {
		t.Fatal(err)
	}
	options := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15",
		"-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath=" + filepath.Join(dir, "s")}
	t.Cleanup(func() {
		exec.Command("ssh", slices.Concat(options, []string{"-O", "exit", dest})...).Run()
		os.RemoveAll(dir)
	})
	const script = `exec 3>&1
said=$(ssh "$@" 2>&1 >&3)
code=$?
case $said in
*"tend-exit "*) code=${said##*tend-exit } said=${said%tend-exit *} ;;
*) [ $code != 0 ] || code=255 ;;
esac
[ -z "$said" ] || printf '%s\n' "$said" >&2
exit $code`
	return func(command string) *exec.Cmd {
		remote := "exec /bin/sh -c " + quote(command+"\necho \"tend-exit $?\" >&2")
		return exec.Command("sh", slices.Concat([]string{"-c", script, "sh"}, options, []string{dest, "--", remote})...)
	}
}

// keepUndo keeps the undo of a fixture on the Mac itself, where the next test
// finds it when this one is killed.
func (h *host) keepUndo(undo string) {
	h.t.Helper()
	if err := mac.Careful(undo); err != nil {
		h.t.Fatal(err)
	}
	h.undo = append(h.undo, undo)
	h.sh(fmt.Sprintf("printf '%%s\\n' %s > %s/%03d", quote("cd / && "+undo), macTest, len(h.undo)))
}

// leaveMac removes what a test applied on the Mac, then its fixtures, and puts
// back the state that tend had there.
func (h *host) leaveMac() {
	h.t.Helper()
	// Deferred, as the first part ends the test when tend cannot run at all.
	defer h.undoMac()
	if h.exists(macTest + "/began") {
		h.removeApplied()
	}
}

func (h *host) undoMac() {
	h.t.Helper()
	out, err := h.try(`cd ` + macTest + `
for f in $(ls -r | grep '^[0-9]'); do
	out=$(/bin/sh $f 2>&1) || echo "$(cat $f): $out"
done
rm -f began
if test -e state; then rm -rf ` + macState + ` && mv state ` + macState + `; elif test -e none; then rm -rf ` + macState + `; fi
cd / && rm -rf ` + macTest + `
rmdir ` + macRoot + ` 2>/dev/null || true`)
	if err != nil {
		h.t.Errorf("leave the Mac as it was: %v: %s", err, out)
	} else if out != "" {
		h.t.Errorf("remove fixture: %s", out)
	}
}

// macUser makes a login user on the Mac with a home directory, as a fixture.
// sysadminctl says little of what goes wrong, and exits 0 all the same.
func (h *host) macUser(name string) {
	h.t.Helper()
	if !strings.HasPrefix(name, "tend-") {
		h.t.Fatalf("user %s: on the Mac the names of the tests' users start with \"tend-\"", name)
	}
	record, home := "dscl . -read /Users/"+name+" UniqueID", h.home(name)
	if h.root(record).Run() == nil || h.exists(home) {
		h.t.Fatalf("user %s is on the Mac already, and is not this test's", name)
	}
	// macOS deletes a user only for a process with Full Disk Access, which can
	// also read this file. The Mac's own SSH server has it, Tailscale's not.
	if h.root("head -c 1 '/Library/Application Support/com.apple.TCC/TCC.db' >/dev/null").Run() != nil {
		h.t.Skipf("%s cannot delete users again: it has no Full Disk Access on the Mac", os.Getenv("TEND_E2E_MAC"))
	}
	h.fixture("sysadminctl -addUser "+name+" -shell /bin/zsh -home "+home+" && createhomedir -c -u "+name+" && "+record+" && test -d "+home,
		"sysadminctl -deleteUser "+name+"; ! "+record+" && test ! -e "+home)
}

// TestMacExec takes a command through its life on a Mac: it runs, is changed,
// and is undone.
func TestMacExec(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("exec")
		cfg := func(command string) string {
			return `
exec "made" {
  command = "` + command + ` >> ` + dir + `/made"
  creates = "` + dir + `/made"
  undo    = "echo undone > ` + dir + `/undone && rm ` + dir + `/made"
}`
		}
		if got := summary(h.apply(h.graph(cfg("echo one")))); got != "exec.made:create" {
			t.Fatalf("got %s", got)
		}
		// Another command does not run again: only the record of it changes.
		h.apply(h.graph(cfg("echo two")))
		if got := h.sh("cat " + dir + "/made"); got != "one\n" {
			t.Fatalf("made: %q", got)
		}
		// Its result removed by hand: it runs again.
		h.sh("rm " + dir + "/made")
		if got := summary(h.apply(h.graph(cfg("echo two")))); got != "exec.made:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/made"); got != "two\n" {
			t.Fatalf("made: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "exec.made:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(dir+"/made") || !h.exists(dir+"/undone") {
			t.Fatalf("not undone: %s", h.sh("ls "+dir))
		}
	})
}

// TestMacFacts reads what a config sees of a Mac.
func TestMacFacts(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		version := strings.TrimSpace(h.sh("sw_vers -productVersion"))
		if h.os.ID != "macos" || h.family != "macos" || h.os.VersionID != version {
			t.Fatalf("got %+v, want macOS %s", h.os, version)
		}
	})
}

// TestMacTools: the tests' commands can use these as on Linux.
func TestMacTools(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("tools")
		h.sh("cd " + dir + " && echo one > f && chmod 4640 f && ln f g && ln -s f l && touch -t 200101010000 z && chmod 0 z && chown daemon:staff z")
		for _, c := range [][2]string{
			{"stat -c '%a %U:%G %s %h' f z", "4640 root:wheel 4 2\n0 daemon:staff 0 1\n"},
			{"stat -c '%n %u %g' z", "z 1 20\n"},
			{"stat -Lc %h l; stat -L -c %h l", "2\n2\n"},
			{"[ $(stat -c %Y z) -lt 1000000000 ]", ""},
			{"sed -i s/one/two/ g && cat g; ls", "two\nf\ng\nl\nz\n"},
			{"echo x | sed -n s/x/y/p; echo a > f", "y\n"},
		} {
			if got := h.sh("cd " + dir + " && " + c[0]); got != c[1] {
				t.Errorf("%s: %q, want %q", c[0], got, c[1])
			}
		}
		if out, err := h.try("stat -c %C " + dir); err == nil {
			t.Errorf("a format of Linux alone: %q", out)
		}
	})
}

// TestMacLocal applies on the Mac itself, as its user does with sudo.
func TestMacLocal(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("local")
		put := func(path string, content []byte, mode string) {
			t.Helper()
			cmd := h.root("mkdir -p " + filepath.Dir(path) + " && cat > " + path + " && chmod " + mode + " " + path)
			cmd.Stdin = bytes.NewReader(content)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("write %s: %v: %s", path, err, out)
			}
		}
		binary, err := os.ReadFile(agentBinaries["darwin/"+strings.TrimSpace(h.sh("uname -m | sed s/x86_64/amd64/"))])
		if err != nil {
			t.Fatal(err)
		}
		put(dir+"/tend", binary, "0755")
		tend := func(args, want string) {
			t.Helper()
			out, err := h.login("cd " + dir + " && sudo ./tend " + args + " 2>&1").Output()
			if err != nil || !strings.Contains(string(out), want) {
				t.Fatalf("tend %s: %v: want %q in\n%s", args, err, want, out)
			}
		}
		cfg := `
exec "made" {
  command = "echo ${host.os.family} > ` + dir + `/made"
  creates = "` + dir + `/made"
  undo    = "rm ` + dir + `/made"
}`
		put(dir+"/cfg/main.hcl", []byte(cfg), "0644")
		tend("apply -c cfg --yes", "exec.made")
		if got := h.sh("cat " + dir + "/made"); got != "macos\n" {
			t.Fatalf("made: %q", got)
		}
		tend("plan -c cfg", "No changes")
		// Over SSH tend finds the same state.
		if out, err := h.tend(h.config(cfg), "plan"); err != nil || !strings.Contains(out, "No changes") {
			t.Fatalf("over SSH: %v: %s", err, out)
		}
		put(dir+"/cfg/main.hcl", nil, "0644")
		tend("apply -c cfg --yes", "exec.made")
		if h.exists(dir + "/made") {
			t.Fatal("not undone")
		}
	})
}

// TestMacAfterAKilledTest: the next test starts on a Mac without anything of one
// that could not clean up.
func TestMacAfterAKilledTest(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		h.user("tend-killed")
		if got, want := h.as("tend-killed", "pwd; id -un"), h.home("tend-killed")+"\ntend-killed\n"; got != want {
			t.Fatalf("as the user: %q, want %q", got, want)
		}
		dir := h.scratch("killed")
		if got := h.sh("stat -c '%a %U' " + dir + " " + macRoot); got != "755 root\n755 root\n" {
			t.Fatalf("scratch directory: %q", got)
		}
		g := h.graph(`
exec "outside" {
  command = "touch ` + macRoot + `/killed-outside"
  creates = "` + macRoot + `/killed-outside"
  undo    = "rm ` + macRoot + `/killed-outside"
}`)
		h.apply(g)

		h.beginMac()
		if h.exists(dir) || h.exists(macRoot+"/killed-outside") || h.exists(h.home("tend-killed")) || h.root("id tend-killed").Run() == nil {
			t.Fatalf("left: %s", h.sh("ls -A "+macRoot+" /Users"))
		}
		if got := summary(h.plan(g)); got != "exec.outside:create" {
			t.Fatalf("got %s", got)
		}
	})
}
