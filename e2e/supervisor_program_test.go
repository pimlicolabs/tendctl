package e2e

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// supervisorFiles are the main configuration of the host's supervisor and
// the file of the program name.
func supervisorFiles(h *host, name string) (conf, path string) {
	if h.family == "debian" {
		return "/etc/supervisor/supervisord.conf", "/etc/supervisor/conf.d/" + name + ".conf"
	}
	return "/etc/supervisord.conf", "/etc/supervisord.d/" + name + ".ini"
}

// supervisor installs supervisor, EPEL first on the RHEL family but
// Fedora, starts supervisord, in a container with env set, and waits up to
// 30 s until it answers.
func (h *host) supervisor(env ...string) {
	h.t.Helper()
	if h.family == "rhel" && h.os.ID != "fedora" {
		h.install("epel-release")
	}
	h.install("supervisor")
	conf, _ := supervisorFiles(h, "")
	cmd := strings.Join(append(env, "supervisord -c "+conf), " ")
	if h.family == "debian" {
		h.daemon("supervisor", cmd)
	} else {
		h.daemon("supervisord", cmd)
	}
	for i := 0; h.root("supervisorctl -c "+conf+" pid").Run() != nil; i++ {
		if i == 300 {
			h.t.Fatalf("supervisord does not answer: %s", h.supervisorctl("pid"))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// supervisorShutdown stops supervisord, if it runs, and waits up to 30 s
// until it is gone: supervisorctl then finds no socket, or nobody behind
// it.
func (h *host) supervisorShutdown() {
	h.t.Helper()
	h.supervisorctl("shutdown")
	for i := 0; ; i++ {
		out := h.supervisorctl("pid")
		if strings.HasPrefix(out, "unix://") {
			return
		}
		if i == 300 {
			h.t.Fatalf("supervisord does not stop: %s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// supervisorctl runs supervisorctl with the main configuration and returns
// its output, whatever its exit status.
func (h *host) supervisorctl(args string) string {
	h.t.Helper()
	conf, _ := supervisorFiles(h, "")
	out, _ := h.try("supervisorctl -c " + conf + " " + args)
	return out
}

// processOf reports whether a name in supervisorctl status is a process
// of the program: the program itself, or <name>:<process>.
func processOf(f, name string) bool {
	proc, ok := strings.CutPrefix(f, name+":")
	return f == name || (ok && proc != "")
}

// programStates are the states of the program's processes, in order: none
// when supervisord has no such group.
func (h *host) programStates(name string) []string {
	h.t.Helper()
	var states []string
	for line := range strings.Lines(h.supervisorctl("status " + name + ":*")) {
		if f := strings.Fields(line); len(f) >= 2 && processOf(f[0], name) {
			states = append(states, f[1])
		}
	}
	return states
}

// runningPids waits up to 30 s for every process of the program to be
// RUNNING, and returns their pids, in order.
func (h *host) runningPids(name string) []string {
	h.t.Helper()
	for i := 0; ; i++ {
		out := h.supervisorctl("status " + name + ":*")
		var pids []string
		all := true
		for line := range strings.Lines(out) {
			f := strings.Fields(line)
			if len(f) < 2 || !processOf(f[0], name) {
				continue
			}
			if f[1] != "RUNNING" || len(f) < 4 || f[2] != "pid" {
				all = false
				continue
			}
			pids = append(pids, strings.TrimSuffix(f[3], ","))
		}
		if all && len(pids) > 0 {
			return pids
		}
		if i == 300 {
			h.t.Fatalf("%s is not running: %s", name, out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// supervisorApplyErr plans and applies g, and returns the apply's error.
func supervisorApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// supervisorInstalled is whether supervisor's package is installed, with
// whether its service starts at boot, and whether supervisord runs, to
// compare before and after a test that installs them. A package removed
// but for its configuration files counts as not installed: its service is
// then masked on the Debian family (dh_installsystemd's postrm), or gone.
func supervisorInstalled(h *host) string {
	h.t.Helper()
	unit := "supervisord"
	pkg := "rpm -q supervisor >/dev/null 2>&1"
	if h.family == "debian" {
		unit, pkg = "supervisor", "test \"$(dpkg-query -W -f '${db:Status-Status}' supervisor 2>/dev/null)\" = installed"
	}
	return h.sh("if " + pkg + "; then echo installed; systemctl is-enabled " + unit + " 2>&1; else echo absent; fi; systemctl is-active " + unit + " 2>&1; true")
}

func TestSupervisorProgramInstalledInTheSameApply(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		// The configuration of supervisor_program's documentation, on both
		// families.
		h.absent("supervisor", "epel-release")
		before := supervisorInstalled(h)
		g := h.graph(`
dnf_package "epel" {
  when = host.os.family == "rhel" && host.os.id != "fedora"
  name = "epel-release"
}

dnf_package "supervisor" {
  when       = host.os.family == "rhel"
  name       = "supervisor"
  depends_on = [dnf_package.epel]
}

apt_package "supervisor" {
  when = host.os.family == "debian"
  name = "supervisor"
}

systemd_service "supervisord" {
  name       = host.os.family == "debian" ? "supervisor" : "supervisord"
  running    = true
  depends_on = [apt_package.supervisor, dnf_package.supervisor]
}

user "app" {
  name = "tend-app"
}

supervisor_program "worker" {
  name       = "tend-worker"
  command    = "sleep infinity"
  settings   = { user = user.app.name }
  depends_on = [systemd_service.supervisord]
}`)
		h.apply(g)
		pid := h.runningPids("tend-worker")[0]
		if got := h.sh("stat -c %U /proc/" + pid); got != "tend-app\n" {
			t.Fatalf("runs as %q", got)
		}

		h.apply(h.graph(""))
		if _, path := supervisorFiles(h, "tend-worker"); h.exists(path) {
			t.Fatal("file left behind")
		}
		if after := supervisorInstalled(h); after != before {
			t.Fatalf("supervisor before:\n%s\nafter:\n%s", before, after)
		}
	})
}

func TestSupervisorProgramLifecycle(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		_, path := supervisorFiles(h, "tend-sleep")
		cfg := func(name, greeting, extra string) *graph.Graph {
			return h.graph(`
supervisor_program "sleep" {
  name        = "` + name + `"
  command     = "sleep infinity"
  environment = { GREETING = "` + greeting + `" }
  ` + extra + `
}`)
		}
		greeting := func(pid, want string) {
			t.Helper()
			if got := h.sh("tr '\\0' '\\n' < /proc/" + pid + "/environ | grep '^GREETING='"); got != "GREETING="+want+"\n" {
				t.Fatalf("environment: %q, want %q", got, want)
			}
		}

		// The plan shows the file, unless the program is sensitive.
		p := h.plan(cfg("tend-sleep", `50% \"hi\" there`, ""))
		if summary(p) != "supervisor_program.sleep:create" || !strings.Contains(p.Changes[0].TextDiff, "+command=sleep infinity\n") {
			t.Fatalf("plan: %+v", p.Changes)
		}
		if p := h.plan(cfg("tend-sleep", `50% \"hi\" there`, "sensitive = true")); !p.Changes[0].Sensitive || p.Changes[0].TextDiff != "" {
			t.Fatalf("sensitive: %+v", p.Changes)
		}

		if got := summary(h.apply(cfg("tend-sleep", `50% \"hi\" there`, ""))); got != "supervisor_program.sleep:create" {
			t.Fatalf("got %s", got)
		}
		want := "[program:tend-sleep]\ncommand=sleep infinity\nautostart=true\nenvironment=GREETING='50%% \"hi\" there'\n"
		if got := h.sh("cat " + path); got != want {
			t.Fatalf("file:\n%s\nwant\n%s", got, want)
		}
		if got := h.sh("stat -c '%a %U %G' " + path); got != "600 root root\n" {
			t.Fatalf("file mode: %q", got)
		}
		pid := h.runningPids("tend-sleep")[0]
		greeting(pid, `50% "hi" there`)

		// What supervisor's parsers could change reaches the program as it is.
		const printed = "/var/tmp/tend-printed"
		h.fixture("true", "rm -f "+printed)
		h.apply(h.graph(`
supervisor_program "sleep" {
  name    = "tend-sleep"
  command = "sh -c 'echo \"50%% %(program_name)s a;b pa#ss\" > ` + printed + `; exec sleep infinity'"
  environment = {
    COMMA = "a,b=c"
    APOS  = "it's"
    UTF8  = "héllo wörld"
    MARKS = "a;b#c"
    PCT   = "100% %(ENV_HOME)s %%"
    EMPTY = ""
    SPACE = " lead and trail "
    BACK  = "back\\slash"
    TAB   = "a\tb"
    lower = "x"
  }
}`))
		env := strings.Split(h.sh("cat /proc/"+h.runningPids("tend-sleep")[0]+"/environ"), "\x00")
		for _, want := range []string{
			"COMMA=a,b=c", "APOS=it's", "UTF8=héllo wörld", "MARKS=a;b#c", "PCT=100% %(ENV_HOME)s %%", "EMPTY=",
			"SPACE= lead and trail ", `BACK=back\slash`, "TAB=a\tb", "lower=x",
		} {
			if !slices.Contains(env, want) {
				t.Errorf("no %q in the environment %q", want, env)
			}
		}
		if got := h.sh("cat " + printed); got != "50% tend-sleep a;b pa#ss\n" {
			t.Errorf("the command printed %q", got)
		}

		// A new environment restarts it.
		if got := summary(h.apply(cfg("tend-sleep", "hello", ""))); got != "supervisor_program.sleep:update" {
			t.Fatalf("got %s", got)
		}
		again := h.runningPids("tend-sleep")[0]
		if again == pid {
			t.Fatal("not restarted for its new environment")
		}
		greeting(again, "hello")

		// Stopped by hand: drift on running, and the apply starts it.
		h.supervisorctl("stop tend-sleep")
		p = h.plan(cfg("tend-sleep", "hello", ""))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "running" || summary(p) != "supervisor_program.sleep:update" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg("tend-sleep", "hello", ""))
		h.runningPids("tend-sleep")

		// Edited by hand: drift on config_sha256, and the apply writes it back.
		h.sh("echo 'user=nobody' >> " + path)
		p = h.plan(cfg("tend-sleep", "hello", ""))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "config_sha256" || summary(p) != "supervisor_program.sleep:update" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg("tend-sleep", "hello", ""))
		if got := h.sh("cat " + path); got != "[program:tend-sleep]\ncommand=sleep infinity\nautostart=true\nenvironment=GREETING=\"hello\"\n" {
			t.Fatalf("file: %q", got)
		}

		// sensitive and signal change nothing on the host. The file is
		// then in no plan, also not in the one that turns sensitive off.
		pid = h.runningPids("tend-sleep")[0]
		secret := cfg("tend-sleep", "hello", "sensitive = true\n  signal = \"USR1\"")
		if got := summary(h.apply(secret)); got != "" || h.runningPids("tend-sleep")[0] != pid {
			t.Fatalf("sensitive and signal: %s", got)
		}
		h.sh("echo 'startsecs=1' >> " + path)
		for what, g := range map[string]*graph.Graph{"edited by hand": secret, "sensitive turned off": cfg("tend-sleep", "public", "")} {
			p := h.plan(g)
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if summary(p) != "supervisor_program.sleep:update" || !p.HasDrift() || !p.Changes[0].Sensitive || strings.Contains(string(raw), "hello") {
				t.Fatalf("%s: %s", what, raw)
			}
		}
		h.apply(cfg("tend-sleep", "hello", ""))

		// Removed from supervisord by hand: the apply adds it again.
		h.supervisorctl("stop tend-sleep")
		h.supervisorctl("remove tend-sleep")
		if got := summary(h.apply(cfg("tend-sleep", "hello", ""))); got != "supervisor_program.sleep:update" {
			t.Fatalf("got %s", got)
		}
		h.runningPids("tend-sleep")

		// Its file deleted by hand, while supervisord still runs it, and once
		// it unloaded it too: the apply makes it again.
		for _, unloaded := range []bool{false, true} {
			h.sh("rm " + path)
			if unloaded {
				h.supervisorctl("update tend-sleep")
			}
			p = h.plan(cfg("tend-sleep", "hello", ""))
			if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "supervisor_program.sleep:create" {
				t.Fatalf("file deleted, unloaded %v: %+v", unloaded, p)
			}
			h.apply(cfg("tend-sleep", "hello", ""))
			h.runningPids("tend-sleep")
		}

		// running = false stops it, also at supervisord's next start.
		h.apply(cfg("tend-sleep", "hello", "running = false"))
		if got := h.programStates("tend-sleep"); !slices.Equal(got, []string{"STOPPED"}) {
			t.Fatalf("states: %q", got)
		}
		if !strings.Contains(h.sh("cat "+path), "\nautostart=false\n") {
			t.Fatal("autostart is not false")
		}

		// Another name replaces it: the new program first, then the old one
		// goes.
		if got := summary(h.apply(cfg("tend-sleep2", "hello", ""))); got != "supervisor_program.sleep:replace" {
			t.Fatalf("got %s", got)
		}
		_, path2 := supervisorFiles(h, "tend-sleep2")
		h.runningPids("tend-sleep2")
		if h.exists(path) || h.programStates("tend-sleep") != nil {
			t.Fatal("the old program is left behind")
		}

		// Removed: stopped, unloaded and deleted.
		if got := summary(h.apply(h.graph(""))); got != "supervisor_program.sleep:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(path2) {
			t.Fatal("file left behind")
		}
		if got := h.supervisorctl("status tend-sleep2:*"); got != "tend-sleep2: ERROR (no such group)\n" {
			t.Fatalf("still loaded: %q", got)
		}
	})
}

func TestSupervisorProgramAdopted(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, path := supervisorFiles(h, "tend-adopt")
		ctl := "supervisorctl -c " + conf + " "
		const original = "[program:tend-adopt]\ncommand=sleep 1000\n"
		// A program the application's repository ships, linked into place.
		h.fixture("mkdir -p /srv && printf %s "+quote(original)+" > /srv/tend-adopt.conf && ln -s /srv/tend-adopt.conf "+path+" && "+ctl+"update tend-adopt",
			"rm -f "+path+" /srv/tend-adopt.conf; "+ctl+"update tend-adopt || true")
		g := h.graph(`
supervisor_program "adopt" {
  name    = "tend-adopt"
  command = "sleep 2000"
}`)
		if got := summary(h.apply(g)); got != "supervisor_program.adopt:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		converged := func() {
			t.Helper()
			if got := h.sh("test ! -L " + path + " && cat " + path); got != "[program:tend-adopt]\ncommand=sleep 2000\nautostart=true\n" {
				t.Fatalf("file: %q", got)
			}
			// coreutils' single binary on EL9 runs sleep as "/usr/bin/coreutils
			// --coreutils-prog-shebang=sleep /usr/bin/sleep".
			if got := h.sh("tr '\\0' ' ' < /proc/" + h.runningPids("tend-adopt")[0] + "/cmdline"); !strings.HasSuffix(got, "sleep 2000 ") {
				t.Fatalf("command: %q", got)
			}
		}
		converged()

		h.undecided(h.graph(""), "supervisor_program.adopt")
		h.apply(h.graph(removed("supervisor_program.adopt", "forget")))
		converged()

		if got := summary(h.apply(g)); got != "supervisor_program.adopt:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("supervisor_program.adopt", "delete")))
		if h.exists(path) {
			t.Fatal("file left behind")
		}
		if got := h.supervisorctl("status tend-adopt:*"); got != "tend-adopt: ERROR (no such group)\n" {
			t.Fatalf("still loaded: %q", got)
		}
		// What the link led to is not tend's.
		if got := h.sh("cat /srv/tend-adopt.conf"); got != original {
			t.Fatalf("the link's target: %q", got)
		}
	})
}

// TestSupervisorProgramFileHandedOver: a program that takes over its file from
// a file resource, and a file resource that takes over the old file of a
// program with another name now, are tend's own, since tend made the files:
// removing them needs no decision, also when someone stopped the program. A file
// that was on the host before, or that someone changed, is adopted, whichever
// resource had it.
func TestSupervisorProgramFileHandedOver(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, path := supervisorFiles(h, "tend-handed")
		_, renamed := supervisorFiles(h, "tend-renamed")
		file := func(onRemove string) string {
			return `
file "program" {
  path    = "` + path + `"
  content = "[program:tend-handed]\ncommand=sleep 1000\n"
` + onRemove + `}`
		}
		program := func(name string) string {
			return `
supervisor_program "p" {
  name    = "` + name + `"
  command = "sleep 2000"
}`
		}
		apply := func(want string, src ...string) {
			t.Helper()
			if got := summary(h.apply(h.graph(strings.Join(src, "\n")))); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		}
		gone := func(paths ...string) {
			t.Helper()
			for _, p := range paths {
				if h.exists(p) {
					t.Fatalf("%s left behind", p)
				}
			}
		}
		apply("file.program:create", file(""))
		apply("file.program:delete supervisor_program.p:create", program("tend-handed"))
		h.runningPids("tend-handed")
		apply("supervisor_program.p:replace file.program:create", program("tend-renamed"), file(""))
		h.runningPids("tend-renamed")
		if got := h.sh("cat " + path); got != "[program:tend-handed]\ncommand=sleep 1000\n" {
			t.Fatalf("file: %q", got)
		}
		apply("file.program:delete supervisor_program.p:delete")
		gone(path, renamed)

		// Stopped by hand, the program leaves a file that is tend's all the same,
		// unless someone changed that as well.
		for _, by := range []struct{ hand, adopts string }{
			{"true", ""},
			{"sed -i s/2000/3000/ " + path, "(adopt)"},
		} {
			apply("supervisor_program.p:create", program("tend-handed"))
			h.runningPids("tend-handed")
			h.sh("supervisorctl -c " + conf + " stop tend-handed && " + by.hand)
			apply("supervisor_program.p:replace file.program:create"+by.adopts, program("tend-renamed"), file(""))
			if by.adopts != "" {
				h.undecided(h.graph(""), "file.program")
				apply("file.program:delete supervisor_program.p:delete", removed("file.program", "delete"))
			} else {
				apply("file.program:delete supervisor_program.p:delete")
			}
			gone(path, renamed)
		}

		// A link that someone put in the file's place is theirs, also when it leads to
		// the same text.
		apply("supervisor_program.p:create", program("tend-handed"))
		h.fixture("mkdir -p /srv && mv "+path+" /srv/tend-handed.conf && ln -s /srv/tend-handed.conf "+path, "rm -f "+path+" /srv/tend-handed.conf")
		apply("supervisor_program.p:replace symlink.program:create(adopt)", program("tend-renamed"), `
symlink "program" {
  path   = "`+path+`"
  target = "/srv/tend-handed.conf"
}`)
		h.undecided(h.graph(""), "symlink.program")
		apply("symlink.program:delete supervisor_program.p:delete", removed("symlink.program", "delete"))
		gone(path, renamed)

		// Made by hand.
		h.fixture("printf '[program:tend-handed]\\ncommand=sleep 1000\\n' > "+path, "rm -f "+path+"; supervisorctl -c "+conf+" update tend-handed || true")
		apply("file.program:create(adopt)", file(""))
		h.undecided(h.graph(program("tend-handed")), "file.program")
		apply("file.program:forget supervisor_program.p:create(adopt)", program("tend-handed"), removed("file.program", "forget"))
		h.undecided(h.graph(""), "supervisor_program.p")
		apply("supervisor_program.p:delete", removed("supervisor_program.p", "delete"))
		gone(path)
	})
}

