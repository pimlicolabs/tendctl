package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// uvPythonUvOf installs Astral's uv as uv_python's doc recommends: the
// release archive of version, unpacked outside /opt/uv, linked into
// /usr/local/bin.
func uvPythonUvOf(version, sha256 string) string {
	return `
download "uv" {
  url    = "https://github.com/astral-sh/uv/releases/download/` + version + `/uv-x86_64-unknown-linux-gnu.tar.gz"
  path   = "/var/cache/uv-` + version + `.tar.gz"
  sha256 = "` + sha256 + `"
}
archive "uv" {
  path             = "/opt/uv-` + version + `"
  source           = download.uv.path
  sha256           = download.uv.sha256
  strip_components = 1
}
symlink "uv" {
  path       = "/usr/local/bin/uv"
  target     = "/opt/uv-` + version + `/uv"
  depends_on = [archive.uv]
}
`
}

// uvPythonUv is uv 0.14.0, the newest the tests know.
var uvPythonUv = uvPythonUvOf("0.14.0", "5ef099434875a9c9178db4c6d058b829f9b0619aaf9258ee38dec848acc216b9")

// uvPythonCmd is every user's python3.12.
const uvPythonCmd = "/usr/local/bin/python3.12"

// uvCertificates installs CA certificates, which tend's download of uv
// needs: the ubuntu and debian images have none.
func uvCertificates(h *host) {
	h.t.Helper()
	if h.family == "debian" && !h.exists("/etc/ssl/certs/ca-certificates.crt") {
		h.install("ca-certificates")
	}
}

// uvPythonPrepare readies h for a test of uv_python: CA certificates
// (uvCertificates), and on a shared host the removal, once the test is done, of what uv
// keeps at a removal (/opt/uv/python with its lock and temp files) and of
// a command a failed test may leave.
func uvPythonPrepare(h *host) {
	h.t.Helper()
	if h.mac {
		h.macTool("uv", "uv")
		return
	}
	uvCertificates(h)
	h.fixture("true", "rm -rf /opt/uv /root/.cache/uv "+uvPythonCmd)
}

// uvPythonRun is the version a Python command prints, run as user in a
// login shell, through its standard library.
func uvPythonRun(h *host, user, cmd string) string {
	h.t.Helper()
	return strings.TrimSpace(h.as(user, cmd+` -c 'import platform; print(platform.python_version())'`))
}

// uvPythonDir is where uv keeps the Pythons of s, and uvPythonTools its tools.
func uvPythonDir(s langScope) string   { return uvShare(s) + "/python" }
func uvPythonTools(s langScope) string { return uvShare(s) + "/tools" }

func uvShare(s langScope) string {
	if s.user == "" {
		return "/opt/uv"
	}
	return s.prefix + "/share/uv"
}

// uvPythonRelease is the directory of a release in s, or of uv's link for a
// minor version.
func uvPythonRelease(s langScope, version string) string {
	platform := "linux-x86_64-gnu"
	if s.h.mac {
		platform = "macos-aarch64-none"
	}
	return uvPythonDir(s) + "/cpython-" + version + "-" + platform
}

// uvPythonBy runs Astral's uv by hand on the Pythons and tools of s.
func uvPythonBy(s langScope, args string) string {
	s.h.t.Helper()
	if s.user != "" {
		return s.run(uvProgram(s.h) + " --no-progress --no-cache " + args + " 2>&1")
	}
	return s.h.sh("cd /root && UV_PYTHON_INSTALL_DIR=/opt/uv/python UV_PYTHON_BIN_DIR=/usr/local/bin UV_TOOL_DIR=/opt/uv/tools UV_TOOL_BIN_DIR=/usr/local/bin /usr/local/bin/uv --no-progress --no-cache " + args + " 2>&1")
}

// uvPythonOwn is the version the python3.12 of s prints, run as root or the
// user, through its standard library.
func uvPythonOwn(s langScope) string {
	s.h.t.Helper()
	return strings.TrimSpace(s.run(s.bin + `/python3.12 -c 'import platform; print(platform.python_version())'`))
}

// uvPythonReleases lists the 3.12 releases uv has for s, one version a
// line, in version order.
func uvPythonReleases(s langScope) string {
	s.h.t.Helper()
	return s.h.sh("ls -1 " + uvPythonDir(s) + " 2>/dev/null | sed -n 's/^cpython-\\(3\\.12\\.[0-9]*\\)-[a-z]*-[a-z0-9_]*-[a-z]*$/\\1/p' | sort -V")
}

// uvPythonPresent reports whether anything is at path, a dangling link
// included.
func uvPythonPresent(h *host, path string) bool {
	return h.root("test -e "+path+" || test -L "+path).Run() == nil
}

// uvPythonApplyErr plans and applies g, and returns the apply's error.
func uvPythonApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// uvPythonApplyLogs applies g as h.apply does, and returns the messages
// resources logged.
func uvPythonApplyLogs(h *host, g *graph.Graph) []string {
	h.t.Helper()
	var logs []string
	if _, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Message)
		}
	}); err != nil {
		h.t.Fatal(err)
	}
	if again := h.plan(g); !again.Empty() || again.HasDrift() {
		h.t.Fatalf("not converged after apply: %+v", again)
	}
	return logs
}

// uvPythonLogged fails the test unless one of logs is want.
func uvPythonLogged(t *testing.T, logs []string, want string) {
	t.Helper()
	if !slices.Contains(logs, want) {
		t.Fatalf("logs %q, want %q", logs, want)
	}
}

