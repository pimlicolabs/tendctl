package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// npmEL8 reports whether h is EL8, whose default nodejs module stream has
// npm 6, which npm_package refuses.
func npmEL8(h *host) bool {
	return h.family == "rhel" && h.os.ID != "fedora" && strings.HasPrefix(h.os.VersionID, "8")
}

// npmTool installs npm outside tend: apt's npm on the Debian family, dnf's
// nodejs on the RHEL family, which requires its npm, but for EL8, whose
// nodejs:22 module stream is enabled first and has npm apart. It stays
// installed on a shared host.
func npmTool(h *host) {
	h.t.Helper()
	switch {
	case h.mac:
		h.macTool("npm", "node")
	case h.root("command -v npm").Run() == nil:
	case h.family == "debian":
		h.install("npm")
	case npmEL8(h):
		h.sh("dnf module enable -y -q nodejs:22 >/dev/null")
		h.install("nodejs", "npm")
	default:
		h.install("nodejs")
	}
}

// npmBy is the command with which a person runs npm in s.
func npmBy(s langScope, args string) string {
	return "npm " + args + " --global --prefix " + s.prefix + " --no-fund --no-audit --no-update-notifier >/dev/null 2>&1"
}

const npmFiles = "/var/tmp/tend-npm"

// npmPack writes the package name at version into /var/tmp/tend-npm/src
// and packs it as /var/tmp/tend-npm/<name>-<version>.tgz, as npm pack
// would: package.json, with bin, and bin/cmd.js, which prints says. extra
// is added to package.json.
func npmPack(name, version, bin, says, extra string) string {
	src := npmFiles + "/src/" + name + "-" + version
	pkg := `{"name":"` + name + `","version":"` + version + `","bin":` + bin + extra + `}`
	return "mkdir -p " + src + "/package/bin && printf '%s\\n' " + quote(pkg) + " > " + src + "/package/package.json" +
		" && printf '#!/usr/bin/env node\\nconsole.log(\"%s\")\\n' " + quote(says) + " > " + src + "/package/bin/cmd.js" +
		" && chmod 755 " + src + "/package/bin/cmd.js" +
		" && tar -czf " + npmFiles + "/" + name + "-" + version + ".tgz -C " + src + " package"
}

// npmTarballs makes the test's tarballs, as a fixture: tend-npm-test 1.0.0
// and 2.0.0, whose commands tend-npm-test and tnt print the version, and
// tend-npm-fail 1.0.0, whose postinstall script fails.
func npmTarballs(h *host) {
	h.t.Helper()
	const bins = `{"tend-npm-test":"bin/cmd.js","tnt":"bin/cmd.js"}`
	h.fixture("mkdir -p "+npmFiles+
		" && "+npmPack("tend-npm-test", "1.0.0", bins, "1.0.0", "")+
		" && "+npmPack("tend-npm-test", "2.0.0", bins, "2.0.0", "")+
		" && "+npmPack("tend-npm-fail", "1.0.0", `{"tend-npm-fail":"bin/cmd.js"}`, "fail", `,"scripts":{"postinstall":"exit 3"}`),
		"rm -rf "+npmFiles)
}

// npmVersion is the version in the package.json at dir.
func npmVersion(s langScope, dir string) string {
	s.h.t.Helper()
	return strings.TrimSpace(s.run("node -p 'require(\"" + dir + "/package.json\").version'"))
}

// npmPresent reports whether anything is at path, a dangling link
// included.
func npmPresent(h *host, path string) bool {
	return h.root("test -e "+path+" || test -L "+path).Run() == nil
}

// npmLabels checks, on a host that runs SELinux, that what npm installed
// at paths has the labels the policy gives it.
func npmLabels(h *host, paths ...string) {
	h.t.Helper()
	if !h.selinux() {
		return
	}
	if out := h.sh("restorecon -R -n -v " + strings.Join(paths, " ")); out != "" {
		h.t.Fatalf("labels the policy would change: %s", out)
	}
}

// npmApplyErr plans and applies g, and returns the apply's error.
func npmApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// npmSemver is an npm_package for semver in s, pinned to version unless it
// is empty.
func npmSemver(s langScope, version string) *graph.Graph {
	s.h.t.Helper()
	pin := ""
	if version != "" {
		pin = `version = "` + version + `"`
	}
	return s.h.graph(`
npm_package "semver" {
  name = "semver"
  ` + pin + s.attr() + `
}`)
}

func TestNpmPackageLifecycle(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		dir := s.prefix + "/lib/node_modules/semver"

		if got := summary(h.apply(npmSemver(s, "7.6.2"))); got != "npm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		// Commands run by their path: EL's sudo leaves /usr/local/bin out
		// of PATH on a droplet.
		if got := s.run(s.bin + "/semver 1.2.3; readlink " + s.bin + "/semver"); got != "1.2.3\n../lib/node_modules/semver/bin/semver.js\n" {
			t.Fatalf("semver: %q", got)
		}
		if v := npmVersion(s, dir); v != "7.6.2" {
			t.Fatalf("version %q", v)
		}
		npmLabels(h, dir, s.bin+"/semver")

		// Another version: an update.
		p := h.apply(npmSemver(s, "7.6.3"))
		if got := summary(p); got != "npm_package.semver:update" || p.Changes[0].Diff[0].Attr != "version" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if v := npmVersion(s, dir); v != "7.6.3" {
			t.Fatalf("version %q", v)
		}

		// A version installed by hand is drift, and the apply puts it back.
		s.run(npmBy(s, "install semver@7.6.2"))
		p = h.plan(npmSemver(s, "7.6.3"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "version" || p.Drift[0].Diff[0].New != "7.6.2" || summary(p) != "npm_package.semver:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(npmSemver(s, "7.6.3"))
		if v := npmVersion(s, dir); v != "7.6.3" {
			t.Fatalf("version %q", v)
		}

		// A command removed by hand is a problem, and the apply links it again.
		s.run("rm " + s.bin + "/semver")
		p = h.plan(npmSemver(s, "7.6.3"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "problems" || summary(p) != "npm_package.semver:update" ||
			!slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{s.bin + "/semver is missing"}) {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(npmSemver(s, "7.6.3"))
		if got := s.run(s.bin + "/semver 1.2.3"); got != "1.2.3\n" || npmVersion(s, dir) != "7.6.3" {
			t.Fatalf("semver: %q", got)
		}

		// A command pointing elsewhere is a problem too.
		s.run("ln -sf /bin/true " + s.bin + "/semver")
		p = h.plan(npmSemver(s, "7.6.3"))
		if len(p.Drift) != 1 || !slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{s.bin + "/semver is not semver's command"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(npmSemver(s, "7.6.3"))

		// The package deleted by hand is gone, and the apply installs it.
		s.run("rm -rf " + dir)
		p = h.plan(npmSemver(s, "7.6.3"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "npm_package.semver:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(npmSemver(s, "7.6.3"))
		if got := s.run(s.bin + "/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver: %q", got)
		}

		// Unpinned: no update, and another version is no drift.
		if got := summary(h.apply(npmSemver(s, ""))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		s.run(npmBy(s, "install semver@7.6.2"))
		if p := h.plan(npmSemver(s, "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned: %+v", p)
		}

		// Removing it uninstalls it.
		if got := summary(h.apply(h.graph(""))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, dir) || npmPresent(h, s.bin+"/semver") {
			t.Fatal("semver is left")
		}
	})
}

func TestNpmPackageForAUser(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		h.user("tend-tester")
		local := userScope(h, "tend-tester").prefix
		cfg := h.graph(`
npm_package "parser" {
  name    = "@babel/parser"
  user    = "tend-tester"
  version = "7.24.0"
}`)
		if got := summary(h.apply(cfg)); got != "npm_package.parser:create" {
			t.Fatalf("got %s", got)
		}
		paths := local + " " + local + "/bin " + local + "/bin/parser " + local + "/lib/node_modules/@babel/parser " + local + "/lib/node_modules/@babel/parser/package.json"
		if got := h.sh("stat -c %U " + paths + " | sort -u"); got != "tend-tester\n" {
			t.Fatalf("owners: %q", got)
		}
		// A login shell finds it on Linux. On a Mac no shell looks there by
		// itself.
		if !h.mac {
			h.as("tend-tester", "true") // installs su where it is missing
			if got := h.sh("su -l tend-tester -c 'command -v parser'"); got != local+"/bin/parser\n" {
				t.Fatalf("command -v parser in the user's login shell: %q", got)
			}
		}
		// npm leaves an empty /usr/local/lib/node_modules/@babel when it
		// uninstalls a package of that scope, as TestNpmPackageAdopted does.
		if npmPresent(h, "/usr/local/lib/node_modules/@babel/parser") || npmPresent(h, "/usr/local/bin/parser") {
			t.Fatal("installed for every user")
		}
		// ~/.local/bin takes the label of ~/.local, as any new directory
		// does, where restorecon would give home_bin_t.
		npmLabels(h, local+"/lib")

		// A command removed by hand is a problem; the apply links it again.
		h.sh("rm " + local + "/bin/parser")
		p := h.plan(cfg)
		if len(p.Drift) != 1 || p.Drift[0].ID != "@babel/parser (user tend-tester)" || !slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{local + "/bin/parser is missing"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg)
		if got := h.sh("stat -c %U " + local + "/bin/parser"); got != "tend-tester\n" {
			t.Fatalf("owner: %q", got)
		}

		// Removing it uninstalls it, as the user; ~/.local/bin stays.
		if got := summary(h.apply(h.graph(""))); got != "npm_package.parser:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, local+"/lib/node_modules/@babel/parser") || npmPresent(h, local+"/bin/parser") || !h.exists(local+"/bin") {
			t.Fatal(h.sh("ls -lR " + local))
		}
	})
}

func TestNpmPackageAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		dir := s.prefix + "/lib/node_modules/semver"
		s.fixture("npm install -g --prefix "+s.prefix+" semver@7.6.2 >/dev/null 2>&1",
			"npm uninstall -g --prefix "+s.prefix+" semver >/dev/null 2>&1")

		if got := summary(h.apply(npmSemver(s, "7.6.3"))); got != "npm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if v := npmVersion(s, dir); v != "7.6.3" {
			t.Fatalf("version %q", v)
		}
		// Removing it needs a decision; delete uninstalls it.
		h.undecided(h.graph(""), "npm_package.semver")
		if got := summary(h.apply(h.graph(removed("npm_package.semver", "delete")))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, dir) || npmPresent(h, s.bin+"/semver") {
			t.Fatal("semver is left")
		}

		// Unpinned, an adopted package is left as it is; forget leaves it at
		// removal.
		parser := s.prefix + "/lib/node_modules/@babel/parser"
		s.fixture("npm install -g --prefix "+s.prefix+" @babel/parser@7.24.0 >/dev/null 2>&1",
			"npm uninstall -g --prefix "+s.prefix+" @babel/parser >/dev/null 2>&1")
		before := s.run("stat -c '%i %Y' " + parser + " " + parser + "/package.json")
		cfg := h.graph(`
npm_package "parser" {
  name = "@babel/parser"` + s.attr() + `
}`)
		if got := summary(h.apply(cfg)); got != "npm_package.parser:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("npm_package.parser", "forget")))
		if after := s.run("stat -c '%i %Y' " + parser + " " + parser + "/package.json"); after != before || npmVersion(s, parser) != "7.24.0" || !npmPresent(h, s.bin+"/parser") {
			t.Fatalf("changed: %q, was %q", after, before)
		}
	})
}