func TestSupervisorProgramNumprocs(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		cfg := func(running string) *graph.Graph {
			return h.graph(`
supervisor_program "pool" {
  name     = "tend-pool"
  command  = "sleep infinity"
  settings = { numprocs = 2, process_name = "%(program_name)s_%(process_num)02d" }
  running  = ` + running + `
}`)
		}
		h.apply(cfg("true"))
		if got := h.runningPids("tend-pool"); len(got) != 2 {
			t.Fatalf("pids: %q", got)
		}

		// One stopped by hand: drift on running; the apply starts it and
		// leaves the other alone.
		other := h.runningPids("tend-pool")[1]
		h.supervisorctl("stop tend-pool:tend-pool_00")
		p := h.plan(cfg("true"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "running" || summary(p) != "supervisor_program.pool:update" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg("true"))
		if got := h.runningPids("tend-pool"); len(got) != 2 || got[1] != other {
			t.Fatalf("pids: %q, the second was %s", got, other)
		}

		// running = false stops both.
		h.apply(cfg("false"))
		if got := h.programStates("tend-pool"); !slices.Equal(got, []string{"STOPPED", "STOPPED"}) {
			t.Fatalf("states: %q", got)
		}
		// One started by hand: drift, and the apply stops it.
		h.supervisorctl("start tend-pool:tend-pool_01")
		if p := h.plan(cfg("false")); len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "running" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg("false"))
		if got := h.programStates("tend-pool"); !slices.Equal(got, []string{"STOPPED", "STOPPED"}) {
			t.Fatalf("states: %q", got)
		}
	})
}