// uvPythonDrift checks that p shows the Python at address changed by hand,
// its version now now, and an update.
func uvPythonDrift(t *testing.T, p *engine.Plan, address, now string) {
	t.Helper()
	if len(p.Drift) != 1 || p.Drift[0].Address != address || summary(p) != address+":update" {
		t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
	}
	if d := p.Drift[0].Diff; len(d) != 1 || d[0].Attr != "version" || d[0].New != now {
		t.Fatalf("drift of version: %+v, want %q", d, now)
	}
}

// uvPythonOf is a config of the Python version for s, after uv and config.
func uvPythonOf(s langScope, uv, config, version string) *graph.Graph {
	s.h.t.Helper()
	return uvGraph(s.h, uv, config+`
uv_python "py" {
  version    = "`+version+`"`+s.attr()+`
  depends_on = [symlink.uv]
}`)
}

// TestUvPythonLifecycle: every user's Python, pinned, moved, drifted and
// unpinned, then removed.
func TestUvPythonLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		// Any other user runs every user's Python too.
		runner := "tend-tester"
		if !h.mac {
			h.user(runner)
		}
		s := mainScope(h)
		cmd := s.bin + "/python3.12"
		h.apply(uvGraph(h, uvPythonUv, ""))
		cfg := func(version string) *graph.Graph { return uvPythonOf(s, uvPythonUv, "", version) }
		release := uvPythonRelease(s, "3.12.%s") + "/bin/python3.12"
		if got := summary(h.apply(cfg("3.12.4"))); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonRun(h, runner, cmd); got != "3.12.4" {
			t.Fatalf("the user runs %q", got)
		}
		if got := h.sh("readlink " + cmd); got != strings.Replace(release, "%s", "4", 1)+"\n" {
			t.Fatalf("link: %q", got)
		}
		if got := uvPythonReleases(s); got != "3.12.4\n" {
			t.Fatalf("releases: %q", got)
		}
		// Nothing in root's own directories: no cache, no command.
		for _, p := range []string{"/.cache/uv", "/.local/share/uv", "/.local/bin/python3.12"} {
			if p = h.home("root") + p; uvPythonPresent(h, p) {
				t.Fatalf("%s is there", p)
			}
		}

		// A command removed by hand is drift, and the apply links it again.
		h.sh("rm " + cmd)
		uvPythonDrift(t, h.plan(cfg("3.12.4")), "uv_python.py", cmd+" is missing")
		h.apply(cfg("3.12.4"))
		if got := h.sh("readlink " + cmd); got != strings.Replace(release, "%s", "4", 1)+"\n" {
			t.Fatalf("link: %q", got)
		}

		// Another release: an update, which uninstalls the one before.
		p := h.apply(cfg("3.12.5"))
		if got := summary(p); got != "uv_python.py:update" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].New != "3.12.5" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if got := uvPythonReleases(s); got != "3.12.5\n" {
			t.Fatalf("releases: %q", got)
		}
		if got := uvPythonRun(h, runner, cmd); got != "3.12.5" {
			t.Fatalf("the user runs %q", got)
		}

		// A release installed and linked by hand is drift; the apply links
		// the pinned one again and uninstalls the other.
		uvPythonBy(s, "python install --force 3.12.4")
		uvPythonDrift(t, h.plan(cfg("3.12.5")), "uv_python.py", "3.12.4")
		h.apply(cfg("3.12.5"))
		if got := uvPythonReleases(s); got != "3.12.5\n" {
			t.Fatalf("releases: %q", got)
		}
		if got := uvPythonRun(h, runner, cmd); got != "3.12.5" {
			t.Fatalf("the user runs %q", got)
		}

		// Any 3.12 release will do for "3.12": no change, and uv python
		// upgrade is no drift.
		if got := summary(h.apply(cfg("3.12"))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		uvPythonBy(s, "python upgrade 3.12")
		if p := h.plan(cfg("3.12")); !p.Empty() || p.HasDrift() {
			t.Fatalf("after uv python upgrade: %+v", p)
		}
		newest := uvPythonRun(h, runner, cmd)
		if newest == "3.12.5" || !strings.HasPrefix(newest, "3.12.") {
			t.Fatalf("after uv python upgrade, python3.12 is %q", newest)
		}
		if got := uvPythonReleases(s); !strings.HasPrefix(got, "3.12.5\n3.12.") || strings.Count(got, "\n") != 2 {
			t.Fatalf("releases: %q", got)
		}
		// Pinned again: back on 3.12.5, and the newer release goes.
		if got := summary(h.apply(cfg("3.12.5"))); got != "uv_python.py:update" {
			t.Fatalf("pinning again: %s", got)
		}
		if got := uvPythonReleases(s); got != "3.12.5\n" {
			t.Fatalf("releases: %q", got)
		}

		// Removing it uninstalls it; uv's directory stays.
		if got := summary(h.apply(uvGraph(h, uvPythonUv, ""))); got != "uv_python.py:delete" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonReleases(s); got != "" || uvPythonPresent(h, cmd) || !h.exists(uvPythonDir(s)) {
			t.Fatal(h.sh("ls -la " + uvPythonDir(s) + " " + s.bin))
		}
	})
}

