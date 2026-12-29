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
// can change in it, and the plan says why. What nobody but root is in the group of
// is root's alone, and another user's environment is theirs to share.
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
			{"pip's configuration", "touch " + venv + "/pip.conf && chgrp " + group + " " + venv + "/pip.conf && chmod g+w " + venv + "/pip.conf", groupWrites(h, venv+"/pip.conf")},
			{"the code of pip install -e git+https", "mkdir -p " + venv + "/src/app && chmod 777 " + venv + "/src/app", "every user can write " + venv + "/src/app"},
			{"an ACL", acl + site + "/pip/__init__.py", whoACL + site + "/pip/__init__.py"},
			{"its interpreter", "ln -sfn " + theirs + " " + venv + "/bin/python", "tend-tester owns " + h.home("tend-tester") + ", where its Python is"},
		} {
			pvMarker(h, venv, "root")
			h.sh(w.cmd)
			p := h.plan(g)
			if summary(p) != "python_venv.app:update" || pvDiff(p.Changes[0].Diff) != "owners: [root a rebuild removes everything in it that no other resource manages, since "+w.who+"] -> [root]" {
				t.Errorf("%s: plan %s: %+v", w.what, summary(p), p.Changes)
				continue
			}
			h.apply(g)
			if pvHasMarker(h, venv) {
				t.Errorf("%s: not rebuilt", w.what)
			}
			notPwned(h, w.what)
		}

		// A loop of root's links leads to nobody's Python.
		h.sh("ln -sfn python3 " + venv + "/bin/python && ln -sfn python " + venv + "/bin/python3")
		if p := h.plan(g); summary(p) != "python_venv.app:update" || !strings.Contains(pvDiff(p.Changes[0].Diff), "bin/python missing") {
			t.Errorf("a loop of links: plan %s: %+v", summary(p), p.Changes)
		}
		h.apply(g)

		// uv's lock, and what only root can write.
		pvMarker(h, venv, "root")
		h.sh("touch " + venv + "/.lock && chmod 666 " + venv + "/.lock")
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
		// Root's link in a directory for everyone stays root's, by the sticky bit,
		// which an ACL of macOS overrides.
		h.sh("mkdir -m 1777 " + dir + "/all && ln -s /usr/bin " + dir + "/all/bin")
		if p := h.plan(g(dir+"/all/bin/python3", "root")); summary(p) != "python_venv.app:create" {
			t.Errorf("in a sticky directory: plan %s", summary(p))
		}
		if h.mac {
			h.sh("chmod +a 'tend-tester allow delete_child' " + dir + "/all")
			othersPython(h, "in a sticky directory with an ACL", g(dir+"/all/bin/python3", "root"), "(every user can write "+dir+"/all)"+remedy)
		}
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

		// A rebuild does not help when they can put another environment there.
		h.sh("chmod 777 " + dir)
		othersPython(h, "the directory above", both, "root runs no Python in "+venv+", as not only root can change it (every user can write "+dir+"): delete it, and build it anew where only root can change it, ")
		h.sh("chmod 755 " + dir)

		// A package that names the environment by its path must still wait for that.
		othersPython(h, "by its path", h.graph(`
pip_package "six" {
  venv = "`+venv+`"
  name = "six"
}
`+app), "pip_package.six must come after python_venv.app, the environment it is in: refer to it or list it in depends_on")

		// A program in it that the config gives to tend-tester: root runs nothing
		// then, which is an error only once it has to. Given back to root, it is.
		six116 := func(owner, version string) *graph.Graph {
			return h.graph(app + `
file "run" {
  path    = "${python_venv.app.path}/bin/tend-run"
  owner   = "` + owner + `"
  mode    = "0755"
  content = "#!/bin/sh\n"
}
pip_package "six" {
  venv       = python_venv.app.path
  name       = "six"
  version    = "` + version + `"
  depends_on = [file.pip, file.run]
}`)
		}
		h.apply(six116("root", "1.16.0"))
		h.apply(six116("tend-tester", "1.16.0"))
		h.as("tend-tester", "echo "+quote(code)+" > "+venv+"/bin/tend-run")
		if _, err := tryApply(h, six116("tend-tester", "1.17.0")); err == nil || !strings.Contains(err.Error(), "(tend-tester owns "+venv+"/bin/tend-run): another resource manages that") {
			t.Errorf("a program of tend-tester's: %v", err)
		}
		h.apply(six116("root", "1.17.0"))
		if got := pipInstalled(h, venv, "six"); got != "1.17.0" {
			t.Errorf("given back to root: six %q", got)
		}

		// Nothing rebuilds it when its lifecycle ignores the owners.
		ignoring := h.graph(strings.Replace(app, "python_venv \"app\" {", "python_venv \"app\" {\n  lifecycle {\n    ignore_changes = [\"owners\"]\n  }", 1) + `
pip_package "six" {
  venv       = python_venv.app.path
  name       = "six"
  depends_on = [file.pip]
}`)
		h.apply(ignoring)
		plant()
		othersPython(h, "owners ignored", ignoring, "): take owners out of the ignore_changes of its python_venv")
		h.apply(both)
		notPwned(h, "owners no longer ignored")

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