// numprocs as an expansion that comes to 0 in supervisord: a group without
// processes, which supervisorctl does not find. Every apply says so, a
// create leaves nothing, and a numprocs of 1 or more works from there.
func TestSupervisorProgramNoProcesses(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("starts supervisord with an environment variable: containers only")
		}
		_, path := supervisorFiles(h, "tend-none")
		h.supervisor("TEND_WORKERS=0")
		cfg := func(numprocs string) *graph.Graph {
			return h.graph(`
supervisor_program "none" {
  name     = "tend-none"
  command  = "sleep infinity"
  settings = { numprocs = "` + numprocs + `", process_name = "%(program_name)s_%(process_num)02d" }
}`)
		}
		none := cfg("%(ENV_TEND_WORKERS)s")
		fails := func() {
			t.Helper()
			err := supervisorApplyErr(h, none)
			if want := `supervisord loaded tend-none with no processes: settings numprocs = "%(ENV_TEND_WORKERS)s" comes to less than 1 there`; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}
		}
		for range 2 {
			fails()
			if h.exists(path) {
				t.Fatal("file left behind")
			}
			// remove finds a group without processes, unlike status.
			if got := h.supervisorctl("remove tend-none"); got != "ERROR: no such process/group: tend-none\n" {
				t.Fatalf("still loaded: %q", got)
			}
		}

		h.apply(cfg("1"))
		h.runningPids("tend-none")
		for range 2 {
			fails()
		}
		h.apply(cfg("2"))
		if got := h.runningPids("tend-none"); len(got) != 2 {
			t.Fatalf("pids: %q", got)
		}

		// Removed after it lost its processes: the group goes too.
		fails()
		h.apply(h.graph(""))
		if got := h.supervisorctl("remove tend-none"); h.exists(path) || got != "ERROR: no such process/group: tend-none\n" {
			t.Fatalf("left behind: %q", got)
		}
	})
}

