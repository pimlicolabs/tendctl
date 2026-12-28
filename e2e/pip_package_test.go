package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// pipPython makes sure the host has a Python with venv support, outside
// tend, and returns its command: python3, or python3.12 on EL8, whose
// python3 is 3.6 (pip 9). On the Mac python3 is Apple's, for root and
// for a user who did not install Homebrew.
func pipPython(h *host) string {
	h.t.Helper()
	if h.mac {
		pvPython(h)
		return "python3"
	}
	py, pkg := "python3", "python3"
	switch {
	case h.family == "debian":
		pkg = "python3-venv"
	case h.os.ID != "fedora" && strings.HasPrefix(h.os.VersionID, "8"):
		py, pkg = "python3.12", "python3.12"
	}
	if h.root(py+" -c 'import ensurepip, venv'").Run() != nil {
		h.install(pkg)
	}
	return py
}

// pipVenv makes a virtual environment at path, owned by owner, as a fixture
// removed with rm -rf. Unless oldPip, a pip below 22.2, which cannot check
// extras, is upgraded to 24.3.1. On the Mac pip keeps its cache in it: root's
// Library/Caches is not the test's to clean.
func (h *host) pipVenv(path, owner string, oldPip bool) {
	h.t.Helper()
	py := pipPython(h)
	h.fixture("mkdir -p "+path+" && chown "+owner+": "+path, "rm -rf "+path)
	cmd := py + " -m venv " + path
	if h.mac {
		cmd += " && " + pipCache(path)
	}
	if !oldPip {
		cmd += " && " + path + `/bin/python -c 'import pip, sys; sys.exit(tuple(map(int, pip.__version__.split(".")[:2])) < (22, 2))'` +
			" || " + path + "/bin/python -m pip install -q --disable-pip-version-check pip==24.3.1"
	}
	if owner == "root" {
		h.sh(cmd)
	} else {
		h.as(owner, cmd)
	}
}

// pipCache is a command that has the pip of venv keep its cache in it.
func pipCache(venv string) string {
	return `printf '[global]\ncache-dir = ` + venv + `/tend-cache\n' > ` + venv + "/pip.conf"
}

// pipInstalled is the version of a package installed in venv, as Python's
// importlib.metadata finds it, or "" when it is not installed.
func pipInstalled(h *host, venv, name string) string {
	h.t.Helper()
	const script = "import importlib.metadata as m, sys\ntry: print(m.version(sys.argv[1]))\nexcept m.PackageNotFoundError: pass"
	return strings.TrimSpace(h.sh(venv + "/bin/python -B -c " + quote(script) + " " + name))
}

// pipHas fails the test unless venv has these packages at these versions,
// "" for not installed.
func pipHas(h *host, venv string, want map[string]string) {
	h.t.Helper()
	for name, version := range want {
		if got := pipInstalled(h, venv, name); got != version {
			h.t.Fatalf("%s in %s: version %q, want %q", name, venv, got, version)
		}
	}
}

// pipDrift fails unless the plan shows drift on attr of addr alone, and
// that resource's update.
func pipDrift(t *testing.T, p *engine.Plan, addr, attr string) {
	t.Helper()
	if len(p.Drift) != 1 || p.Drift[0].Address != addr || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != attr || summary(p) != addr+":update" {
		t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
	}
}

// pipApplyErr plans and applies g, and returns the apply's error.
func pipApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// pipApplyLogs applies g as h.apply does, and returns what it logged.
func pipApplyLogs(h *host, g *graph.Graph) []string {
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
		h.t.Fatalf("not converged after apply: %s %+v", summary(again), again.Drift)
	}
	return logs
}

// pipWheel downloads six 1.16.0's wheel into dir with venv's pip, as a
// fixture, and returns its path.
func pipWheel(h *host, venv, dir string) string {
	h.t.Helper()
	h.fixture("mkdir -p "+dir+" && "+venv+"/bin/python -m pip download -q --disable-pip-version-check --no-deps -d "+dir+" six==1.16.0", "rm -rf "+dir)
	return dir + "/six-1.16.0-py2.py3-none-any.whl"
}

// pipUv installs uv 0.14.0 in a tools venv and links it as
// /usr/local/bin/uv, as fixtures, then makes a venv with it at venv, owned
// by root. It skips where a uv is there already. uv run as root fills
// root's cache: it goes at the end when it was not there before.
//
// On the Mac uv is Homebrew's, which root does not run: the venv is a
// user's. pipUv returns uv and the owner of the venv.
func pipUv(h *host, tools, venv string) (uv, owner string) {
	h.t.Helper()
	py := pipPython(h)
	if h.mac {
		uv, owner = "/opt/homebrew/bin/uv", "tend-tester"
		h.macTool("uv", "uv")
		h.user(owner)
		h.fixture("mkdir "+venv+" && chown "+owner+": "+venv, "rm -rf "+venv)
		h.as(owner, uv+" venv -q --python "+py+" "+venv)
		return uv, owner
	}
	uv, owner = "/usr/local/bin/uv", "root"
	if h.exists(uv) {
		h.t.Skip(uv + " is there already")
	}
	if !h.exists("/root/.cache/uv") {
		h.fixture("true", "rm -rf /root/.cache/uv")
	}
	h.pipVenv(tools, "root", false)
	h.sh(tools + "/bin/python -m pip install -q --disable-pip-version-check uv==0.14.0")
	h.fixture("ln -s "+tools+"/bin/uv "+uv, "rm -f "+uv)
	h.fixture(uv+" venv -q --python "+py+" "+venv, "rm -rf "+venv)
	return uv, owner
}

// TestPipPackageLifecycle: created in a venv of another user, as that
// user; a version change is an update; a hand change of a pinned version
// is drift, and of an unpinned one is not; removal uninstalls it.
func TestPipPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-tester")
		const venv = "/opt/tend-pip-life"
		h.pipVenv(venv, "tend-tester", false)
		cfg := func(version string) *graph.Graph {
			return h.graph(`
pip_package "six" {
  venv = "` + venv + `"
  name = "six"
  ` + version + `
}`)
		}
		if got := summary(h.apply(cfg(`version = "1.16.0"`))); got != "pip_package.six:create" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "1.16.0"})
		if got := h.sh("stat -c %U " + venv + "/lib/python3*/site-packages/six.py"); got != "tend-tester\n" {
			t.Fatalf("six.py is owned by %q", got)
		}

		if got := summary(h.apply(cfg(`version = "1.17.0"`))); got != "pip_package.six:update" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "1.17.0"})

		// A pinned version changed by hand is drift, put back.
		h.as("tend-tester", venv+"/bin/python -m pip install -q --disable-pip-version-check six==1.16.0")
		pipDrift(t, h.plan(cfg(`version = "1.17.0"`)), "pip_package.six", "version")
		h.apply(cfg(`version = "1.17.0"`))
		pipHas(h, venv, map[string]string{"six": "1.17.0"})

		// Unpinned, a downgrade by hand is not drift.
		if got := summary(h.apply(cfg(""))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		h.as("tend-tester", venv+"/bin/python -m pip install -q --disable-pip-version-check six==1.16.0")
		if p := h.plan(cfg("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned downgrade: %s %+v", summary(p), p.Drift)
		}

		if got := summary(h.apply(h.graph(""))); got != "pip_package.six:delete" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": ""})
	})
}