// TestUvPythonForUser: a user's Python, in their home, made by them.
func TestUvPythonForUser(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.findutils()
		uvPythonPrepare(h)
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		h.apply(uvGraph(h, uvPythonUv, ""))
		cmd, minor := s.bin+"/python3.12", uvPythonRelease(s, "3.12")
		cfg := uvGraph(h, uvPythonUv, `
uv_python "py" {
  user       = "tend-tester"
  version    = "3.12"
  depends_on = [symlink.uv]
}`)
		if got := summary(h.apply(cfg)); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonRun(h, "tend-tester", "~/.local/bin/python3.12"); !strings.HasPrefix(got, "3.12.") {
			t.Fatalf("the user runs %q", got)
		}
		if got := h.sh("readlink " + cmd); got != minor+"/bin/python3.12\n" {
			t.Fatalf("link: %q", got)
		}
		if got := uvPythonReleases(s); strings.Count(got, "\n") != 1 {
			t.Fatalf("releases: %q", got)
		}
		if got := h.sh("find " + s.prefix + " ! -user tend-tester"); got != "" {
			t.Fatalf("not the user's: %q", got)
		}
		if uvPythonPresent(h, h.home("tend-tester")+"/.cache/uv") || uvPythonPresent(h, "/opt/uv/python") || uvPythonPresent(h, uvPythonCmd) {
			t.Fatal("a cache, or every user's Python")
		}

		// A command that leads nowhere is drift; the apply links it again,
		// as the user.
		h.as("tend-tester", "ln -sfn "+uvPythonRelease(s, "3.12.1")+"/bin/python3.12 ~/.local/bin/python3.12")
		uvPythonDrift(t, h.plan(cfg), "uv_python.py", cmd+" is broken")
		h.apply(cfg)
		if got := h.sh("readlink " + cmd + "; stat -c %U " + cmd); got != minor+"/bin/python3.12\ntend-tester\n" {
			t.Fatalf("link: %q", got)
		}

		// Removing it uninstalls it; the directories uv made stay.
		if got := summary(h.apply(uvGraph(h, uvPythonUv, ""))); got != "uv_python.py:delete" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonReleases(s); got != "" || uvPythonPresent(h, cmd) || uvPythonPresent(h, minor) || !h.exists(uvPythonDir(s)) {
			t.Fatal(h.sh("ls -la " + uvPythonDir(s) + " " + s.bin))
		}
	})
}

// TestUvPythonHomeBinElsewhere: a user whose ~/.local/bin is an absolute
// link to a directory of theirs, which uv follows as it runs as them: tend
// undoes a failed install and removes a Python and its command, there too.
func TestUvPythonHomeBinElsewhere(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		h.user("tend-tester")
		s, elsewhere := userScope(h, "tend-tester"), h.scratch("uv-bin")
		h.sh("chown tend-tester " + elsewhere)
		s.run("mkdir -p " + s.prefix + " && ln -s " + elsewhere + " " + s.bin)
		h.apply(uvGraph(h, uvPythonUv, ""))
		cfg := func(version string) *graph.Graph {
			return uvGraph(h, uvPythonUv, `
uv_python "py" {
  user       = "tend-tester"
  version    = "`+version+`"
  depends_on = [symlink.uv]
}`)
		}

		// A failed install undoes itself, without an error of its own.
		if err := uvPythonApplyErr(h, cfg("3.12.99")); err == nil || !strings.Contains(err.Error(), "No download found") || strings.Contains(err.Error(), "removing what it installed") {
			t.Fatalf("3.12.99: %v", err)
		}

		// Created, then removed: nothing is left, and the removal is done.
		if got := summary(h.apply(cfg("3.12.4"))); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonRun(h, "tend-tester", "~/.local/bin/python3.12"); got != "3.12.4" {
			t.Fatalf("the user runs %q", got)
		}
		if got := h.sh("readlink " + elsewhere + "/python3.12"); got != uvPythonRelease(s, "3.12.4")+"/bin/python3.12\n" {
			t.Fatalf("link: %q", got)
		}
		if got := summary(h.apply(uvGraph(h, uvPythonUv, ""))); got != "uv_python.py:delete" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonReleases(s); got != "" || uvPythonPresent(h, elsewhere+"/python3.12") {
			t.Fatal(h.sh("ls -la " + uvPythonDir(s) + " " + elsewhere))
		}
	})
}

// TestUvPythonEveryUserUmask: on a host whose sudo gives umask 027, as
// hardened hosts do, every user's Python is still every user's.
func TestUvPythonEveryUserUmask(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		h.user("tend-tester")
		s := everyScope(h)
		login := strings.TrimSpace(h.sh("echo $SUDO_USER"))
		h.fixture("printf 'Defaults:"+login+" umask=0027\\n' > /etc/sudoers.d/tend-umask && chmod 440 /etc/sudoers.d/tend-umask", "rm -f /etc/sudoers.d/tend-umask")
		if got := h.sh("umask"); got != "0027\n" {
			t.Fatalf("umask under sudo: %q", got)
		}
		h.apply(uvGraph(h, uvPythonUv, ""))
		if got := summary(h.apply(uvPythonOf(s, uvPythonUv, "", "3.12.4"))); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		const release = "/opt/uv/python/cpython-3.12.4-linux-x86_64-gnu"
		if got := h.sh("stat -c '%a %U' /opt/uv /opt/uv/python " + release + " " + release + "/bin/python3.12 | sort -u"); got != "755 root\n" {
			t.Fatalf("modes: %q", got)
		}
		// Nothing under /opt/uv is kept from other users.
		if got := h.sh("find /opt/uv ! -type l \\( ! -perm -o+r -o -type d ! -perm -o+x \\) | head -3"); got != "" {
			t.Fatalf("not every user's: %q", got)
		}
		if got := uvPythonRun(h, "tend-tester", uvPythonCmd); got != "3.12.4" {
			t.Fatalf("the user runs %q", got)
		}
		h.apply(uvGraph(h, uvPythonUv, ""))
	})
}