func TestSupervisorProgramTriggers(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		const log = "/tmp/tend-trigger-log"
		h.fixture("true", "rm -f "+log)
		// Each action has a source on either side of the edge.
		cfg := func(signaled, restarted, signals, restarts, extra string) *graph.Graph {
			return h.graph(`
file "signaled" {
  path    = "/etc/tend-trigger-signaled.conf"
  content = "` + signaled + `"
}

file "restarted" {
  path    = "/etc/tend-trigger-restarted.conf"
  content = "` + restarted + `"
}

file "signals" {
  path     = "/etc/tend-trigger-signals.conf"
  content  = "` + signals + `"
  triggers = supervisor_program.x.signal
}

file "restarts" {
  path     = "/etc/tend-trigger-restarts.conf"
  content  = "` + restarts + `"
  triggers = supervisor_program.x.restart
}

supervisor_program "x" {
  name         = "tend-trigger"
  command      = "sh -c 'trap \"echo usr1 >> ` + log + `\" USR1; trap \"echo hup >> ` + log + `\" HUP; echo start >> ` + log + `; while :; do sleep 0.2; done'"
  signaled_by  = file.signaled
  restarted_by = file.restarted
  ` + extra + `
}`)
		}
		// step applies g and returns what the program logged for it.
		step := func(g *graph.Graph, changes, logged string) {
			t.Helper()
			h.sh("rm -f " + log)
			if got := summary(h.apply(g)); got != changes {
				t.Fatalf("got %s, want %s", got, changes)
			}
			for i := 0; !h.exists(log) && logged != ""; i++ {
				if i == 50 {
					t.Fatalf("after %s the program logged nothing, want %q", changes, logged)
				}
				time.Sleep(100 * time.Millisecond)
			}
			time.Sleep(time.Second) // for one that comes too much
			if got := h.sh("cat " + log + " 2>/dev/null || true"); got != logged {
				t.Fatalf("after %s the program logged %q, want %q", changes, got, logged)
			}
		}
		h.apply(cfg("1", "1", "1", "1", ""))
		pid := h.runningPids("tend-trigger")[0]
		time.Sleep(time.Second) // its handlers are in place

		const x = " supervisor_program.x:trigger"
		step(cfg("2", "1", "1", "1", ""), "file.signaled:update"+x, "hup\n")
		step(cfg("2", "1", "2", "1", ""), "file.signals:update"+x, "hup\n")
		step(cfg("2", "1", "3", "1", `signal = "USR1"`), "file.signals:update"+x, "usr1\n")
		if got := h.runningPids("tend-trigger")[0]; got != pid {
			t.Fatalf("restarted: pid %s, was %s", got, pid)
		}
		step(cfg("2", "2", "3", "1", ""), "file.restarted:update"+x, "start\n")
		step(cfg("2", "2", "3", "2", ""), "file.restarts:update"+x, "start\n")
		if got := h.runningPids("tend-trigger")[0]; got == pid {
			t.Fatal("not restarted")
		}
		// Both in one apply: one restart, and no signal.
		step(cfg("3", "3", "4", "3", ""), "file.signaled:update file.restarted:update file.signals:update file.restarts:update"+x, "start\n")

		// Not running: a trigger does nothing.
		h.apply(cfg("3", "3", "4", "3", "running = false"))
		step(cfg("4", "4", "4", "3", "running = false"), "file.signaled:update file.restarted:update"+x, "")
		if got := h.programStates("tend-trigger"); !slices.Equal(got, []string{"STOPPED"}) {
			t.Fatalf("states: %q", got)
		}
	})
}

// A program's file that was changed by hand and is ignored is in no text diff,
// and stays while the program is started again.
func TestSupervisorProgramIgnoredFile(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		cfg := func(sleep string) *graph.Graph {
			return h.graph(`
supervisor_program "x" {
  name    = "tend-ignfile"
  command = "sleep ` + sleep + `"
  lifecycle {
    ignore_changes = ["config_sha256"]
  }
}`)
		}
		h.apply(cfg("1001"))
		_, file := supervisorFiles(h, "tend-ignfile")
		h.sh("echo '; by hand' >> " + file)
		h.supervisorctl("stop tend-ignfile")
		p := h.apply(cfg("1001"))
		if got := heDiffAttrs(p.Changes[0].Diff); !slices.Equal(got, []string{"running"}) || p.Changes[0].TextDiff != "" {
			t.Errorf("diff %q, text diff:\n%s", got, p.Changes[0].TextDiff)
		}
		if got := h.sh("tail -n 1 " + file); got != "; by hand\n" {
			t.Errorf("file ends with %q", got)
		}
		p = h.apply(cfg("1002"))
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "\n-command=sleep 1001\n+command=sleep 1002\n") || !strings.Contains(d, "\n-; by hand") {
			t.Errorf("text diff:\n%s", d)
		}
		h.apply(h.graph(""))
	})
}

// With running ignored, the processes someone stopped or started stay so
// whatever else changes; those that run are restarted for a change.
func TestSupervisorProgramIgnoredRunning(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		// The file restarts the program, or signals it with hup as extra.
		const hup = "signal"
		cfg := func(conf, sleep, extra string) *graph.Graph {
			argument := "restarted_by"
			if extra == hup {
				argument, extra = "signaled_by", ""
			}
			return h.graph(`
file "conf" {
  path    = "/etc/tend-ignored.conf"
  content = "` + conf + `"
}

supervisor_program "x" {
  name         = "tend-ignored"
  command      = "sleep ` + sleep + `"
  ` + argument + ` = file.conf
  ` + extra + `
  lifecycle {
    ignore_changes = ["running"]
  }
}`)
		}
		const trigger = "file.conf:update supervisor_program.x:trigger"
		const update = "supervisor_program.x:update"
		step := func(g *graph.Graph, changes string, states ...string) {
			t.Helper()
			if got := summary(h.apply(g)); got != changes {
				t.Fatalf("got %q, want %q", got, changes)
			}
			// A process is STARTING for a second. What supervisord still
			// starts by itself shows within another.
			got := h.programStates("tend-ignored")
			for i := 0; i < 30 && slices.Contains(got, "STARTING"); i++ {
				time.Sleep(time.Second)
				got = h.programStates("tend-ignored")
			}
			time.Sleep(time.Second)
			if again := h.programStates("tend-ignored"); !slices.Equal(got, states) || !slices.Equal(again, states) {
				t.Fatalf("after %s: %q, then %q, want %q", changes, got, again, states)
			}
		}
		pid := func() string { return h.runningPids("tend-ignored")[0] }

		step(cfg("1", "1001", ""), "file.conf:create supervisor_program.x:create", "RUNNING")
		h.supervisorctl("stop tend-ignored")
		step(cfg("1", "1001", ""), "", "STOPPED")
		step(cfg("2", "1001", ""), trigger, "STOPPED")
		step(cfg("2", "1002", ""), update, "STOPPED")
		step(cfg("3", "1003", ""), "file.conf:update "+update, "STOPPED")
		step(cfg("4", "1003", hup), trigger, "STOPPED")

		// Started again: it runs the new command, and changes restart it.
		h.supervisorctl("start tend-ignored")
		if got := h.sh("tr '\\0' ' ' < /proc/" + pid() + "/cmdline"); !strings.HasSuffix(got, "sleep 1003 ") {
			t.Fatalf("command: %q", got)
		}
		old := pid()
		step(cfg("5", "1003", ""), trigger, "RUNNING")
		if pid() == old {
			t.Fatal("not restarted")
		}
		step(cfg("5", "1004", ""), update, "RUNNING")

		// running = false in the config stops it; one started by hand runs on.
		step(cfg("5", "1004", "running = false"), update, "STOPPED")
		h.supervisorctl("start tend-ignored")
		step(cfg("5", "1005", "running = false"), update, "RUNNING")
		old = pid()
		step(cfg("6", "1005", "running = false"), trigger, "RUNNING")
		if pid() == old {
			t.Fatal("not restarted")
		}

		// One process of two: each keeps its state, and only the one that
		// runs is restarted.
		two := `settings = { numprocs = 2, process_name = "%(program_name)s_%(process_num)d" }`
		step(cfg("6", "1005", two), update, "RUNNING", "RUNNING")
		h.supervisorctl("stop tend-ignored:tend-ignored_0")
		step(cfg("7", "1005", two), trigger, "STOPPED", "RUNNING")
		step(cfg("7", "1006", two), update, "STOPPED", "RUNNING")
		step(cfg("8", "1007", two), "file.conf:update "+update, "STOPPED", "RUNNING")
	})
}