func TestNpmPackageSource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmTarballs(h)
		dir := s.prefix + "/lib/node_modules/tend-npm-test"
		cfg := func(name, version, rest string) *graph.Graph {
			return h.graph(`
npm_package "tool" {
  name    = "` + name + `"
  source  = "` + npmFiles + `/tend-npm-test-` + version + `.tgz"
  ` + rest + `` + s.attr() + `
}`)
		}
		pinned := func(version string) *graph.Graph { return cfg("tend-npm-test", version, `version = "`+version+`"`) }
		says := func(want string) {
			t.Helper()
			if got := s.run(s.bin + "/tnt; " + s.bin + "/tend-npm-test"); got != want+"\n"+want+"\n" {
				t.Fatalf("tnt: %q, want %s", got, want)
			}
		}

		if got := summary(h.apply(pinned("1.0.0"))); got != "npm_package.tool:create" {
			t.Fatalf("got %s", got)
		}
		says("1.0.0")
		if got := summary(h.apply(pinned("2.0.0"))); got != "npm_package.tool:update" {
			t.Fatalf("got %s", got)
		}
		says("2.0.0")

		// A tarball rebuilt under the same version is installed when what
		// makes it changes.
		withBuild := func(build string) *graph.Graph {
			return h.graph(`
file "build" {
  path    = "` + npmFiles + `/build-id"
  content = "` + build + `"
}
npm_package "tool" {
  name         = "tend-npm-test"
  source       = "` + npmFiles + `/tend-npm-test-2.0.0.tgz"
  version      = "2.0.0"
  triggered_by = [file.build]` + s.attr() + `
}`)
		}
		h.apply(withBuild("1"))
		h.sh(npmPack("tend-npm-test", "2.0.0", `{"tend-npm-test":"bin/cmd.js","tnt":"bin/cmd.js"}`, "2.0.0 rebuilt", ""))
		if got := summary(h.apply(withBuild("2"))); got != "file.build:update npm_package.tool:trigger" {
			t.Fatalf("got %s", got)
		}
		says("2.0.0 rebuilt")

		if got := summary(h.apply(h.graph(""))); got != "file.build:delete npm_package.tool:delete" && got != "npm_package.tool:delete file.build:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, dir) || npmPresent(h, s.bin+"/tnt") || npmPresent(h, s.bin+"/tend-npm-test") {
			t.Fatal("the package is left")
		}

		// A source holding another package, or another version: the apply
		// fails and leaves nothing.
		for _, tc := range []struct {
			g    *graph.Graph
			want string
		}{
			{cfg("other", "2.0.0", ""), "source " + npmFiles + "/tend-npm-test-2.0.0.tgz holds package tend-npm-test, not other"},
			{cfg("tend-npm-test", "2.0.0", `version = "3.0.0"`), "tend-npm-test@" + npmFiles + "/tend-npm-test-2.0.0.tgz installed version 2.0.0, not 3.0.0"},
		} {
			err := npmApplyErr(h, tc.g)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			for _, p := range []string{s.prefix + "/lib/node_modules/other", dir, s.bin + "/tnt", s.bin + "/tend-npm-test"} {
				if npmPresent(h, p) {
					t.Fatalf("%s is left: %s", p, s.run("ls -l "+s.bin+" "+s.prefix+"/lib/node_modules"))
				}
			}
			if got := summary(h.plan(tc.g)); got != "npm_package.tool:create" {
				t.Fatalf("next plan: %s", got)
			}
		}
	})
}

func TestNpmPackageFailedInstallLeavesNothing(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmTarballs(h)
		g := h.graph(`
npm_package "fail" {
  name   = "tend-npm-fail"
  source = "` + npmFiles + `/tend-npm-fail-1.0.0.tgz"` + s.attr() + `
}`)
		err := npmApplyErr(h, g)
		if err == nil || !strings.Contains(err.Error(), "npm: exit status 3") || !strings.Contains(err.Error(), "exit 3\n") {
			t.Fatalf("err = %v", err)
		}
		// npm leaves the command's link behind; tend removes it.
		if npmPresent(h, s.bin+"/tend-npm-fail") || npmPresent(h, s.prefix+"/lib/node_modules/tend-npm-fail") {
			t.Fatal(s.run("ls -l " + s.bin + " " + s.prefix + "/lib/node_modules"))
		}
		if got := summary(h.plan(g)); got != "npm_package.fail:create" {
			t.Fatalf("next plan: %s", got)
		}
	})
}