// linkInPlace has tend-tester put a link to /opt in place of env, an application's
// environment there, and gives an admin a command below /opt. The function it returns
// fails the test unless the removal of the application took only its own link.
func linkInPlace(h *host, env string) (check func()) {
	h.t.Helper()
	const admins, command = "/usr/local/bin/tend-admins", "/usr/local/bin/pycowsay"
	h.fixture("mkdir -p /opt/tend-other/bin && ln -s /bin/true /opt/tend-other/bin/tool && ln -s /opt/tend-other/bin/tool "+admins, "rm -rf /opt/tend-other "+admins)
	h.sh("chmod 777 $(dirname " + env + ")")
	h.as("tend-tester", "mv "+env+" "+env+".was && ln -s /opt "+env)
	return func() {
		h.t.Helper()
		notPwned(h, "a link in its place")
		// One at a time: the readlink of ubuntu:26.04, of uutils and not of GNU, stops at the first that is gone.
		if got := h.sh("for l in " + admins + " " + command + " " + env + "; do readlink $l || echo none; done"); got != "/opt/tend-other/bin/tool\nnone\n/opt\n" {
			h.t.Errorf("a link in its place: the links left lead to %q", got)
		}
		h.sh("rm -rf " + env + " " + env + ".was")
	}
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

		// Nor of root's own application, in root's home, which runs their Python.
		h.fixture("true", "rm -rf /root/.local/pipx /root/.local/share/pipx")
		own := pipxCow(h, `user = "root"`)
		h.apply(own)
		mine := strings.TrimSpace(h.sh("ls -d /root/.local/pipx/venvs/pycowsay /root/.local/share/pipx/venvs/pycowsay 2>/dev/null || true"))
		h.sh("ln -sfn " + theirs + " " + mine + "/bin/python")
		othersPython(h, "root's own", own, "root runs no Python in "+mine+", as not only root can change it (tend-tester owns /home/tend-tester, where its Python is)")
		h.sh("rm -rf " + mine)
		h.apply(own)
		h.apply(cow)
		notPwned(h, "root's own")

		// It can still be removed: root runs nothing for that.
		plant(venv)
		if got := summary(h.apply(h.graph(""))); got != "pipx_package.cow:delete" {
			t.Errorf("removed: got %s", got)
		}
		notPwned(h, "removed")
		if pipxPresent(h, venv) || pipxPresent(h, "/usr/local/bin/pycowsay") {
			t.Error("pycowsay is left")
		}
		h.apply(cow)
		check := linkInPlace(h, venv)
		h.apply(h.graph(""))
		check()
	})
}

// So are uv's tools, whose Pythons uv runs all to list one.
func TestUvToolOthersCanChange(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvToolPrepare(h)
		theirs := theirPython(h)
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

		// Nor of root's own tool, in root's home, which runs their Python.
		h.fixture("true", "rm -rf /root/.local/share/uv")
		own := uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  name       = "pycowsay"
  depends_on = [symlink.uv]
}
uv_tool "own" {
  name       = "pycowsay"
  user       = "root"
  depends_on = [symlink.uv]
}`)
		h.apply(own)
		const mine = "/root/.local/share/uv/tools/pycowsay"
		h.sh("ln -sfn " + theirs + " " + mine + "/bin/python")
		refused("root's own", own, mine, "tend-tester owns /home/tend-tester, where its Python is")
		h.sh("rm -rf " + mine)
		h.apply(own)
		h.apply(cow)
		notPwned(h, "root's own")

		// Of a user, whose directory of commands is on another disk.
		h.fixture("mkdir -p /srv/tend-bin /home/tend-tester/.local && chown tend-tester: /srv/tend-bin /home/tend-tester/.local", "rm -rf /srv/tend-bin")
		h.as("tend-tester", "ln -s /srv/tend-bin ~/.local/bin")
		h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  name       = "pycowsay"
  python     = "3.11"
  depends_on = [symlink.uv]
}
uv_tool "theirs" {
  name       = "pycowsay"
  user       = "tend-tester"
  depends_on = [symlink.uv]
}`))
		if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Errorf("of a user: %q", got)
		}
		h.as("tend-tester", "rm ~/.local/bin && cp -a /srv/tend-bin ~/.local/bin") // for the removal
		h.apply(cow)

		// It can still be removed: root runs nothing for that.
		plant()
		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.cowsay:delete" {
			t.Errorf("removed: got %s", got)
		}
		notPwned(h, "removed")
		if uvToolPresent(h, env) || uvToolPresent(h, "/usr/local/bin/pycowsay") {
			t.Error("pycowsay is left")
		}
		h.apply(cow)
		check := linkInPlace(h, env)
		h.apply(uvGraph(h, uvToolUv, ""))
		check()

		// uv lists no tool through a link, but installs one through it.
		h.sh("chmod 755 /opt/uv/tools")
		h.as("tend-tester", "mkdir -p ~/tend-env/bin && echo 'home = /usr/bin' > ~/tend-env/pyvenv.cfg && ln -s "+theirs+" ~/tend-env/bin/python3 && ln -s python3 ~/tend-env/bin/python")
		h.sh("ln -s /home/tend-tester/tend-env " + env + " && chown -h tend-tester " + env)
		refused("a link in its place", cow, env, "tend-tester owns "+env)
	})
}