// An earlier resource of the same apply stops the program, such as for a
// migration, and triggers it: it runs again after, restarted or signalled.
func TestSupervisorProgramStoppedInTheSameApply(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		h.fixture("true", "rm -f /run/tend-migrated-*") // undo removes the last one
		conf, _ := supervisorFiles(h, "")
		cfg := func(version, stop, argument, extra string) *graph.Graph {
			return h.graph(`
exec "migrate" {
  command = "supervisorctl -c ` + conf + ` ` + stop + `; touch /run/tend-migrated-` + version + `"
  creates = "/run/tend-migrated-` + version + `"
  undo    = "rm -f /run/tend-migrated-` + version + `"
}

supervisor_program "x" {
  name         = "tend-migrated"
  command      = "sleep 1001"
  settings     = { numprocs = 2, process_name = "%(program_name)s_%(process_num)d" }
  ` + argument + ` = exec.migrate
  ` + extra + `
}`)
		}
		all, one := "stop tend-migrated:*", "stop tend-migrated:tend-migrated_0"
		h.apply(cfg("1", all, "restarted_by", ""))
		for _, k := range []struct{ version, stop, argument, extra string }{
			{"2", all, "restarted_by", ""},
			{"3", one, "restarted_by", ""},
			{"4", all, "signaled_by", `signal = "CONT"`},
			{"5", one, "signaled_by", `signal = "CONT"`},
			{"6", "stop tend-migrated:*; supervisorctl -c " + conf + " remove tend-migrated", "restarted_by", ""},
		} {
			if got := summary(h.apply(cfg(k.version, k.stop, k.argument, k.extra))); got != "exec.migrate:update supervisor_program.x:trigger" {
				t.Fatalf("%s: got %q", k.version, got)
			}
			if got := h.runningPids("tend-migrated"); len(got) != 2 {
				t.Fatalf("%s: pids %q", k.version, got)
			}
		}
		h.apply(cfg("7", all, "restarted_by", "lifecycle {\nignore_changes = [\"running\"]\n}"))
		if got := h.programStates("tend-migrated"); !slices.Equal(got, []string{"STOPPED", "STOPPED"}) {
			t.Fatalf("states with running ignored: %q", got)
		}
	})
}