// What reads as no package, an empty directory or an alias, is still there
// after a create npm fails, without the links npm leaves; a create that
// succeeds replaces it.
func TestNpmPackageCreateOverWhatWasThere(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmTarballs(h)
		nm := s.prefix + "/lib/node_modules"
		fail := h.graph(`
npm_package "fail" {
  name   = "tend-npm-fail"
  source = "` + npmFiles + `/tend-npm-fail-1.0.0.tgz"` + s.attr() + `
}`)
		fails := func(what string) {
			t.Helper()
			if err := npmApplyErr(h, fail); err == nil || !strings.Contains(err.Error(), "npm: exit status 3") {
				t.Fatalf("%s: err = %v", what, err)
			}
			if npmPresent(h, s.bin+"/tend-npm-fail") {
				t.Fatalf("%s: %s", what, s.run("ls -l "+s.bin+"/tend-npm-fail"))
			}
			if got := summary(h.plan(fail)); got != "npm_package.fail:create" {
				t.Fatalf("%s: next plan: %s", what, got)
			}
		}

		s.fixture("mkdir -p "+nm+"/tend-npm-fail", "rm -rf "+nm+"/tend-npm-fail "+s.bin+"/tend-npm-fail")
		fails("over an empty directory")
		if got := s.run("ls -A " + nm + "/tend-npm-fail"); got != "" {
			t.Fatalf("the empty directory holds %q", got)
		}
		s.run("rmdir " + nm + "/tend-npm-fail")

		s.fixture("for n in tend-npm-fail tend-npm-test; do npm install -g --prefix "+s.prefix+" --no-fund --no-audit --no-update-notifier $n@npm:semver@7.6.2 >/dev/null 2>&1 || exit; rm "+s.bin+"/semver; done"+
			" && ln -s ../lib/node_modules/tend-npm-fail/bin/semver.js "+s.bin+"/semver",
			"rm -rf "+nm+"/tend-npm-fail "+nm+"/tend-npm-test "+s.bin+"/semver "+s.bin+"/tnt "+s.bin+"/tend-npm-test")
		fails("over an alias")
		if got := s.run(s.bin + "/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("the alias's command: %q", got)
		}

		s.run("ln -sfn ../lib/node_modules/tend-npm-test/bin/semver.js " + s.bin + "/semver")
		if got := summary(h.apply(h.graph(`
npm_package "tool" {
  name    = "tend-npm-test"
  version = "2.0.0"
  source  = "` + npmFiles + `/tend-npm-test-2.0.0.tgz"` + s.attr() + `
}`))); got != "npm_package.tool:create" {
			t.Fatalf("got %s", got)
		}
		if got := s.run(s.bin + "/tnt"); got != "2.0.0\n" || npmPresent(h, s.bin+"/semver") {
			t.Fatalf("tnt: %q; %s", got, s.run("ls -l "+s.bin))
		}
		h.apply(h.graph(""))
		if npmPresent(h, nm+"/tend-npm-test") || npmPresent(h, s.bin+"/tnt") {
			t.Fatal(s.run("ls -l " + s.bin + " " + nm))
		}
	})
}

func TestNpmPackageErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmTarballs(h)
		dir := s.prefix + "/lib/node_modules/semver"
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			err := npmApplyErr(h, g)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %s", err, want)
			}
			// Nothing recorded: the next plan creates it again.
			if p := h.plan(g); len(p.Changes) != 1 || p.Changes[0].Action != "create" || p.Changes[0].Adopt {
				t.Fatalf("next plan: %s", summary(p))
			}
		}

		if h.mac {
			// Root does not run Homebrew's npm.
			fails(npmSemver(everyScope(h), ""), `root has no npm: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. Set user, such as user = host.user, and install npm for that user first, with brew_package "node" in depends_on`)
		}

		// npm's own errors: a package or a version the registry lacks.
		fails(h.graph(`
npm_package "missing" {
  name = "tend-npm-no-such-package-4f1c"`+s.attr()+`
}`), "E404")
		fails(npmSemver(s, "99.99.99"), "ETARGET")
		if npmPresent(h, dir) {
			t.Fatal("semver is left")
		}

		// A command another file holds: npm refuses, and the file stays.
		s.fixture("mkdir -p "+s.bin+" && printf keep > "+s.bin+"/semver", "rm -f "+s.bin+"/semver")
		fails(npmSemver(s, "7.6.3"), "EEXIST")
		if got := s.run("cat " + s.bin + "/semver"); got != "keep" || npmPresent(h, dir) {
			t.Fatalf("%s/semver: %q", s.bin, got)
		}
		s.run("rm " + s.bin + "/semver")

		// A user without a home, or no user at all.
		if !h.mac {
			h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
			fails(h.graph(`
npm_package "svc" {
  name = "semver"
  user = "tend-svc"
}`), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on")
		}
		fails(h.graph(`
npm_package "nobody" {
  name = "semver"
  user = "tend-nobody"
}`), "user tend-nobody does not exist")

		// An alias under the name is not the package: it is created, not
		// adopted, and replaces the alias.
		s.fixture("npm install -g --prefix "+s.prefix+" semver@npm:is-number@7.0.0 >/dev/null 2>&1",
			"npm uninstall -g --prefix "+s.prefix+" semver >/dev/null 2>&1")
		if got := summary(h.apply(npmSemver(s, "7.6.3"))); got != "npm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if got := s.run(s.bin + "/semver 1.2.3"); got != "1.2.3\n" || npmVersion(s, dir) != "7.6.3" {
			t.Fatalf("semver: %q", got)
		}

		// A package npm link made fails the plan.
		s.fixture("ln -s "+npmFiles+"/src/tend-npm-test-1.0.0/package "+s.prefix+"/lib/node_modules/tend-npm-test",
			"rm -f "+s.prefix+"/lib/node_modules/tend-npm-test")
		linked := h.graph(`
npm_package "linked" {
  name = "tend-npm-test"` + s.attr() + `
}`)
		if _, err := h.target.Plan(context.Background(), linked); err == nil || !strings.Contains(err.Error(), s.prefix+"/lib/node_modules/tend-npm-test is a link made by npm link: tend manages installed packages only") {
			t.Fatalf("plan: %v", err)
		}
		s.run("rm " + s.prefix + "/lib/node_modules/tend-npm-test")
	})
}

func TestNpmPackageInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if npmEL8(h) {
			t.Skip("EL8 needs the nodejs:22 module stream enabled first")
		}
		// Fedora's nodejs conflicts with nodejs22-bin, which dnf install npm
		// brings.
		h.absent("npm", "nodejs*")
		nodejs := "nodejs"
		if h.os.ID == "fedora" && h.os.VersionID == "44" {
			nodejs = "nodejs22" // provides nodejs, which no package there is named
		}
		// The tool of each family in depends_on: the other family's adds
		// nothing. The RHEL family's nodejs brings npm.
		g := h.graph(`
apt_package "npm" {
  when = host.os.family == "debian"
  name = "npm"
}
dnf_package "nodejs" {
  when = host.os.family == "rhel"
  name = "` + nodejs + `"
}
user "dev" {
  name = "tend-dev"
  home = "/home/tend-dev"
}
directory "home" {
  path  = "/home/tend-dev"
  owner = user.dev.name
  group = user.dev.name
}
npm_package "semver" {
  name       = "semver"
  user       = "tend-dev"
  version    = "7.6.3"
  depends_on = [apt_package.npm, dnf_package.nodejs, directory.home]
}`)
		p := h.apply(g)
		if got := summary(p); !strings.HasSuffix(got, "npm_package.semver:create") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U /home/tend-dev/.local/lib/node_modules/semver; /home/tend-dev/.local/bin/semver 1.2.3"); got != "tend-dev\n1.2.3\n" {
			t.Fatalf("got %q", got)
		}
		if got := summary(h.apply(h.graph(""))); !strings.Contains(got, "npm_package.semver:delete") {
			t.Fatalf("got %s", got)
		}
		if h.exists("/home/tend-dev") {
			t.Fatal("/home/tend-dev is left")
		}
	})
}

func TestNpmPackageNeedsNpm7(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.shared || !npmEL8(h) {
			t.Skip("needs an EL8 container (TEND_E2E_IMAGES=rockylinux/rockylinux:8): its default nodejs stream has npm 6")
		}
		h.install("nodejs", "npm")
		err := npmApplyErr(h, npmSemver(everyScope(h), "7.6.3"))
		if err == nil || !strings.Contains(err.Error(), "npm 6.14.11 is too old: npm_package needs 7 or later") {
			t.Fatalf("err = %v", err)
		}
		if npmPresent(h, "/usr/local/lib/node_modules/semver") || npmPresent(h, "/usr/local/bin/semver") {
			t.Fatal("semver is installed")
		}
	})
}

