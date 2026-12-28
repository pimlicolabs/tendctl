package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// pvPython installs the host's Python with its venv module, outside tend.
// It stays installed on a shared host. The Mac has two already: Apple's, which
// root runs as python3, as does a user who did not install Homebrew, and Homebrew's.
func pvPython(h *host) {
	h.t.Helper()
	switch {
	case h.mac:
		h.sh("/usr/bin/python3 -c ''") // Apple's
		h.macTool("python3", "python")
	case h.family == "debian":
		h.install("python3-venv")
	default:
		h.install("python3")
	}
}

// pvVersion is the major.minor version of the interpreter python names for
// user.
func pvVersion(h *host, python, user string) string {
	h.t.Helper()
	return strings.TrimSpace(h.as(user, quote(python)+` -B -c 'import sys; print("%d.%d" % sys.version_info[:2])'`))
}

// pvMarker writes a module in the environment's site-packages, owned by
// owner: it stands for the packages pip would install, without PyPI.
func pvMarker(h *host, venv, owner string) {
	h.t.Helper()
	h.sh("cd " + quote(venv) + "/lib/*/site-packages && echo X=1 > tend_marker.py && chown " + owner + " tend_marker.py")
}

// pvHasMarker reports whether the environment's Python imports the marker.
// Python runs as root, so it writes no bytecode (-B): root's files in a
// user's environment are drift.
func pvHasMarker(h *host, venv string) bool {
	return h.root(quote(venv+"/bin/python")+" -B -c 'import tend_marker'").Run() == nil
}

// pvNotOwnedBy lists what in the environment user does not own.
func pvNotOwnedBy(h *host, venv, user string) string {
	h.t.Helper()
	h.findutils()
	return h.sh("find " + quote(venv) + " ! -user " + user)
}

// pvSystemSite reports whether the environment's Python sees the
// interpreter's own site-packages: "True" or "False". Python runs as root,
// without writing bytecode.
func pvSystemSite(h *host, venv string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(quote(venv+"/bin/python") + ` -B -c 'import sys; print(any(p.endswith("-packages") and not p.startswith(sys.prefix + "/") for p in sys.path))'`))
}

// pvDiff shows a resource's diffs as "attr: old -> new", one per line.
func pvDiff(d []engine.FieldDiff) string {
	var out []string
	for _, f := range d {
		out = append(out, fmt.Sprintf("%s: %v -> %v", f.Attr, f.Old, f.New))
	}
	return strings.Join(out, "\n")
}

// pvApplyErr plans and applies g, and returns the apply's error.
func pvApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// pvCreated is the value the plan to create the resource at addr gives
// attr.
func pvCreated(p *engine.Plan, addr, attr string) any {
	for _, c := range p.Changes {
		if c.Address != addr {
			continue
		}
		for _, d := range c.Diff {
			if d.Attr == attr {
				return d.New
			}
		}
	}
	return nil
}

func TestPythonVenvLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend venv"
		cfg := func(systemSite bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
python_venv "app" {
  path                 = %q
  user                 = "tend-tester"
  system_site_packages = %v
}`, venv, systemSite))
		}
		if got := summary(h.apply(cfg(false))); got != "python_venv.app:create" {
			t.Fatalf("got %s", got)
		}
		if out := h.as("tend-tester", quote(venv+"/bin/python")+" -m pip --version"); !strings.HasPrefix(out, "pip ") {
			t.Fatalf("pip as tester: %q", out)
		}
		if got := pvNotOwnedBy(h, venv, "tend-tester"); got != "" {
			t.Fatalf("not tester's: %s", got)
		}
		if got := pvSystemSite(h, venv); got != "False" {
			t.Fatalf("system site-packages seen: %s", got)
		}

		// system_site_packages is changed in place.
		pvMarker(h, venv, "tend-tester")
		if got := summary(h.apply(cfg(true))); got != "python_venv.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := pvSystemSite(h, venv); got != "True" {
			t.Fatalf("system site-packages not seen: %s", got)
		}
		if !pvHasMarker(h, venv) {
			t.Fatal("rebuilt to set system_site_packages")
		}

		// The line set back by hand is drift, and the apply sets it again.
		h.sh("sed -i 's/^include-system-site-packages = true$/include-system-site-packages = false/' " + quote(venv+"/pyvenv.cfg"))
		p := h.plan(cfg(true))
		if len(p.Drift) != 1 || pvDiff(p.Drift[0].Diff) != "system_site_packages: true -> false" || summary(p) != "python_venv.app:update" {
			t.Fatalf("drift: %+v, plan %s", p.Drift, summary(p))
		}
		h.apply(cfg(true))
		if got := pvSystemSite(h, venv); got != "True" {
			t.Fatalf("system site-packages not seen: %s", got)
		}

		// A file root left, as pip run as root leaves them, is drift; the
		// apply gives it to tester.
		h.sh("touch " + quote(venv+"/lib/stray"))
		p = h.plan(cfg(true))
		if len(p.Drift) != 1 || pvDiff(p.Drift[0].Diff) != "owners: [tend-tester] -> [root tend-tester]" || summary(p) != "python_venv.app:update" {
			t.Fatalf("drift: %+v, plan %s", p.Drift, summary(p))
		}
		h.apply(cfg(true))
		if got := pvNotOwnedBy(h, venv, "tend-tester"); got != "" {
			t.Fatalf("not tester's: %s", got)
		}

		// Removing an environment tend created deletes it.
		h.apply(h.graph(""))
		if h.exists(quote(venv)) {
			t.Fatal("environment left")
		}
	})
}

func TestPythonVenvAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend-adopted"
		h.fixture("/usr/bin/python3 -m venv --system-site-packages "+venv, "rm -rf "+venv)
		pvMarker(h, venv, "root")
		g := h.graph(`
python_venv "app" {
  path   = "` + venv + `"
  python = "/usr/bin/python3"
  user   = "tend-tester"
}`)
		if got := summary(h.apply(g)); got != "python_venv.app:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if !pvHasMarker(h, venv) {
			t.Fatal("adopting rebuilt it")
		}
		if got := pvNotOwnedBy(h, venv, "tend-tester"); got != "" {
			t.Fatalf("not tester's: %s", got)
		}
		if got := pvSystemSite(h, venv); got != "False" {
			t.Fatalf("system site-packages seen: %s", got)
		}

		// Removing it needs a decision: forget leaves the environment as
		// tend made it, delete deletes it.
		h.undecided(h.graph(""), "python_venv.app")
		h.apply(h.graph(removed("python_venv.app", "forget")))
		if !pvHasMarker(h, venv) || pvNotOwnedBy(h, venv, "tend-tester") != "" || pvSystemSite(h, venv) != "False" {
			t.Fatal("forgetting it changed it")
		}
		// As the config wants it already: adopting it writes nothing.
		h.findutils()
		files := func() string {
			t.Helper()
			show := " -printf '%p %i %U:%G %m %s %T@\\n' | sort"
			if h.mac {
				show = " -exec stat -f '%N %i %u:%g %p %z %Fm' {} + | sort"
			}
			return h.sh("find " + venv + show)
		}
		before := files()
		if got := summary(h.apply(g)); got != "python_venv.app:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if after := files(); after != before {
			t.Fatalf("adopting it changed it:\n%s\nwas:\n%s", after, before)
		}
		h.apply(h.graph(removed("python_venv.app", "delete")))
		if h.exists(venv) {
			t.Fatal("environment left")
		}
	})
}

// TestPythonVenvPathTaken: the environment is deleted by hand and its path
// holds something else. The plan fails and asks for another path; with one,
// what is at the old path stays. An environment that moves is replaced: an
// adopted one needs a decision for the old path.
func TestPythonVenvPathTaken(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pvPython(h)
		const a, b = "/opt/tend-venv-a", "/opt/tend-venv-b"
		h.fixture("true", "rm -rf "+a+" "+b)
		cfg := func(path, lifecycle string) *graph.Graph {
			return h.graph("python_venv \"app\" {\n  path = \"" + path + "\"\n" + lifecycle + "}\n")
		}
		h.apply(cfg(a, ""))
		h.sh("rm -rf " + a + " && mkdir " + a + " && echo mine > " + a + "/data")
		if _, err := h.target.Plan(context.Background(), cfg(a, "")); err == nil || !strings.Contains(err.Error(), a+" exists but is not a Python virtual environment (no pyvenv.cfg): remove it, or choose another path") {
			t.Fatalf("err = %v", err)
		}
		if got := summary(h.apply(cfg(b, ""))); got != "python_venv.app:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + a + "/data"); got != "mine\n" {
			t.Fatalf("data: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(b) {
			t.Fatal("environment left")
		}

		// Adopted, then moved.
		h.sh("rm -rf " + a + " && python3 -m venv " + a)
		h.apply(cfg(a, ""))
		h.undecided(cfg(b, ""), "python_venv.app")
		h.apply(cfg(b, "  lifecycle {\n    on_remove = \"forget\"\n  }\n"))
		if !h.exists(a+"/pyvenv.cfg") || !h.exists(b+"/pyvenv.cfg") {
			t.Fatal("an environment is missing")
		}
		h.apply(cfg(a, "  lifecycle {\n    on_remove = \"delete\"\n  }\n"))
		if !h.exists(a+"/pyvenv.cfg") || h.exists(b) {
			t.Fatal("the environment did not move back")
		}
		h.apply(h.graph(""))
		if h.exists(a) {
			t.Fatal("environment left")
		}
	})
}

func TestPythonVenvRebuilds(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend-rebuilt"
		cfg := func(python string) *graph.Graph {
			return h.graph(`
python_venv "app" {
  path   = "` + venv + `"
  python = "` + python + `"
  user   = "tend-tester"
}
file "pip" {
  path       = "${python_venv.app.path}/pip.conf"
  content    = "[global]\ntimeout = 60\n"
  depends_on = [python_venv.app]
}`)
		}
		h.apply(cfg("python3"))
		version := pvVersion(h, "python3", "tend-tester")
		kept := func() {
			t.Helper()
			if got := h.sh("stat -c %U " + venv + "/pip.conf; cat " + venv + "/pip.conf"); got != "root\n[global]\ntimeout = 60\n" {
				t.Fatalf("pip.conf: %q", got)
			}
			if got := pvNotOwnedBy(h, venv, "tend-tester"); got != venv+"/pip.conf\n" {
				t.Fatalf("not tester's: %q", got)
			}
			if got := h.sh("ls -A " + venv); strings.Contains(got, ".tend-rebuild-") {
				t.Fatalf("stash left: %s", got)
			}
		}

		// Another Python version in pyvenv.cfg, as after an upgrade of the
		// host's Python: rebuilt, empty.
		pvMarker(h, venv, "tend-tester")
		h.sh("sed -i 's/^version = .*/version = 3.1.0/' " + venv + "/pyvenv.cfg")
		p := h.plan(cfg("python3"))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "python" ||
			!strings.HasPrefix(fmt.Sprint(p.Drift[0].Diff[0].Old), version+" (") || !strings.HasPrefix(fmt.Sprint(p.Drift[0].Diff[0].New), "3.1 (") ||
			summary(p) != "python_venv.app:update" {
			t.Fatalf("drift: %+v, plan %s", p.Drift, summary(p))
		}
		h.apply(cfg("python3"))
		if pvHasMarker(h, venv) {
			t.Fatal("not rebuilt")
		}
		if got := h.sh("grep -c '^version = " + version + "' " + venv + "/pyvenv.cfg"); got != "1\n" {
			t.Fatalf("version: %s", h.sh("cat "+venv+"/pyvenv.cfg"))
		}
		kept()

		// A failed rebuild puts back what was there: an interpreter whose
		// venv fails.
		const tendPy = `#!/bin/sh
case " $* " in *" venv "*) echo "tend-py builds no venv" >&2; exit 1;; esac
exec python3 "$@"
`
		h.fixture("mkdir -p /opt/tend-py && printf '%s' "+quote(tendPy)+" > /opt/tend-py/python3 && chmod 755 /opt/tend-py/python3", "rm -rf /opt/tend-py")
		pvMarker(h, venv, "tend-tester")
		h.sh("sed -i 's/^version = .*/version = 3.1.0/' " + venv + "/pyvenv.cfg")
		err := pvApplyErr(h, cfg("/opt/tend-py/python3"))
		if err == nil || !strings.Contains(err.Error(), "tend-py builds no venv") {
			t.Fatalf("err = %v", err)
		}
		if !pvHasMarker(h, venv) {
			t.Fatal("packages gone after a failed rebuild")
		}
		if got := h.sh("grep -c '^version = 3.1.0$' " + venv + "/pyvenv.cfg"); got != "1\n" {
			t.Fatalf("pyvenv.cfg: %s", h.sh("cat "+venv+"/pyvenv.cfg"))
		}
		kept()
		h.apply(cfg("python3"))
		if pvHasMarker(h, venv) {
			t.Fatal("not rebuilt")
		}

		// Its interpreter gone, bin/python dangles: rebuilt.
		h.sh("rm " + venv + "/bin/python3*")
		p = h.plan(cfg("python3"))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || !strings.HasSuffix(fmt.Sprint(p.Drift[0].Diff[0].New), "), bin/python missing") ||
			summary(p) != "python_venv.app:update" {
			t.Fatalf("drift: %+v, plan %s", p.Drift, summary(p))
		}
		h.apply(cfg("python3"))
		if out := h.as("tend-tester", venv+"/bin/python -m pip --version"); !strings.HasPrefix(out, "pip ") {
			t.Fatalf("pip: %q", out)
		}
		kept()
	})
}

func TestPythonVenvSwitchesPython(t *testing.T) {
	// The Debian family's archives carry one Python each: TestPythonVenvRebuilds
	// covers it.
	onHosts(t, rhelHosts.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		alt := "python3.12"
		switch {
		case h.mac:
			alt = "/opt/homebrew/bin/python3" // python3 is Apple's, for who has no Homebrew of their own
		case pvVersion(h, "python3", "tend-tester") == "3.12":
			alt = "python3.14"
		}
		if !h.mac {
			h.install(alt)
		}
		altVersion := pvVersion(h, alt, "tend-tester")
		if altVersion == pvVersion(h, "python3", "tend-tester") {
			t.Fatalf("%s is python3's version", alt)
		}
		const venv = "/opt/tend-switched"
		cfg := func(python string) *graph.Graph {
			return h.graph(`
python_venv "app" {
  path   = "` + venv + `"
  python = "` + python + `"
  user   = "tend-tester"
}`)
		}
		h.apply(cfg("python3"))
		pvMarker(h, venv, "tend-tester")
		p := h.apply(cfg(alt))
		if summary(p) != "python_venv.app:update" || !strings.HasPrefix(fmt.Sprint(p.Changes[0].Diff[0].New), altVersion+" (") {
			t.Fatalf("plan %s: %s", summary(p), pvDiff(p.Changes[0].Diff))
		}
		if got := pvVersion(h, venv+"/bin/python", "tend-tester"); got != altVersion {
			t.Fatalf("bin/python runs %s, want %s", got, altVersion)
		}
		if pvHasMarker(h, venv) {
			t.Fatal("not rebuilt")
		}
		if out := h.as("tend-tester", venv+"/bin/python -m pip --version"); !strings.Contains(out, "(python "+altVersion+")") {
			t.Fatalf("pip: %q", out)
		}
	})
}

func TestPythonVenvInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.absent("python3*-venv")
		missing := h.root("command -v python3").Run() != nil
		// EL8's python3 is python36's: dnf_package takes the package's
		// own name, not what it provides.
		pkg := "python3"
		if h.family == "rhel" && h.os.ID != "fedora" && strings.HasPrefix(h.os.VersionID, "8") {
			pkg = "python36"
		}
		g := h.graph(`