// With running ignored, a program that a bad file or command brought down was
// not stopped by anyone: it runs again once that is corrected.
func TestSupervisorProgramIgnoredCrash(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		cfg := func(conf, command string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-crash.conf"
  content = "` + conf + `"
}

supervisor_program "x" {
  name         = "tend-crash"
  command      = "` + command + `"
  settings     = { startretries = 0 }
  restarted_by = file.conf
  lifecycle {
    ignore_changes = ["running"]
  }
}`)
		}
		crashed := func() {
			t.Helper()
			for i := 0; !slices.Equal(h.programStates("tend-crash"), []string{"FATAL"}); i++ {
				if i == 30 {
					t.Fatalf("states: %q", h.programStates("tend-crash"))
				}
				time.Sleep(time.Second)
			}
		}
		h.apply(cfg("1001", "sleep 1001"))
		h.runningPids("tend-crash")

		// The command, then the file it reads.
		supervisorApplyErr(h, cfg("1001", "/nonexistent/sleep 1002")) // may see the crash, or not
		crashed()
		script := "sh -c 'exec sleep $(cat /etc/tend-crash.conf)'"
		h.apply(cfg("1001", script))
		h.runningPids("tend-crash")
		supervisorApplyErr(h, cfg("nonsense", script))
		crashed()
		if got := summary(h.apply(cfg("1003", script))); got != "file.conf:update supervisor_program.x:trigger" {
			t.Fatalf("got %q", got)
		}
		h.runningPids("tend-crash")
	})
}

// With running ignored, a failed apply that left the program without
// processes does not count as someone stopping it.
func TestSupervisorProgramIgnoredNoProcesses(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("starts supervisord with an environment variable: containers only")
		}
		h.supervisor("TEND_WORKERS=0")
		cfg := func(numprocs string) *graph.Graph {
			return h.graph(`
supervisor_program "x" {
  name     = "tend-none"
  command  = "sleep infinity"
  settings = { numprocs = "` + numprocs + `", process_name = "%(program_name)s_%(process_num)d" }
  lifecycle {
    ignore_changes = ["running"]
  }
}`)
		}
		h.apply(cfg("1"))
		h.runningPids("tend-none")
		if err := supervisorApplyErr(h, cfg("%(ENV_TEND_WORKERS)s")); err == nil {
			t.Fatal("applied")
		}
		h.apply(cfg("2"))
		if got := h.runningPids("tend-none"); len(got) != 2 {
			t.Fatalf("pids: %q", got)
		}
	})
}

func TestSupervisorProgramRejectsConfig(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, _ := supervisorFiles(h, "")
		ctl := "supervisorctl -c " + conf + " "
		other := `
supervisor_program "other" {
  name    = "tend-other"
  command = "sleep infinity"
}`
		h.apply(h.graph(other))
		pid := h.runningPids("tend-other")[0]
		unchanged := func() {
			t.Helper()
			if got := h.runningPids("tend-other"); !slices.Equal(got, []string{pid}) {
				t.Fatalf("the other program changed: %q, was %s", got, pid)
			}
		}
		// absent says the program has no file, and supervisord no group.
		absent := func(name string) {
			t.Helper()
			if _, path := supervisorFiles(h, name); h.exists(path) {
				t.Fatalf("%s is left behind", path)
			}
			if got := h.supervisorctl("status " + name + ":*"); got != name+": ERROR (no such group)\n" {
				t.Fatalf("%s is loaded: %q", name, got)
			}
		}

		// supervisord rejects a user that does not exist: nothing is left.
		err := supervisorApplyErr(h, h.graph(other+`
supervisor_program "bad" {
  name     = "tend-bad"
  command  = "sleep infinity"
  settings = { user = "tend-nosuch" }
}`))
		if err == nil || !strings.Contains(err.Error(), "Invalid user name tend-nosuch") {
			t.Fatalf("got %v", err)
		}
		absent("tend-bad")
		unchanged()

		// A section of the name in another file: refused before anything is
		// written.
		_, dup := supervisorFiles(h, "tend-dupx")
		h.fixture("printf '[program:tend-dup]\\ncommand=sleep 1\\nautostart=false\\n' > "+dup, "rm -f "+dup+"; "+ctl+"update tend-dup || true")
		err = supervisorApplyErr(h, h.graph(other+`
supervisor_program "dup" {
  name    = "tend-dup"
  command = "sleep infinity"
}`))
		if want := dup + " also defines [program:tend-dup]; supervisor would merge them: remove it there"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if _, path := supervisorFiles(h, "tend-dup"); h.exists(path) {
			t.Fatalf("%s written", path)
		}
		h.sh("rm -f " + dup)

		// A program that another file's [group:x] lists: supervisord loads it
		// in that group alone, so tend takes its file back.
		_, group := supervisorFiles(h, "tend-grouped")
		h.fixture("printf '[group:tend-grouped]\\nprograms=tend-member\\n' > "+group, "rm -f "+group+"; "+ctl+"update tend-grouped || true")
		err = supervisorApplyErr(h, h.graph(other+`
supervisor_program "member" {
  name    = "tend-member"
  command = "sleep infinity"
}`))
		if want := "supervisord has no group tend-member: a [group:x] section in another file lists it in its programs; remove it there"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		absent("tend-member")
		unchanged()
		h.sh("rm -f " + group)

		// Another file supervisord rejects fails every update: the new
		// program is rolled back, and the host is as it was.
		_, broken := supervisorFiles(h, "tend-broken")
		h.fixture("printf '[program:tend-broken]\\ncommand=sleep 1\\nnumprocs=two\\n' > "+broken, "rm -f "+broken)
		err = supervisorApplyErr(h, h.graph(other+`
supervisor_program "new" {
  name    = "tend-new"
  command = "sleep infinity"
}`))
		if err == nil || !strings.Contains(err.Error(), "supervisord rejects its configuration") || !strings.Contains(err.Error(), broken) {
			t.Fatalf("got %v", err)
		}
		absent("tend-new")
		if got := h.supervisorctl("status tend-broken:*"); got != "tend-broken: ERROR (no such group)\n" {
			t.Fatalf("tend-broken is loaded: %q", got)
		}
		unchanged()
		h.sh("rm -f " + broken)
		if p := h.plan(h.graph(other)); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		// A program that was there, whose command cannot start: the file tend
		// writes is the one found, so update leaves it stopped, and start
		// fails. It stays, for the next apply to adopt.
		const nocmd = "[program:tend-nocmd]\ncommand=/nonexistent/tend-cmd\nautostart=true\n"
		_, path := supervisorFiles(h, "tend-nocmd")
		h.fixture("printf %s "+quote(nocmd)+" > "+path+" && "+ctl+"update tend-nocmd && "+ctl+"stop tend-nocmd",
			"rm -f "+path+"; "+ctl+"update tend-nocmd || true")
		g := h.graph(other + `
supervisor_program "nocmd" {
  name    = "tend-nocmd"
  command = "/nonexistent/tend-cmd"
}`)
		for range 2 {
			if got := summary(h.plan(g)); got != "supervisor_program.nocmd:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			if err := supervisorApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "tend-nocmd: ERROR (no such file)") {
				t.Fatalf("got %v", err)
			}
			if got := h.sh("cat " + path); got != nocmd {
				t.Fatalf("file: %q", got)
			}
		}

		// supervisord rejects what tend makes of a program that was there: it
		// is as it was, a link here, and still runs.
		_, link := supervisorFiles(h, "tend-linked")
		h.fixture("mkdir -p /srv && printf '[program:tend-linked]\\ncommand=sleep 1000\\n' > /srv/tend-linked.conf && ln -s /srv/tend-linked.conf "+link+" && "+ctl+"update tend-linked",
			"rm -f "+link+" /srv/tend-linked.conf; "+ctl+"update tend-linked || true")
		linked := h.runningPids("tend-linked")
		err = supervisorApplyErr(h, h.graph(other+`
supervisor_program "linked" {
  name     = "tend-linked"
  command  = "sleep 2000"
  settings = { user = "tend-nosuch" }
}`))
		if err == nil || !strings.Contains(err.Error(), "Invalid user name tend-nosuch") {
			t.Fatalf("got %v", err)
		}
		if got := h.sh("readlink " + link); got != "/srv/tend-linked.conf\n" {
			t.Fatalf("link: %q", got)
		}
		if got := h.runningPids("tend-linked"); !slices.Equal(got, linked) {
			t.Fatalf("the linked program changed: %q, was %q", got, linked)
		}
		unchanged()
	})
}

func TestSupervisorProgramNeedsSupervisord(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("installs supervisor and stops supervisord: containers only")
		}
		_, path := supervisorFiles(h, "tend-sleep")
		g := h.graph(`
supervisor_program "sleep" {
  name    = "tend-sleep"
  command = "sleep infinity"
}`)
		// Without supervisor, the plan works, and the apply says what is
		// missing, writing nothing.
		if got := summary(h.plan(g)); got != "supervisor_program.sleep:create" {
			t.Fatalf("got %s", got)
		}
		err := supervisorApplyErr(h, g)
		if err == nil || !strings.Contains(err.Error(), "supervisor is not installed: install it first, with an apt_package or dnf_package in depends_on") {
			t.Fatalf("got %v", err)
		}
		if h.exists(path) {
			t.Fatal("file written")
		}

		// Installed, with supervisord stopped.
		if h.family == "rhel" && h.os.ID != "fedora" {
			h.install("epel-release")
		}
		h.install("supervisor")
		h.supervisorShutdown()
		if got := summary(h.plan(g)); got != "supervisor_program.sleep:create" {
			t.Fatalf("got %s", got)
		}
		err = supervisorApplyErr(h, g)
		if err == nil || !strings.Contains(err.Error(), `supervisord is not running: add systemd_service "supervisor" (Debian family) or "supervisord" (RHEL family) to depends_on`) {
			t.Fatalf("got %v", err)
		}
		if h.exists(path) {
			t.Fatal("file written")
		}

		// supervisord runs, but the program's directory is gone: the apply
		// says so, creating nothing.
		h.supervisor()
		dir := filepath.Dir(path)
		h.sh("mv " + dir + " " + dir + ".tend-moved")
		err = supervisorApplyErr(h, g)
		if want := "the parent directory of " + path + " does not exist: create it first, with a directory resource in depends_on"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if h.exists(dir) {
			t.Fatalf("%s created", dir)
		}
		h.sh("mv " + dir + ".tend-moved " + dir)

		// Created, then supervisord stops: plans still work, and removing
		// the program deletes its file, which its next start does not load.
		h.apply(g)
		h.supervisorShutdown()
		if p := h.plan(g); len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "running" {
			t.Fatalf("plan while supervisord is down: %+v", p)
		}
		if got := summary(h.apply(h.graph(""))); got != "supervisor_program.sleep:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(path) {
			t.Fatal("file left behind")
		}

		// So does removing it once supervisor is gone.
		h.supervisor()
		h.apply(g)
		h.supervisorShutdown()
		if h.family == "debian" {
			h.sh("dpkg --remove supervisor")
		} else {
			h.sh("rpm -e supervisor")
		}
		if !h.exists(path) {
			t.Fatal("supervisor's package took the file")
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file left behind")
		}
	})
}

func TestSupervisorProgramSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.supervisor()
		_, path := supervisorFiles(h, "tend-sleep")
		g := h.graph(`
supervisor_program "sleep" {
  name    = "tend-sleep"
  command = "sleep infinity"
}`)
		h.apply(g)
		pid := h.runningPids("tend-sleep")[0]

		h.reboot()
		if got := h.runningPids("tend-sleep")[0]; got == pid {
			t.Fatalf("pid %s after a reboot", got)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after the reboot: %+v", p)
		}

		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file left behind")
		}
	})
}

// An adopted file that defines no program, commented out or a link to a
// file not deployed yet, is taken over and deleted as any other.
func TestSupervisorProgramAdoptedWithoutProgram(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		_, empty := supervisorFiles(h, "tend-empty")
		_, dangling := supervisorFiles(h, "tend-dangle")
		h.fixture("printf '; disabled for now\\n' > "+empty+" && ln -s /srv/tend-not-deployed.conf "+dangling,
			"rm -f "+empty+" "+dangling)
		g := h.graph(`
supervisor_program "empty" {
  name    = "tend-empty"
  command = "sleep infinity"
}

supervisor_program "dangle" {
  name    = "tend-dangle"
  command = "sleep infinity"
}`)
		if got := attrSorted(summary(h.apply(g))); got != "supervisor_program.dangle:create(adopt) supervisor_program.empty:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.runningPids("tend-empty")
		h.runningPids("tend-dangle")
		gone := removed("supervisor_program.dangle", "delete") + removed("supervisor_program.empty", "delete")
		if got := attrSorted(summary(h.apply(h.graph(gone)))); got != "supervisor_program.dangle:delete supervisor_program.empty:delete" {
			t.Fatalf("got %s", got)
		}
		h.sh("test ! -e " + empty + " && test ! -L " + dangling + " && test ! -e " + dangling + " && test ! -e /srv/tend-not-deployed.conf")
		for _, name := range []string{"tend-empty", "tend-dangle"} {
			if got := h.supervisorctl("status " + name + ":*"); got != name+": ERROR (no such group)\n" {
				t.Fatalf("%s is loaded: %q", name, got)
			}
		}
	})
}

// Another program's file supervisord rejects fails every reread: tend
// still starts a program stopped by hand, and removes programs, created or
// adopted, since none of that needs a reread.
func TestSupervisorProgramOtherFileBroken(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, path := supervisorFiles(h, "tend-brk")
		_, adopted := supervisorFiles(h, "tend-brkadopt")
		_, broken := supervisorFiles(h, "tend-broken")
		ctl := "supervisorctl -c " + conf + " "
		const original = "[program:tend-brkadopt]\ncommand=sleep 1000\n"
		h.fixture("printf %s "+quote(original)+" > "+adopted+" && "+ctl+"update tend-brkadopt && "+ctl+"stop tend-brkadopt",
			"rm -f "+adopted+"; "+ctl+"update tend-brkadopt || true")
		g := h.graph(`
supervisor_program "b" {
  name    = "tend-brk"
  command = "sleep infinity"
}

supervisor_program "a" {
  name    = "tend-brkadopt"
  command = "sleep 2000"
}`)
		h.apply(g)
		h.fixture("printf '[program:tend-broken]\\ncommand=sleep 1\\nnumprocs=two\\n' > "+broken, "rm -f "+broken)
		if out := h.supervisorctl("reread"); !strings.Contains(out, "invalid literal") {
			t.Fatalf("reread: %q", out)
		}

		// Stopped by hand: the apply starts it.
		h.supervisorctl("stop tend-brk")
		if got := summary(h.plan(g)); got != "supervisor_program.b:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		h.runningPids("tend-brk")

		// Removed: both are unloaded and their files gone.
		h.apply(h.graph(removed("supervisor_program.a", "delete")))
		if h.exists(path) || h.exists(adopted) {
			t.Fatal("file left behind")
		}
		for _, name := range []string{"tend-brk", "tend-brkadopt"} {
			if got := h.supervisorctl("status " + name + ":*"); got != name+": ERROR (no such group)\n" {
				t.Fatalf("%s is loaded: %q", name, got)
			}
		}
		h.sh("rm -f " + broken)
	})
}

// A trigger leaves alone the processes the same apply started: an update
// that restarts the program is not followed by a second restart, nor by a
// signal the new process may not handle yet; a process that was running
// still gets it.
func TestSupervisorProgramTriggerAfterUpdate(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		const starts, hups = "/var/tmp/tend-trup-starts", "/var/tmp/tend-trup-hup"
		h.fixture("true", "rm -f /etc/tend-trup.conf "+starts+" "+hups)
		cfg := func(content, program string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-trup.conf"
  content = "` + content + `"
}

supervisor_program "x" {
  name = "tend-trup"
` + program + `
}`)
		}

		// A restart trigger: the command runs once for the update.
		restart := func(v string) string {
			return `  restarted_by = file.conf
  command     = "sh -c 'echo start >> ` + starts + `; exec sleep infinity'"
  environment = { V = "` + v + `" }`
		}
		h.apply(cfg("one", restart("1")))
		h.runningPids("tend-trup")
		if got := summary(h.apply(cfg("two", restart("2")))); got != "file.conf:update supervisor_program.x:update" {
			t.Fatalf("got %s", got)
		}
		h.runningPids("tend-trup")
		if got := h.sh("wc -l < " + starts); strings.TrimSpace(got) != "2" {
			t.Fatalf("started %s times, want 2: restarted twice", strings.TrimSpace(got))
		}

		// A signal trigger, to a command that handles HUP only after 2 s:
		// the restarted process gets no HUP, which would end it.
		signal := func(v string) string {
			return `  signaled_by    = file.conf
  command        = "sh -c 'sleep 2; trap \"\" HUP; while :; do sleep 0.2; done'"
  environment    = { V = "` + v + `" }
  settings       = { startsecs = 0, autorestart = false }`
		}
		h.apply(cfg("two", signal("1")))
		h.runningPids("tend-trup")
		time.Sleep(3 * time.Second) // the handler is in place
		if got := summary(h.apply(cfg("three", signal("2")))); got != "file.conf:update supervisor_program.x:update" {
			t.Fatalf("got %s", got)
		}
		time.Sleep(3 * time.Second)
		if got := h.programStates("tend-trup"); !slices.Equal(got, []string{"RUNNING"}) {
			t.Fatalf("after an update with a signal trigger: %q", got)
		}

		// Two processes, one stopped by hand: the apply starts it, and only
		// the other gets the signal.
		pool := `  signaled_by    = file.conf
  command        = "sh -c 'trap \"echo %(process_num)d >> ` + hups + `\" HUP; while :; do sleep 0.2; done'"
  settings       = { numprocs = 2, process_name = "%(program_name)s_%(process_num)d" }`
		h.apply(cfg("three", pool))
		h.runningPids("tend-trup")
		h.supervisorctl("stop tend-trup:tend-trup_0")
		if got := summary(h.plan(cfg("four", pool))); got != "file.conf:update supervisor_program.x:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(cfg("four", pool))
		if got := h.runningPids("tend-trup"); len(got) != 2 {
			t.Fatalf("pids: %q", got)
		}
		for i := 0; !h.exists(hups); i++ {
			if i == 50 {
				t.Fatal("no process got SIGHUP")
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(time.Second)
		if got := h.sh("cat " + hups); got != "1\n" {
			t.Fatalf("signalled: %q, want process 1 alone", got)
		}
	})
}