// npmProblemsIn is the problems a plan shows, as a list.
func npmProblemsIn(v any) []string {
	var problems []string
	list, _ := v.([]any)
	for _, p := range list {
		if s, ok := p.(string); ok {
			problems = append(problems, s)
		}
	}
	return problems
}

// npmChg packs into the fixture directory tend-npm-chg 1.0.0 and 2.0.0,
// whose command tend-npm-chg prints the version, and 3.0.0, which adds a
// command tend-npm-chg-new and whose postinstall script fails. The
// registry has none of them.
func npmChg(h *host) {
	h.t.Helper()
	npmTarballs(h)
	const one = `{"tend-npm-chg":"bin/cmd.js"}`
	h.sh(npmPack("tend-npm-chg", "1.0.0", one, "1.0.0", "") +
		" && " + npmPack("tend-npm-chg", "2.0.0", one, "2.0.0", "") +
		" && " + npmPack("tend-npm-chg", "3.0.0", `{"tend-npm-chg":"bin/cmd.js","tend-npm-chg-new":"bin/cmd.js"}`, "3.0.0", `,"scripts":{"postinstall":"exit 3"}`))
}

// An adoption, update or trigger npm fails leaves the package as it was. One
// tend's check refuses is fixed by the next apply that can. Removal also
// takes the link of a command only the failed version has, which npm 6 to 10
// leave.
func TestNpmPackageFailedChange(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmChg(h)
		nm := s.prefix + "/lib/node_modules"
		dir := nm + "/tend-npm-chg"
		cfg := func(version, tarball string) *graph.Graph {
			return h.graph(`
npm_package "chg" {
  name    = "tend-npm-chg"
  version = "` + version + `"
  source  = "` + npmFiles + `/tend-npm-chg-` + tarball + `.tgz"` + s.attr() + `
}`)
		}
		// asItWas fails the test unless the host has 1.0.0, as before.
		asItWas := func(what string) {
			t.Helper()
			if got := s.run(s.bin + "/tend-npm-chg; readlink " + s.bin + "/tend-npm-chg"); got != "1.0.0\n../lib/node_modules/tend-npm-chg/bin/cmd.js\n" || npmVersion(s, dir) != "1.0.0" {
				t.Fatalf("%s: %q, version %s", what, got, npmVersion(s, dir))
			}
			npmLabels(h, dir, s.bin+"/tend-npm-chg")
		}
		fails := func(g *graph.Graph, action, want string) {
			t.Helper()
			if got := summary(h.plan(g)); got != "npm_package.chg:"+action {
				t.Fatalf("plan: %s, want %s", got, action)
			}
			if err := npmApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: err = %v, want %s", action, err, want)
			}
		}

		// Installed by hand from a tarball.
		s.fixture("npm install -g --prefix "+s.prefix+" --no-fund --no-audit --no-update-notifier "+npmFiles+"/tend-npm-chg-1.0.0.tgz >/dev/null 2>&1",
			"rm -rf "+dir+" "+s.bin+"/tend-npm-chg "+s.bin+"/tend-npm-chg-new")
		fails(cfg("3.0.0", "3.0.0"), "create(adopt)", "npm: exit status 3")
		asItWas("a failed adoption")
		if got := summary(h.apply(cfg("1.0.0", "1.0.0"))); got != "npm_package.chg:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		fails(cfg("3.0.0", "3.0.0"), "update", "npm: exit status 3")
		asItWas("a failed update")

		// A source that holds another version than asked for.
		fails(cfg("9.0.0", "2.0.0"), "update", "tend-npm-chg@"+npmFiles+"/tend-npm-chg-2.0.0.tgz installed version 2.0.0, not 9.0.0")
		if got := summary(h.apply(cfg("1.0.0", "1.0.0"))); got != "npm_package.chg:update" {
			t.Fatalf("got %s", got)
		}
		asItWas("the next apply")

		// A failed rebuild: a trigger installs a tarball rebuilt under the
		// same version, whose install script fails.
		withBuild := func(build string) *graph.Graph {
			return h.graph(`
file "build" {
  path    = "` + npmFiles + `/build-id"
  content = "` + build + `"
}
npm_package "chg" {
  name         = "tend-npm-chg"
  version      = "1.0.0"
  source       = "` + npmFiles + `/tend-npm-chg-1.0.0.tgz"
  triggered_by = [file.build]` + s.attr() + `
}`)
		}
		h.apply(withBuild("1"))
		h.sh(npmPack("tend-npm-chg", "1.0.0", `{"tend-npm-chg":"bin/cmd.js","tend-npm-chg-new":"bin/cmd.js"}`, "1.0.0 rebuilt", `,"scripts":{"postinstall":"exit 3"}`))
		if err := npmApplyErr(h, withBuild("2")); err == nil || !strings.Contains(err.Error(), "npm: exit status 3") {
			t.Fatalf("trigger: err = %v", err)
		}
		asItWas("a failed trigger")

		h.apply(h.graph(removed("npm_package.chg", "delete")))
		if npmPresent(h, dir) || npmPresent(h, s.bin+"/tend-npm-chg") || npmPresent(h, s.bin+"/tend-npm-chg-new") {
			t.Fatal(s.run("ls -l " + s.bin + " " + nm))
		}
	})
}

// A source that holds another package than name: npm installs it under
// name, where it reads as absent and no removal would find it, so a failed
// update takes it away.
func TestNpmPackageSourceOfAnotherPackage(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmChg(h)
		dir := s.prefix + "/lib/node_modules/tend-npm-chg"
		cfg := func(tarball string) *graph.Graph {
			return h.graph(`
npm_package "chg" {
  name   = "tend-npm-chg"
  source = "` + npmFiles + `/` + tarball + `.tgz"` + s.attr() + `
}`)
		}
		h.apply(cfg("tend-npm-chg-1.0.0"))
		s.run("rm " + s.bin + "/tend-npm-chg") // so that there is something to do
		if err := npmApplyErr(h, cfg("tend-npm-test-1.0.0")); err == nil || !strings.Contains(err.Error(), "tend-npm-test-1.0.0.tgz holds package tend-npm-test, not tend-npm-chg") {
			t.Fatalf("err = %v", err)
		}
		h.apply(h.graph(""))
		for _, p := range []string{dir, s.bin + "/tend-npm-chg", s.bin + "/tend-npm-test", s.bin + "/tnt"} {
			if npmPresent(h, p) {
				t.Fatalf("%s is left", p)
			}
		}
	})
}

// npm uninstall deletes whatever is at the names of a package's commands. A
// program a person put there, or another package's command, stays.
func TestNpmPackageRemovalKeepsForeignCommands(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		npmTarballs(h)
		scopes := bothScopes(h)
		for _, s := range scopes {
			prefix := s.prefix
			bin := prefix + "/bin"
			h.apply(h.graph(`
npm_package "tool" {
  name   = "tend-npm-test"
  user   = "` + s.user + `"
  source = "` + npmFiles + `/tend-npm-test-1.0.0.tgz"
}`))
			s.fixture("rm "+bin+"/tend-npm-test "+bin+"/tnt && printf mine > "+bin+"/tend-npm-test && chmod 700 "+bin+"/tend-npm-test && ln -s /usr/bin/env "+bin+"/tnt",
				"rm -f "+bin+"/tend-npm-test "+bin+"/tnt")
			state := "stat -c '%i %a %U %C' " + bin + "/tend-npm-test " + bin + "/tnt 2>/dev/null || stat -c '%i %a %U' " + bin + "/tend-npm-test " + bin + "/tnt"
			before := h.sh(state)
			h.apply(h.graph(""))
			if npmPresent(h, prefix+"/lib/node_modules/tend-npm-test") {
				t.Fatalf("%s: the package is left", prefix)
			}
			if got := h.sh(state); got != before || h.sh("cat "+bin+"/tend-npm-test; readlink "+bin+"/tnt; ls -A "+bin+" | grep tend-kept || true") != "mine/usr/bin/env\n" {
				t.Fatalf("%s: %q, was %q", bin, got, before)
			}
		}
	})
}