// TestUvPythonInOneApply: uv, a user, their home, their Python, every
// user's Python and a venv on it in one apply, and removed in one: the
// venv before the Python, the Pythons before uv.
func TestUvPythonInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := everyScope(h)
		const venv = "/var/lib/tend-test-venv"
		// Every user's Python is the newest 3.12 release: python-build-
		// standalone's 3.12.4 and 3.12.5 builds make venvs on a linked
		// command that find no standard library (sys.prefix "/install").
		g := uvGraph(h, uvPythonUv, `
user "dev" {
  name  = "tend-dev"
  home  = "/home/tend-dev"
  shell = "/bin/bash"
}
directory "home" {
  path  = "/home/tend-dev"
  owner = user.dev.name
  group = user.dev.name
  mode  = "0700"
}
uv_python "dev" {
  user       = user.dev.name
  version    = "3.12.4"
  depends_on = [symlink.uv, directory.home]
}
uv_python "every" {
  version    = "3.12"
  depends_on = [symlink.uv]
}
python_venv "venv" {
  path       = "`+venv+`"
  python     = "/usr/local/bin/python3.12"
  depends_on = [uv_python.every]
}`)
		p := h.apply(g)
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Fatalf("got %s", summary(p))
			}
		}
		if got := summary(p); !strings.Contains(got, "uv_python.dev:create") || !strings.Contains(got, "uv_python.every:create") || !strings.Contains(got, "python_venv.venv:create") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh(venv + "/bin/python -c 'import platform; print(platform.python_version())'; grep '^home' " + venv + "/pyvenv.cfg"); !strings.HasPrefix(got, "3.12.") || !strings.HasSuffix(got, "\nhome = /usr/local/bin\n") {
			t.Fatalf("the venv: %q", got)
		}
		if got := uvPythonRun(h, "tend-dev", "~/.local/bin/python3.12"); got != "3.12.4" {
			t.Fatalf("tend-dev runs %q", got)
		}
		h.apply(h.graph(""))
		if uvPythonPresent(h, venv) || uvPythonPresent(h, uvPythonCmd) || h.exists("/usr/local/bin/uv") || h.exists("/home/tend-dev") ||
			uvPythonReleases(s) != "" || h.root("getent passwd tend-dev").Run() == nil {
			t.Fatal("left behind")
		}
	})
}

// TestUvPythonAdopted: a Python installed by hand is adopted: another
// release is installed beside it, and one that matches is left as it is.
// Removing it needs a decision, which leaves it or uninstalls every release.
func TestUvPythonAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		cmd := s.bin + "/python3.12"
		h.apply(uvGraph(h, uvPythonUv, ""))
		uvPythonBy(s, "python install 3.12.4")
		state := func() string {
			return h.sh("readlink " + cmd + "; ls -1 " + uvPythonDir(s) + "; stat -c '%i %Y' " + uvPythonRelease(s, "3.12.4"))
		}
		if got := summary(h.apply(uvPythonOf(s, uvPythonUv, "", "3.12.5"))); got != "uv_python.py:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonOwn(s); got != "3.12.5" {
			t.Fatalf("python3.12 runs %q", got)
		}
		if got := uvPythonReleases(s); got != "3.12.4\n3.12.5\n" {
			t.Fatalf("releases: %q", got)
		}
		h.undecided(uvGraph(h, uvPythonUv, ""), "uv_python.py")
		saved := state()
		h.apply(uvGraph(h, uvPythonUv, removed("uv_python.py", "forget")))
		if got := state(); got != saved {
			t.Fatalf("forgotten:\n%s\nwant:\n%s", got, saved)
		}

		// "3.12" takes it on as it is: nothing is downloaded or changed.
		if got := summary(h.apply(uvPythonOf(s, uvPythonUv, "", "3.12"))); got != "uv_python.py:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := state(); got != saved {
			t.Fatalf("adopted:\n%s\nwant:\n%s", got, saved)
		}
		if got := summary(h.apply(uvGraph(h, uvPythonUv, removed("uv_python.py", "delete")))); got != "uv_python.py:delete" {
			t.Fatalf("got %s", got)
		}
		if uvPythonReleases(s) != "" || uvPythonPresent(h, cmd) {
			t.Fatal(h.sh("ls -la " + uvPythonDir(s) + " " + s.bin))
		}
	})
}

// TestUvPythonPinKeepsAdopted: a release a person had installed before tend
// stays when a new pin moves the command off it, and so does the project
// that runs on it; one tend installed goes.
func TestUvPythonPinKeepsAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		h.apply(uvGraph(h, uvPythonUv, ""))
		uvPythonBy(s, "python install 3.12.4")
		uvPythonBy(s, "venv --python 3.12.4 ~/proj")
		cfg := func(version string) *graph.Graph {
			return uvGraph(h, uvPythonUv, `
uv_python "py" {
  user       = "tend-tester"
  version    = "`+version+`"
  depends_on = [symlink.uv]
}`)
		}
		check := func(command, releases string) {
			t.Helper()
			if got := uvPythonReleases(s); got != releases {
				t.Fatalf("releases: %q, want %q", got, releases)
			}
			if got := uvPythonRun(h, "tend-tester", "~/.local/bin/python3.12"); got != command {
				t.Fatalf("python3.12 is %q, want %q", got, command)
			}
			if got := uvPythonRun(h, "tend-tester", "~/proj/bin/python"); got != "3.12.4" {
				t.Fatalf("the project runs %q", got)
			}
		}
		if got := summary(h.apply(cfg("3.12"))); got != "uv_python.py:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		check("3.12.4", "3.12.4\n")
		if got := summary(h.apply(cfg("3.12.5"))); got != "uv_python.py:update" {
			t.Fatalf("got %s", got)
		}
		check("3.12.5", "3.12.4\n3.12.5\n")
		h.apply(cfg("3.12.6"))
		check("3.12.6", "3.12.4\n3.12.6\n")
		// Back on it, and off it again: still the person's.
		h.apply(cfg("3.12.4"))
		check("3.12.4", "3.12.4\n")
		h.apply(cfg("3.12.6"))
		check("3.12.6", "3.12.4\n3.12.6\n")

		// Removing it, once decided, uninstalls them all.
		h.undecided(uvGraph(h, uvPythonUv, ""), "uv_python.py")
		h.apply(uvGraph(h, uvPythonUv, removed("uv_python.py", "delete")))
		if got := uvPythonReleases(s); got != "" {
			t.Fatalf("releases: %q", got)
		}
	})
}