apt_package "venv" {
  when = host.os.family == "debian"
  name = "python3-venv"
}
dnf_package "python" {
  when = host.os.family == "rhel"
  name = "` + pkg + `"
}
python_venv "app" {
  path       = "/opt/tend-same-apply"
  depends_on = [apt_package.venv, dnf_package.python]
}
user "dev" {
  name = "tend-dev"
}
python_venv "theirs" {
  path       = "/opt/tend-same-apply-theirs"
  user       = user.dev.name
  depends_on = [apt_package.venv, dnf_package.python]
}`)
		p := h.plan(g)
		if got := pvCreated(p, "python_venv.app", "python"); missing && got != "python3 (not installed yet)" {
			t.Fatalf("python: %v", got)
		}
		if got := fmt.Sprint(pvCreated(p, "python_venv.theirs", "owners")); got != "[tend-dev]" {
			t.Fatalf("owners: %s", got)
		}
		h.apply(g)
		if out := h.sh("/opt/tend-same-apply/bin/python -m pip --version"); !strings.HasPrefix(out, "pip ") {
			t.Fatalf("pip: %q", out)
		}
		if got := pvNotOwnedBy(h, "/opt/tend-same-apply-theirs", "tend-dev"); got != "" {
			t.Fatalf("not tend-dev's: %s", got)
		}
		// The host may have had python3 before: it stays.
		h.apply(h.graph(removed("apt_package.venv", "forget") + removed("dnf_package.python", "forget")))
		if h.exists("/opt/tend-same-apply") || h.exists("/opt/tend-same-apply-theirs") {
			t.Fatal("environment left")
		}
	})
}

func TestPythonVenvErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		venv := func(path, python string) *graph.Graph {
			return h.graph(`
python_venv "app" {
  path   = "` + path + `"
  python = "` + python + `"
}`)
		}

		// The Debian family without the venv module: venv's message, and
		// nothing left, though venv leaves an environment without pip.
		if h.family == "debian" {
			h.absent("python3*-venv")
			h.install("python3")
			err := pvApplyErr(h, venv("/opt/tend-novenv", "python3"))
			if err == nil || !strings.Contains(err.Error(), "apt install python3.") {
				t.Fatalf("err = %v", err)
			}
			if h.exists("/opt/tend-novenv") {
				t.Fatal("a failed create left the environment")
			}
		}

		// An interpreter that is not installed: planned as such, and the
		// apply fails before making anything.
		g := venv("/opt/tend-nopython", "python3.99")
		if got := pvCreated(h.plan(g), "python_venv.app", "python"); got != "python3.99 (not installed yet)" {
			t.Fatalf("python: %v", got)
		}
		err := pvApplyErr(h, g)
		want := "python3.99 is not installed: install it first, with an apt_package or dnf_package in depends_on"
		if h.mac {
			want = `root has no python3.99: tend runs nothing from Homebrew's directories as root`
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/opt/tend-nopython") {
			t.Fatal("a failed create left the environment")
		}

		// A missing parent is not created.
		err = pvApplyErr(h, venv("/opt/tend-noparent/venv", "python3"))
		if err == nil || !strings.Contains(err.Error(), "the parent directory of /opt/tend-noparent/venv does not exist: create it first, with a directory resource in depends_on") {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/opt/tend-noparent") {
			t.Fatal("parent made")
		}

		// A directory holding something else fails the plan.
		h.fixture("mkdir /opt/tend-notvenv && touch /opt/tend-notvenv/data", "rm -rf /opt/tend-notvenv")
		_, err = h.target.Plan(context.Background(), venv("/opt/tend-notvenv", "python3"))
		if err == nil || !strings.Contains(err.Error(), "/opt/tend-notvenv exists but is not a Python virtual environment (no pyvenv.cfg): remove it, or choose another path") {
			t.Fatalf("err = %v", err)
		}

		// A create that fails in an empty directory leaves it there, empty:
		// an interpreter whose venv fails once it has written its files.
		pvPython(h)
		const failsLate = `#!/bin/sh
case " $* " in *" venv "*) python3 "$@"; echo "tend-late fails" >&2; exit 1;; esac
exec python3 "$@"
`
		h.fixture("mkdir /opt/tend-late && printf '%s' "+quote(failsLate)+" > /opt/tend-late/python3 && chmod 755 /opt/tend-late/python3", "rm -rf /opt/tend-late")
		h.fixture("mkdir /opt/tend-empty", "rm -rf /opt/tend-empty")
		if err := pvApplyErr(h, venv("/opt/tend-empty", "/opt/tend-late/python3")); err == nil || !strings.Contains(err.Error(), "tend-late fails") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls -A /opt/tend-empty"); got != "" {
			t.Fatalf("a failed create left %q", got)
		}

		// An empty directory is built in, as created: removal deletes it.
		g = venv("/opt/tend-empty", "python3")
		if got := summary(h.apply(g)); got != "python_venv.app:create" {
			t.Fatalf("got %s", got)
		}
		if out := h.sh("/opt/tend-empty/bin/python -m pip --version"); !strings.HasPrefix(out, "pip ") {
			t.Fatalf("pip: %q", out)
		}
		h.apply(h.graph(""))
		if h.exists("/opt/tend-empty") {
			t.Fatal("environment left")
		}
	})
}

// pvFails makes a Python in the directory dir and returns its path. Its venv fails
// once it has written its files and let others in. A user other than root goes on
// writing there, until they no longer can.
func pvFails(h *host, dir string) string {
	h.t.Helper()
	const late = `#!/bin/sh
case " $* " in *" venv "*)
  python3 "$@"
  for venv; do :; done
  chmod 777 "$venv"
  chmod +a 'everyone allow list,add_file,file_inherit' "$venv" 2>/dev/null || setfacl -m u:nobody:rwx,d:u:nobody:rwx "$venv"
  if [ "$(id -u)" != 0 ]; then
    { i=0; while [ $i -lt 100000 ] && echo > "$venv/late$i"; do i=$((i+1)); done; } >/dev/null 2>&1 &
    sleep 0.2
  fi
  echo "tend-late fails" >&2
  exit 1;;
esac
exec python3 "$@"
`
	python := dir + "/py/python3"
	h.sh("mkdir " + dir + "/py && printf '%s' " + quote(late) + " > " + python + " && chmod 755 " + python)
	return python
}

