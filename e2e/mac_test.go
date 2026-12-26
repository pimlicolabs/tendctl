package e2e

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/e2e/mac"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

const (
	// macRoot holds the scratch directories of the tests on the Mac.
	macRoot = "/opt/tend-e2e"
	// macTest is there while a test runs on the Mac, and lets the next one clean
	// up when that was killed. It holds the undos of the fixtures, each in a file.
	macTest = macRoot + "/.test"
)

// macTools let the tests' commands say "stat -c", "sed -i" and "find -printf" as on
// Linux, which a Mac's own tools do not know. Of the formats of stat and find they
// know those that the tests use and that say the same on both; find's come last,
// after one directory. The mode of a link means nothing, and is Linux's 777.
const macTools = `stat() {
	links=
	case $1 in -L) links=-L; shift ;; -Lc) links=-L; shift; set -- -c "$@" ;; esac
	[ "$1" = -c ] || { command stat $links "$@"; return; }
	case $(printf %s "$2" | sed 's/%[aUGughisnYZ]//g') in *%*) echo "stat on the Mac: no format $2" >&2; return 1 ;; esac
	format=$(printf %s "$2" | sed 's/%s/%z/g; s/%h/%l/g; s/%n/%N/g; s/%Y/%m/g; s/%Z/%c/g; s/%U/%Su/g; s/%G/%Sg/g; s/%a/@%Mp%Lp/g')
	shift 2
	said=$(command stat $links -f "$format" "$@") || return
	printf '%s\n' "$said" | command sed 's/@0\{0,1\}//g'
}
sed() {
	[ "$1" = -i ] || { command sed "$@"; return; }
	shift
	command sed -i '' "$@"
}
find() {
	case " $* " in *" -printf "*) ;; *) command find "$@"; return ;; esac
	command find "${@:1:$#-2}" -print0 | perl -0 -MTime::HiRes -e '
		my ($top, $format) = @ARGV;
		$format =~ s/\\n/\n/g; $format =~ s/\\0/\0/g;
		while (my $p = <STDIN>) {
			chomp $p;
			my @s = Time::HiRes::lstat($p) or die "find on the Mac: $p: $!\n";
			lstat $p;
			my %is = (p => $p, P => substr($p, length $top) =~ s{^/}{}r, s => $s[7], l => (readlink $p) // "",
				m => -l _ ? "777" : sprintf("%o", $s[2] & 07777), u => scalar getpwuid $s[4], g => scalar getgrgid $s[5],
				U => $s[4], G => $s[5], "C@" => $s[10], y => -l _ ? "l" : -d _ ? "d" : -f _ ? "f" : -p _ ? "p" : -S _ ? "s" : "?");
			print $format =~ s{%(C@|.)}{$is{$1} // die "find on the Mac: no format %$1\n"}ger;
		}' "$1" "${@:$#}"
}
`

// realState finds the state of the people who use the Mac.
var realState = regexp.MustCompile(`/var/lib/tend($|[^A-Za-z0-9-])`)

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
		shared: true,
		mac:    true,
	}
	run := macSSH(t)
	careful := func(command string) {
		t.Helper()
		if err := mac.Careful(command); err != nil {
			t.Fatal(err)
		}
		if realState.MatchString(command) {
			t.Fatalf("%s: tend's state in a test on the Mac is in h.stateDir(), not in /var/lib/tend", command)
		}
	}
	h.login = func(command string) *exec.Cmd {
		t.Helper()
		careful(command)
		return run(command)
	}
	h.root = func(command string) *exec.Cmd {
		t.Helper()
		careful(command)
		return run("sudo -n -H /bin/sh -c " + quote(macTools+"cd / && "+command))
	}
	t.Cleanup(func() { h.target.Close() })
	h.beginMac()
	t.Cleanup(h.leaveMac)
	h.readOS()
	return h
}

// beginMac removes what a test that was killed left on the Mac.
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
	h.sh("umask 022 && mkdir -p " + macRoot + " && mkdir -m 700 " + macTest)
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

// leaveMac removes what a test applied on the Mac, then its fixtures and its
// state.
func (h *host) leaveMac() {
	h.t.Helper()
	// Deferred, as the first part ends the test when tend cannot run at all.
	defer h.undoMac()
	h.removeApplied()
}