// TestPipPackageVersionPadded: a version is matched as == does, so "1.16"
// holds the 1.16.0 pip installs, and the plan after is empty.
func TestPipPackageVersionPadded(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-padded"
		h.pipVenv(venv, "root", false)
		cfg := h.graph(`
pip_package "six" {
  venv    = "` + venv + `"
  name    = "six"
  version = "1.16"
}`)
		if got := summary(h.apply(cfg)); got != "pip_package.six:create" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "1.16.0"})
		if p := h.plan(cfg); !p.Empty() {
			t.Fatalf("after create: %s", summary(p))
		}
		if got := summary(h.apply(h.graph(""))); got != "pip_package.six:delete" {
			t.Fatalf("got %s", got)
		}
	})
}

// TestPipPackageExtras: extras added later install their dependencies; a
// dependency removed by hand is drift on extras; removal leaves it.
func TestPipPackageExtras(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-extras"
		h.pipVenv(venv, "root", false)
		cfg := func(extras string) *graph.Graph {
			return h.graph(`
pip_package "urllib3" {
  venv    = "` + venv + `"
  name    = "urllib3"
  version = "2.2.3"
  ` + extras + `
}`)
		}
		if got := summary(h.apply(cfg(""))); got != "pip_package.urllib3:create" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": ""})
		if got := summary(h.apply(cfg(`extras = ["Socks"]`))); got != "pip_package.urllib3:update" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": "1.7.1"})

		h.sh(venv + "/bin/python -m pip uninstall -q -y PySocks")
		pipDrift(t, h.plan(cfg(`extras = ["socks"]`)), "pip_package.urllib3", "extras")
		h.apply(cfg(`extras = ["socks"]`))
		pipHas(h, venv, map[string]string{"PySocks": "1.7.1"})

		h.apply(h.graph(""))
		pipHas(h, venv, map[string]string{"urllib3": "", "PySocks": "1.7.1"})
	})
}

// TestPipPackageAdopted: packages there before tend are adopted, under
// names written in any PEP 503 form; removing them needs a decision, which
// uninstalls one and leaves the other at the version tend installed.
func TestPipPackageAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-adopt"
		h.pipVenv(venv, "root", false)
		h.sh(venv + "/bin/python -m pip install -q --disable-pip-version-check six==1.16.0 junit-xml==1.9")
		g := h.graph(`
pip_package "six" {
  venv    = "` + venv + `"
  name    = "Six"
  version = "1.17.0"
}
pip_package "junit" {
  venv = "` + venv + `"
  name = "Junit_XML"
}`)
		if got := summary(h.apply(g)); got != "pip_package.six:create(adopt) pip_package.junit:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "1.17.0", "junit-xml": "1.9"})
		h.undecided(h.graph(""), "pip_package.junit", "pip_package.six")
		pipHas(h, venv, map[string]string{"six": "1.17.0", "junit-xml": "1.9"})
		h.apply(h.graph(removed("pip_package.six", "forget") + removed("pip_package.junit", "delete")))
		pipHas(h, venv, map[string]string{"six": "1.17.0", "junit-xml": ""})
	})
}

// TestPipPackageKeepsWhatOthersNeed: removing a package another installed
// package needs keeps it, and says so.
func TestPipPackageKeepsWhatOthersNeed(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-keep"
		h.pipVenv(venv, "root", false)
		dateutil := `
pip_package "dateutil" {
  venv    = "` + venv + `"
  name    = "python-dateutil"
  version = "2.9.0.post0"
}`
		g := h.graph(`
pip_package "six" {
  venv    = "` + venv + `"
  name    = "six"
  version = "1.17.0"
}` + dateutil)
		h.apply(g)
		pipHas(h, venv, map[string]string{"six": "1.17.0", "python-dateutil": "2.9.0.post0"})
		logs := pipApplyLogs(h, h.graph(dateutil))
		if want := "keeping six in " + venv + ": python-dateutil needs it"; !slices.Contains(logs, want) {
			t.Fatalf("logs %q, want %q", logs, want)
		}
		pipHas(h, venv, map[string]string{"six": "1.17.0"})
		h.sh(venv + "/bin/python -B -c 'import dateutil.tz'")
		h.apply(h.graph(""))
		pipHas(h, venv, map[string]string{"six": "1.17.0", "python-dateutil": ""})
	})
}

// TestPipPackageKeepsWhatExtrasNeed: removing a package that the extras of
// another installed package require keeps it, though pip show's
// Required-by leaves extras out, and the apply converges.
func TestPipPackageKeepsWhatExtrasNeed(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-keepx"
		h.pipVenv(venv, "root", false)
		pipKeepsWhatExtrasNeed(h, venv, "pip")
	})
}

// TestPipPackageUvKeepsWhatExtrasNeed: the same with installer uv, whose
// uv pip show leaves extras out too.
func TestPipPackageUvKeepsWhatExtrasNeed(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-uvkeepx"
		pipUv(h, "/opt/tend-pip-uvkeepx-tools", venv)
		pipKeepsWhatExtrasNeed(h, venv, "uv")
	})
}

// pipKeepsWhatExtrasNeed applies urllib3[socks] and PySocks with installer
// in venv, then removes PySocks: it stays, and the log says why.
func pipKeepsWhatExtrasNeed(h *host, venv, installer string) {
	h.t.Helper()
	urllib3 := `
pip_package "urllib3" {
  venv      = "` + venv + `"
  name      = "urllib3"
  version   = "2.2.3"
  extras    = ["socks"]
  installer = "` + installer + `"
}`
	h.apply(h.graph(urllib3 + `
pip_package "pysocks" {
  venv      = "` + venv + `"
  name      = "PySocks"
  version   = "1.7.1"
  installer = "` + installer + `"
}`))
	pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": "1.7.1"})
	g := h.graph(urllib3)
	if got := summary(h.plan(g)); got != "pip_package.pysocks:delete" {
		h.t.Fatalf("got %s", got)
	}
	logs := pipApplyLogs(h, g)
	if want := "keeping pysocks in " + venv + ": urllib3[socks] needs it"; !slices.Contains(logs, want) {
		h.t.Fatalf("logs %q, want %q", logs, want)
	}
	pipHas(h, venv, map[string]string{"PySocks": "1.7.1"})
	h.apply(h.graph(""))
	pipHas(h, venv, map[string]string{"urllib3": "", "PySocks": "1.7.1"})
}