// A user's ~/.local may be a link to another directory in their home, as
// npm, run as them, follows it. One that leads out of the home fails the
// plan: tend works there as root.
func TestNpmPackageLinkedLocal(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		h.user("tend-vlink")
		s := userScope(h, "tend-vlink")
		home := h.home("tend-vlink")
		real := home + "/dot-local"
		h.sh("mkdir " + real + " && ln -s " + real + " " + home + "/.local && chown -h tend-vlink: " + real + " " + home + "/.local")
		cfg := func(version string) *graph.Graph {
			return h.graph(`
npm_package "semver" {
  name    = "semver"
  user    = "tend-vlink"
  version = "` + version + `"
}`)
		}
		if got := summary(h.apply(cfg("7.6.2"))); got != "npm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if got := s.run(home + "/.local/bin/semver 1.2.3; readlink " + home + "/.local; stat -c %U " + real + "/lib/node_modules/semver " + real + "/bin/semver | sort -u"); got != "1.2.3\n"+real+"\ntend-vlink\n" {
			t.Fatalf("installed: %q", got)
		}
		// A removed command is drift; the apply links it again.
		h.sh("rm " + real + "/bin/semver")
		p := h.plan(cfg("7.6.2"))
		if len(p.Drift) != 1 || !slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{real + "/bin/semver is missing"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("7.6.2"))
		if got := summary(h.apply(cfg("7.6.3"))); got != "npm_package.semver:update" {
			t.Fatalf("got %s", got)
		}
		if npmVersion(s, real+"/lib/node_modules/semver") != "7.6.3" {
			t.Fatal("not updated")
		}
		if got := summary(h.apply(h.graph(""))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, real+"/lib/node_modules/semver") || npmPresent(h, real+"/bin/semver") || h.sh("readlink "+home+"/.local") != real+"\n" {
			t.Fatal(h.sh("ls -lR " + home))
		}

		// ~/.local a link out of the home.
		h.fixture("mkdir -p /var/tmp/tend-npm-out && chown tend-vlink: /var/tmp/tend-npm-out", "rm -rf /var/tmp/tend-npm-out")
		h.sh("ln -sfn /var/tmp/tend-npm-out " + home + "/.local")
		_, err := h.target.Plan(context.Background(), cfg("7.6.3"))
		want := home + "/.local/lib/node_modules leads outside " + home + ": tend follows only links that stay inside the home"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("plan: %v", err)
		}
	})
}

// Read runs as root in a user's home: a package.json the user links to a
// file out of it, which only root can read, fails the plan, unread.
func TestNpmPackageUserLinkOutOfHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		h.user("tend-tester")
		pkg := h.home("tend-tester") + "/.local/lib/node_modules/semver/package.json"
		cfg := h.graph(`
npm_package "semver" {
  name    = "semver"
  user    = "tend-tester"
  version = "7.6.3"
}`)
		h.apply(cfg)
		secret := h.home("root") + "/tend-npm-secret.json"
		h.fixture(`printf '{"name":"semver","version":"6.6.6-rootonly"}' > `+secret+" && chmod 600 "+secret, "rm -f "+secret)
		h.as("tend-tester", "cp "+pkg+" "+pkg+".keep && ln -sf "+secret+" "+pkg)
		_, err := h.target.Plan(context.Background(), cfg)
		want := pkg + " leads outside " + h.home("tend-tester") + ": tend follows only relative links inside the home"
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "rootonly") {
			t.Fatalf("plan: %v", err)
		}
		// coreutils 8's mv (EL8, EL9, Ubuntu 22.04) looks at its destination
		// first, here a link to a file the user may not read.
		h.as("tend-tester", "rm "+pkg+" && mv "+pkg+".keep "+pkg)
		h.apply(h.graph(""))
	})
}

// npmKill packs tend-npm-kill 1.0.0 and, for each of the install scripts
// preinstall and postinstall, a version, 2.0.0 and 3.0.0, whose script kills
// the npm that runs it, once: while armed exists.
func npmKill(h *host) {
	h.t.Helper()
	npmTarballs(h)
	const bin = `{"tend-npm-kill":"bin/cmd.js"}`
	kill := `test -e ` + npmFiles + `/armed || exit 0
rm -f ` + npmFiles + `/armed
if ! test -d /proc; then exec pkill -9 -a -f 'npm instal[l]'; fi
for p in /proc/[0-9]*; do
  if tr '\000' ' ' < $p/cmdline 2>/dev/null | grep -q 'npm instal[l]'; then kill -9 ${p#/proc/}; fi
done
`
	h.sh(npmPack("tend-npm-kill", "1.0.0", bin, "1.0.0", ""))
	for version, script := range map[string]string{"2.0.0": "preinstall", "3.0.0": "postinstall"} {
		h.sh(npmPack("tend-npm-kill", version, bin, version, `,"scripts":{"`+script+`":"sh ./kill.sh"}`) +
			" && printf '%s' " + quote(kill) + " > " + npmFiles + "/src/tend-npm-kill-" + version + "/package/kill.sh" +
			" && tar -czf " + npmFiles + "/tend-npm-kill-" + version + ".tgz -C " + npmFiles + "/src/tend-npm-kill-" + version + " package")
	}
	h.sh("chmod 777 " + npmFiles)
}

// npm killed while it replaces a package leaves the old version hidden
// beside it, where the next npm would fail to put another: the next apply
// and the removal go ahead, and leave nothing hidden. Also behind a linked
// ~/.local, whose real path npm names the hidden copy after.
func TestNpmPackageNpmKilled(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		npmKill(h)
		scopes := bothScopes(h)
		h.as("tend-tester", "mkdir dot-local && ln -s dot-local .local")
		for _, s := range scopes {
			prefix := s.prefix
			nm := prefix + "/lib/node_modules"
			cfg := func(version string) *graph.Graph {
				return h.graph(`
npm_package "kill" {
  name    = "tend-npm-kill"
  user    = "` + s.user + `"
  version = "` + version + `"
  source  = "` + npmFiles + `/tend-npm-kill-` + version + `.tgz"
}`)
			}
			hidden := func() string {
				t.Helper()
				return h.sh("ls -A " + nm + " " + prefix + "/bin | grep '^[.]tend' || true")
			}
			killed := func(version string) {
				t.Helper()
				h.sh("touch " + npmFiles + "/armed && chmod 666 " + npmFiles + "/armed")
				if err := npmApplyErr(h, cfg(version)); err == nil || !strings.Contains(err.Error(), "signal: killed") {
					t.Fatalf("npm killed: err = %v", err)
				}
				if hidden() == "" {
					t.Fatalf("%s: npm left nothing hidden: this tests nothing", nm)
				}
			}

			// Killed before it linked the command: the next apply does.
			h.apply(cfg("1.0.0"))
			killed("2.0.0")
			h.apply(cfg("2.0.0"))
			if got := s.run(prefix + "/bin/tend-npm-kill"); got != "2.0.0\n" || hidden() != "" {
				t.Fatalf("%s: tend-npm-kill: %q, hidden: %q", prefix, got, hidden())
			}

			// Killed before it had unpacked the new version, whose directory
			// it makes first: the same, and removal takes all.
			for _, next := range []*graph.Graph{cfg("2.0.0"), h.graph("")} {
				h.apply(cfg("1.0.0"))
				killed("2.0.0")
				h.sh("rm -r " + nm + "/tend-npm-kill/*")
				h.apply(next)
				if hidden() != "" {
					t.Fatal(h.sh("ls -lA " + nm + " " + prefix + "/bin"))
				}
			}
			if npmPresent(h, nm+"/tend-npm-kill") || npmPresent(h, prefix+"/bin/tend-npm-kill") {
				t.Fatal(h.sh("ls -lA " + nm + " " + prefix + "/bin"))
			}

			// Killed once all was in place: removal has no more to do than
			// ever.
			h.apply(cfg("1.0.0"))
			killed("3.0.0")
			h.apply(h.graph(""))
			if npmPresent(h, nm+"/tend-npm-kill") || npmPresent(h, prefix+"/bin/tend-npm-kill") || hidden() != "" {
				t.Fatal(h.sh("ls -lA " + nm + " " + prefix + "/bin"))
			}
		}
	})
}

