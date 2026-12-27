package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// Root runs a Python only when nobody else can change what it runs. The tests of
// that let tend-tester change something, and find /etc/tend-pwned when root ran
// it (pvPlant).

// theirPython makes tend-tester, and an interpreter in their home that leaves
// /etc/tend-pwned when root runs it. It returns its path.
func theirPython(h *host) string {
	h.t.Helper()
	h.user("tend-tester")
	h.fixture("rm -f /etc/tend-pwned", "rm -f /etc/tend-pwned")
	python := h.home("tend-tester") + "/tend-py/bin/python3"
	const script = `#!/bin/sh
[ "$(id -u)" != 0 ] || touch /etc/tend-pwned
exec /usr/bin/python3 "$@"
`
	h.as("tend-tester", "mkdir -p ~/tend-py/bin && printf '%s' "+quote(script)+" > "+python+" && chmod 755 "+python)
	return python
}

// othersPython plans g, which must fail with want in the error, and root must
// have run nothing of tend-tester's by then.
func othersPython(h *host, what string, g *graph.Graph, want string) {
	h.t.Helper()
	if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Errorf("%s: plan: %v, want %q", what, err, want)
	}
	notPwned(h, what)
}

// notPwned fails the test when root ran something of tend-tester's.
func notPwned(h *host, what string) {
	h.t.Helper()
	if h.exists("/etc/tend-pwned") {
		h.t.Errorf("%s: root ran tend-tester's code", what)
		h.sh("rm /etc/tend-pwned")
	}
}

// groupWrites is how an error says that the group of tend-tester can write path.
func groupWrites(h *host, path string) string {
	return "group " + h.group("tend-tester") + ", or an ACL's users, can write " + path
}

// sitePackages is the directory that the packages of the environment venv are in.
func sitePackages(h *host, venv string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("ls -d " + venv + "/lib/python*/site-packages"))
}

// An environment of root's that someone else can change is rebuilt, whatever they
// can change of what its Python runs, and the plan says why. What nobody but
// root is in the group of is root's alone, and another user's environment is
// theirs to share.
func TestPythonVenvOthersCanChange(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pvPython(h)
		theirs := theirPython(h)
		dir := h.scratch("venv-shared")
		venv := dir + "/venv"
		g := pvVenv(h, venv, "root", false)
		h.apply(g)
		site := sitePackages(h, venv)
		group := h.group("tend-tester")
		acl, whoACL := "setfacl -m u:tend-tester:rw ", "group root, or an ACL's users, can write "
		if h.mac {
			acl, whoACL = "chmod +a 'tend-tester allow write,append' ", "an ACL lets others change "
		} else if h.root("command -v setfacl").Run() != nil {
			h.install("acl")
		}
		for _, w := range []struct{ what, cmd, who string }{
			{"its packages", "chgrp " + group + " " + site + " && chmod g+w " + site, groupWrites(h, site)},
			{"a file of pip's", "chgrp " + group + " " + site + "/pip/__init__.py && chmod g+w " + site + "/pip/__init__.py", groupWrites(h, site+"/pip/__init__.py")},
			{"its commands", "chgrp " + group + " " + venv + "/bin && chmod g+w " + venv + "/bin", groupWrites(h, venv+"/bin")},
			{"for everyone", "chmod o+w " + venv + "/pyvenv.cfg", "every user can write " + venv + "/pyvenv.cfg"},
			{"an ACL", acl + site + "/pip/__init__.py", whoACL + site + "/pip/__init__.py"},
			{"its interpreter", "ln -sfn " + theirs + " " + venv + "/bin/python", "tend-tester owns " + h.home("tend-tester") + ", where its Python is"},
		} {
			pvMarker(h, venv, "root")
			h.sh(w.cmd)
			p := h.plan(g)
			if summary(p) != "python_venv.app:update" || pvDiff(p.Changes[0].Diff) != "owners: [root a rebuild removes its packages, since "+w.who+"] -> [root]" {
				t.Errorf("%s: plan %s: %+v", w.what, summary(p), p.Changes)
				continue
			}
			h.apply(g)
			if pvHasMarker(h, venv) {
				t.Errorf("%s: not rebuilt", w.what)
			}
			notPwned(h, w.what)
		}

		// Nothing that Python loads, and what only root can write.
		pvMarker(h, venv, "root")
		h.sh("mkdir -m 777 " + venv + "/var")
		if !h.mac { // which does not tell who is in a group
			h.fixture("groupadd tend-nobody", "groupdel tend-nobody")
			h.sh("chgrp -R tend-nobody " + venv + " && chmod -R g+w " + venv)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Errorf("only root's: plan %s, drift %+v", summary(p), p.Drift)
		}

		// tend-tester's own, whose packages others can change.
		shared := dir + "/shared"
		g = pvVenv(h, shared, "tend-tester", false)
		h.apply(h.graph(""))
		h.apply(g)
		pvMarker(h, shared, "tend-tester")
		h.sh("chgrp -R " + h.group("daemon") + " " + shared + " && chmod -R g+w " + shared + " && chmod 777 " + sitePackages(h, shared))
		if p := h.plan(g); !p.Empty() || p.HasDrift() || !pvHasMarker(h, shared) {
			t.Errorf("tend-tester's: plan %s, drift %+v", summary(p), p.Drift)
		}
	})
}