// TestPipPackageLeaveTogether: packages leave the config with the
// packages that need them, which were created first, so they are removed
// last: each needed one is kept while what needs it is installed, then
// uninstalled after it, in the same apply, also when an extra needs it.
func TestPipPackageLeaveTogether(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-together"
		h.pipVenv(venv, "root", false)
		h.apply(h.graph(`
pip_package "dateutil" {
  venv    = "` + venv + `"
  name    = "python-dateutil"
  version = "2.9.0.post0"
}
pip_package "six" {
  venv    = "` + venv + `"
  name    = "six"
  version = "1.17.0"
}
pip_package "urllib3" {
  venv    = "` + venv + `"
  name    = "urllib3"
  version = "2.2.3"
  extras  = ["socks"]
}
pip_package "pysocks" {
  venv    = "` + venv + `"
  name    = "PySocks"
  version = "1.7.1"
}`))
		pipHas(h, venv, map[string]string{"python-dateutil": "2.9.0.post0", "six": "1.17.0", "urllib3": "2.2.3", "PySocks": "1.7.1"})
		empty := h.graph("")
		if got := summary(h.plan(empty)); got != "pip_package.pysocks:delete pip_package.urllib3:delete pip_package.six:delete pip_package.dateutil:delete" {
			t.Fatalf("got %s", got)
		}
		logs := pipApplyLogs(h, empty)
		for _, want := range []string{
			"keeping pysocks in " + venv + ": urllib3[socks] needs it",
			"removing pysocks in " + venv + " after all: what needed it is gone too",
			"keeping six in " + venv + ": python-dateutil needs it",
			"removing six in " + venv + " after all: what needed it is gone too",
		} {
			if !slices.Contains(logs, want) {
				t.Fatalf("logs %q, want %q", logs, want)
			}
		}
		pipHas(h, venv, map[string]string{"python-dateutil": "", "six": "", "urllib3": "", "PySocks": ""})
	})
}

// TestPipPackageLeavesBeforePip: a pip_package of the venv's own pip comes
// before those that run it, or the plan fails; so they leave together, pip
// last. Alone it stays, as they still run it.
func TestPipPackageLeavesBeforePip(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-self"
		h.pipVenv(venv, "root", false)
		// Its extras list pip, which they would keep.
		h.sh("if " + venv + "/bin/python -m pip show -q setuptools 2>/dev/null; then " + venv + "/bin/python -m pip uninstall -q -y --disable-pip-version-check setuptools; fi")
		six := func(extra string) string {
			return `
pip_package "six" {
  venv = "` + venv + `"
  name = "six"
  ` + extra + `
}`
		}
		pip := `
pip_package "pip" {
  venv = "` + venv + `"
  name = "pip"
}`
		if _, err := h.target.Plan(context.Background(), h.graph(pip+six(""))); err == nil || !strings.Contains(err.Error(), "pip_package.six must come after pip_package.pip, the pip it runs") {
			t.Fatalf("err = %v", err)
		}
		both := h.graph(pip + six("depends_on = [pip_package.pip]"))
		if got := summary(h.apply(both)); got != "pip_package.pip:create(adopt) pip_package.six:create" {
			t.Fatalf("got %s", got)
		}
		logs := pipApplyLogs(h, h.graph(six("")+removed("pip_package.pip", "delete")))
		if want := "keeping pip in " + venv + ": other pip_package resources run it"; !slices.Contains(logs, want) {
			t.Fatalf("logs %q, want %q", logs, want)
		}
		h.apply(both)
		if got := summary(h.apply(h.graph(removed("pip_package.pip", "delete")))); got != "pip_package.six:delete pip_package.pip:delete" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "", "pip": ""})
	})
}

// TestPipPackageOwnerGone: the venv's owner is deleted by hand, and the
// package leaves the config: nobody is left to run pip as, so it stays,
// rather than fail every apply from then on.
func TestPipPackageOwnerGone(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-orphan"
		remove := "userdel -r tend-orphan 2>/dev/null"
		if h.mac {
			h.user("tend-orphan")
			remove = "sysadminctl -deleteUser tend-orphan"
		} else {
			h.fixture("useradd tend-orphan", remove+" || true")
		}
		h.pipVenv(venv, "tend-orphan", false)
		h.apply(h.graph(`
pip_package "six" {
  venv = "` + venv + `"
  name = "six"
  version = "1.17.0"
}`))
		h.sh(remove)
		logs := pipApplyLogs(h, h.graph(""))
		if len(logs) != 1 || !strings.HasPrefix(logs[0], "keeping six: "+venv+" is owned by uid ") {
			t.Fatalf("logs %q", logs)
		}
		pipHas(h, venv, map[string]string{"six": "1.17.0"})
	})
}

// TestPipPackageSource: a package from a local wheel; a trigger reinstalls
// it, which repairs its files.
func TestPipPackageSource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-src"
		h.pipVenv(venv, "root", false)
		wheel := pipWheel(h, venv, "/opt/tend-pip-src-wheels")
		cfg := func(marker string) *graph.Graph {
			return h.graph(`
file "marker" {
  path    = "/opt/tend-pip-src.marker"
  content = "` + marker + `"
}
pip_package "six" {
  venv         = "` + venv + `"
  name         = "six"
  version      = "1.16.0"
  source       = "` + wheel + `"
  triggered_by = [file.marker]
}`)
		}
		if got := summary(h.apply(cfg("v1"))); got != "file.marker:create pip_package.six:create" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "1.16.0"})
		six := venv + "/lib/python3*/site-packages/six.py"
		h.sh("for f in " + six + "; do echo x >> $f; done")
		if got := summary(h.apply(cfg("v2"))); got != "file.marker:update pip_package.six:trigger" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("tail -n 1 " + six); got == "x\n" {
			t.Fatal("six.py was not reinstalled")
		}
		h.apply(h.graph(""))
		pipHas(h, venv, map[string]string{"six": ""})
	})
}

// TestPipPackageAdoptedOrigin: a package that a person installed from a file is
// not taken from the index instead, where one of its name and version is too, when
// a trigger reinstalls it.
func TestPipPackageAdoptedOrigin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-origin"
		h.pipVenv(venv, "root", false)
		pipAdoptedOrigin(h, venv, "pip", "root", venv+"/bin/python -m pip --disable-pip-version-check")
	})
}

func TestPipPackageUvAdoptedOrigin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-uvorigin"
		uv, owner := pipUv(h, "/opt/tend-pip-uvorigin-tools", venv)
		pipAdoptedOrigin(h, venv, "uv", owner, "VIRTUAL_ENV="+venv+" "+uv+" pip")
	})
}