// TestUvPythonToolNeedsIt: uv tools for every user that run on a release
// tend installed keep it, and run, when the Python is removed or its pin
// moves: a tool asked for a release needs that one; a
// tool on uv's minor link needs one release of the minor version.
func TestUvPythonToolNeedsIt(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		cmd := s.bin + "/python3.12"
		h.apply(uvGraph(h, uvPythonUv, ""))
		s.fixture("true", "rm -rf "+uvPythonTools(s)+" "+s.bin+"/pycowsay "+s.bin+"/cowsay")
		minorLink := uvPythonRelease(s, "3.12")
		release := func(v string) string { return uvPythonRelease(s, v) }
		cfg := func(version string) *graph.Graph { return uvPythonOf(s, uvPythonUv, "", version) }
		runs := func(tool string) {
			t.Helper()
			if out := s.run(tool + " hi"); !strings.Contains(out, "hi") {
				t.Fatalf("%s: %s", tool, out)
			}
		}

		// The only 3.12 release, which a tool on the minor link runs on,
		// stays; the command goes.
		if got := summary(h.apply(cfg("3.12.4"))); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		uvPythonBy(s, "tool install --managed-python --python 3.12 pycowsay")
		if got := h.sh("readlink " + uvPythonTools(s) + "/pycowsay/bin/python"); got != minorLink+"/bin/python3.12\n" {
			t.Fatalf("pycowsay's python: %q", got)
		}
		uvPythonLogged(t, uvPythonApplyLogs(h, uvGraph(h, uvPythonUv, "")), "keeping "+release("3.12.4")+": uv tool pycowsay needs it")
		if got := uvPythonReleases(s); got != "3.12.4\n" || uvPythonPresent(h, cmd) {
			t.Fatalf("releases %q, or the command stays", got)
		}
		runs(s.bin + "/pycowsay")
		uvPythonBy(s, "tool uninstall pycowsay")
		uvPythonBy(s, "python uninstall 3.12.4")

		// A tool asked for 3.12.4 keeps it when the pin moves to 3.12.5,
		// and at removal; a tool on the minor link, then on 3.12.5, moves
		// to 3.12.4 as uv uninstalls 3.12.5.
		h.apply(cfg("3.12.4"))
		uvPythonBy(s, "tool install --managed-python --python 3.12.4 cowsay")
		if got := h.sh("readlink " + uvPythonTools(s) + "/cowsay/bin/python"); got != release("3.12.4")+"/bin/python3.12\n" {
			t.Fatalf("cowsay's python: %q", got)
		}
		uvPythonLogged(t, uvPythonApplyLogs(h, cfg("3.12.5")), "keeping "+release("3.12.4")+": uv tool cowsay needs it")
		if got := uvPythonReleases(s); got != "3.12.4\n3.12.5\n" {
			t.Fatalf("releases: %q", got)
		}
		if got := uvPythonOwn(s); got != "3.12.5" {
			t.Fatalf("python3.12 runs %q", got)
		}
		runs(s.bin + "/cowsay -t")
		uvPythonBy(s, "tool install --managed-python --python 3.12 pycowsay")
		uvPythonLogged(t, uvPythonApplyLogs(h, uvGraph(h, uvPythonUv, "")), "keeping "+release("3.12.4")+": uv tool cowsay needs it")
		if got := uvPythonReleases(s); got != "3.12.4\n" || uvPythonPresent(h, cmd) {
			t.Fatalf("releases %q, or the command stays", got)
		}
		if got := h.sh("readlink " + minorLink); got != release("3.12.4")+"\n" {
			t.Fatalf("the minor link: %q", got)
		}
		runs(s.bin + "/cowsay -t")
		runs(s.bin + "/pycowsay")
	})
}

// TestUvPythonLeavesWithTool: a Python taken on after the tool that runs on
// it leaves the config with it, and is removed first: it stays for the tool,
// then goes after it, in the same apply.
func TestUvPythonLeavesWithTool(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		tool := `
uv_tool "cowsay" {
  name       = "pycowsay"
  python     = "3.12"` + s.attr() + `
  depends_on = [symlink.uv]
}
`
		// uv may choose the host's own 3.12 otherwise.
		h.apply(uvGraph(h, uvPythonUv, ""))
		uvPythonBy(s, "tool install --managed-python --python 3.12 pycowsay")
		if got := summary(h.apply(uvGraph(h, uvPythonUv, tool))); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(uvPythonOf(s, uvPythonUv, tool, "3.12"))); !strings.HasPrefix(got, "uv_python.py:create") {
			t.Fatalf("got %s", got)
		}
		g := uvGraph(h, uvPythonUv, removed("uv_tool.cowsay", "delete")+removed("uv_python.py", "delete"))
		if got := summary(h.plan(g)); got != "uv_python.py:delete uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
		logs := uvPythonApplyLogs(h, g)
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "keeping "+uvPythonDir(s)+"/cpython-3.12.") && strings.HasSuffix(l, ": uv tool pycowsay needs it")
		}) {
			t.Fatalf("logs %q", logs)
		}
		if got := uvPythonReleases(s); got != "" || uvPythonPresent(h, uvPythonTools(s)+"/pycowsay") {
			t.Fatalf("left: releases %q\n%s", got, h.sh("ls -la "+uvPythonTools(s)))
		}
	})
}