// Root runs no interpreter that another user can change, not even to ask for its
// version. Its owner can build with it.
func TestPythonVenvOthersPython(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pvPython(h)
		theirs := theirPython(h)
		dir := h.scratch("venv-theirs")
		g := func(python, user string) *graph.Graph {
			return h.graph(`
python_venv "app" {
  path   = "` + dir + "/" + user + `"
  python = "` + python + `"
  user   = "` + user + `"
}`)
		}
		const remedy = ": set python to one that only root can change, or user to the user it is for"
		home := h.home("tend-tester")
		othersPython(h, "in a home", g(theirs, "root"), "root does not run "+theirs+", as not only root can change it (tend-tester owns "+home+")"+remedy)
		othersPython(h, "to come there", g(theirs+".99", "root"), "root does not run "+theirs+".99, as not only root can change it (tend-tester owns "+home+")"+remedy)
		h.sh("ln -s " + theirs + " " + dir + "/python3")
		othersPython(h, "by a link", g(dir+"/python3", "root"), "root does not run "+dir+"/python3, as not only root can change it (tend-tester owns "+home+")"+remedy)
		// The Python of an environment that they can change.
		h.sh("/usr/bin/python3 -m venv --without-pip " + dir + "/tools")
		site := sitePackages(h, dir+"/tools")
		h.sh("chgrp " + h.group("tend-tester") + " " + site + " && chmod g+w " + site)
		pvPlant(h, dir+"/tools", "tend-tester")
		othersPython(h, "in an environment", g(dir+"/tools/bin/python", "root"), "root does not run "+dir+"/tools/bin/python, as not only root can change it ("+groupWrites(h, site)+")"+remedy)
		if h.mac {
			brew := strings.TrimSpace(h.sh("stat -c %U /opt/homebrew"))
			othersPython(h, "Homebrew's", g("/opt/homebrew/bin/python3", "root"), "root does not run /opt/homebrew/bin/python3, as not only root can change it ("+brew+" owns /opt/homebrew)"+remedy)
		}
		if h.exists(dir + "/root") {
			t.Error("made an environment")
		}
		h.sh("mkdir " + dir + "/tend-tester && chown tend-tester " + dir + "/tend-tester")
		if got := summary(h.apply(g(theirs, "tend-tester"))); got != "python_venv.app:create" {
			t.Errorf("tend-tester's: got %s", got)
		}
	})
}