// An empty directory that was there keeps its owner, group, mode and ACL when the
// build in it fails, whatever the environment's user did with it meanwhile, and
// nothing that they still write while tend empties it stays there.
func TestPythonVenvFailedBuild(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		h.user("tend-heir")
		pvPython(h)
		dir := h.scratch("venv-failed")
		fails, missing := pvFails(h, dir), "/usr/local/bin/python3.99"
		const notInstalled = "/usr/local/bin/python3.99 is not installed: install it first, with "

		for i, c := range []struct {
			user, owner, mode string
			inherit           bool // an ACL that root refuses, once the directory is root's
			python, want      string
		}{
			{"tend-tester", "root", "750", false, missing, notInstalled},
			{"tend-tester", "root", "750", false, fails, "tend-late fails"},
			{"tend-tester", "tend-heir", "700", true, fails, "tend-late fails"},
			{"root", "tend-heir", "777", false, missing, notInstalled},
			{"root", "tend-heir", "777", false, fails, "tend-late fails"},
			{"root", "tend-heir", "775", true, fails, " to what root builds in it: remove it with "},
		} {
			venv := fmt.Sprintf("%s/%d", dir, i)
			h.sh("mkdir -m " + c.mode + " " + venv + " && chown " + c.owner + ":" + h.group(c.owner) + " " + venv)
			h.allow(venv, c.inherit)
			look := func() string { return h.sh("stat -c '%U:%G %a' "+venv+" && ls -A "+venv) + h.acl(venv) }
			before := look()
			err := pvApplyErr(h, h.graph(fmt.Sprintf(`
python_venv "app" {
  path   = %q
  user   = %q
  python = %q
}`, venv, c.user, c.python)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%+v: err = %v", c, err)
			}
			if after := look(); after != before {
				t.Errorf("%+v: the directory was\n%sand is\n%s", c, before, after)
			}
		}
	})
}

// TestPythonVenvMacNoACLs: the directory gets its owner back also on a file system
// that has owners but no ACLs, as one over NFS can be. The one macOS always has is
// devfs, in which the build makes directories and no files.
func TestPythonVenvMacNoACLs(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		python := pvFails(h, h.scratch("venv-no-acls"))
		// Not in the scratch directory: what is mounted must not go with that.
		const devfs, venv = macRoot + "/venv-devfs", macRoot + "/venv-devfs/venv"
		h.fixture("mkdir "+devfs+" && mount -t devfs devfs "+devfs, "umount -f "+devfs+"; rmdir "+devfs)
		h.sh("mkdir -m 750 " + venv)
		if out, err := h.try("chmod +a 'daemon allow read' " + venv); err == nil || !strings.Contains(out, "not supported") {
			t.Fatalf("devfs has ACLs: %v: %s", err, out)
		}
		look := func() string { return h.sh("stat -c '%U:%G %a' " + venv + " && ls -A " + venv) }
		before := look()
		err := pvApplyErr(h, h.graph(fmt.Sprintf(`
python_venv "app" {
  path   = %q
  user   = "tend-tester"
  python = %q
}`, venv, python)))
		if err == nil || !strings.Contains(err.Error(), "tend-late fails") {
			t.Errorf("err = %v", err)
		}
		if after := look(); after != before {
			t.Errorf("the directory was\n%sand is\n%s", before, after)
		}
	})
}

// TestPythonVenvMacACL: root does not build where an ACL, which no mode limits on
// macOS, lets a user swap what root would run. It says how to remove it, and
// leaves it.
func TestPythonVenvMacACL(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		h.user("tend-tester")
		venv := h.scratch("venv-acl") + "/venv"
		g := pvVenv(h, venv, "root", false)
		for _, inherited := range []string{"", ",file_inherit,directory_inherit"} {
			h.sh("mkdir " + venv + " && chmod 755 " + venv + " && chmod +a 'tend-tester allow list,add_file,search,add_subdirectory,delete_child" + inherited + "' " + venv)
			err := pvApplyErr(h, g)
			if err == nil || !strings.Contains(err.Error(), venv+" has an ACL that gives other users access to it, or to what root builds in it: remove it with chmod -N, ") {
				t.Fatalf("%q: err = %v", inherited, err)
			}
			if got := h.sh("ls -A " + venv + " && ls -lde " + venv); !strings.Contains(got, "user:tend-tester") || strings.Contains(got, "pyvenv.cfg") {
				t.Fatalf("%q: left %s", inherited, got)
			}
			h.sh("chmod -N " + venv)
			if got := summary(h.apply(g)); got != "python_venv.app:create" {
				t.Fatalf("%q: got %s", inherited, got)
			}
			h.apply(h.graph(""))
		}
	})
}

// TestPythonVenvMacPython: what an interpreter that is not there needs, by its
// name and by its path.
func TestPythonVenvMacPython(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		h.user("tend-tester")
		dir := h.scratch("venv-python")
		h.sh("chown tend-tester " + dir)
		for _, c := range []struct{ user, python, want string }{
			{"root", "/usr/local/bin/python3.99", "/usr/local/bin/python3.99 is not installed: install it first, with what provides it, such as a uv_python, in depends_on"},
			{"tend-tester", "python3.99", `python3.99 is not installed: install it first, with brew_package "python@3.99" in depends_on`},
			{"tend-tester", "/opt/homebrew/bin/python3.99", `/opt/homebrew/bin/python3.99 is not installed: install it first, with brew_package "python@3.99" in depends_on`},
			{"tend-tester", "python", "python is not installed: set python to a command that is, such as "},
		} {
			path := dir + "/venv"
			if c.user == "root" {
				path = "/opt/tend-e2e/venv-python-root"
			}
			err := pvApplyErr(h, h.graph(fmt.Sprintf(`
python_venv "app" {
  path   = %q
  user   = %q
  python = %q
}`, path, c.user, c.python)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s for %s: err = %v", c.python, c.user, err)
			}
		}
	})
}

// pvVenv is a python_venv "app" at path for user, on python3.
func pvVenv(h *host, path, user string, systemSite bool) *graph.Graph {
	return h.graph(fmt.Sprintf(`
python_venv "app" {
  path                 = %q
  user                 = %q
  system_site_packages = %v
}`, path, user, systemSite))
}

// The environment's user keeps a link to a root-only file at pyvenv.cfg
// while tend rebuilds it: the build, theirs, cannot write through it.
func TestPythonVenvRebuildIgnoresOwnersLink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend-race"
		g := pvVenv(h, venv, "tend-tester", false)
		h.apply(g)
		h.fixture("echo original > /etc/tend-target && chmod 600 /etc/tend-target", "rm -f /etc/tend-target")
		h.fixture("rm -f /tmp/tend-race-stop", "touch /tmp/tend-race-stop")
		// tester's loop: a link at pyvenv.cfg whenever there is none.
		h.as("tend-tester", "nohup sh -c 'cd "+venv+" && while [ ! -e /tmp/tend-race-stop ]; do ln -s /etc/tend-target pyvenv.cfg 2>/dev/null; done' >/dev/null 2>&1 </dev/null &")
		// Another version, as tester can write it: a rebuild.
		h.as("tend-tester", "sed -i 's/^version = .*/version = 3.1.0/' "+venv+"/pyvenv.cfg")
		err := pvApplyErr(h, g)
		h.sh("touch /tmp/tend-race-stop; sleep 1")
		got := h.sh("cat /etc/tend-target; stat -c '%U %a' /etc/tend-target")
		if got != "original\nroot 600\n" {
			t.Fatalf("root wrote through tester's link (apply: %v):\n%s", err, got)
		}
		// What was there is back, or the environment is rebuilt.
		if out := h.sh("ls -l " + venv + "/pyvenv.cfg"); !strings.HasPrefix(out, "-") {
			t.Fatalf("pyvenv.cfg (apply: %v): %s", err, out)
		}
		h.apply(g)
	})
}