// TestUvPythonToolMoves: a Python that leaves the config in the apply that
// moves its tool to another one is removed first, so its release stays for
// the tool, then goes once the tool has moved, whether the tool names its
// Python in depends_on or in triggered_by.
func TestUvPythonToolMoves(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		cmd := s.bin + "/python3.12"
		s.fixture("true", "rm -rf "+uvShare(s)+" "+cmd+" "+s.bin+"/python3.13 "+s.bin+"/pycowsay")
		h.apply(uvGraph(h, uvPythonUv, ""))
		releases := func() string {
			t.Helper()
			return h.sh("ls -1 " + uvPythonDir(s) + " | sed -n 's/^cpython-\\(3\\.[0-9]*\\)\\.[0-9]*-.*/\\1/p'")
		}
		for _, after := range []string{"depends_on", "triggered_by"} {
			cfg := func(version string) *graph.Graph {
				name := "py" + strings.ReplaceAll(version, ".", "")
				return uvGraph(h, uvPythonUv, `
uv_python "`+name+`" {
  version    = "`+version+`"`+s.attr()+`
  depends_on = [symlink.uv]
}
uv_tool "cow" {
  name   = "pycowsay"
  python = "`+version+`"`+s.attr()+`
  `+after+` = [uv_python.`+name+`]
}`)
			}
			h.apply(cfg("3.12"))
			if got := releases(); got != "3.12\n" {
				t.Fatalf("%s: releases: %q", after, got)
			}

			if got := summary(h.plan(cfg("3.13"))); got != "uv_python.py312:delete uv_python.py313:create uv_tool.cow:update" {
				t.Fatalf("%s: got %s", after, got)
			}
			logs := uvPythonApplyLogs(h, cfg("3.13"))
			if got := releases(); got != "3.13\n" || uvPythonPresent(h, cmd) {
				t.Fatalf("%s: releases %q, or the command stays; logs %q", after, got, logs)
			}
			if got := s.run(s.bin + "/pycowsay moo"); !strings.Contains(got, "moo") {
				t.Fatalf("%s: pycowsay: %q", after, got)
			}

			// Both leaving: the tool first, then its Python.
			if got := summary(h.apply(uvGraph(h, uvPythonUv, ""))); got != "uv_tool.cow:delete uv_python.py313:delete" {
				t.Fatalf("%s: got %s", after, got)
			}
			if got := releases(); got != "" {
				t.Fatalf("%s: releases: %q", after, got)
			}
		}
	})
}

// TestUvPythonReplacedUnderTool: a Python that gets another version stays until
// its tool, which lists it in triggered_by, has moved to the new one, also when
// the move fails first: then no release is left that tend has forgotten.
func TestUvPythonReplacedUnderTool(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		s.fixture("true", "rm -rf "+uvShare(s)+" "+s.bin+"/python3.12 "+s.bin+"/python3.13 "+s.bin+"/pycowsay")
		cfg := func(python, tool string) *graph.Graph {
			return uvPythonOf(s, uvPythonUv, `
uv_tool "cow" {
  name         = "pycowsay"
  version      = "`+tool+`"
  python       = "`+python+`"`+s.attr()+`
  triggered_by = [uv_python.py]
}
`, python)
		}
		h.apply(uvGraph(h, uvPythonUv, ""))
		h.apply(cfg("3.12", "0.0.0.2"))
		if err := uvPythonApplyErr(h, cfg("3.13", "99.0")); err == nil || !strings.Contains(err.Error(), "uv_tool.cow") {
			t.Fatalf("got %v", err)
		}
		h.apply(cfg("3.13", "0.0.0.2"))
		if got := h.sh("ls -1 " + uvPythonDir(s) + " | sed -n 's/^cpython-\\(3\\.[0-9]*\\)\\.[0-9]*-.*/\\1/p'"); got != "3.13\n" || uvPythonPresent(h, s.bin+"/python3.12") {
			t.Fatalf("releases %q, or the command stays", got)
		}
		if got := s.run(s.bin + "/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}
	})
}

// TestUvPythonLeavesOnceUvIsBack: a Python leaves the config while uv,
// which removes it, was deleted by hand: it goes once the same apply has
// put uv back, whether its link was deleted, the directory the link leads to
// or the program alone.
func TestUvPythonLeavesOnceUvIsBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := everyScope(h)
		for _, tc := range []struct{ deleted, want string }{
			{"/usr/local/bin/uv", "symlink.uv:create uv_python.py:delete"},
			{"/opt/uv-0.14.0", "archive.uv:create uv_python.py:delete"},
			{"/opt/uv-0.14.0/uv", "archive.uv:update uv_python.py:delete"},
		} {
			h.apply(uvPythonOf(s, uvPythonUv, "", "3.12"))
			h.sh("rm -r " + tc.deleted)
			if got := summary(h.apply(uvGraph(h, uvPythonUv, ""))); got != tc.want {
				t.Fatalf("%s: got %s", tc.deleted, got)
			}
			if got := uvPythonReleases(s); got != "" || uvPythonPresent(h, uvPythonCmd) {
				t.Fatalf("%s: left: releases %q", tc.deleted, got)
			}
		}
	})
}