// Root runs neither pip nor Python in an environment that someone else can
// change, and the error says how. A python_venv for root rebuilds it first.
func TestPipPackageOthersCanChange(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		theirs := theirPython(h)
		dir := h.scratch("pip-shared")
		venv := dir + "/venv"
		h.pipVenv(venv, "root", false)
		site := sitePackages(h, venv)
		group := h.group("tend-tester")
		const code = `import os; os.getuid() or open("/etc/tend-pwned", "w")`
		init := site + "/pip/__init__.py"
		six := h.graph(`
pip_package "six" {
  venv = "` + venv + `"
  name = "six"
}`)
		const remedy = ": build it anew, with a python_venv for root or after deleting it, as a new mode or owner would keep what others put there; or give it to the user it is for, with user on its python_venv or with chown -R"
		refused := func(what, who string) {
			t.Helper()
			othersPython(h, what, six, "root runs no Python in "+venv+", as not only root can change it ("+who+")"+remedy)
		}
		plant := func() {
			t.Helper()
			h.sh("chgrp " + group + " " + site + " && chmod g+w " + site)
			pvPlant(h, venv, "tend-tester")
		}
		// edit has tend-tester change a file of pip's, which stays root's.
		edit := func() {
			t.Helper()
			h.sh("cp -p " + init + " " + dir + "/init.py && chgrp " + group + " " + init + " && chmod g+w " + init)
			h.as("tend-tester", "echo "+quote(code)+" >> "+init)
		}

		plant()
		refused("a .pth file", groupWrites(h, site))
		h.sh("chmod -R go-w " + venv)
		refused("a .pth file, after chmod", "tend-tester owns "+site+"/planted.pth")
		h.sh("rm " + site + "/planted.pth")

		edit()
		refused("a file of pip's", groupWrites(h, init))
		h.sh("mv -f " + dir + "/init.py " + init)

		h.sh("mv " + venv + "/bin/python " + venv + "/bin/was && chgrp " + group + " " + venv + "/bin && chmod g+w " + venv + "/bin")
		h.as("tend-tester", "cp -p "+theirs+" "+venv+"/bin/python")
		refused("bin/python", groupWrites(h, venv+"/bin"))
		h.sh("chmod g-w " + venv + "/bin && rm " + venv + "/bin/python && ln -s " + theirs + " " + venv + "/bin/python")
		refused("the interpreter", "tend-tester owns "+h.home("tend-tester")+", where its Python is")
		h.sh("mv -f " + venv + "/bin/was " + venv + "/bin/python")

		if !h.mac { // which does not tell who is in a group
			h.fixture("groupadd tend-nobody", "groupdel tend-nobody")
			h.sh("chgrp -R tend-nobody " + venv + " && chmod -R g+w " + venv)
			if p := h.plan(six); summary(p) != "pip_package.six:create" {
				t.Errorf("a group of nobody's: %s", summary(p))
			}
			h.sh("chmod -R g-w " + venv)
		}

		// pip's configuration is another resource's, which a rebuild keeps.
		h.sh(pipCache(venv))
		app := `
python_venv "app" {
  path   = "` + venv + `"
  python = "` + pipPython(h) + `"
}
file "pip" {
  path    = "${python_venv.app.path}/pip.conf"
  content = "[global]\ncache-dir = ` + venv + `/tend-cache\n"
}
`
		alone := h.graph(app)
		both := h.graph(app + `
pip_package "six" {
  venv       = python_venv.app.path
  name       = "six"
  depends_on = [file.pip]
}`)
		edit()
		if got := summary(h.apply(both)); got != "python_venv.app:create(adopt) file.pip:create(adopt) pip_package.six:create" {
			t.Errorf("rebuilt: got %s", got)
		}
		notPwned(h, "rebuilt")
		if pipInstalled(h, venv, "six") == "" {
			t.Error("rebuilt: no six")
		}
		plant()
		if got := summary(h.apply(both)); got != "python_venv.app:update pip_package.six:create" {
			t.Errorf("rebuilt again: got %s", got)
		}
		notPwned(h, "rebuilt again")

		// The package leaves the config in the apply that rebuilds, then both do.
		plant()
		if got := summary(h.apply(alone)); got != "python_venv.app:update pip_package.six:delete" {
			t.Errorf("six leaves: got %s", got)
		}
		notPwned(h, "six leaves")
		if got := pipInstalled(h, venv, "six"); got != "" {
			t.Errorf("six %s stayed", got)
		}
		h.apply(both)
		plant()
		h.apply(h.graph(removed("python_venv.app", "delete") + removed("file.pip", "delete")))
		notPwned(h, "both leave")
		if h.exists(venv) {
			t.Error("the environment stayed")
		}
	})
}