// tester owns the parent of their environment, so they can swap it for a
// link to another directory while tend rebuilds it: an interpreter whose
// venv does that, then fails, stands for them. Every move and removal
// stays in the environment tend opened. Root never builds where a user
// could do that.
func TestPythonVenvRebuildStaysInTheEnvironment(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		home := h.home("tend-tester")
		venv := home + "/venv"
		h.fixture("mkdir -m 700 /opt/tend-decoy && echo keep > /opt/tend-decoy/precious", "rm -rf /opt/tend-decoy")
		swapPy := `#!/bin/sh
case " $* " in *" venv "*)
  cd ` + home + ` && mv venv venv.real && ln -s /opt/tend-decoy venv
  echo "tend-swap swapped the environment" >&2; exit 1;;
esac
exec python3 "$@"
`
		h.fixture("mkdir -p /opt/tend-swap && printf '%s' "+quote(swapPy)+" > /opt/tend-swap/python3 && chmod 755 /opt/tend-swap/python3", "rm -rf /opt/tend-swap")
		cfg := func(python string) *graph.Graph {
			return h.graph(`
python_venv "app" {
  path   = "` + venv + `"
  python = "` + python + `"
  user   = "tend-tester"
}`)
		}
		h.apply(cfg("python3"))
		pvMarker(h, venv, "tend-tester")
		h.as("tend-tester", "sed -i 's/^version = .*/version = 3.1.0/' "+venv+"/pyvenv.cfg")
		err := pvApplyErr(h, cfg("/opt/tend-swap/python3"))
		if err == nil || !strings.Contains(err.Error(), "tend-swap swapped the environment") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls -A /opt/tend-decoy; cat /opt/tend-decoy/precious"); got != "precious\nkeep\n" {
			t.Fatalf("tend acted in /opt/tend-decoy through tester's link:\n%s", h.sh("ls -laR /opt/tend-decoy"))
		}
		// What was there is back in the environment, wherever it went.
		h.sh("rm " + venv + " && mv " + venv + ".real " + venv)
		if !pvHasMarker(h, venv) {
			t.Fatal("packages gone after a failed rebuild")
		}
		if got := h.sh("ls -A " + venv); strings.Contains(got, ".tend-rebuild-") {
			t.Fatalf("stash left: %s", got)
		}
		h.apply(cfg("python3"))
		if pvHasMarker(h, venv) {
			t.Fatal("not rebuilt")
		}
		if got := pvNotOwnedBy(h, venv, "tend-tester"); got != "" {
			t.Fatalf("not tester's: %s", got)
		}

		// Root builds nothing in tester's directory.
		err = pvApplyErr(h, h.graph(`
python_venv "app" {
  path = "`+venv+`"
  user = "tend-tester"
}
python_venv "root" {
  path = "`+home+`/root-venv"
}`))
		if err == nil || !strings.Contains(err.Error(), home+`/root-venv could be swapped for a link while root works in it (tend-tester owns `+home+`): set user to the user it is for, or choose a directory only root can change`) {
			t.Fatalf("err = %v", err)
		}
		if h.exists(home + "/root-venv") {
			t.Fatal("root's environment made")
		}
	})
}

// tester points pyvenv.cfg at root's environment's: tend reads and writes
// neither.
func TestPythonVenvRefusesLinkedCfg(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		h.fixture("python3 -m venv --without-pip /opt/tend-victim", "rm -rf /opt/tend-victim")
		before := h.sh("cat /opt/tend-victim/pyvenv.cfg")
		const venv = "/opt/tend-linked"
		h.apply(pvVenv(h, venv, "tend-tester", false))
		h.as("tend-tester", "ln -sf /opt/tend-victim/pyvenv.cfg "+venv+"/pyvenv.cfg")
		_, err := h.target.Plan(context.Background(), pvVenv(h, venv, "tend-tester", true))
		if err == nil || !strings.Contains(err.Error(), venv+"/pyvenv.cfg is a symlink, which tend does not follow in an environment: replace it with the file, or remove the environment") {
			t.Fatalf("err = %v", err)
		}
		if after := h.sh("cat /opt/tend-victim/pyvenv.cfg"); after != before {
			t.Fatalf("root's environment changed:\n%s", after)
		}
		// Removal deletes the environment, the link with it, and nothing
		// it leads to.
		h.apply(h.graph(""))
		if h.exists(venv) {
			t.Fatal("environment left")
		}
		if after := h.sh("cat /opt/tend-victim/pyvenv.cfg"); after != before {
			t.Fatalf("root's environment changed:\n%s", after)
		}
	})
}

// Two names for tester's uid: the environment of the second converges. A Mac's
// users are made by its own tools, which give each a uid of its own.
func TestPythonVenvAliasUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.findutils()
		h.user("tend-tester")
		pvPython(h)
		h.fixture("useradd -o -u $(id -u tend-tester) -g $(id -g tend-tester) -M -s /bin/sh tend-alias", "userdel tend-alias")
		const venv = "/opt/tend-alias"
		p := h.apply(pvVenv(h, venv, "tend-alias", false))
		if got := summary(p); got != "python_venv.app:create" {
			t.Fatalf("got %s", got)
		}
		if got := pvCreated(p, "python_venv.app", "owners"); fmt.Sprint(got) != "[tend-tester]" {
			t.Fatalf("owners: %v", got)
		}
		if got := h.sh("find " + venv + " ! -uid $(id -u tend-tester)"); got != "" {
			t.Fatalf("not tester's uid: %s", got)
		}
	})
}

// tester names their own interpreter, as with a uv_python under their
// home: tend runs it only as tester, never as root, at the plan as at the
// build.
func TestPythonVenvRunsPythonAsItsUser(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		h.fixture("mkdir -m 777 /opt/tend-uids && touch /opt/tend-uids/log && chmod 666 /opt/tend-uids/log", "rm -rf /opt/tend-uids")
		const py = `#!/bin/sh
id -u >> /opt/tend-uids/log
exec python3 "$@"
`
		h.as("tend-tester", "mkdir -p ~/bin && printf '%s' "+quote(py)+" > ~/bin/python3 && chmod 755 "+h.home("tend-tester")+"/bin/python3")
		g := h.graph(`
python_venv "app" {
  path   = "/opt/tend-users-python"
  python = "` + h.home("tend-tester") + `/bin/python3"
  user   = "tend-tester"
}`)
		h.apply(g)
		// Another version, as after an upgrade: rebuilt.
		h.as("tend-tester", "sed -i 's/^version = .*/version = 3.1.0/' /opt/tend-users-python/pyvenv.cfg")
		if got := summary(h.apply(g)); got != "python_venv.app:update" {
			t.Fatalf("rebuild: %s", got)
		}
		if got, want := h.sh("sort -u /opt/tend-uids/log"), h.sh("id -u tend-tester"); got != want {
			t.Fatalf("tester's interpreter ran as %q, want only tester (%q)", got, want)
		}
	})
}

// pvSquat starts tester's loop in the directory dir: once wait says so, it
// keeps a .pth file in the site-packages of python3's version there. Were
// root to build where tester can write, ensurepip's Python would run it
// as root, and /opt/tend-pwned would hold "0". The loop stops when
// /opt/tend-squat-stop exists.
func pvSquat(h *host, dir, wait string) {
	h.t.Helper()
	h.fixture("rm -f /opt/tend-pwned /opt/tend-squat-stop", "touch /opt/tend-squat-stop; sleep 1; rm -f /opt/tend-pwned /opt/tend-squat-stop /opt/tend-squat.sh")
	loop := `cd ` + dir + ` || exit 1
` + wait + `
sp=lib/python` + pvVersion(h, "python3", "root") + `/site-packages
while [ ! -e /opt/tend-squat-stop ]; do
  mkdir -p $sp 2>/dev/null
  [ -e $sp/tend_squat.pth ] || echo 'import os; os.system("id -u > /opt/tend-pwned")' > $sp/tend_squat.pth 2>/dev/null
done
`
	h.sh("printf '%s' " + quote(loop) + " > /opt/tend-squat.sh && chmod 755 /opt/tend-squat.sh")
	h.as("tend-tester", "nohup sh /opt/tend-squat.sh >/dev/null 2>&1 </dev/null &")
}