// Names as supervisor reads them: the longest name tend takes fits in the
// names of the files made from it, the program's and its log files; a
// header with spaces around the name, such as [program: x], is the same
// program to supervisor: adopted in the program's own file, refused in
// another.
func TestSupervisorProgramNames(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, path := supervisorFiles(h, "tend-spaced")
		ctl := "supervisorctl -c " + conf + " "
		cfg := func(name, command string) *graph.Graph {
			return h.graph(`
supervisor_program "p" {
  name    = "` + name + `"
  command = "` + command + `"
}`)
		}
		cmdline := func(name string) string {
			t.Helper()
			return h.sh("tr '\\0' ' ' < /proc/" + h.runningPids(name)[0] + "/cmdline")
		}

		long := "tend-" + strings.Repeat("x", 195)
		_, longPath := supervisorFiles(h, long)
		h.apply(cfg(long, "sleep infinity"))
		h.runningPids(long)
		h.apply(h.graph(""))
		if h.exists(longPath) || h.programStates(long) != nil {
			t.Fatal("the long-named program is left behind")
		}

		// The program's own file, its header spaced: adopted, and deleted.
		const original = "[program: tend-spaced ]\ncommand=sleep 1000\n"
		h.fixture("printf %s "+quote(original)+" > "+path+" && "+ctl+"update tend-spaced",
			"rm -f "+path+"; "+ctl+"update tend-spaced || true")
		if got := cmdline("tend-spaced"); !strings.HasSuffix(got, "sleep 1000 ") {
			t.Fatalf("original: %q", got)
		}
		if got := summary(h.apply(cfg("tend-spaced", "sleep 2000"))); got != "supervisor_program.p:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := cmdline("tend-spaced"); !strings.HasSuffix(got, "sleep 2000 ") {
			t.Fatalf("tend's: %q", got)
		}
		h.apply(h.graph(removed("supervisor_program.p", "delete")))
		if h.exists(path) || h.programStates("tend-spaced") != nil {
			t.Fatal("the program is left behind")
		}

		// Another file's: refused before anything is written, though
		// supervisord runs the other file's command.
		_, other := supervisorFiles(h, "aa-tend-spaced2")
		_, path2 := supervisorFiles(h, "tend-spaced2")
		h.fixture("printf '[program: tend-spaced2]\\ncommand=sleep 111\\n' > "+other+" && "+ctl+"update tend-spaced2",
			"rm -f "+other+"; "+ctl+"update tend-spaced2 || true")
		h.runningPids("tend-spaced2")
		err := supervisorApplyErr(h, cfg("tend-spaced2", "sleep 222"))
		if want := other + " also defines [program: tend-spaced2]; supervisor would merge them: remove it there"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if h.exists(path2) {
			t.Fatalf("%s written", path2)
		}
	})
}