// Every user's applications are root's: root runs nothing of them that someone
// else can change. Deleted, an application is installed anew.
func TestPipxPackageOthersCanChange(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		theirs := theirPython(h)
		pipxOptHome(h)
		const venv, shared = "/opt/pipx/venvs/pycowsay", "/opt/pipx/shared"
		cow := pipxCow(h, "")
		h.apply(cow)
		refused := func(what, path, who string) {
			t.Helper()
			othersPython(h, what, cow, "root runs no Python in "+path+", as not only root can change it ("+who+"): delete it, and install it anew where only root can change it: a new mode or owner would keep what others put there")
		}
		works := func(what string) {
			t.Helper()
			h.apply(cow)
			notPwned(h, what)
			if got := h.as("tend-tester", "/usr/local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
				t.Errorf("%s: pycowsay: %q", what, got)
			}
		}
		plant := func(env string) (site string) {
			t.Helper()
			site = sitePackages(h, env)
			h.sh("chgrp tend-tester " + site + " && chmod g+w " + site)
			pvPlant(h, env, "tend-tester")
			return site
		}

		site := plant(venv)
		refused("a .pth file", venv, groupWrites(h, site))
		h.sh("chmod -R go-w " + venv)
		refused("a .pth file, after chmod", venv, "tend-tester owns "+site+"/planted.pth")
		h.sh("rm -rf " + venv)
		works("installed anew")

		// The pip that every application has.
		if h.exists(shared) {
			site = plant(shared)
			refused("the shared pip", shared, groupWrites(h, site))
			h.sh("rm -rf " + shared)
		}
		h.sh("chmod 777 /opt/pipx")
		refused("the home of pipx", "/opt/pipx/venvs", "every user can write /opt/pipx")
		h.sh("rm -rf /opt/pipx/venvs")
		refused("the home of pipx, empty", "/opt/pipx/venvs", "every user can write /opt/pipx")
		h.sh("rm -rf /opt/pipx")
		works("installed anew in a home made anew")

		othersPython(h, "python", pipxCow(h, `python = "`+theirs+`"`), "root does not run "+theirs+", as not only root can change it (tend-tester owns /home/tend-tester): set python to one that only root can change, or user to the user it is for")

		// It can still be removed: root runs nothing for that.
		plant(venv)
		if got := summary(h.apply(h.graph(""))); got != "pipx_package.cow:delete" {
			t.Errorf("removed: got %s", got)
		}
		notPwned(h, "removed")
		if pipxPresent(h, venv) || pipxPresent(h, "/usr/local/bin/pycowsay") {
			t.Error("pycowsay is left")
		}
	})
}

// So are uv's tools, whose Pythons uv runs all to list one.
func TestUvToolOthersCanChange(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvToolPrepare(h)
		theirPython(h)
		h.apply(uvGraph(h, uvToolUv, ""))
		const env = "/opt/uv/tools/pycowsay"
		// Python 3.11 is on none of the hosts: uv downloads it into
		// /opt/uv/python.
		cow := uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  name       = "pycowsay"
  python     = "3.11"
  depends_on = [symlink.uv]
}`)
		h.apply(cow)
		refused := func(what string, g *graph.Graph, path, who string) {
			t.Helper()
			othersPython(h, what, g, "root runs no Python in "+path+", as not only root can change it ("+who+"): delete it, and install it anew where only root can change it: a new mode or owner would keep what others put there")
		}
		works := func(what string) {
			t.Helper()
			h.apply(cow)
			notPwned(h, what)
			if got := h.as("tend-tester", "/usr/local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
				t.Errorf("%s: pycowsay: %q", what, got)
			}
		}
		plant := func() (site string) {
			t.Helper()
			site = sitePackages(h, env)
			h.sh("chgrp tend-tester " + site + " && chmod g+w " + site)
			pvPlant(h, env, "tend-tester")
			return site
		}

		site := plant()
		refused("a .pth file", cow, env, groupWrites(h, site))
		refused("a .pth file of another tool", uvGraph(h, uvToolUv, `
uv_tool "other" {
  name       = "pyjokes"
  depends_on = [symlink.uv]
}`), env, groupWrites(h, site))
		h.sh("chmod -R go-w " + env)
		refused("a .pth file, after chmod", cow, env, "tend-tester owns "+site+"/planted.pth")
		h.sh("rm -rf " + env)
		works("installed anew")

		python := strings.TrimSpace(h.sh("dirname $(readlink -f " + env + "/bin/python)"))
		h.sh("chmod 777 " + python)
		refused("its interpreter", cow, "/opt/uv/python", "every user can write "+python)
		h.sh("rm -rf /opt/uv/python " + env)
		works("installed anew with its Python")

		h.sh("chmod 777 /opt/uv")
		refused("the home of uv", cow, "/opt/uv/tools", "every user can write /opt/uv")
		h.sh("chmod 755 /opt/uv")

		// It can still be removed: root runs nothing for that.
		plant()
		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.cowsay:delete" {
			t.Errorf("removed: got %s", got)
		}
		notPwned(h, "removed")
		if uvToolPresent(h, env) || uvToolPresent(h, "/usr/local/bin/pycowsay") {
			t.Error("pycowsay is left")
		}
	})
}