// pipAdoptedOrigin does so with installer in owner's venv, where pip is the
// command of its installer.
func pipAdoptedOrigin(h *host, venv, installer, owner, pip string) {
	t := h.t
	t.Helper()
	// Its module has a main, which the index's has not.
	file, data := pipxWheel("six", "1.16.0", "")
	wheel := h.wheel(h.scratch("pip-origin"), file, data)
	run := func(cmd string) {
		t.Helper()
		if owner == "root" {
			h.sh(cmd)
		} else {
			h.as(owner, cmd)
		}
	}
	run(pip + " install -q " + wheel)
	marker := venv + ".marker"
	h.fixture("true", "rm -f "+marker)
	cfg := func(content, source string) *graph.Graph {
		return h.graph(`
file "marker" {
  path    = "` + marker + `"
  content = "` + content + `"
}
pip_package "six" {
  venv         = "` + venv + `"
  name         = "six"
  installer    = "` + installer + `"
  triggered_by = [file.marker]
  ` + source + `
}`)
	}
	theirs := func() bool {
		return h.root("grep -q 'def main' "+venv+"/lib/python3*/site-packages/six.py").Run() == nil
	}
	refused := func(what string, g *graph.Graph) {
		t.Helper()
		want := "six was installed from " + wheel + ", which a reinstall by tend would replace with the package of that name on the index: set source, or uninstall it first"
		if err := pipApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %s", what, err, want)
		}
		if !theirs() {
			t.Fatalf("%s: six is the index's now", what)
		}
	}

	// The file that triggers it is made in the apply that adopts it.
	refused("triggered as it is adopted", cfg("1", ""))
	refused("the trigger that is still due", cfg("1", ""))
	h.apply(cfg("1", `source = "`+wheel+`"`))
	if !theirs() {
		t.Fatal("not installed from source")
	}
	refused("without its source again", cfg("2", ""))

	// Uninstalled by hand, it comes from the index, and a trigger's reinstall
	// too.
	yes := " -y"
	if installer == "uv" {
		yes = ""
	}
	run(pip + " uninstall -q" + yes + " six")
	h.apply(cfg("2", ""))
	if pipInstalled(h, venv, "six") == "" || theirs() {
		t.Fatal("not installed from the index")
	}
	if got := summary(h.apply(cfg("3", ""))); got != "file.marker:update pip_package.six:trigger" {
		t.Fatalf("got %s", got)
	}
}

// pipSdist writes, as a fixture, an sdist of tendpipdemo version at
// dir/tendpipdemo-1.0.tar.gz, whatever the version, whose module holds
// VALUE = value: each call rebuilds it at that path. pip keeps the wheel
// it builds from an sdist named in this name-version form under its URL.
func pipSdist(h *host, dir, version, value string) string {
	h.t.Helper()
	src := dir + "/tendpipdemo-1.0"
	h.fixture("set -e; rm -rf "+src+"; mkdir -p "+src+"; cd "+src+
		"; printf '[build-system]\\nrequires = [\"setuptools>=61\"]\\nbuild-backend = \"setuptools.build_meta\"\\n\\n[project]\\nname = \"tendpipdemo\"\\nversion = \""+version+"\"\\n' > pyproject.toml"+
		"; printf 'VALUE = "+value+"\\n' > tendpipdemo.py"+
		"; printf 'Metadata-Version: 2.1\\nName: tendpipdemo\\nVersion: "+version+"\\n' > PKG-INFO"+
		"; cd "+dir+"; tar czf tendpipdemo-1.0.tar.gz tendpipdemo-1.0; rm -rf "+src,
		"rm -rf "+dir)
	return dir + "/tendpipdemo-1.0.tar.gz"
}

// TestPipPackageSourceRebuilt: an sdist rebuilt at the same path is
// installed as it is now, not as pip's cache kept the wheel it built from
// it: under the same version by the trigger its rebuild fires, under a new
// version by the update.
func TestPipPackageSourceRebuilt(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-rebuilt"
		h.pipVenv(venv, "root", false)
		pipSourceRebuilt(h, venv, "pip")
	})
}

// TestPipPackageUvSourceRebuilt: the same with installer uv, without the
// update: uv refuses an sdist whose file name says another version than
// its metadata.
func TestPipPackageUvSourceRebuilt(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-uvrebuilt"
		pipUv(h, "/opt/tend-pip-uvrebuilt-tools", venv)
		pipSourceRebuilt(h, venv, "uv")
	})
}

// pipSourceRebuilt installs tendpipdemo from an sdist with installer in
// venv, then rebuilds the sdist: with the same version, and a change in
// the package's triggered_by; then, for pip, with a new version, set in the
// config.
func pipSourceRebuilt(h *host, venv, installer string) {
	h.t.Helper()
	dir, marker := venv+"-src", venv+".marker"
	h.fixture("true", "rm -f "+marker)
	sdist := pipSdist(h, dir, "1.0", "1")
	cfg := func(version, content string) *graph.Graph {
		return h.graph(`
file "marker" {
  path    = "` + marker + `"
  content = "` + content + `"
}
pip_package "demo" {
  venv         = "` + venv + `"
  name         = "tendpipdemo"
  version      = "` + version + `"
  source       = "` + sdist + `"
  installer    = "` + installer + `"
  triggered_by = [file.marker]
}`)
	}
	value := func() string {
		h.t.Helper()
		return strings.TrimSpace(h.sh(venv + "/bin/python -B -c 'import tendpipdemo; print(tendpipdemo.VALUE)'"))
	}
	if got := summary(h.apply(cfg("1.0", "v1"))); got != "file.marker:create pip_package.demo:create" {
		h.t.Fatalf("got %s", got)
	}
	if got := value(); got != "1" {
		h.t.Fatalf("VALUE %s after the create, want 1", got)
	}
	pipSdist(h, dir, "1.0", "2")
	if got := summary(h.apply(cfg("1.0", "v2"))); got != "file.marker:update pip_package.demo:trigger" {
		h.t.Fatalf("got %s", got)
	}
	if got := value(); got != "2" {
		h.t.Fatalf("%s: VALUE %s after the trigger, want 2: the rebuilt sdist was not installed", installer, got)
	}
	if installer == "uv" {
		h.apply(h.graph(""))
		pipHas(h, venv, map[string]string{"tendpipdemo": ""})
		return
	}
	pipSdist(h, dir, "1.1", "3")
	if got := summary(h.apply(cfg("1.1", "v2"))); got != "pip_package.demo:update" {
		h.t.Fatalf("got %s", got)
	}
	pipHas(h, venv, map[string]string{"tendpipdemo": "1.1"})
	if got := value(); got != "3" {
		h.t.Fatalf("%s: VALUE %s after the update, want 3", installer, got)
	}
	h.apply(h.graph(""))
	pipHas(h, venv, map[string]string{"tendpipdemo": ""})
}