// pvSquatDone stops pvSquat's loop and fails the test if root ran tester's
// .pth file; apply is the apply's error.
func pvSquatDone(h *host, apply error) {
	h.t.Helper()
	h.sh("touch /opt/tend-squat-stop; sleep 1")
	if h.exists("/opt/tend-pwned") {
		h.t.Fatalf("root ran tester's .pth file while building (apply: %v): /opt/tend-pwned holds %q", apply, h.sh("cat /opt/tend-pwned"))
	}
}

// Root builds only where root alone can write: tester's directory, given
// to root, leaves tester no way in, whether tend builds in it, adopts it
// or rebuilds it.
func TestPythonVenvRootBuildsAlone(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		sealed := func(dir string) {
			t.Helper()
			if got := h.sh("stat -c '%U %a' " + dir); got != "root 755\n" {
				t.Fatalf("%s: %s", dir, got)
			}
		}

		// An empty directory of tester's, for anyone to write in, in /opt,
		// which only root changes: built in once it is root's alone. The loop
		// starts writing once it is root's, which, before root seals it,
		// fails the apply instead.
		const venv = "/opt/tend-empty-venv"
		h.fixture("mkdir -m 777 "+venv+" && chown tend-tester: "+venv, "rm -rf "+venv)
		g := h.graph(`
python_venv "app" {
  path = "` + venv + `"
}`)
		pvSquat(h, venv, `while [ -z "$(find . -prune -user root)" ]; do [ -e /opt/tend-squat-stop ] && exit 0; done`)
		if got := summary(h.plan(g)); got != "python_venv.app:create" {
			t.Fatalf("plan %s", got)
		}
		err := pvApplyErr(h, g)
		pvSquatDone(h, err)
		if err == nil {
			sealed(venv)
			h.apply(h.graph(""))
		} else if !strings.Contains(err.Error(), venv+" is not empty any more") {
			t.Fatalf("err = %v", err)
		}

		// tester's own environment, in /opt, which only root changes, left
		// for anyone to write in: adopted as root's, rebuilt by root alone.
		const users = "/opt/tend-users-venv"
		h.fixture("mkdir "+users+" && chown tend-tester: "+users, "rm -rf "+users)
		h.as("tend-tester", "python3 -m venv --without-pip "+users+" && chmod 777 "+users+" && sed -i 's/^version = .*/version = 3.1.0/' "+users+"/pyvenv.cfg")
		pvSquat(h, users, "")
		err = pvApplyErr(h, h.graph(`
python_venv "app" {
  path = "`+users+`"
}`))
		pvSquatDone(h, err)
		if err != nil {
			t.Fatalf("adopt and rebuild: %v", err)
		}
		sealed(users)
	})
}

// ownTree walks the environment as root while tester keeps swapping a
// directory of theirs in it for a link to a root-only directory: it never
// leaves the environment, so what the link leads to stays root's.
func TestPythonVenvOwnTreeStaysInTheEnvironment(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend-own"
		h.fixture("mkdir -m 755 /opt/tend-own-victim && echo secret > /opt/tend-own-victim/secret && chmod 600 /opt/tend-own-victim/secret && rm -f /opt/tend-own-stop",
			"touch /opt/tend-own-stop; sleep 1; rm -rf /opt/tend-own-victim /opt/tend-own-stop")
		g := pvVenv(h, venv, "tend-tester", false)
		h.apply(g)
		swap := `import ctypes, os
libc = ctypes.CDLL(None, use_errno=True)
os.chdir("/opt/tend-own")
while not os.path.exists("/opt/tend-own-stop"):
    libc.renameat2(-100, b"d", -100, b"dlink", 2)
`
		if h.mac {
			swap = strings.Replace(swap, "renameat2(-100, b\"d\", -100,", "renameatx_np(-2, b\"d\", -2,", 1)
		}
		h.as("tend-tester", "mkdir "+venv+"/d && ln -s /opt/tend-own-victim "+venv+"/dlink && printf '%s' "+quote(swap)+" > ~/swap.py && (nohup python3 -B ~/swap.py >/dev/null 2>&1 </dev/null &)")
		const applies = 30
		for i := 1; i <= applies; i++ {
			// Root leaves a file, as root running pip does: owners drift,
			// and the apply gives the tree to tester.
			h.sh(fmt.Sprintf("touch %s/lib/stray-%d", venv, i))
			if p, err := h.target.Plan(context.Background(), g); err == nil {
				h.target.Apply(context.Background(), g, p, nil)
			}
			if got := h.sh("stat -c %U /opt/tend-own-victim/secret"); got != "root\n" {
				h.sh("touch /opt/tend-own-stop; sleep 1")
				t.Fatalf("after %d applies, root's /opt/tend-own-victim/secret is %s's", i, strings.TrimSpace(got))
			}
		}
		h.sh("touch /opt/tend-own-stop; sleep 1")
		h.apply(g)
		if got := pvNotOwnedBy(h, venv, "tend-tester"); got != "" {
			t.Fatalf("not tester's: %s", got)
		}
	})
}

// Another build of the same version in the same directory, free-threaded
// CPython or PyPy, keeps its packages elsewhere: switching python to it
// rebuilds the environment, and back again.
func TestPythonVenvSwitchesBuild(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.user("tend-tester")
		var pairs [][2]string
		if h.root("dnf install -y -q python3.14 python3.14-freethreading >/dev/null 2>&1").Run() == nil {
			pairs = append(pairs, [2]string{"python3.14", "python3.14t"})
		}
		if h.root("dnf install -y -q python3.12 pypy3.12 >/dev/null 2>&1").Run() == nil {
			pairs = append(pairs, [2]string{"python3.12", "pypy3.12"})
		}
		if len(pairs) == 0 {
			t.Skip("dnf offers no second build of one Python version here")
		}
		const which = `-B -c 'import sys, sysconfig; print(sys.implementation.name, sys.version_info[:2], sysconfig.get_config_var("Py_GIL_DISABLED"))'`
		for i, pair := range pairs {
			venv := fmt.Sprintf("/opt/tend-build-%d", i)
			cfg := func(python string) *graph.Graph {
				return h.graph(`
python_venv "app" {
  path   = "` + venv + `"
  python = "` + python + `"
  user   = "tend-tester"
}`)
			}
			h.apply(cfg(pair[0]))
			for _, python := range []string{pair[1], pair[0]} {
				pvMarker(h, venv, "tend-tester")
				p := h.apply(cfg(python))
				if summary(p) != "python_venv.app:update" {
					t.Fatalf("python %s: plan %s", python, summary(p))
				}
				if got, want := h.sh(venv+"/bin/python "+which), h.sh(python+" "+which); got != want {
					t.Fatalf("python %s (%s): bin/python runs %s, want %s", python, pvDiff(p.Changes[0].Diff), got, want)
				}
				if pvHasMarker(h, venv) {
					t.Fatalf("python %s: not rebuilt", python)
				}
			}
			h.apply(h.graph(""))
		}
	})
}