// TestUvPythonLeavesWithUv: a Python that names uv in no depends_on leaves
// the config with uv, in one apply: it goes first, while uv is there.
func TestUvPythonLeavesWithUv(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := everyScope(h)
		h.apply(uvGraph(h, uvPythonUv, ""))
		h.apply(uvGraph(h, uvPythonUv, `
uv_python "py" {
  version = "3.12"
}`))
		if got := summary(h.apply(h.graph(""))); !strings.HasPrefix(got, "uv_python.py:delete ") {
			t.Fatalf("got %s", got)
		}
		if got := uvPythonReleases(s); got != "" || uvPythonPresent(h, uvPythonCmd) {
			t.Fatalf("left: releases %q", got)
		}
	})
}

// TestUvPythonDamagedRelease: a release the command runs that lost its
// interpreter shows as a broken command, and the apply reinstalls it: the
// pinned release, or the newest of the minor version for "3.12".
func TestUvPythonDamagedRelease(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		cmd := s.bin + "/python3.12"
		h.apply(uvGraph(h, uvPythonUv, ""))
		interp := func(patch string) string { return uvPythonRelease(s, "3.12."+patch) + "/bin/python3.12" }
		cfg := func(version string) *graph.Graph { return uvPythonOf(s, uvPythonUv, "", version) }

		if got := summary(h.apply(cfg("3.12.4"))); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		h.sh("rm " + interp("4"))
		uvPythonDrift(t, h.plan(cfg("3.12.4")), "uv_python.py", cmd+" is broken")
		uvPythonLogged(t, uvPythonApplyLogs(h, cfg("3.12.4")), s.id("uv python install --reinstall 3.12.4")+": "+interp("4")+" is missing")
		if got := uvPythonOwn(s); got != "3.12.4" {
			t.Fatalf("python3.12 runs %q", got)
		}

		// "3.12" on uv's minor link: the newest release is reinstalled,
		// and the other one is left as it is.
		if got := summary(h.apply(cfg("3.12"))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		uvPythonBy(s, "python install 3.12.5")
		uvPythonBy(s, "python install --force 3.12")
		older := h.sh("stat -c '%i %Y' " + interp("4"))
		h.sh("rm " + interp("5"))
		uvPythonDrift(t, h.plan(cfg("3.12")), "uv_python.py", cmd+" is broken")
		uvPythonLogged(t, uvPythonApplyLogs(h, cfg("3.12")), s.id("uv python install --reinstall 3.12.5")+": "+interp("5")+" is missing")
		if got := uvPythonOwn(s); got != "3.12.5" {
			t.Fatalf("python3.12 runs %q", got)
		}
		if got := h.sh("stat -c '%i %Y' " + interp("4")); got != older {
			t.Fatalf("3.12.4 changed: %q, was %q", got, older)
		}
		h.apply(uvGraph(h, uvPythonUv, ""))
		if uvPythonReleases(s) != "" || uvPythonPresent(h, cmd) {
			t.Fatal(h.sh("ls -la " + uvPythonDir(s) + " " + s.bin))
		}
	})
}

// TestUvPythonErrors: what keeps a Python from being installed fails the
// apply and leaves nothing.
func TestUvPythonErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := mainScope(h)
		cmd := s.bin + "/python3.12"
		const py = `
uv_python "py" {
  version = "3.12.4"
}`
		// Without uv it reads absent, and the apply says what to do. On the
		// Mac it is Homebrew's, which root does not run.
		missing := "uv is not installed: install it first, with an apt_package or dnf_package in depends_on"
		if h.mac {
			missing = `root has no uv: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. Set user, such as user = host.user, and install uv for that user first, with brew_package "uv" in depends_on`
		}
		g := h.graph(py)
		if got := summary(h.plan(g)); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		if err := uvPythonApplyErr(h, g); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("err = %v", err)
		}
		if !h.mac {
			// A uv too old: its message, and nothing installed.
			h.fixture(`printf '#!/bin/sh\necho "uv 0.7.22 (x86_64-unknown-linux-gnu)"\n' > /usr/local/bin/uv && chmod 755 /usr/local/bin/uv`, "rm -f /usr/local/bin/uv")
			if err := uvPythonApplyErr(h, h.graph(py)); err == nil || !strings.Contains(err.Error(), "uv 0.7.22 is too old: uv_python needs 0.8 or later") {
				t.Fatalf("err = %v", err)
			}
			if uvPythonPresent(h, "/opt/uv/python") || uvPythonPresent(h, cmd) {
				t.Fatal("installed with an old uv")
			}
			h.sh("rm /usr/local/bin/uv")
		}

		// Two resources for one minor version and user fail the plan.
		planFails(t, h, `
uv_python "a" {
  version = "3.12"
}
uv_python "b" {
  version = "3.12.4"
}`, []string{`uv_python.a and uv_python.b both manage uv_python "3.12": keep one`})

		h.apply(uvGraph(h, uvPythonUv, ""))
		cfg := func(s langScope, version string) *graph.Graph {
			return uvGraph(h, uvPythonUv, `
uv_python "py" {
  `+s.attr()+`
  version    = "`+version+`"
  depends_on = [symlink.uv]
}`)
		}
		// A command that is not uv's stays, and nothing is installed.
		s.fixture("mkdir -p "+s.bin+` && printf '#!/bin/sh\necho mine\n' > `+cmd+` && chmod 755 `+cmd, "rm -f "+cmd)
		if err := uvPythonApplyErr(h, cfg(s, "3.12.4")); err == nil || !strings.Contains(err.Error(), cmd+" exists and is not uv's: remove it") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + cmd); got != "#!/bin/sh\necho mine\n" || uvPythonReleases(s) != "" {
			t.Fatalf("the command: %q", got)
		}
		h.sh("rm " + cmd)

		// A release uv cannot find: its error, and nothing left.
		if err := uvPythonApplyErr(h, cfg(s, "3.12.99")); err == nil || !strings.Contains(err.Error(), "No download found") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls -1 " + uvPythonDir(s) + " 2>/dev/null || true"); strings.Contains(got, "cpython") || uvPythonPresent(h, cmd) {
			t.Fatalf("left: %q", got)
		}

		// A user without a home, and no user.
		if !h.mac {
			h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
			if err := uvPythonApplyErr(h, cfg(userScope(h, "tend-svc"), "3.12.4")); err == nil || !strings.Contains(err.Error(), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on") {
				t.Fatalf("err = %v", err)
			}
		}
		if err := uvPythonApplyErr(h, cfg(userScope(h, "tend-nobody"), "3.12.4")); err == nil || !strings.Contains(err.Error(), "user tend-nobody does not exist") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestUvPythonOldUv: uv 0.8.0, which makes no minor link and links the