// A package can declare its commands as the files of a directory
// (directories.bin): one deleted by hand is a problem, and a person's
// program at the path of one stays at removal.
func TestNpmPackageDirectoriesBin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		scopes := bothScopes(h)
		const src = npmFiles + "/src/tend-npm-dir"
		h.fixture("mkdir -p "+src+"/package/cmds/more && cd "+src+"/package && echo '"+
			`{"name":"tend-npm-dir","version":"1.0.0","directories":{"bin":"./cmds"}}`+"' > package.json"+
			` && for f in tend-npm-dir-a more/tend-npm-dir-b .tend-npm-dir-c; do printf '#!/usr/bin/env node\nconsole.log("dir")\n' > cmds/$f || exit; done && chmod -R 755 `+src+`/package/cmds`+
			" && tar -czf "+npmFiles+"/tend-npm-dir-1.0.0.tgz -C "+src+" package", "rm -rf "+npmFiles)
		for _, s := range scopes {
			prefix := s.prefix
			bin := prefix + "/bin"
			a, b := bin+"/tend-npm-dir-a", bin+"/tend-npm-dir-b"
			cfg := h.graph(`
npm_package "dir" {
  name   = "tend-npm-dir"
  user   = "` + s.user + `"
  source = "` + npmFiles + `/tend-npm-dir-1.0.0.tgz"
}`)
			h.apply(cfg)
			if got := s.run("ls -A " + bin + " | grep tend-npm-dir; " + a + "; " + b); got != "tend-npm-dir-a\ntend-npm-dir-b\ndir\ndir\n" {
				t.Fatalf("commands: %q", got)
			}
			mine := "rm " + b + " && printf mine > " + b
			h.sh("rm " + a + " && " + mine)
			p := h.plan(cfg)
			if len(p.Drift) != 1 || !slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{a + " is missing", b + " is not tend-npm-dir's command"}) {
				t.Fatalf("drift: %+v", p.Drift)
			}
			h.apply(cfg)
			if got := s.run(a + "; " + b); got != "dir\ndir\n" {
				t.Fatalf("commands: %q", got)
			}
			h.fixture(mine, "rm -f "+b)
			h.apply(h.graph(""))
			if npmPresent(h, prefix+"/lib/node_modules/tend-npm-dir") || npmPresent(h, a) || h.sh("cat "+b) != "mine" {
				t.Fatal(h.sh("ls -lA " + bin))
			}
			h.sh("rm " + b)
		}
	})
}

// What ignore_changes keeps stays through a change of anything else, and
// through a trigger: a version upgraded by hand while a missing command is
// linked again, and a command replaced or deleted by hand while the version
// changes.
func TestNpmPackageIgnoreChanges(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		npmTool(h)
		s := mainScope(h)
		npmTarballs(h)
		nm := s.prefix + "/lib/node_modules"
		bin := s.bin
		cfg := func(name, version, source, ignore, build string) *graph.Graph {
			if source != "" {
				source = `source = "` + npmFiles + "/" + source + `"`
			}
			return h.graph(`
file "build" {
  path    = "` + npmFiles + `/build-id"
  content = "` + build + `"
}
npm_package "p" {
  name         = "` + name + `"
  version      = "` + version + `"
  triggered_by = [file.build]
  ` + source + `
  lifecycle {
    ignore_changes = ["` + ignore + `"]
  }` + s.attr() + `
}`)
		}
		unchanged := func(g *graph.Graph) {
			t.Helper()
			if got := summary(h.plan(g)); got != "" {
				t.Fatalf("ignored: %s", got)
			}
		}
		applies := func(g *graph.Graph, want string) {
			t.Helper()
			if got := summary(h.apply(g)); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		}
		const update, trigger = "npm_package.p:update", "file.build:update npm_package.p:trigger"

		// From the registry.
		semver := func(version, build string) *graph.Graph { return cfg("semver", version, "", "version", build) }
		h.apply(semver("7.6.3", "1"))
		s.run(npmBy(s, "install semver@7.6.2"))
		unchanged(semver("7.6.3", "1"))
		s.run("rm " + bin + "/semver")
		applies(semver("7.6.3", "1"), update)
		if got := s.run(bin + "/semver 1.2.3"); got != "1.2.3\n" || npmVersion(s, nm+"/semver") != "7.6.2" {
			t.Fatalf("a repair: %q, version %s", got, npmVersion(s, nm+"/semver"))
		}
		applies(semver("7.6.3", "2"), trigger)
		if v := npmVersion(s, nm+"/semver"); v != "7.6.2" {
			t.Fatalf("a trigger: version %s", v)
		}
		// Changed in the config, it is no longer ignored.
		applies(semver("7.6.1", "2"), update)
		if v := npmVersion(s, nm+"/semver"); v != "7.6.1" {
			t.Fatalf("another version: %s", v)
		}
		h.apply(h.graph(""))

		// From a source, which holds the config's version alone.
		says := func(want string) {
			t.Helper()
			if got := s.run(bin + "/tnt; " + bin + "/tend-npm-test"); got != want+"\n"+want+"\n" {
				t.Fatalf("tnt: %q, want %s", got, want)
			}
		}
		one := func(build string) *graph.Graph {
			return cfg("tend-npm-test", "1.0.0", "tend-npm-test-1.0.0.tgz", "version", build)
		}
		h.apply(one("1"))
		s.run(npmBy(s, "install "+npmFiles+"/tend-npm-test-2.0.0.tgz"))
		unchanged(one("1"))
		s.run("rm " + bin + "/tnt")
		applies(one("1"), update)
		says("2.0.0")
		applies(one("2"), trigger)
		says("2.0.0")
		h.apply(h.graph(""))

		// The commands ignored, and the version changed.
		tool := func(version, build string) *graph.Graph {
			return cfg("tend-npm-test", version, "tend-npm-test-"+version+".tgz", "problems", build)
		}
		h.apply(tool("1.0.0", "1"))
		s.fixture("rm "+bin+"/tnt "+bin+"/tend-npm-test && printf mine > "+bin+"/tnt", "rm -f "+bin+"/tnt")
		unchanged(tool("1.0.0", "1"))
		kept := func(what, version string) {
			t.Helper()
			if got := s.run("cat " + bin + "/tnt; ls -A " + bin + " | grep tend || true"); got != "mine" || npmVersion(s, nm+"/tend-npm-test") != version {
				t.Fatalf("%s: %q, version %s", what, got, npmVersion(s, nm+"/tend-npm-test"))
			}
		}
		applies(tool("2.0.0", "1"), update)
		kept("another version", "2.0.0")
		applies(tool("2.0.0", "2"), trigger)
		kept("a trigger", "2.0.0")
		h.apply(h.graph(""))
		if npmPresent(h, nm+"/tend-npm-test") || s.run("cat "+bin+"/tnt") != "mine" {
			t.Fatal(s.run("ls -lA " + bin + " " + nm))
		}
	})
}

// Node.js 24's release for Linux on x86-64, which brings npm 11.21.3. npm 12 needs
// a newer Node.js than most distributions have.
const (
	nodeRelease       = "node-v24.24.0-linux-x64"
	nodeReleaseSHA256 = "dde10a3a9dc4b3a942ecd0aef322dd9ed3ad869eebe7988cfba8101efd6ea937"
)

// nodeInLocal puts Node.js 24 and its npm 11 in /usr/local, as a fixture, where
// npm_package finds npm and upgrades it in place. On the Mac it is Homebrew's.
func nodeInLocal(h *host) {
	h.t.Helper()
	if h.mac {
		npmTool(h)
		return
	}
	if h.family == "debian" {
		h.install("ca-certificates", "curl")
	}
	const tgz = "/var/tmp/tend-node.tgz"
	h.fixture("curl -fsSL -o "+tgz+" https://nodejs.org/dist/v24.24.0/"+nodeRelease+".tar.gz"+
		" && echo '"+nodeReleaseSHA256+"  "+tgz+"' | sha256sum -c --quiet"+
		" && tar -xzf "+tgz+" -C /usr/local --no-same-owner --strip-components=1 "+nodeRelease+"/bin/node "+nodeRelease+"/bin/npm "+nodeRelease+"/lib/node_modules/npm"+
		" && rm "+tgz,
		"rm -rf "+tgz+" /usr/local/bin/node /usr/local/bin/npm /usr/local/bin/npx /usr/local/lib/node_modules/npm")
}