// TestPipPackageFailedCreateLeavesNothing: a source of another package
// fails in pip; a source of another version is installed, found wrong and
// uninstalled. Nothing is recorded, and the next plan creates it again.
func TestPipPackageFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-fail"
		h.pipVenv(venv, "root", false)
		wheel := pipWheel(h, venv, "/opt/tend-pip-fail-wheels")
		err := pipApplyErr(h, h.graph(`
pip_package "idna" {
  venv   = "`+venv+`"
  name   = "idna"
  source = "`+wheel+`"
}`))
		if err == nil || !strings.Contains(err.Error(), "idna") {
			t.Fatalf("another package's source: %v", err)
		}
		pipHas(h, venv, map[string]string{"idna": "", "six": ""})

		g := h.graph(`
pip_package "six" {
  venv    = "` + venv + `"
  name    = "six"
  version = "1.17.0"
  source  = "` + wheel + `"
}`)
		err = pipApplyErr(h, g)
		if err == nil || !strings.Contains(err.Error(), wheel+" installed six 1.16.0, not version 1.17.0") {
			t.Fatalf("another version's source: %v", err)
		}
		pipHas(h, venv, map[string]string{"six": ""})
		if got := summary(h.plan(g)); got != "pip_package.six:create" {
			t.Fatalf("next plan: %s", got)
		}
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("recorded: %s", summary(p))
		}

		// The dependencies the install brought go too: python-dateutil
		// brings six.
		h.fixture(venv+"/bin/python -m pip download -q --disable-pip-version-check --no-deps -d /opt/tend-pip-fail-wheels python-dateutil==2.9.0.post0", "true")
		list := venv + "/bin/python -m pip list --format freeze --disable-pip-version-check"
		before := h.sh(list)
		err = pipApplyErr(h, h.graph(`
pip_package "dateutil" {
  venv    = "`+venv+`"
  name    = "python-dateutil"
  version = "2.8.2"
  source  = "/opt/tend-pip-fail-wheels/python_dateutil-2.9.0.post0-py2.py3-none-any.whl"
}`))
		if err == nil || !strings.Contains(err.Error(), "installed python-dateutil 2.9.0.post0, not version 2.8.2") {
			t.Fatalf("another version's source, with dependencies: %v", err)
		}
		if after := h.sh(list); after != before {
			t.Fatalf("the failed create changed the venv:\nbefore:\n%s\nafter:\n%s", before, after)
		}
	})
}

// TestPipPackageWithUv: a venv uv made has no pip, so installer pip fails
// the plan; installer uv works with uv on the agent's PATH, which the same
// apply links there: until then the packages read as absent. (The test may
// not make /usr/local/bin on the Mac; the uv of a user there is in the other
// tests of uv.)
func TestPipPackageWithUv(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.exists("/usr/local/bin/uv") {
			t.Skip("/usr/local/bin/uv is there already")
		}
		h.user("tend-tester")
		py := pipPython(h)
		const tools, venv = "/opt/tend-pip-uvtools", "/opt/tend-pip-uv"
		h.pipVenv(tools, "root", false)
		h.sh(tools + "/bin/python -m pip install -q --disable-pip-version-check uv==0.14.0")
		h.fixture("mkdir -p "+venv+" && chown tend-tester: "+venv, "rm -rf "+venv)
		h.as("tend-tester", tools+"/bin/uv venv -q --python "+py+" "+venv)

		pkgs := func(installer string) string {
			return `
pip_package "six" {
  venv       = "` + venv + `"
  name       = "six"
  version    = "1.16.0"
  installer  = "` + installer + `"
  depends_on = [symlink.uv]
}
pip_package "urllib3" {
  venv       = "` + venv + `"
  name       = "urllib3"
  version    = "2.2.3"
  extras     = ["socks"]
  installer  = "` + installer + `"
  depends_on = [symlink.uv]
}`
		}
		const link = `
symlink "uv" {
  path   = "/usr/local/bin/uv"
  target = "` + tools + `/bin/uv"
}`
		if _, err := h.target.Plan(context.Background(), h.graph(link+pkgs("pip"))); err == nil || !strings.Contains(err.Error(), venv+` has no pip: set installer = "uv"`) {
			t.Fatalf("installer pip: %v", err)
		}

		g := h.graph(link + pkgs("uv"))
		if got := summary(h.apply(g)); got != "symlink.uv:create pip_package.six:create pip_package.urllib3:create" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"six": "1.16.0", "urllib3": "2.2.3", "PySocks": "1.7.1"})
		if got := h.sh("stat -c %U " + venv + "/lib/python3*/site-packages/six.py"); got != "tend-tester\n" {
			t.Fatalf("six.py is owned by %q", got)
		}

		h.as("tend-tester", tools+"/bin/uv pip install -q --python "+venv+"/bin/python six==1.17.0")
		pipDrift(t, h.plan(g), "pip_package.six", "version")
		h.apply(g)
		h.as("tend-tester", tools+"/bin/uv pip uninstall -q --python "+venv+"/bin/python pysocks")
		pipDrift(t, h.plan(g), "pip_package.urllib3", "extras")
		h.apply(g)
		pipHas(h, venv, map[string]string{"six": "1.16.0", "PySocks": "1.7.1"})

		h.apply(h.graph(""))
		pipHas(h, venv, map[string]string{"six": "", "urllib3": "", "PySocks": "1.7.1"})
		if h.exists("/usr/local/bin/uv") {
			t.Fatal("the uv link stayed")
		}

		// PySocks, which stayed, is found before uv is there: it is
		// adopted, not taken for tend's own.
		one := `
pip_package "one" {
  venv       = "` + venv + `"
  name       = "PySocks"
  installer  = "uv"
  depends_on = [symlink.uv]
}`
		if got := summary(h.apply(h.graph(link + one))); got != "symlink.uv:create pip_package.one:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(link), "pip_package.one")
		h.apply(h.graph(link + removed("pip_package.one", "delete")))
		pipHas(h, venv, map[string]string{"PySocks": ""})
	})
}