// undoMac runs the undos of the fixtures, the last one first. Apple's Python
// keeps the bytecode of what root runs in root's caches.
func (h *host) undoMac() {
	h.t.Helper()
	out, err := h.try(`cd ` + macTest + `
for f in $(ls -r | grep '^[0-9]'); do
	out=$(/bin/sh $f 2>&1) || echo "$(cat $f): $out"
done
cd / && rm -rf ` + mac.StateDir + ` ` + macTest + `
rm -rf /var/root/Library/Caches/com.apple.python/opt/tend-*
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
	h.canDeleteUsers()
	// macOS shares the user's Public folder, and can leave the group of that,
	// which every user is in.
	const group = `com\.apple\.sharepoint\.group\.[0-9]*`
	h.fixture("sysadminctl -addUser "+name+" -shell /bin/zsh -home "+home+" && createhomedir -c -u "+name+" && "+record+" && test -d "+home,
		"sysadminctl -deleteUser "+name+`; for g in $(dscl . -list /Groups RealName | sed -n 's/^\(`+group+`\) *`+name+`[^ ]* Public Folder$/\1/p'); do
	dseditgroup -o delete $g
done; ! `+record+" && test ! -e "+home)
}

// canDeleteUsers skips a test that makes a user on the Mac when it could not delete
// them again. macOS does that only for a process with Full Disk Access, which can
// also read this file. The Mac's own SSH server has it, Tailscale's not.
func (h *host) canDeleteUsers() {
	h.t.Helper()
	if h.root("head -c 1 '/Library/Application Support/com.apple.TCC/TCC.db' >/dev/null").Run() != nil {
		h.t.Skipf("%s cannot delete users again: it has no Full Disk Access on the Mac", os.Getenv("TEND_E2E_MAC"))
	}
}

// macTool fails the test when a program of the Mac is not there, which a person
// installs with Homebrew: a test installs nothing there, and does not pass
// without its tool either.
func (h *host) macTool(program, formula string) {
	h.t.Helper()
	if !h.exists("/opt/homebrew/bin/" + program) {
		h.t.Fatalf("the Mac has no %s, which this test needs: brew install %s", program, formula)
	}
}

// macBrewed lists, one per line, the formulae on the Mac that are there for the
// tests alone.
const macBrewed = macRoot + "/brew-installed-by-tests"

// unbrew uninstalls a formula for the time of the test, which macBrewed must
// name: any other is people's.
func (h *host) unbrew(formula string) {
	h.t.Helper()
	if h.root("grep -qx "+formula+" "+macBrewed).Run() != nil {
		h.t.Skipf("%s does not say that %s is there for the tests alone", macBrewed, formula)
	}
	b := &brewHost{host: h, prefix: "/opt/homebrew"}
	b.owner = strings.TrimSpace(h.sh("stat -c %U " + b.prefix + "/bin/brew"))
	dir := h.scratch("unbrew")
	list := "(cd " + b.prefix + " && ls Cellar opt bin) > " + dir
	h.fixture(list+"/before", list+"/after; diff "+dir+"/before "+dir+"/after")
	brew := b.prefix + "/bin/brew "
	h.fixture(b.asOwner("cd / && "+brew+"uninstall --formula "+formula),
		b.asOwner("cd / && test -d "+b.prefix+"/Cellar/"+formula+" || "+brew+"install --quiet --formula "+formula+" >/dev/null"))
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
		f, err := h.target.Facts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		who, err := h.login("id -un; id -gn; echo ~").Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := f.User + "\n" + f.Group + "\n" + f.Home + "\n"; got != string(who) {
			t.Fatalf("login user, group and home: %q, want %q", got, who)
		}
	})
}

// TestMacEnvironment: a command gets the same environment from a run over SSH
// and from one on the Mac itself, whatever the person who starts that has set. As
// root it finds programs only where root alone puts them, as the login user
// Homebrew's first.
func TestMacEnvironment(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("environment")
		h.sh("mkdir -m 777 " + dir + "/user") // the user writes there
		const show = `{ id -un; echo $HOME; pwd; echo $LC_ALL $${LANGUAGE-unset}; umask; echo $PATH; } > `
		cfg := `
exec "root" {
  command = "` + show + dir + `/root"
  creates = "` + dir + `/root"
  undo    = "rm ` + dir + `/root"
}
exec "user" {
  command = "` + show + dir + `/user/env"
  creates = "` + dir + `/user/env"
  undo    = "rm ` + dir + `/user/env"
  user    = host.user
}`
		who, err := h.login("id -un; echo ~; echo ~").Output()
		if err != nil {
			t.Fatal(err)
		}
		const system = "/usr/bin:/bin:/usr/sbin:/sbin\n"
		check := func(how string) {
			t.Helper()
			got := h.sh("cat " + dir + "/root")
			path, ok := strings.CutPrefix(got, "root\n/var/root\n/private/var/root\nC unset\n0022\n")
			if !ok || !strings.HasSuffix(path, system) {
				t.Fatalf("%s, root's environment: %q", how, got)
			}
			for _, d := range strings.Split(strings.TrimSpace(path), ":") {
				if owner := h.sh("stat -c %U " + d); owner != "root\n" {
					t.Errorf("%s: %s on root's PATH is %s's", how, d, strings.TrimSpace(owner))
				}
			}
			want := string(who) + "C unset\n0022\n/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/sbin:" + system
			if got := h.sh("cat " + dir + "/user/env"); got != want {
				t.Errorf("%s, the user's environment: %q, want %q", how, got, want)
			}
		}
		h.apply(h.graph(cfg))
		check("over SSH")
		h.apply(h.graph(""))

		// A home whose git config is broken: git, which tend runs as itself here,
		// fails when it reads that one. An exec says nothing of this, as its
		// environment is made anew.
		home := dir + "/home"
		h.sh("mkdir " + home + " && echo '[broken' > " + home + "/.gitconfig && git init -q --bare " + dir + "/app.git")
		if out, err := h.try("HOME=" + home + " git --git-dir=" + dir + "/app.git rev-parse"); err == nil {
			t.Fatalf("git does not read the broken config: %s", out)
		}
		tend := h.macLocal(dir, "HOME="+home+" LC_ALL=de_DE.UTF-8 LANGUAGE=de PATH=/opt/homebrew/bin:$PATH")
		tend(cfg, "apply --yes", "exec.user")
		check("on the Mac")
		tend("", "apply --yes", "exec.user")
		tend(`git_bare_repo "app" { path = "`+dir+`/app.git" }`, "plan", "git_bare_repo.app")
	})
}

// TestMacManyGroups: macOS keeps 16 groups for a process. A command of a user who
// is in more can use them all, as after a login.
func TestMacManyGroups(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("groups")
		const user = "tend-groups"
		record := "dscl . -create /Users/" + user
		h.fixture(record+" UniqueID 5970 && "+record+" PrimaryGroupID 20 && "+record+" UserShell /bin/sh && "+record+" NFSHomeDirectory /var/empty",
			"dscl . -delete /Users/"+user)
		var make, undo, want []string
		for i := range 17 {
			name, gid, file := fmt.Sprintf("%s-%d", user, i), 5970+i, fmt.Sprintf("%s/%d", dir, i)
			make = append(make, fmt.Sprintf("dscl . -create /Groups/%s PrimaryGroupID %d && dscl . -append /Groups/%s GroupMembership %s", name, gid, name, user),
				fmt.Sprintf("echo %d > %s && chown root:%d %s && chmod 640 %s", i, file, gid, file, file))
			undo = append(undo, "dscl . -delete /Groups/"+name)
			want = append(want, fmt.Sprint(i))
		}
		h.fixture(strings.Join(make, " && "), strings.Join(undo, "; "))
		h.sh("touch " + dir + "/roots && chmod 640 " + dir + "/roots && mkdir -m 777 " + dir + "/out")
		h.apply(h.graph(`
exec "read" {
  command = "cd ` + dir + ` && { cat $(seq 0 16); cat roots 2>/dev/null || echo not root; } > out/read"
  creates = "` + dir + `/out/read"
  undo    = "rm ` + dir + `/out/read"
  user    = "` + user + `"
}`))
		if got := h.sh("cat " + dir + "/out/read"); got != strings.Join(want, "\n")+"\nnot root\n" {
			t.Fatalf("read as the user: %q", got)
		}
	})
}

// TestMacLinuxType: a type that works on Linux alone is refused with the when to
// write, and nothing else is planned; with that when it is left out.
func TestMacLinuxType(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("linux-type")
		cfg := func(when string) *graph.Graph {
			return h.graph(`
apt_package "tree" {
  ` + when + `
  name = "tree"
}
exec "made" {
  command = "touch ` + dir + `/made"
  creates = "` + dir + `/made"
  undo    = "rm ` + dir + `/made"
}`)
		}
		p := h.plan(cfg(""))
		want := engine.Problem{Address: "apt_package.tree", Message: `apt_package does not work on macOS: guard it with when = host.os.family != "macos"`}
		if len(p.Problems) != 1 || p.Problems[0] != want || len(p.Changes) != 0 {
			t.Fatalf("got %+v", p)
		}
		if _, err := h.target.Apply(t.Context(), cfg(""), p, nil); err == nil || !strings.Contains(err.Error(), want.Message) || h.exists(dir+"/made") {
			t.Fatalf("applied: err = %v", err)
		}
		if got := summary(h.apply(cfg(`when = host.os.family != "macos"`))); got != "exec.made:create" {
			t.Fatalf("got %s", got)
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
			{"[ $(stat -c %Y z) -lt 1000000000 ] && [ $(stat -c %Z z) -gt 1000000000 ]", ""},
			{"sed -i s/one/two/ g && cat g; ls", "two\nf\ng\nl\nz\n"},
			{"echo x | sed -n s/x/y/p; echo a > f", "y\n"},
			{"find . ! -name z -printf '%P %y %m %u %g -> %l\\n' | sort", " d 755 root wheel -> \nf f 4640 root wheel -> \ng f 4640 root wheel -> \nl l 777 root wheel -> f\n"},
			{"find . -name z; find . -name f -printf '%p\\0' | tr '\\0' .", "./z\n./f."},
		} {
			if got := h.sh("cd " + dir + " && " + c[0]); got != c[1] {
				t.Errorf("%s: %q, want %q", c[0], got, c[1])
			}
		}
		for _, c := range []string{"stat -c %C " + dir, "find " + dir + " -printf %Z"} {
			if out, err := h.try(c); err == nil {
				t.Errorf("%s: a format of Linux alone: %q", c, out)
			}
		}
	})
}

// macLocal puts tend in dir and returns a function that runs it on the Mac
// itself, with sudo as its user does, on the config cfg. Its output must have want
// in it. env is what the user has set.
func (h *host) macLocal(dir, env string) func(cfg, args, want string) {
	h.t.Helper()
	put := func(path string, content []byte, mode string) {
		h.t.Helper()
		cmd := h.root("mkdir -p " + filepath.Dir(path) + " && cat > " + path + " && chmod " + mode + " " + path)
		cmd.Stdin = bytes.NewReader(content)
		if out, err := cmd.CombinedOutput(); err != nil {
			h.t.Fatalf("write %s: %v: %s", path, err, out)
		}
	}
	binary, err := os.ReadFile(agentBinaries["darwin/"+strings.TrimSpace(h.sh("uname -m | sed s/x86_64/amd64/"))])
	if err != nil {
		h.t.Fatal(err)
	}
	put(dir+"/tend", binary, "0755")
	return func(cfg, args, want string) {
		h.t.Helper()
		put(dir+"/cfg/main.hcl", []byte(cfg), "0644")
		out, err := h.login("cd " + dir + " && sudo " + env + " ./tend " + args + " -c cfg 2>&1").Output()
		if err != nil || !strings.Contains(string(out), want) {
			h.t.Fatalf("tend %s: %v: want %q in\n%s", args, err, want, out)
		}
	}
}

// TestMacLocal applies on the Mac itself, as its user does with sudo.
func TestMacLocal(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("local")
		tend := h.macLocal(dir, "")
		cfg := `
exec "made" {
  command = "echo ${host.os.family} > ` + dir + `/made"
  creates = "` + dir + `/made"
  undo    = "rm ` + dir + `/made"
}`
		tend(cfg, "apply --yes", "exec.made")
		if got := h.sh("cat " + dir + "/made"); got != "macos\n" {
			t.Fatalf("made: %q", got)
		}
		tend(cfg, "plan", "No changes")
		// Over SSH tend finds the same state.
		if out, err := h.tend(h.config(cfg), "plan"); err != nil || !strings.Contains(out, "No changes") {
			t.Fatalf("over SSH: %v: %s", err, out)
		}
		tend("", "apply --yes", "exec.made")
		if h.exists(dir + "/made") {
			t.Fatal("not undone")
		}
	})
}

// TestMacSudoPassword reaches the Mac as most people do: as an admin whose sudo
// asks for a password, with the login shell that macOS gives and with fish.
func TestMacSudoPassword(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		h.macTool("fish", "fish")
		r := h.adminRoute("tend-sudo")
		dir := h.scratch("sudo")
		cfg := h.config(`
file "f" {
  path    = "` + dir + `/f"
  content = "it's ${host.user}'s\n"
  owner   = host.user
}
exec "who" {
  command = "id -un > ` + dir + `/who"
  creates = "` + dir + `/who"
  undo    = "rm ` + dir + `/who"
}`)
		run := func(t *testing.T, password string, want int, args ...string) string {
			t.Helper()
			out, stderr, code := tend(t, []string{"TEND_SUDO_PASSWORD=" + password}, slices.Concat(args, r.flags)...)
			if code != want || password != "" && strings.Contains(out+stderr, password) {
				t.Fatalf("%q: exit %d, want %d, and no password in: %s%s", args, code, want, out, stderr)
			}
			return out + stderr
		}
		for _, shell := range []string{"/bin/zsh", "/opt/homebrew/bin/fish"} {
			t.Run(path.Base(shell), func(t *testing.T) {
				sub := *h
				sub.t = t
				sub.sh("dscl . -create /Users/tend-sudo UserShell " + shell + " && dscacheutil -flushcache")
				if got := sub.overSSH(r, "echo $SHELL"); got != shell+"\n" {
					t.Fatalf("login shell %q, want %s", got, shell)
				}
				has(t, run(t, r.password, 0, "plan", "-c", cfg), "+ file.f ("+dir+"/f)", "Plan: 2 to create.")
				run(t, r.password, 0, "apply", "-y", "-c", cfg)
				if got := sub.sh("cat " + dir + "/f " + dir + "/who; stat -c %U " + dir + "/f"); got != "it's tend-sudo's\nroot\ntend-sudo\n" {
					t.Fatalf("applied: %q", got)
				}
				has(t, run(t, r.password, 0, "plan", "--detailed-exitcode", "-c", cfg), "No changes")
				has(t, run(t, "tend-wrong", 1, "plan", "-c", cfg), "Error: sudo on "+r.flags[1]+": exit status 1: ")
				has(t, run(t, "", 1, "plan", "-c", cfg), "Error: sudo on "+r.flags[1]+" asks for a password: put it in TEND_SUDO_PASSWORD")
				run(t, r.password, 0, "apply", "-y", "-c", h.config(""))
				if sub.exists(dir+"/f") || sub.exists(dir+"/who") {
					t.Fatal("not deleted")
				}
				if got := sub.sh("ls " + h.home("tend-sudo") + "/.cache/tend"); strings.Count(got, "\n") != 1 {
					t.Errorf("more than the agent stays: %s", got)
				}
			})
		}
	})
}

// adminRoute makes an admin of the Mac, as a fixture, whose sudo asks for a
// password, and returns the way in as that user, with a key of the test.
func (h *host) adminRoute(name string) route {
	h.t.Helper()
	h.user(name)
	password := "tend-" + rand.Text()
	h.fixture("dscl . -passwd /Users/"+name+" "+password+" && dseditgroup -o edit -a "+name+" -t user admin",
		"dseditgroup -o edit -d "+name+" -t user admin")
	key := filepath.Join(h.t.TempDir(), "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-N", "", "-t", "ed25519", "-f", key).CombinedOutput(); err != nil {
		h.t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		h.t.Fatal(err)
	}
	h.as(name, "mkdir -m 700 .ssh && echo "+quote(strings.TrimSpace(string(pub)))+" > .ssh/authorized_keys")
	dest := os.Getenv("TEND_E2E_MAC")
	r := sshRoute(name+"@"+dest[strings.LastIndex(dest, "@")+1:], password, []string{"-i", key})
	for platform, file := range agentBinaries {
		r.flags = append(r.flags, "--agent-binary", platform+"="+file)
	}
	return r
}

// overSSH runs a command in the login shell of the user of r, over a connection of
// its own.
func (h *host) overSSH(r route, command string) string {
	h.t.Helper()
	s := r.transport().(*target.SSH)
	out, err := exec.Command("ssh", slices.Concat([]string{"-o", "BatchMode=yes"}, s.Options, []string{s.Destination, "--", command})...).Output()
	if err != nil {
		h.t.Fatalf("%s over SSH to %s: %v: %s", command, s, err, out)
	}
	return string(out)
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
		// What people apply there has a state of its own, which no test sees.
		theirs := func() string { return h.sh("cd /var/lib && ls -lRT tend 2>&1 || true") }
		before := theirs()
		h.apply(g)
		if after := theirs(); after != before || !h.exists(h.stateDir()) {
			t.Fatalf("the test's state is in /var/lib/tend: %q, before %q", after, before)
		}

		h.beginMac()
		if h.exists(dir) || h.exists(macRoot+"/killed-outside") || h.exists(h.home("tend-killed")) || h.root("id tend-killed").Run() == nil {
			t.Fatalf("left: %s", h.sh("ls -A "+macRoot+" /Users"))
		}
		if got := summary(h.plan(g)); got != "exec.outside:create" {
			t.Fatalf("got %s", got)
		}
	})
}