// What a person added to the program's file, another program here, is not
// tend's to delete: the removal fails and says so, and goes through once it
// moved to a file of its own.
func TestSupervisorProgramFileHoldsAnother(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, path := supervisorFiles(h, "tend-main")
		_, helper := supervisorFiles(h, "tend-helper")
		ctl := "supervisorctl -c " + conf + " "
		h.apply(h.graph(`
supervisor_program "main" {
  name    = "tend-main"
  command = "sleep infinity"
}`))
		h.fixture("printf '[program:tend-helper]\\ncommand=sleep 1000\\n' >> "+path+" && "+ctl+"update tend-helper",
			"rm -f "+helper+"; "+ctl+"update tend-helper || true")
		pids := append(h.runningPids("tend-main"), h.runningPids("tend-helper")...)
		file := h.sh("cat " + path)

		err := supervisorApplyErr(h, h.graph(""))
		if want := path + " also defines [program:tend-helper]: move it to a file of its own first"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if got := h.sh("cat " + path); got != file {
			t.Fatalf("file: %q, was %q", got, file)
		}
		if got := append(h.runningPids("tend-main"), h.runningPids("tend-helper")...); !slices.Equal(got, pids) {
			t.Fatalf("pids: %q, were %q", got, pids)
		}

		h.sh("sed -n '/tend-helper/,$p' " + path + " > " + helper + " && sed -i '/tend-helper/,$d' " + path)
		h.apply(h.graph(""))
		if h.exists(path) || h.programStates("tend-main") != nil {
			t.Fatal("the program is left behind")
		}
		if got := h.runningPids("tend-helper"); !slices.Equal(got, pids[1:]) {
			t.Fatalf("tend-helper: %q, was %q", got, pids[1:])
		}
	})
}

// A renamed program that was adopted needs a decision about the old one,
// which lifecycle makes: forgotten, it keeps running beside the new one;
// deleted, it goes. One deleted by hand and made again is tend's, and needs
// none.
func TestSupervisorProgramAdoptedReplaced(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, a := supervisorFiles(h, "tend-ren-a")
		_, b := supervisorFiles(h, "tend-ren-b")
		_, c := supervisorFiles(h, "tend-ren-c")
		ctl := "supervisorctl -c " + conf + " "
		h.fixture("printf '[program:tend-ren-a]\\ncommand=sleep 1000\\n' > "+a+" && printf '[program:tend-ren-b]\\ncommand=sleep 1000\\n' > "+b+" && "+ctl+"update",
			"rm -f "+a+" "+b+" "+c+"; "+ctl+"update || true")
		cfg := func(name, onRemove string) *graph.Graph {
			src := `
supervisor_program "x" {
  name    = "` + name + `"
  command = "sleep infinity"
`
			if onRemove != "" {
				src += `  lifecycle {
    on_remove = "` + onRemove + `"
  }
`
			}
			return h.graph(src + "}")
		}
		if got := summary(h.apply(cfg("tend-ren-a", ""))); got != "supervisor_program.x:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(cfg("tend-ren-b", ""), "supervisor_program.x")
		if got := summary(h.apply(cfg("tend-ren-b", "forget"))); got != "supervisor_program.x:replace(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.runningPids("tend-ren-a")
		h.runningPids("tend-ren-b")
		if !h.exists(a) {
			t.Fatal("the forgotten program's file is gone")
		}
		if got := summary(h.apply(cfg("tend-ren-c", "delete"))); got != "supervisor_program.x:replace" {
			t.Fatalf("got %s", got)
		}
		h.runningPids("tend-ren-c")
		if h.exists(b) || h.programStates("tend-ren-b") != nil {
			t.Fatal("the replaced program is left behind")
		}

		if got := summary(h.apply(cfg("tend-ren-a", "delete"))); got != "supervisor_program.x:replace(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("rm " + a + " && " + ctl + "update tend-ren-a")
		if got := summary(h.apply(cfg("tend-ren-a", ""))); got != "supervisor_program.x:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(a) || h.programStates("tend-ren-a") != nil {
			t.Fatal("the program is left behind")
		}
	})
}

// A program a person listed in a [group:x] is not deleted: supervisord
// would keep it running in the group, and reject its configuration at its
// next start.
func TestSupervisorProgramInAGroup(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		conf, path := supervisorFiles(h, "tend-main")
		_, group := supervisorFiles(h, "tend-grouped")
		ctl := "supervisorctl -c " + conf + " "
		h.apply(h.graph(`
supervisor_program "main" {
  name    = "tend-main"
  command = "sleep infinity"
}`))
		h.fixture("printf '[group:tend-grouped]\\nprograms=tend-main\\n' > "+group+" && "+ctl+"update",
			"rm -f "+group+"; "+ctl+"update || true")

		err := supervisorApplyErr(h, h.graph(""))
		if want := group + " lists tend-main in the programs of [group:tend-grouped]: remove it there first"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if !h.exists(path) {
			t.Fatal("file deleted")
		}
		if out := h.supervisorctl("reread"); strings.Contains(out, "ERROR") {
			t.Fatalf("reread: %q", out)
		}

		h.sh("rm " + group + " && " + ctl + "update")
		h.apply(h.graph(""))
		if h.exists(path) || h.programStates("tend-main") != nil {
			t.Fatal("the program is left behind")
		}
	})
}

// h.daemon's undo puts the unit back as it was, enabled or not, running or
// not: the Debian family's supervisor package leaves its unit enabled and
// running, the RHEL family's neither.
func TestSupervisorProgramDaemonUndo(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.family == "rhel" && h.os.ID != "fedora" {
			h.install("epel-release")
		}
		h.install("supervisor")
		unit := "supervisord"
		if h.family == "debian" {
			unit = "supervisor"
		}
		state := func() string {
			t.Helper()
			return h.sh("systemctl is-enabled " + unit + "; systemctl is-active " + unit + "; true")
		}
		// The unit as the test found it, put back at its end.
		restore := "systemctl disable " + unit
		if h.root("systemctl -q is-enabled "+unit).Run() == nil {
			restore = "systemctl enable " + unit
		}
		if h.root("systemctl -q is-active "+unit).Run() == nil {
			restore += " && systemctl start " + unit
		} else {
			restore += " && systemctl stop " + unit
		}
		h.fixture("true", restore)

		for _, before := range []string{"enable --now", "disable --now"} {
			h.sh("systemctl " + before + " " + unit)
			want := state()
			n := len(h.undo)
			h.daemon(unit, "")
			if got := state(); got != "enabled\nactive\n" {
				t.Fatalf("after h.daemon: %q", got)
			}
			undo := slices.Clone(h.undo[n:])
			h.undo = h.undo[:n]
			for _, cmd := range slices.Backward(undo) {
				h.sh(cmd)
			}
			if got := state(); got != want {
				t.Errorf("systemctl %s, then h.daemon and its undo %q: %q, want %q", before, undo, got, want)
			}
		}
	})
}