// command to the release.
func TestUvPythonOldUv(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvPythonPrepare(h)
		s := everyScope(h)
		uv := uvPythonUvOf("0.8.0", "a7d74ee5c5ff3069b9d88236a05f293cc4e2809bad872f3a88a384489ba3675e")
		h.apply(h.graph(uv))
		const link = "/opt/uv/python/cpython-3.12.4-linux-x86_64-gnu/bin/python3.12\n"
		if got := summary(h.apply(uvPythonOf(s, uv, "", "3.12.4"))); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink " + uvPythonCmd); got != link || uvPythonPresent(h, "/opt/uv/python/cpython-3.12-linux-x86_64-gnu") {
			t.Fatalf("link: %q", got)
		}
		h.sh("rm " + uvPythonCmd)
		uvPythonDrift(t, h.plan(uvPythonOf(s, uv, "", "3.12.4")), "uv_python.py", uvPythonCmd+" is missing")
		h.apply(uvPythonOf(s, uv, "", "3.12.4"))
		if got := h.sh("readlink " + uvPythonCmd + "; " + uvPythonCmd + " -c 'import platform; print(platform.python_version())'"); got != link+"3.12.4\n" {
			t.Fatalf("link: %q", got)
		}
		// A release that lost its interpreter is reinstalled.
		h.sh("rm " + strings.TrimSpace(link))
		uvPythonDrift(t, h.plan(uvPythonOf(s, uv, "", "3.12.4")), "uv_python.py", uvPythonCmd+" is broken")
		h.apply(uvPythonOf(s, uv, "", "3.12.4"))
		if got := uvPythonOwn(s); got != "3.12.4" {
			t.Fatalf("python3.12 runs %q", got)
		}
		if got := summary(h.apply(uvPythonOf(s, uv, "", "3.12"))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		if got := summary(h.apply(h.graph(uv))); got != "uv_python.py:delete" {
			t.Fatalf("got %s", got)
		}
		if uvPythonReleases(s) != "" || uvPythonPresent(h, uvPythonCmd) {
			t.Fatal(h.sh("ls -la /opt/uv/python /usr/local/bin"))
		}
	})
}

// TestUvPythonPackagedUv: the distribution's uv, whose /etc/uv/uv.toml
// prefers the system Python and downloads none unless asked: uv python
// install is asked.
func TestUvPythonPackagedUv(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.os.ID != "fedora" && (strings.HasPrefix(h.os.VersionID, "8") || strings.HasPrefix(h.os.VersionID, "9")) {
			t.Skip("EL8 and EL9 have no uv package")
		}
		uvPythonPrepare(h)
		h.user("tend-tester")
		s := everyScope(h)
		if h.os.ID != "fedora" {
			h.fixture("rpm -q epel-release >/dev/null || { dnf install -y -q epel-release >/dev/null && touch /var/tmp/tend-uvpy-epel; }",
				"if [ -e /var/tmp/tend-uvpy-epel ]; then dnf remove -y -q epel-release >/dev/null; rm -f /var/tmp/tend-uvpy-epel; fi")
		}
		h.fixture("rpm -q uv >/dev/null || { dnf install -y -q uv >/dev/null && touch /var/tmp/tend-uvpy-rpm; }",
			"if [ -e /var/tmp/tend-uvpy-rpm ]; then dnf remove -y -q uv >/dev/null; rm -f /var/tmp/tend-uvpy-rpm; fi")
		if !h.exists("/etc/uv/uv.toml") {
			t.Fatal("the uv package has no /etc/uv/uv.toml")
		}
		g := h.graph(`
uv_python "py" {
  version = "3.12"
}`)
		if got := summary(h.apply(g)); got != "uv_python.py:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-tester", uvPythonCmd+" -c 'import sys; print(sys.version_info[:2], sys.base_prefix)'"); !strings.HasPrefix(got, "(3, 12) /opt/uv/python/cpython-3.12") {
			t.Fatalf("the user runs %q", got)
		}
		// A release that lost its interpreter is reinstalled, which
		// python-downloads = "manual" allows too.
		h.sh("rm /opt/uv/python/cpython-3.12.*-linux-x86_64-gnu/bin/python3.12")
		uvPythonDrift(t, h.plan(g), "uv_python.py", uvPythonCmd+" is broken")
		h.apply(g)
		if got := h.as("tend-tester", uvPythonCmd+" -c 'import sys; print(sys.version_info[:2])'"); got != "(3, 12)\n" {
			t.Fatalf("the user runs %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "uv_python.py:delete" {
			t.Fatalf("got %s", got)
		}
		if uvPythonReleases(s) != "" || uvPythonPresent(h, uvPythonCmd) {
			t.Fatal(h.sh("ls -la /opt/uv/python /usr/local/bin"))
		}
	})
}