// An attribute the lifecycle ignores keeps what was done to it by hand
// when the environment is rebuilt or changed for another one.
func TestPythonVenvIgnored(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend-ignored"
		cfg := func(ignore string, systemSite bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
python_venv "app" {
  path                 = "%s"
  user                 = "tend-tester"
  system_site_packages = %v

  lifecycle {
    ignore_changes = ["%s"]
  }
}`, venv, systemSite, ignore))
		}
		ignored := func(g *graph.Graph) {
			t.Helper()
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
			}
		}
		version := pvVersion(h, "python3", "tend-tester")
		// As after an upgrade of the host's Python.
		otherPython := "sed -i 's/^version = .*/version = 3.1.0/' " + venv + "/pyvenv.cfg"
		rebuilt := func(want bool) {
			t.Helper()
			if pvHasMarker(h, venv) == want {
				t.Fatalf("rebuilt: %v, want %v", !want, want)
			}
		}

		// system_site_packages set by hand, then a rebuild.
		h.apply(cfg("system_site_packages", false))
		h.sh("sed -i 's/^include-system-site-packages = false$/include-system-site-packages = true/' " + venv + "/pyvenv.cfg")
		ignored(cfg("system_site_packages", false))
		pvMarker(h, venv, "tend-tester")
		h.sh(otherPython)
		if got := summary(h.apply(cfg("system_site_packages", false))); got != "python_venv.app:update" {
			t.Fatalf("got %s", got)
		}
		rebuilt(true)
		if got := pvSystemSite(h, venv); got != "True" {
			t.Fatalf("system site-packages seen after the rebuild: %s", got)
		}
		// Changed in the config, it is set.
		h.apply(cfg("python", true))
		h.apply(cfg("python", false))
		if got := pvSystemSite(h, venv); got != "False" {
			t.Fatalf("system site-packages seen: %s", got)
		}

		// Another Python by hand, then system_site_packages: no rebuild.
		pvMarker(h, venv, "tend-tester")
		h.sh(otherPython)
		ignored(cfg("python", false))
		h.apply(cfg("python", true))
		rebuilt(false)
		if got := h.sh("grep -E '^(version|include)' " + venv + "/pyvenv.cfg | sort"); got != "include-system-site-packages = true\nversion = 3.1.0\n" {
			t.Fatalf("pyvenv.cfg: %q", got)
		}

		// Files given to root by hand stay root's while another attribute
		// is set in place; a rebuild still works, and makes them anew.
		h.sh("sed -i 's/^version = .*/version = " + version + ".0/' " + venv + "/pyvenv.cfg")
		h.apply(cfg("owners", true))
		h.sh("chown root " + venv + " " + venv + "/lib")
		ignored(cfg("owners", true))
		h.apply(cfg("owners", false))
		if got := h.sh("stat -c %U " + venv + " " + venv + "/lib " + venv + "/bin"); got != "root\nroot\ntend-tester\n" {
			t.Fatalf("owners: %q", got)
		}
		h.sh(otherPython)
		h.apply(cfg("owners", false))
		rebuilt(true)
		if got := pvNotOwnedBy(h, venv, "tend-tester"); got != "" {
			t.Fatalf("not tester's: %s", got)
		}
	})
}

// TestPythonVenvIgnoredPythonUpgraded: another Python is at the ignored python by
// now, put there since the last apply or by an earlier resource of this one. The
// environment with its packages stays, until the config names another python.
func TestPythonVenvIgnoredPythonUpgraded(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv, python, upgraded = "/opt/tend-ignored-late", "/opt/tend-ignored-python", "/opt/tend-ignored-upgraded"
		first := `printf '#!/bin/sh\nexec python3 "$@"\n' > ` + python + " && chmod 755 " + python
		h.fixture(first, "rm -f "+python+" "+upgraded)
		cfg := func(before, after, python string, systemSite bool) *graph.Graph {
			return h.graph(before + fmt.Sprintf(`
python_venv "app" {
  path                 = %q
  python               = %q
  user                 = "tend-tester"
  system_site_packages = %v
  depends_on           = [%s]

  lifecycle {
    ignore_changes = ["python"]
  }
}`, venv, python, systemSite, after))
		}
		// It says it is 3.1, as another version would, when tend asks.
		upgrade := `printf '#!/bin/sh\ncase "$2" in -c) python3 "$@" | sed 1s,.*,3.1,;; *) exec python3 "$@";; esac\n' > ` + python + " && touch " + upgraded
		stays := func(systemSite string) {
			t.Helper()
			if got := strings.Fields(h.sh(python + " -I -c 'print(3)'")); !slices.Equal(got, []string{"3.1"}) {
				t.Fatalf("the upgraded Python says %q", got)
			}
			if !pvHasMarker(h, venv) || pvSystemSite(h, venv) != systemSite {
				t.Fatalf("packages kept: %v, system site-packages seen: %s", pvHasMarker(h, venv), pvSystemSite(h, venv))
			}
		}
		h.apply(cfg("", "", python, false))
		pvMarker(h, venv, "tend-tester")
		h.sh(upgrade)
		if got := summary(h.apply(cfg("", "", python, false))); got != "" {
			t.Fatalf("upgraded since: got %s", got)
		}
		stays("False")

		h.sh("rm " + upgraded + " && " + first)
		h.apply(cfg(lateExec(upgrade, upgraded), "exec.late", python, true))
		stays("True")

		// On another Python by hand, it stays there too.
		h.sh("sed -i 's/^version = .*/version = 3.2.0/' " + venv + "/pyvenv.cfg")
		if got := summary(h.apply(cfg("", "", python, true))); got != "exec.late:delete" {
			t.Fatalf("got %s", got)
		}
		stays("True")
		if got := summary(h.apply(cfg("", "", "python3", true))); got != "python_venv.app:update" || pvHasMarker(h, venv) {
			t.Fatalf("got %s, packages kept: %v", got, pvHasMarker(h, venv))
		}
	})
}

// TestPythonVenvIgnoredOwners: with owners ignored, a rebuild throws away
// files its user may not have, takes over only the directories it builds in
// or keeps, and leaves what another resource manages in one as it is.
func TestPythonVenvIgnoredOwners(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		pvPython(h)
		const venv = "/opt/tend-ignored-owners"
		const secret = "/opt/tend-ignored-owners.secret"
		app := `
python_venv "app" {
  path = "` + venv + `"
  user = "tend-tester"

  lifecycle {
    ignore_changes = ["owners"]
  }
}`
		h.apply(h.graph(app))
		h.sh("mkdir " + venv + "/etc")
		g := h.graph(app + `
file "conf" {
  path       = "` + venv + `/etc/app.conf"
  content    = "kept"
  mode       = "0600"
  depends_on = [python_venv.app]
}`)
		h.apply(g)
		h.fixture("umask 077; echo secret > "+secret, "rm -f "+secret)
		h.sh("umask 077; echo secret > " + venv + "/root.conf; ln " + secret + " " + venv + "/linked")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
		}

		// As after an upgrade of the host's Python.
		h.sh("sed -i 's/^version = .*/version = 3.1.0/' " + venv + "/pyvenv.cfg")
		if got := summary(h.apply(g)); got != "python_venv.app:update" {
			t.Fatalf("got %s", got)
		}
		if h.exists(venv+"/root.conf") || h.exists(venv+"/linked") {
			t.Fatal("not rebuilt")
		}
		if got := h.sh("stat -c '%U %n' " + venv + " " + venv + "/etc " + venv + "/bin " + venv + "/etc/app.conf " + secret); got != "tend-tester "+venv+"\ntend-tester "+venv+"/etc\ntend-tester "+venv+"/bin\nroot "+venv+"/etc/app.conf\nroot "+secret+"\n" {
			t.Fatalf("owners: %s", got)
		}
		if got := h.sh("cat " + venv + "/etc/app.conf"); got != "kept" {
			t.Fatalf("app.conf: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// pvPlant has user leave a .pth file in the site-packages of the environment
// venv: root running its Python from then on leaves /etc/tend-pwned.
func pvPlant(h *host, venv, user string) {
	h.t.Helper()
	h.as(user, `echo 'import os; os.getuid() or open("/etc/tend-pwned", "w")' > "$(ls -d `+venv+`/lib/python*/site-packages)/planted.pth"`)
}

// An environment for root that another user owns, or something in it, is rebuilt
// rather than given to root, who would run what they left in it. The plan says
// what goes.
func TestPythonVenvTakenFromAUser(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		h.user("tend-heir")
		pvPython(h)
		h.fixture("rm -f /etc/tend-pwned", "rm -f /etc/tend-pwned")
		const dir = "/opt/tend-taken"
		h.fixture("mkdir "+dir, "rm -rf "+dir)
		// Made by tester, in a directory that only root can change.
		made := func(venv string) {
			t.Helper()
			h.sh("mkdir " + venv + " && chown tend-tester: " + venv)
			h.as("tend-tester", "/usr/bin/python3 -m venv --without-pip "+venv)
			pvPlant(h, venv, "tend-tester")
		}
		cfg := func(venv, user, more string) *graph.Graph {
			if !strings.Contains(more, "python =") {
				more += "  python = \"/usr/bin/python3\"\n" // on the Mac python3 is another for root than for a user
			}
			return h.graph("python_venv \"app\" {\n  path = \"" + venv + "\"\n  user = \"" + user + "\"\n" + more + "}\n")
		}
		// taken applies g, which rebuilds venv for root, once the plan has said
		// that something at or in owned is tester's.
		taken := func(g *graph.Graph, action, owned, venv string) {
			t.Helper()
			p := h.plan(g)
			if got := pvDiff(p.Changes[0].Diff); summary(p) != "python_venv.app:"+action || !strings.Contains(got, "tend-tester a rebuild removes everything in it that no other resource manages, since tend-tester owns "+owned) || !strings.HasSuffix(got, "] -> [root]") {
				t.Fatalf("%s: plan %s: %s", venv, summary(p), got)
			}
			h.apply(g)
			if got := h.sh(venv + "/bin/python -B -m pip --version; stat -c %a " + venv + "; ls /etc/tend-pwned 2>&1 || true"); !strings.HasPrefix(got, "pip ") || !strings.Contains(got, "\n755\n") || !strings.Contains(got, "No such file") {
				t.Fatalf("%s: %s", venv, got)
			}
			if got := pvNotOwnedBy(h, venv, "root"); got != "" {
				t.Fatalf("not root's: %s", got)
			}
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("not converged: %s %+v", summary(p), p.Drift)
			}
		}

		// Adopted, left for anyone to write in. Another resource's file stays.
		venv := dir + "/adopted"
		made(venv)
		h.as("tend-tester", "mkdir "+venv+"/etc && echo -n kept > "+venv+"/etc/conf && chmod 777 "+venv+" "+venv+"/etc")
		taken(h.graph(`
python_venv "app" {
  path   = "`+venv+`"
  python = "/usr/bin/python3"
}
file "conf" {
  path       = "`+venv+`/etc/conf"
  content    = "kept"
  depends_on = [python_venv.app]
}`), "create(adopt) file.conf:create(adopt)", venv, venv)
		if got := h.sh("cat " + venv + "/etc/conf"); got != "kept" {
			t.Fatalf("conf: %q", got)
		}
		h.apply(h.graph(removed("python_venv.app", "delete") + removed("file.conf", "delete")))

		// Only its directory is root's.
		venv = dir + "/inside"
		made(venv)
		h.sh("chown root: " + venv)
		taken(cfg(venv, "root", ""), "create(adopt)", venv+"/", venv)
		h.apply(h.graph(removed("python_venv.app", "delete")))

		// tester's in the config too, until its user changes.
		venv = dir + "/passed"
		h.apply(cfg(venv, "tend-tester", ""))
		pvPlant(h, venv, "tend-tester")
		taken(cfg(venv, "root", ""), "update", venv, venv)

		// Anything in it counts, since a .pth file can name any directory.
		pvMarker(h, venv, "root")
		h.sh("mkdir " + venv + "/var && touch " + venv + "/var/app.py && chown -R tend-tester: " + venv + "/var")
		taken(cfg(venv, "root", ""), "update", venv+"/var", venv)
		if pvHasMarker(h, venv) {
			t.Fatal("not rebuilt")
		}

		// One that passes to another user than root is not rebuilt.
		pvMarker(h, venv, "root")
		h.apply(cfg(venv, "tend-heir", ""))
		if got := pvNotOwnedBy(h, venv, "tend-heir"); got != "" || !pvHasMarker(h, venv) {
			t.Fatalf("not tend-heir's: %q; packages kept: %v", got, pvHasMarker(h, venv))
		}
		h.apply(h.graph(""))

		// Owners that the lifecycle ignores stay, while something else is set.
		const owners = "  lifecycle {\n    ignore_changes = [\"owners\"]\n  }\n"
		venv = dir + "/owners"
		h.apply(cfg(venv, "root", owners))
		h.sh("touch " + venv + "/lib/left && chown tend-tester " + venv + "/lib/left")
		if p := h.plan(cfg(venv, "root", owners)); !p.Empty() || p.HasDrift() {
			t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
		}
		h.apply(cfg(venv, "root", "  system_site_packages = true\n"+owners))
		if got := h.sh("stat -c %U " + venv + "/lib/left"); got != "tend-tester\n" {
			t.Fatalf("left: %s", got)
		}
		h.apply(h.graph(""))

		// An ignored python is the one it has: rebuilt on that when the config
		// names it, and refused, with nothing changed, when it names another.
		const python = "  lifecycle {\n    ignore_changes = [\"python\"]\n  }\n"
		venv = dir + "/python"
		h.apply(cfg(venv, "tend-tester", python))
		home := strings.TrimSpace(h.sh("grep '^home = ' " + venv + "/pyvenv.cfg"))
		h.sh("sed -i 's,^home = .*,home = /nowhere,' " + venv + "/pyvenv.cfg")
		if err := pvApplyErr(h, cfg(venv, "root", python)); err == nil || !strings.Contains(err.Error(), "python is in ignore_changes: it runs on Python ") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("stat -c %U " + venv + " " + venv + "/pyvenv.cfg; grep ^home " + venv + "/pyvenv.cfg"); got != "tend-tester\ntend-tester\nhome = /nowhere\n" {
			t.Fatalf("changed: %s", got)
		}
		h.sh("sed -i 's,^home = .*," + home + ",' " + venv + "/pyvenv.cfg")
		taken(cfg(venv, "root", python), "update", venv, venv)
		h.apply(h.graph(""))

		// A failed rebuild leaves what was there, still tester's.
		const noVenv = `#!/bin/sh
case " $* " in *" venv "*) echo "tend-py builds no venv" >&2; exit 1;; esac
exec python3 "$@"
`
		h.fixture("mkdir -p /opt/tend-py && printf '%s' "+quote(noVenv)+" > /opt/tend-py/python3 && chmod 755 /opt/tend-py/python3", "rm -rf /opt/tend-py")
		venv = dir + "/failed"
		made(venv)
		if err := pvApplyErr(h, cfg(venv, "root", "  python = \"/opt/tend-py/python3\"\n")); err == nil || !strings.Contains(err.Error(), "tend-py builds no venv") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("stat -c %U " + venv + "/lib/python*/site-packages/planted.pth; ls -A " + venv); !strings.HasPrefix(got, "tend-tester\n") || strings.Contains(got, ".tend-rebuild-") {
			t.Fatalf("after a failed rebuild: %s", got)
		}
		taken(cfg(venv, "root", ""), "create(adopt)", venv+"/", venv)
		h.apply(h.graph(removed("python_venv.app", "delete")))
	})
}