// TestPipPackageUvTriggerRepairs: uv copies the files into the venv, so a
// file changed there leaves uv's cache as it was, and a trigger's
// reinstall repairs it, as with pip.
func TestPipPackageUvTriggerRepairs(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv, marker = "/opt/tend-pip-uvtrig", "/opt/tend-pip-uvtrig.marker"
		pipUv(h, "/opt/tend-pip-uvtrig-tools", venv)
		h.fixture("true", "rm -f "+marker)
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file "marker" {
  path    = "` + marker + `"
  content = "` + content + `"
}
pip_package "six" {
  venv         = "` + venv + `"
  name         = "six"
  version      = "1.16.0"
  installer    = "uv"
  triggered_by = [file.marker]
}`)
		}
		h.apply(cfg("v1"))
		six := venv + "/lib/python3*/site-packages/six.py"
		if got := h.sh("stat -c %h " + six); got != "1\n" {
			t.Fatalf("six.py has %q links: it shares uv's cache", got)
		}
		h.sh("for f in " + six + "; do echo x >> $f; done")
		if got := summary(h.apply(cfg("v2"))); got != "file.marker:update pip_package.six:trigger" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("tail -n 1 " + six); got == "x\n" {
			t.Fatal("six.py was not repaired by the trigger's reinstall")
		}
		h.apply(h.graph(""))
		pipHas(h, venv, map[string]string{"six": ""})
	})
}

// TestPipPackageExtrasNeedPip22: a pip that cannot check extras fails the
// create with the hint and leaves nothing; upgrading pip in the same apply
// works.
func TestPipPackageExtrasNeedPip22(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-old"
		h.pipVenv(venv, "root", true)
		old := pipInstalled(h, venv, "pip")
		if h.root(venv+`/bin/python -c 'import pip, sys; sys.exit(tuple(map(int, pip.__version__.split(".")[:2])) >= (22, 2))'`).Run() != nil {
			t.Skipf("a new venv has pip %s here, which checks extras", old)
		}
		urllib3 := func(dependsOn string) string {
			return `
pip_package "urllib3" {
  venv       = "` + venv + `"
  name       = "urllib3"
  version    = "2.2.3"
  extras     = ["socks"]
  depends_on = [` + dependsOn + `]
}`
		}
		err := pipApplyErr(h, h.graph(urllib3("")))
		if want := "pip " + old + " in " + venv + ` cannot check extras (pip install --dry-run needs 22.2): add a pip_package for pip, version "24.3.1" or later, that this one depends on`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %s", err, want)
		}
		pipHas(h, venv, map[string]string{"urllib3": "", "PySocks": ""})

		g := h.graph(`
pip_package "pip" {
  venv    = "` + venv + `"
  name    = "pip"
  version = "24.3.1"
}` + urllib3("pip_package.pip"))
		if got := summary(h.apply(g)); got != "pip_package.pip:create(adopt) pip_package.urllib3:create" {
			t.Fatalf("got %s", got)
		}
		pipHas(h, venv, map[string]string{"pip": "24.3.1", "urllib3": "2.2.3", "PySocks": "1.7.1"})
		h.apply(h.graph(removed("pip_package.pip", "forget")))
		pipHas(h, venv, map[string]string{"pip": "24.3.1", "urllib3": ""})
	})
}

// TestPipPackageErrors: a path that is no venv, such as /usr, and a
// package the index lacks fail the apply, and record nothing; a venv no
// user owns fails the plan.
func TestPipPackageErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-err"
		h.pipVenv(venv, "root", false)
		err := pipApplyErr(h, h.graph(`
pip_package "six" {
  venv = "/usr"
  name = "six"
}`))
		if err == nil || !strings.Contains(err.Error(), "/usr is not a virtual environment (no pyvenv.cfg): create it with python_venv") {
			t.Fatalf("venv /usr: %v", err)
		}
		err = pipApplyErr(h, h.graph(`
pip_package "missing" {
  venv = "`+venv+`"
  name = "tend-no-such-package"
}`))
		if err == nil || !strings.Contains(err.Error(), "No matching distribution found for tend-no-such-package") {
			t.Fatalf("missing package: %v", err)
		}
		if h.mac {
			// Homebrew's uv is not for root, and pip_package has no user.
			err = pipApplyErr(h, h.graph(`
pip_package "six" {
  venv      = "`+venv+`"
  name      = "six"
  installer = "uv"
}`))
			if err == nil || !strings.Contains(err.Error(), "root has no uv: ") || !strings.Contains(err.Error(), `Set installer = "pip", or build the environment for a user, with user on its python_venv, `) {
				t.Fatalf("root's uv: %v", err)
			}
		}
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("recorded: %s", summary(p))
		}

		// The installer runs as the venv's owner, which must be a user.
		h.fixture("mkdir -p /opt/tend-pip-nouser && touch /opt/tend-pip-nouser/pyvenv.cfg && chown 4242 /opt/tend-pip-nouser", "rm -rf /opt/tend-pip-nouser")
		_, err = h.target.Plan(context.Background(), h.graph(`
pip_package "six" {
  venv = "/opt/tend-pip-nouser"
  name = "six"
}`))
		if err == nil || !strings.Contains(err.Error(), "/opt/tend-pip-nouser is owned by uid 4242, which no user has") {
			t.Fatalf("venv of no user: %v", err)
		}
	})
}

// TestPipPackageVenvOfTheSameApply: Python's venv support, the venv and the
// packages in one apply: the packages read as absent until the venv
// exists.
func TestPipPackageVenvOfTheSameApply(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-same"
		h.user("tend-tester")
		if h.mac {
			pipPython(h)
		}
		// python3, or python3.12 on EL8, whose python3 is 3.6 (pip 9); the
		// RHEL family's package has the command's name.
		py := "python3"
		if h.family == "rhel" && h.os.ID != "fedora" && strings.HasPrefix(h.os.VersionID, "8") {
			py = "python3.12"
		}
		g := h.graph(`
apt_package "venv" {
  when = host.os.family == "debian"
  name = "python3-venv"
}
dnf_package "python" {
  when = host.os.family == "rhel"
  name = "` + py + `"
}
python_venv "app" {
  path       = "` + venv + `"
  python     = "` + py + `"
  user       = "tend-tester"
  depends_on = [apt_package.venv, dnf_package.python]
}
pip_package "app" {
  for_each     = { "six" = "1.16.0", "PySocks" = "1.7.1" }
  venv         = python_venv.app.path
  name         = each.key
  version      = each.value
  triggered_by = [python_venv.app]
}`)
		p := h.apply(g)
		if p.Count(engine.Create) != len(p.Changes) || !strings.Contains(summary(p), "python_venv.app:create") || !strings.Contains(summary(p), `pip_package.app["six"]:create`) || !strings.Contains(summary(p), `pip_package.app["PySocks"]:create`) {
			t.Fatalf("got %s", summary(p))
		}
		pipHas(h, venv, map[string]string{"six": "1.16.0", "PySocks": "1.7.1"})
		// The host may have had the package before: it stays.
		h.apply(h.graph(removed("apt_package.venv", "forget") + removed("dnf_package.python", "forget")))
		if h.exists(venv) {
			t.Fatal("the venv stayed")
		}
	})
}

// pipMake is a command for a config that makes a venv at venv.
func pipMake(h *host, venv string) string {
	h.t.Helper()
	cmd := pipPython(h) + " -m venv " + venv
	if h.mac {
		cmd += " && " + strings.ReplaceAll(pipCache(venv), `\`, `\\`)
	}
	return cmd
}

// TestPipPackageAfterRebuild: a venv rebuilt empty in the apply triggers
// its packages, which are installed again with their dependencies. (An
// exec stands for python_venv.)
func TestPipPackageAfterRebuild(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-rebuild"
		make := pipMake(h, venv)
		h.fixture("true", "rm -rf "+venv)
		cfg := func(marker string) *graph.Graph {
			return h.graph(`
file "marker" {
  path    = "/opt/tend-pip-rebuild.marker"
  content = "` + marker + `"
}
exec "venv" {
  command      = "rm -rf ` + venv + ` && ` + make + `"
  creates      = "` + venv + `/pyvenv.cfg"
  undo         = "rm -rf ` + venv + `"
  triggered_by = [file.marker]
}
pip_package "dateutil" {
  venv         = "` + venv + `"
  name         = "python-dateutil"
  version      = "2.9.0.post0"
  triggered_by = [exec.venv]
}`)
		}
		h.apply(cfg("v1"))
		pipHas(h, venv, map[string]string{"python-dateutil": "2.9.0.post0"})
		// A marker in the venv shows it is rebuilt.
		h.sh("touch " + venv + "/tend-old")
		if got := summary(h.apply(cfg("v2"))); got != "file.marker:update exec.venv:trigger pip_package.dateutil:trigger" {
			t.Fatalf("got %s", got)
		}
		if h.exists(venv + "/tend-old") {
			t.Fatal("the venv was not rebuilt")
		}
		pipHas(h, venv, map[string]string{"python-dateutil": "2.9.0.post0"})
		if pipInstalled(h, venv, "six") == "" {
			t.Fatal("six, python-dateutil's dependency, is missing")
		}
		h.sh(venv + "/bin/python -B -c 'import dateutil.tz'")
		h.apply(h.graph(""))
	})
}

// TestPipPackagesAfterRebuild: a venv rebuilt empty in the apply gets each
// package back as the config has it, though the rebuild brings a pip of its
// own, and a package installed first brings another in as a dependency, at
// its newest version and without its extras.
func TestPipPackagesAfterRebuild(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipPackagesAfterRebuild(h, "/opt/tend-pip-rebuilt", "pip", "root")
	})
}

func TestPipPackagesUvAfterRebuild(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		_, owner := pipUv(h, "/opt/tend-pip-rebuilt-tools", "/opt/tend-pip-rebuilt-unused")
		pipPackagesAfterRebuild(h, "/opt/tend-pip-uvrebuilt", "uv", owner)
	})
}

// pipPackagesAfterRebuild does so with installer in a venv of owner's.
func pipPackagesAfterRebuild(h *host, venv, installer, owner string) {
	t := h.t
	t.Helper()
	make := pipMake(h, venv)
	h.fixture("true", "rm -rf "+venv)
	cfg := func(marker string) *graph.Graph {
		return h.graph(`
file "marker" {
  path    = "` + venv + `.marker"
  content = "` + marker + `"
}
exec "venv" {
  command      = "rm -rf ` + venv + ` && ` + make + ` && chown -R ` + owner + `: ` + venv + `"
  creates      = "` + venv + `/pyvenv.cfg"
  undo         = "rm -rf ` + venv + `"
  triggered_by = [file.marker]
}
pip_package "pip" {
  venv         = "` + venv + `"
  name         = "pip"
  version      = "25.2"
  installer    = "` + installer + `"
  triggered_by = [exec.venv]
}
pip_package "requests" {
  venv         = "` + venv + `"
  name         = "requests"
  version      = "2.32.3"
  installer    = "` + installer + `"
  triggered_by = [exec.venv]
  depends_on   = [pip_package.pip]
}
pip_package "urllib3" {
  venv         = "` + venv + `"
  name         = "urllib3"
  version      = "2.2.2"
  extras       = ["socks"]
  installer    = "` + installer + `"
  triggered_by = [exec.venv]
  depends_on   = [pip_package.requests]
}`)
	}
	want := map[string]string{"pip": "25.2", "requests": "2.32.3", "urllib3": "2.2.2", "PySocks": "1.7.1"}
	h.apply(cfg("v1"))
	pipHas(h, venv, want)
	if got := summary(h.apply(cfg("v2"))); got != "file.marker:update exec.venv:trigger pip_package.pip:trigger pip_package.requests:trigger pip_package.urllib3:trigger" {
		t.Fatalf("got %s", got)
	}
	pipHas(h, venv, want)
	h.apply(h.graph(""))
}

// TestPipPackageChangedWithItsVenv: a package whose version changes in the
// apply that switches its environment to another Python, as an application's
// upgrade does, is installed at the new version, though the plan updates it:
// the rebuild took it away. It is tend's own from then on, and what comes after
// it is applied too.
func TestPipPackageChangedWithItsVenv(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		py := pipPython(h)
		h.user("tend-tester")
		const venv = "/opt/tend-pip-with-venv"
		other := "/opt/homebrew/bin/python3" // on the Mac, where py is Apple's
		if !h.mac {
			other = "/opt/tend-other-python/python3"
			h.fixture("mkdir /opt/tend-other-python && cp \"$(readlink -f \"$(command -v "+py+")\")\" "+other, "rm -rf "+venv+" /opt/tend-other-python")
		}
		env := func(python string) string {
			return `
python_venv "app" {
  path   = "` + venv + `"
  python = "` + python + `"
  user   = "tend-tester"
}`
		}
		cfg := func(python, six string) *graph.Graph {
			return h.graph(env(python) + `
pip_package "six" {
  venv         = python_venv.app.path
  name         = "six"
  version      = "` + six + `"
  triggered_by = [python_venv.app]
}
file "after" {
  path       = "` + venv + `.after"
  content    = "` + six + `"
  depends_on = [pip_package.six]
}`)
		}
		// The environment's own, before tend manages the package: adopted.
		h.apply(h.graph(env(py)))
		h.as("tend-tester", venv+"/bin/python -m pip install -q --disable-pip-version-check six==1.16.0")
		if got := summary(h.apply(cfg(py, "1.16.0"))); got != "pip_package.six:create(adopt) file.after:create" {
			t.Fatalf("got %s", got)
		}
		h.sh("touch " + venv + "/tend-old")
		if got := summary(h.apply(cfg(other, "1.17.0"))); got != "python_venv.app:update pip_package.six:update file.after:update" {
			t.Fatalf("got %s", got)
		}
		if h.exists(venv + "/tend-old") {
			t.Fatal("the venv was not rebuilt")
		}
		pipHas(h, venv, map[string]string{"six": "1.17.0"})
		if got := h.sh("cat " + venv + ".after"); got != "1.17.0" {
			t.Fatalf("after: %q", got)
		}
		// Removed without a decision.
		h.apply(h.graph(env(other)))
		pipHas(h, venv, map[string]string{"six": ""})
		h.apply(h.graph(""))
	})
}

// TestPipPackageHostPythonUpgraded: a release upgrade moves the host's
// Python to another minor version under the same name, and the venv's
// bin/python then runs it, which imports none of the venv's packages, pip
// included. The package reads as absent, so the plan holds, and one apply
// rebuilds the venv and installs it again. (An exec stands for
// python_venv, which rebuilds a venv whose Python changed version.)
func TestPipPackageHostPythonUpgraded(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.os.ID == "fedora" {
			t.Skip("needs EL's python3 and python3.12")
		}
		h.install("python3")
		old := strings.TrimSpace(h.sh(`python3 -c 'import os, sys; print(os.path.realpath(sys.executable))'`))
		h.install("python3.12")
		if strings.HasSuffix(old, "3.12") {
			t.Skip("python3 is 3.12 here")
		}
		const venv, link = "/opt/tend-pip-upgraded", "/usr/local/bin/tend-pip-python3"
		h.fixture("ln -sfn "+old+" "+link, "rm -f "+link)
		h.fixture("true", "rm -rf "+venv)
		g := h.graph(`
exec "venv" {
  command = "rm -rf ` + venv + ` && ` + link + ` -m venv ` + venv + `"
  unless  = "` + venv + `/bin/python -c 'import pip'"
  undo    = "rm -rf ` + venv + `"
}
pip_package "six" {
  venv       = "` + venv + `"
  name       = "six"
  version    = "1.16.0"
  depends_on = [exec.venv]
}`)
		h.apply(g)
		// The upgrade: the same name now runs Python 3.12.
		h.sh("ln -sfn /usr/bin/python3.12 " + link)
		if got := summary(h.plan(g)); !strings.HasSuffix(got, " pip_package.six:create") {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		h.sh(venv + "/bin/python -c 'import six, sys; assert sys.version_info[:2] == (3, 12) and six.__version__ == \"1.16.0\"'")
		h.apply(h.graph(""))
		if h.exists(venv) {
			t.Fatal("the venv is still there")
		}
	})
}

// TestPipPackageOnPython36: EL8's python3 is 3.6, whose venvs have pip 9
// and at most pip 21.3.1. pip 9 cannot tell what needs a package, nor can
// Python 3.6 tell what extras do, so removal keeps it, and says why;
// extras fail before installing, with a hint that works there.
func TestPipPackageOnPython36(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.os.ID == "fedora" || !strings.HasPrefix(h.os.VersionID, "8") {
			t.Skip("only EL8's python3 is 3.6")
		}
		h.install("python3")
		const venv = "/opt/tend-pip-nine"
		h.fixture("python3 -m venv "+venv, "rm -rf "+venv)
		pipPackage := func(name string) *graph.Graph {
			return h.graph(`
pip_package "pkg" {
  venv = "` + venv + `"
  name = "` + name + `"
}`)
		}
		if got := summary(h.apply(pipPackage("six"))); got != "pip_package.pkg:create" {
			t.Fatalf("got %s", got)
		}
		logs := pipApplyLogs(h, h.graph(""))
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "keeping six in "+venv+": pip 9.") && strings.HasSuffix(l, " cannot tell what needs it (pip show says from pip 10 on)")
		}) {
			t.Fatalf("logs: %q", logs)
		}
		h.sh(venv + "/bin/python -c 'import six'")

		err := pipApplyErr(h, h.graph(`
pip_package "urllib3" {
  venv    = "`+venv+`"
  name    = "urllib3"
  version = "1.26.20"
  extras  = ["socks"]
}`))
		if want := `cannot check extras (pip install --dry-run needs 22.2), and its Python 3.6 cannot run pip 24.3.1: make the venv with Python 3.8 or later, such as python3.12`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %s", err, want)
		}
		if got := h.sh(venv + "/bin/python -m pip list --format freeze --disable-pip-version-check"); strings.Contains(strings.ToLower(got), "urllib3") || strings.Contains(strings.ToLower(got), "pysocks") {
			t.Fatalf("installed:\n%s", got)
		}
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("recorded: %s", summary(p))
		}

		// pip 21.3.1 tells; Python 3.6 still cannot say what extras need.
		h.sh(venv + "/bin/python -m pip install -q --disable-pip-version-check pip==21.3.1")
		if got := summary(h.apply(pipPackage("junit-xml"))); got != "pip_package.pkg:create" {
			t.Fatalf("got %s", got)
		}
		logs = pipApplyLogs(h, h.graph(""))
		if want := "keeping junit-xml in " + venv + ": its Python cannot tell what extras need it (importlib.metadata comes with Python 3.8)"; !slices.Contains(logs, want) {
			t.Fatalf("logs %q, want %q", logs, want)
		}

		// Where a package came from is found without importlib.metadata.
		file, data := pipxWheel("tend-pip-nine", "1.0", "")
		wheel := h.wheel(h.scratch("pip-nine"), file, data)
		h.sh(venv + "/bin/python -m pip install -q --disable-pip-version-check " + wheel)
		h.fixture("true", "rm -f "+venv+".marker")
		err = pipApplyErr(h, h.graph(`
file "marker" {
  path    = "`+venv+`.marker"
  content = "1"
}
pip_package "nine" {
  venv         = "`+venv+`"
  name         = "tend-pip-nine"
  triggered_by = [file.marker]
}`))
		if want := "tend-pip-nine was installed from " + wheel + ", which a reinstall by tend would replace"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %s", err, want)
		}
	})
}

// An attribute the lifecycle ignores keeps what was done to it by hand
// when an update, or a trigger, installs the package for another one.
func TestPipPackageIgnored(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-ignored"
		h.pipVenv(venv, "root", false)
		pipIgnored(h, venv, "pip", "root", venv+"/bin/python -m pip")
	})
}

func TestPipPackageUvIgnored(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const venv = "/opt/tend-pip-uvignored"
		uv, owner := pipUv(h, "/opt/tend-pip-ignored-tools", venv)
		pipIgnored(h, venv, "uv", owner, uv+" pip")
	})
}

// pipIgnored does so with installer in owner's venv, where pip is the command of
// its installer.
func pipIgnored(h *host, venv, installer, owner, pip string) {
	t := h.t
	t.Helper()
	install, uninstall := " install -q --disable-pip-version-check ", " uninstall -q -y --disable-pip-version-check "
	if installer == "uv" {
		to := " -q --python " + venv + "/bin/python "
		install, uninstall = " install"+to, " uninstall"+to
	}
	marker := venv + ".marker"
	h.fixture("true", "rm -f "+marker)
	cfg := func(ignore, version, extras, content string) *graph.Graph {
		return h.graph(`
file "marker" {
  path    = "` + marker + `"
  content = "` + content + `"
}
pip_package "urllib3" {
  venv         = "` + venv + `"
  name         = "urllib3"
  version      = "` + version + `"
  extras       = [` + extras + `]
  installer    = "` + installer + `"
  triggered_by = [file.marker]

  lifecycle {
    ignore_changes = ["` + ignore + `"]
  }
}`)
	}
	ignored := func(g *graph.Graph) {
		t.Helper()
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
		}
	}

	// The version, while the extras change, then in a trigger's reinstall.
	h.apply(cfg("version", "2.2.2", "", "v1"))
	h.as(owner, pip+install+"urllib3==2.2.3")
	ignored(cfg("version", "2.2.2", "", "v1"))
	if got := summary(h.apply(cfg("version", "2.2.2", `"socks"`, "v1"))); got != "pip_package.urllib3:update" {
		t.Fatalf("got %s", got)
	}
	pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": "1.7.1"})
	if got := summary(h.apply(cfg("version", "2.2.2", `"socks"`, "v2"))); got != "file.marker:update pip_package.urllib3:trigger" {
		t.Fatalf("got %s", got)
	}
	pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": "1.7.1"})
	// Changed in the config, it is installed.
	h.apply(cfg("version", "2.2.1", `"socks"`, "v2"))
	pipHas(h, venv, map[string]string{"urllib3": "2.2.1", "PySocks": "1.7.1"})

	// The extras, while the version changes, then in a trigger's
	// reinstall: a dependency removed by hand stays away.
	h.as(owner, pip+uninstall+"PySocks")
	ignored(cfg("extras", "2.2.1", `"socks"`, "v2"))
	if got := summary(h.apply(cfg("extras", "2.2.3", `"socks"`, "v2"))); got != "pip_package.urllib3:update" {
		t.Fatalf("got %s", got)
	}
	pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": ""})
	h.apply(cfg("extras", "2.2.3", `"socks"`, "v3"))
	pipHas(h, venv, map[string]string{"urllib3": "2.2.3", "PySocks": ""})
}