// npm12 is the npm_package that upgrades nodeInLocal's npm.
const npm12 = `
npm_package "npm" {
  name    = "npm"
  version = "12.2.3"
}`

// npmScripts packs tend-npm-post 1.0.0 and 2.0.0, whose postinstall script makes
// the file ran in the package, and tend-npm-esbuild 1.0.0, which depends on
// esbuild, whose script puts its program in place of bin/esbuild.
func npmScripts(h *host) {
	h.t.Helper()
	const post = `,"scripts":{"postinstall":"echo ran > ran"}`
	npmTarballs(h)
	h.sh(npmPack("tend-npm-post", "1.0.0", `{"tend-npm-post":"bin/cmd.js"}`, "1.0.0", post) +
		" && " + npmPack("tend-npm-post", "2.0.0", `{"tend-npm-post":"bin/cmd.js"}`, "2.0.0", post) +
		" && " + npmPack("tend-npm-esbuild", "1.0.0", `{"tend-npm-esbuild":"bin/cmd.js"}`, "1.0.0", `,"dependencies":{"esbuild":"0.24.0"}`))
}

// npmRefuses applies g, and fails the test unless npm 12 refuses the install
// scripts of pkg, a name and version.
func npmRefuses(h *host, g *graph.Graph, pkg string) {
	h.t.Helper()
	err := npmApplyErr(h, g)
	if err == nil || !strings.Contains(err.Error(), " "+pkg+" (") || !strings.Contains(err.Error(), "set build_scripts = true to run those of the package and its dependencies") {
		h.t.Fatalf("err = %v, want one about %s", err, pkg)
	}
}

// npm runs install scripts up to 11, with and without build_scripts. From 12 on it
// leaves them out unless they are allowed, and succeeds: tend fails then, also when
// the same apply has upgraded npm, and leaves what was there.
func TestNpmPackageBuildScripts(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		nodeInLocal(h)
		npmScripts(h)
		for _, s := range bothScopes(h) {
			nm := s.prefix + "/lib/node_modules"
			dir := nm + "/tend-npm-post"
			cfg := func(name, version, more string) string {
				return `
npm_package "p" {
  name    = "` + name + `"
  version = "` + version + `"
  source  = "` + npmFiles + `/` + name + `-` + version + `.tgz"
  ` + more + s.attr() + `
}`
			}
			installed := func(what, version string) {
				t.Helper()
				if got := s.run(s.bin + "/tend-npm-post; cat " + dir + "/ran"); got != version+"\nran\n" || npmVersion(s, dir) != version {
					t.Fatalf("%s: %q", what, got)
				}
			}

			h.apply(h.graph(cfg("tend-npm-post", "1.0.0", "")))
			installed("npm 11", "1.0.0")
			if h.mac {
				h.apply(h.graph(cfg("tend-npm-post", "2.0.0", "build_scripts = true")))
				installed("npm 11 with build_scripts", "2.0.0")
				h.apply(h.graph(""))
				continue
			}

			// npm 12, which this apply brings.
			npmRefuses(h, h.graph(npm12+cfg("tend-npm-post", "2.0.0", "depends_on = [npm_package.npm]")), "tend-npm-post@2.0.0")
			if v := strings.TrimSpace(s.run("/usr/local/bin/npm --version")); v != "12.2.3" {
				t.Fatalf("npm is %s", v)
			}
			installed("refused", "1.0.0")
			if got := summary(h.apply(h.graph(npm12 + cfg("tend-npm-post", "2.0.0", "build_scripts = true")))); got != "npm_package.p:update" {
				t.Fatalf("got %s", got)
			}
			installed("npm 12 with build_scripts", "2.0.0")
			h.apply(h.graph(npm12))

			// The script of a dependency. The refused create leaves nothing.
			refused := h.graph(npm12 + cfg("tend-npm-esbuild", "1.0.0", ""))
			npmRefuses(h, refused, "esbuild@0.24.0")
			if npmPresent(h, nm+"/tend-npm-esbuild") || npmPresent(h, s.bin+"/tend-npm-esbuild") {
				t.Fatal(s.run("ls -l " + s.bin + " " + nm))
			}
			if got := summary(h.plan(refused)); got != "npm_package.p:create" {
				t.Fatalf("next plan: %s", got)
			}
			h.apply(h.graph(npm12 + cfg("tend-npm-esbuild", "1.0.0", "build_scripts = true")))
			if got := s.run(nm + "/tend-npm-esbuild/node_modules/esbuild/bin/esbuild --version; head -c 4 " + nm + "/tend-npm-esbuild/node_modules/esbuild/bin/esbuild | od -An -c | tr -d ' \\n'"); got != "0.24.0\n177ELF" {
				t.Fatalf("esbuild: %q", got)
			}
			h.apply(h.graph(npm12))

			// Back to npm 11 for the next scope.
			h.apply(h.graph(removed("npm_package.npm", "forget")))
			h.sh("cd / && export HOME=/root && npm install --global --prefix /usr/local npm@11.21.3 >/dev/null 2>&1")
		}
	})
}

// With npm 12: a user without a ~/.local, a tarball with commands in a directory,
// which npm links when it builds the package again, a package of a source that
// has another version, which a trigger builds again: there npm looks at the
// scripts of every package in node_modules; a binding.gyp, which npm sees only
// once it has unpacked the tarball; and a bundled package, whose script npm leaves
// out and does not tell, also when it builds the package that bundles it again.
func TestNpmPackageNpm12(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		nodeInLocal(h)
		npmScripts(h)
		h.apply(h.graph(npm12))
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		if h.exists(s.prefix) {
			t.Fatalf("%s is there before the test", s.prefix)
		}
		nm := s.prefix + "/lib/node_modules"

		// kept is version 1.0.0 of name, whose version is ignored, beside a package
		// whose scripts build_scripts has allowed.
		kept := func(name, more, build string) *graph.Graph {
			return h.graph(npm12 + `
npm_package "beside" {
  name          = "tend-npm-esbuild"
  source        = "` + npmFiles + `/tend-npm-esbuild-1.0.0.tgz"
  build_scripts = true` + s.attr() + `
}
file "build" {
  path    = "` + npmFiles + `/build-id"
  content = "` + build + `"
}
npm_package "p" {
  name         = "` + name + `"
  version      = "1.0.0"
  source       = "` + npmFiles + `/` + name + `-1.0.0.tgz"
  triggered_by = [file.build]
  ` + more + `
  lifecycle {
    ignore_changes = ["version"]
  }` + s.attr() + `
}`)
		}
		const trigger = "file.build:update npm_package.p:trigger"
		byHand := func(name string) {
			t.Helper()
			s.run(npmBy(s, "install --dangerously-allow-all-scripts "+npmFiles+"/"+name+"-2.0.0.tgz"))
		}

		// tend-npm-test has no script, and those of the other one are not its.
		h.apply(kept("tend-npm-test", "", "1"))
		byHand("tend-npm-test")
		if got := summary(h.apply(kept("tend-npm-test", "", "2"))); got != trigger {
			t.Fatalf("got %s", got)
		}
		if got := s.run(s.bin + "/tnt"); got != "2.0.0\n" {
			t.Fatalf("tnt: %q", got)
		}

		// tend-npm-post has one.
		post := nm + "/tend-npm-post"
		h.apply(kept("tend-npm-post", "build_scripts = true", "2"))
		byHand("tend-npm-post")
		s.run("rm " + post + "/ran")
		npmRefuses(h, kept("tend-npm-post", "", "3"), "tend-npm-post@2.0.0")
		h.apply(kept("tend-npm-post", "build_scripts = true", "3"))
		if got := s.run(s.bin + "/tend-npm-post; cat " + post + "/ran"); got != "2.0.0\nran\n" {
			t.Fatalf("built again: %q", got)
		}

		// Removed, beside packages whose scripts are not allowed any more.
		if got := summary(h.apply(h.graph(npm12))); strings.Contains(got, "create") {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, post) || npmPresent(h, s.bin+"/tend-npm-post") || npmPresent(h, nm+"/tend-npm-esbuild") {
			t.Fatal(s.run("ls -l " + s.bin + " " + nm))
		}

		// tend-npm-gyp has a binding.gyp from 2.0.0 on, which makes npm build it, and
		// no script in its package.json. tend-npm-native depends on it.
		// tend-npm-bundle has tend-npm-post in its tarball. What npm did not build is
		// not left there, also not by an update.
		native := func(name, version, more string) *graph.Graph {
			return h.graph(npm12 + `
npm_package "p" {
  name    = "` + name + `"
  version = "` + version + `"
  source  = "` + npmFiles + `/` + name + `-` + version + `.tgz"
  ` + more + s.attr() + `
}`)
		}
		const bundle = npmFiles + "/src/tend-npm-bundle-1.0.0/package/node_modules"
		const bundles = `,"dependencies":{"tend-npm-post":"1.0.0"},"bundleDependencies":["tend-npm-post"]`
		h.sh("mkdir -p " + bundle + " && cp -R " + npmFiles + "/src/tend-npm-post-1.0.0/package " + bundle + "/tend-npm-post" +
			" && " + npmPack("tend-npm-bundle", "1.0.0", `{"tend-npm-bundle":"bin/cmd.js"}`, "1.0.0", bundles))
		h.sh(npmPack("tend-npm-gyp", "1.0.0", `{"tend-npm-gyp":"bin/cmd.js"}`, "1.0.0", "") +
			" && mkdir -p " + npmFiles + "/src/tend-npm-gyp-2.0.0/package && echo '{\"targets\":[]}' > " + npmFiles + "/src/tend-npm-gyp-2.0.0/package/binding.gyp" +
			" && " + npmPack("tend-npm-gyp", "2.0.0", `{"tend-npm-gyp":"bin/cmd.js"}`, "2.0.0", "") +
			" && " + npmPack("tend-npm-native", "1.0.0", `{"tend-npm-native":"bin/cmd.js"}`, "1.0.0", `,"dependencies":{"tend-npm-gyp":"file:`+npmFiles+`/tend-npm-gyp-2.0.0.tgz"}`))
		h.apply(native("tend-npm-gyp", "1.0.0", ""))
		for _, p := range [][3]string{
			{"tend-npm-gyp", "2.0.0", "tend-npm-gyp@2.0.0"},
			{"tend-npm-native", "1.0.0", "tend-npm-gyp@2.0.0"},
			{"tend-npm-bundle", "1.0.0", "tend-npm-post@1.0.0"},
		} {
			name, version := p[0], p[1]
			refused := native(name, version, "")
			npmRefuses(h, refused, p[2])
			if npmPresent(h, nm+"/"+name) || npmPresent(h, s.bin+"/"+name) {
				t.Fatal(s.run("ls -l " + s.bin + " " + nm))
			}
			if got := summary(h.plan(refused)); got != "npm_package.p:create" {
				t.Fatalf("%s, next plan: %s", name, got)
			}
			h.apply(h.graph(npm12))
		}
		h.apply(native("tend-npm-bundle", "1.0.0", "build_scripts = true"))
		if got := s.run("cat " + nm + "/tend-npm-bundle/node_modules/tend-npm-post/ran"); got != "ran\n" {
			t.Fatalf("bundled: %q", got)
		}
		h.apply(h.graph(npm12))

		// A trigger builds again what the package itself bundles, and not what a
		// dependency of it does: tend-npm-outer depends on tend-npm-bundle.
		more := `,"dependencies":{"tend-npm-bundle":"file:` + npmFiles + `/tend-npm-bundle-1.0.0.tgz"}`
		h.sh(npmPack("tend-npm-outer", "1.0.0", `{"tend-npm-outer":"bin/cmd.js"}`, "1.0.0", more) +
			" && " + npmPack("tend-npm-outer", "2.0.0", `{"tend-npm-outer":"bin/cmd.js"}`, "2.0.0", more) +
			" && cp -R " + npmFiles + "/src/tend-npm-bundle-1.0.0 " + npmFiles + "/src/tend-npm-bundle-2.0.0" +
			" && " + npmPack("tend-npm-bundle", "2.0.0", `{"tend-npm-bundle":"bin/cmd.js"}`, "2.0.0", bundles))
		ran := nm + "/tend-npm-outer/node_modules/tend-npm-bundle/node_modules/tend-npm-post/ran"
		h.apply(kept("tend-npm-outer", "build_scripts = true", "1"))
		byHand("tend-npm-outer")
		s.run("rm " + ran)
		if got := summary(h.apply(kept("tend-npm-outer", "", "2"))); got != trigger {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, ran) {
			t.Fatal("npm rebuild ran the script of what a dependency bundles")
		}
		h.apply(kept("tend-npm-bundle", "build_scripts = true", "2"))
		byHand("tend-npm-bundle")
		npmRefuses(h, kept("tend-npm-bundle", "", "3"), "tend-npm-post@1.0.0")
	})
}

// A source that is a git repository or a tarball's URL, which npm 12 fetches only
// when told. A git dependency of the package needs .npmrc then.
func TestNpmPackageSourceURL(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		nodeInLocal(h)
		h.installGit()
		s := mainScope(h)
		upgraded := ""
		if !h.mac {
			upgraded = npm12
			h.apply(h.graph(npm12))
		}
		nm := s.prefix + "/lib/node_modules"
		cfg := func(name, version, source string) *graph.Graph {
			return h.graph(upgraded + `
npm_package "p" {
  name    = "` + name + `"
  version = "` + version + `"
  source  = "` + source + `"` + s.attr() + `
}`)
		}
		for _, source := range []string{
			"git+https://github.com/jonschlinkert/is-number.git#7.0.0",
			"https://registry.npmjs.org/is-number/-/is-number-7.0.0.tgz",
		} {
			if got := summary(h.apply(cfg("is-number", "7.0.0", source))); got != "npm_package.p:create" {
				t.Fatalf("%s: got %s", source, got)
			}
			if v := npmVersion(s, nm+"/is-number"); v != "7.0.0" {
				t.Fatalf("%s: version %s", source, v)
			}
			h.apply(h.graph(upgraded))
		}

		// tend-npm-needs depends on the repository of tend-npm-git.
		const repos = npmFiles + "/repos"
		repo := func(name, more string) string {
			dir := repos + "/" + name
			return " && mkdir " + dir + " && printf '%s' " + quote(`{"name":"`+name+`","version":"1.0.0"`+more+`}`) + " > " + dir + "/package.json" +
				" && git -C " + dir + " init -q && git -C " + dir + " add package.json" +
				" && git -C " + dir + " -c user.name=tend -c user.email=tend@example.com commit -q -m one && git -C " + dir + " tag v1"
		}
		h.fixture("mkdir -p "+repos+" && chown "+strings.Fields(s.owner)[0]+" "+repos, "rm -rf "+npmFiles)
		s.run("true" + repo("tend-npm-git", "") + repo("tend-npm-needs", `,"dependencies":{"tend-npm-git":"git+file://`+repos+`/tend-npm-git#v1"}`))
		h.apply(cfg("tend-npm-git", "1.0.0", "git+file://"+repos+"/tend-npm-git#v1"))
		needs := cfg("tend-npm-needs", "1.0.0", "git+file://"+repos+"/tend-npm-needs#v1")
		if !h.mac {
			h.apply(h.graph(upgraded))
			if err := npmApplyErr(h, needs); err == nil || !strings.Contains(err.Error(), "EALLOWGIT") || !strings.Contains(err.Error(), "tend-npm-git@git+file://") {
				t.Fatalf("err = %v", err)
			}
			if npmPresent(h, nm+"/tend-npm-needs") {
				t.Fatal("tend-npm-needs is left")
			}
			s.fixture("echo allow-git=all > ~/.npmrc", "rm -f ~/.npmrc")
		}
		h.apply(needs)
		if v := npmVersion(s, nm+"/tend-npm-needs/node_modules/tend-npm-git"); v != "1.0.0" {
			t.Fatalf("the dependency: version %s", v)
		}
	})
}
