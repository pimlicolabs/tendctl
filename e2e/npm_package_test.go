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

// npmBy runs npm as root on the host, in /usr/local, as a person would.
func npmBy(h *host, args string) {
	h.t.Helper()
	h.sh("cd / && npm " + args + " --global --prefix /usr/local --no-fund --no-audit --no-update-notifier >/dev/null 2>&1")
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
func npmVersion(h *host, dir string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("node -p 'require(\"" + dir + "/package.json\").version'"))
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

// npmNoneAside fails the test if tend left in the node_modules directory
// nm a directory it set aside or kept.
func npmNoneAside(h *host, nm string) {
	h.t.Helper()
	if out := h.sh("ls -A " + nm + " | grep -e '-tend-' || true"); out != "" {
		h.t.Fatalf("left in %s: %s", nm, out)
	}
}

// npmApplyErr plans and applies g, and returns the apply's error.
func npmApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// npmSemver is an npm_package for semver, pinned to version unless it is
// empty.
func npmSemver(h *host, version string) *graph.Graph {
	h.t.Helper()
	pin := ""
	if version != "" {
		pin = `version = "` + version + `"`
	}
	return h.graph(`
npm_package "semver" {
  name = "semver"
  ` + pin + `
}`)
}

func TestNpmPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		const dir = "/usr/local/lib/node_modules/semver"

		if got := summary(h.apply(npmSemver(h, "7.6.2"))); got != "npm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		// Commands run by their path: EL's sudo leaves /usr/local/bin out
		// of PATH on a droplet.
		if got := h.sh("/usr/local/bin/semver 1.2.3; readlink /usr/local/bin/semver"); got != "1.2.3\n../lib/node_modules/semver/bin/semver.js\n" {
			t.Fatalf("semver: %q", got)
		}
		if v := npmVersion(h, dir); v != "7.6.2" {
			t.Fatalf("version %q", v)
		}
		npmLabels(h, dir, "/usr/local/bin/semver")

		// Another version: an update.
		p := h.apply(npmSemver(h, "7.6.3"))
		if got := summary(p); got != "npm_package.semver:update" || p.Changes[0].Diff[0].Attr != "version" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if v := npmVersion(h, dir); v != "7.6.3" {
			t.Fatalf("version %q", v)
		}

		// A version installed by hand is drift, and the apply puts it back.
		npmBy(h, "install semver@7.6.2")
		p = h.plan(npmSemver(h, "7.6.3"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "version" || p.Drift[0].Diff[0].New != "7.6.2" || summary(p) != "npm_package.semver:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(npmSemver(h, "7.6.3"))
		if v := npmVersion(h, dir); v != "7.6.3" {
			t.Fatalf("version %q", v)
		}

		// A command removed by hand is a problem, and the apply links it again.
		h.sh("rm /usr/local/bin/semver")
		p = h.plan(npmSemver(h, "7.6.3"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "problems" || summary(p) != "npm_package.semver:update" ||
			!slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{"/usr/local/bin/semver is missing"}) {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(npmSemver(h, "7.6.3"))
		if got := h.sh("/usr/local/bin/semver 1.2.3"); got != "1.2.3\n" || npmVersion(h, dir) != "7.6.3" {
			t.Fatalf("semver: %q", got)
		}

		// A command pointing elsewhere is a problem too.
		h.sh("ln -sf /bin/true /usr/local/bin/semver")
		p = h.plan(npmSemver(h, "7.6.3"))
		if len(p.Drift) != 1 || !slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{"/usr/local/bin/semver is not semver's command"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(npmSemver(h, "7.6.3"))

		// The package deleted by hand is gone, and the apply installs it.
		h.sh("rm -rf " + dir)
		p = h.plan(npmSemver(h, "7.6.3"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "npm_package.semver:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(npmSemver(h, "7.6.3"))
		if got := h.sh("/usr/local/bin/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver: %q", got)
		}

		// Unpinned: no update, and another version is no drift.
		if got := summary(h.apply(npmSemver(h, ""))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		npmBy(h, "install semver@7.6.2")
		if p := h.plan(npmSemver(h, "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned: %+v", p)
		}

		// Removing it uninstalls it.
		if got := summary(h.apply(h.graph(""))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, dir) || npmPresent(h, "/usr/local/bin/semver") {
			t.Fatal("semver is left")
		}
	})
}

func TestNpmPackageForAUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		h.user("tester")
		h.as("tester", "true") // su, for the login shell below
		const local = "/home/tester/.local"
		cfg := h.graph(`
npm_package "parser" {
  name    = "@babel/parser"
  user    = "tester"
  version = "7.24.0"
}`)
		if got := summary(h.apply(cfg)); got != "npm_package.parser:create" {
			t.Fatalf("got %s", got)
		}
		paths := local + " " + local + "/bin " + local + "/bin/parser " + local + "/lib/node_modules/@babel/parser " + local + "/lib/node_modules/@babel/parser/package.json"
		if got := h.sh("stat -c %U " + paths + " | sort -u"); got != "tester\n" {
			t.Fatalf("owners: %q", got)
		}
		if got := h.sh("su -l tester -c 'command -v parser'"); got != local+"/bin/parser\n" {
			t.Fatalf("command -v parser in tester's login shell: %q", got)
		}
		if npmPresent(h, "/usr/local/lib/node_modules/@babel") || npmPresent(h, "/usr/local/bin/parser") {
			t.Fatal("installed for every user")
		}
		// ~/.local/bin takes the label of ~/.local, as any new directory
		// does, where restorecon would give home_bin_t.
		npmLabels(h, local+"/lib")

		// A command removed by hand is a problem; the apply links it again.
		h.sh("rm " + local + "/bin/parser")
		p := h.plan(cfg)
		if len(p.Drift) != 1 || p.Drift[0].ID != "@babel/parser (user tester)" || !slices.Equal(npmProblemsIn(p.Drift[0].Diff[0].New), []string{local + "/bin/parser is missing"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg)
		if got := h.sh("stat -c %U " + local + "/bin/parser"); got != "tester\n" {
			t.Fatalf("owner: %q", got)
		}

		// Removing it uninstalls it, as tester; ~/.local/bin stays.
		if got := summary(h.apply(h.graph(""))); got != "npm_package.parser:delete" {
			t.Fatalf("got %s", got)
		}
		if npmPresent(h, local+"/lib/node_modules/@babel/parser") || npmPresent(h, local+"/bin/parser") || !h.exists(local+"/bin") {
			t.Fatal(h.sh("ls -lR " + local))
		}
	})
}

func TestNpmPackageAdoptedIsRestored(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		const dir = "/usr/local/lib/node_modules/semver"
		h.fixture("cd / && npm install -g --prefix /usr/local semver@7.6.2 >/dev/null 2>&1",
			"cd / && npm uninstall -g --prefix /usr/local semver >/dev/null 2>&1")

		if got := summary(h.apply(npmSemver(h, "7.6.3"))); got != "npm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if v := npmVersion(h, dir); v != "7.6.3" {
			t.Fatalf("version %q", v)
		}
		// Removing it puts the version it had back.
		if got := summary(h.apply(h.graph(""))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/semver 1.2.3"); got != "1.2.3\n" || npmVersion(h, dir) != "7.6.2" {
			t.Fatalf("restored: %q, version %q", got, npmVersion(h, dir))
		}

		// Unpinned, an adopted package is left as it is, and stays at
		// removal.
		const parser = "/usr/local/lib/node_modules/@babel/parser"
		h.fixture("cd / && npm install -g --prefix /usr/local @babel/parser@7.24.0 >/dev/null 2>&1",
			"cd / && npm uninstall -g --prefix /usr/local @babel/parser >/dev/null 2>&1")
		before := h.sh("stat -c '%i %Y' " + parser + " " + parser + "/package.json")
		cfg := h.graph(`
npm_package "parser" {
  name = "@babel/parser"
}`)
		if got := summary(h.apply(cfg)); got != "npm_package.parser:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "npm_package.parser:delete" {
			t.Fatalf("got %s", got)
		}
		if after := h.sh("stat -c '%i %Y' " + parser + " " + parser + "/package.json"); after != before || npmVersion(h, parser) != "7.24.0" || !npmPresent(h, "/usr/local/bin/parser") {
			t.Fatalf("changed: %q, was %q", after, before)
		}
	})
}

func TestNpmPackageSource(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		npmTarballs(h)
		const dir = "/usr/local/lib/node_modules/tend-npm-test"
		cfg := func(name, version, rest string) *graph.Graph {
			return h.graph(`
npm_package "tool" {
  name    = "` + name + `"
  source  = "` + npmFiles + `/tend-npm-test-` + version + `.tgz"
  ` + rest + `
}`)
		}
		pinned := func(version string) *graph.Graph { return cfg("tend-npm-test", version, `version = "`+version+`"`) }
		says := func(want string) {
			t.Helper()
			if got := h.sh("/usr/local/bin/tnt; /usr/local/bin/tend-npm-test"); got != want+"\n"+want+"\n" {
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
  name     = "tend-npm-test"
  source   = "` + npmFiles + `/tend-npm-test-2.0.0.tgz"
  version  = "2.0.0"
  triggers = [file.build]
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
		if npmPresent(h, dir) || npmPresent(h, "/usr/local/bin/tnt") || npmPresent(h, "/usr/local/bin/tend-npm-test") {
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
			for _, p := range []string{"/usr/local/lib/node_modules/other", dir, "/usr/local/bin/tnt", "/usr/local/bin/tend-npm-test"} {
				if npmPresent(h, p) {
					t.Fatalf("%s is left: %s", p, h.sh("ls -l /usr/local/bin /usr/local/lib/node_modules"))
				}
			}
			if got := summary(h.plan(tc.g)); got != "npm_package.tool:create" {
				t.Fatalf("next plan: %s", got)
			}
		}
	})
}

func TestNpmPackageFailedInstallLeavesNothing(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		npmTarballs(h)
		g := h.graph(`
npm_package "fail" {
  name   = "tend-npm-fail"
  source = "` + npmFiles + `/tend-npm-fail-1.0.0.tgz"
}`)
		err := npmApplyErr(h, g)
		if err == nil || !strings.Contains(err.Error(), "npm: exit status 3") || !strings.Contains(err.Error(), "exit 3\n") {
			t.Fatalf("err = %v", err)
		}
		// npm leaves the command's link behind; tend removes it.
		if npmPresent(h, "/usr/local/bin/tend-npm-fail") || npmPresent(h, "/usr/local/lib/node_modules/tend-npm-fail") {
			t.Fatal(h.sh("ls -l /usr/local/bin /usr/local/lib/node_modules"))
		}
		if got := summary(h.plan(g)); got != "npm_package.fail:create" {
			t.Fatalf("next plan: %s", got)
		}
	})
}

// A failed create over what reads as no package, an empty directory or an
// alias, puts it back as it was, links included: npm rolls back neither
// what verify rejects nor a failed install script's links.
func TestNpmPackageFailedCreatePutsBackWhatWasThere(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		npmTarballs(h)
		const nm = "/usr/local/lib/node_modules"
		noneAside := func(nm string) {
			t.Helper()
			npmNoneAside(h, nm)
		}

		// An install script that fails, over an empty directory.
		h.fixture("mkdir -p "+nm+"/tend-npm-fail", "rm -rf "+nm+"/tend-npm-fail /usr/local/bin/tend-npm-fail")
		fail := h.graph(`
npm_package "fail" {
  name   = "tend-npm-fail"
  source = "` + npmFiles + `/tend-npm-fail-1.0.0.tgz"
}`)
		if err := npmApplyErr(h, fail); err == nil || !strings.Contains(err.Error(), "npm: exit status 3") {
			t.Fatalf("err = %v", err)
		}
		if npmPresent(h, "/usr/local/bin/tend-npm-fail") {
			t.Fatal(h.sh("ls -l /usr/local/bin/tend-npm-fail"))
		}
		if got := h.sh("ls -A " + nm + "/tend-npm-fail"); got != "" {
			t.Fatalf("the empty directory holds %q", got)
		}
		noneAside(nm)
		if got := summary(h.plan(fail)); got != "npm_package.fail:create" {
			t.Fatalf("next plan: %s", got)
		}
		h.sh("rmdir " + nm + "/tend-npm-fail")

		// A source with another version, over an alias with a command.
		h.fixture("cd / && npm install -g --prefix /usr/local --no-fund --no-audit --no-update-notifier tend-npm-test@npm:semver@7.6.2 >/dev/null 2>&1",
			"rm -rf "+nm+"/tend-npm-test /usr/local/bin/semver /usr/local/bin/tnt /usr/local/bin/tend-npm-test")
		alias := func() {
			t.Helper()
			if got := h.sh("/usr/local/bin/semver 1.2.3; readlink /usr/local/bin/semver"); got != "1.2.3\n../lib/node_modules/tend-npm-test/bin/semver.js\n" {
				t.Fatalf("the alias's command: %q", got)
			}
			if got := h.sh("node -p 'require(\"" + nm + "/tend-npm-test/package.json\").name'"); got != "semver\n" {
				t.Fatalf("package.json names %q", got)
			}
		}
		alias()
		cfg := func(version string) *graph.Graph {
			return h.graph(`
npm_package "tool" {
  name    = "tend-npm-test"
  version = "` + version + `"
  source  = "` + npmFiles + `/tend-npm-test-2.0.0.tgz"
}`)
		}
		err := npmApplyErr(h, cfg("3.0.0"))
		if err == nil || !strings.Contains(err.Error(), "installed version 2.0.0, not 3.0.0") {
			t.Fatalf("err = %v", err)
		}
		alias()
		npmLabels(h, nm+"/tend-npm-test", "/usr/local/bin/semver")
		if npmPresent(h, "/usr/local/bin/tnt") || npmPresent(h, "/usr/local/bin/tend-npm-test") {
			t.Fatal(h.sh("ls -l /usr/local/bin"))
		}
		noneAside(nm)
		if got := summary(h.plan(cfg("3.0.0"))); got != "npm_package.tool:create" {
			t.Fatalf("next plan: %s", got)
		}

		// A create that succeeds replaces the alias, its command too, as npm
		// does.
		if got := summary(h.apply(cfg("2.0.0"))); got != "npm_package.tool:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/tnt"); got != "2.0.0\n" || npmPresent(h, "/usr/local/bin/semver") {
			t.Fatalf("tnt: %q; %s", got, h.sh("ls -l /usr/local/bin"))
		}
		noneAside(nm)
		h.apply(h.graph(""))
		if npmPresent(h, nm+"/tend-npm-test") || npmPresent(h, "/usr/local/bin/tnt") {
			t.Fatal(h.sh("ls -l /usr/local/bin " + nm))
		}

		// For a user, in their home: the empty directory stays theirs.
		h.user("tester")
		const local = "/home/tester/.local"
		h.sh("mkdir -p " + local + "/lib/node_modules/tend-npm-fail && chown -R tester: " + local)
		forTester := h.graph(`
npm_package "fail" {
  name   = "tend-npm-fail"
  user   = "tester"
  source = "` + npmFiles + `/tend-npm-fail-1.0.0.tgz"
}`)
		if err := npmApplyErr(h, forTester); err == nil {
			t.Fatal("no error")
		}
		if npmPresent(h, local+"/bin/tend-npm-fail") {
			t.Fatal(h.sh("ls -l " + local + "/bin"))
		}
		if got := h.sh("stat -c %U " + local + "/lib/node_modules/tend-npm-fail; ls -A " + local + "/lib/node_modules/tend-npm-fail"); got != "tester\n" {
			t.Fatalf("the empty directory: %q", got)
		}
		noneAside(local + "/lib/node_modules")
		if got := summary(h.plan(forTester)); got != "npm_package.fail:create" {
			t.Fatalf("next plan: %s", got)
		}
	})
}

func TestNpmPackageErrors(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		npmTarballs(h)
		const dir = "/usr/local/lib/node_modules/semver"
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

		// npm's own errors: a package or a version the registry lacks.
		fails(h.graph(`
npm_package "missing" {
  name = "tend-npm-no-such-package-4f1c"
}`), "E404")
		fails(npmSemver(h, "99.99.99"), "ETARGET")
		if npmPresent(h, dir) {
			t.Fatal("semver is left")
		}

		// A command another file holds: npm refuses, and the file stays.
		h.fixture("printf keep > /usr/local/bin/semver", "rm -f /usr/local/bin/semver")
		fails(npmSemver(h, "7.6.3"), "EEXIST")
		if got := h.sh("cat /usr/local/bin/semver"); got != "keep" || npmPresent(h, dir) {
			t.Fatalf("/usr/local/bin/semver: %q", got)
		}
		h.sh("rm /usr/local/bin/semver")

		// A user without a home, or no user at all.
		h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
		fails(h.graph(`
npm_package "svc" {
  name = "semver"
  user = "tend-svc"
}`), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on")
		fails(h.graph(`
npm_package "nobody" {
  name = "semver"
  user = "tend-nobody"
}`), "user tend-nobody does not exist")

		// An alias under the name is not the package: it is created, not
		// adopted, and replaces the alias.
		h.fixture("cd / && npm install -g --prefix /usr/local semver@npm:is-number@7.0.0 >/dev/null 2>&1",
			"cd / && npm uninstall -g --prefix /usr/local semver >/dev/null 2>&1")
		if got := summary(h.apply(npmSemver(h, "7.6.3"))); got != "npm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/semver 1.2.3"); got != "1.2.3\n" || npmVersion(h, dir) != "7.6.3" {
			t.Fatalf("semver: %q", got)
		}

		// A package npm link made fails the plan.
		h.fixture("ln -s "+npmFiles+"/src/tend-npm-test-1.0.0/package /usr/local/lib/node_modules/tend-npm-test",
			"rm -f /usr/local/lib/node_modules/tend-npm-test")
		linked := h.graph(`
npm_package "linked" {
  name = "tend-npm-test"
}`)
		if _, err := h.target.Plan(context.Background(), linked); err == nil || !strings.Contains(err.Error(), "/usr/local/lib/node_modules/tend-npm-test is a link made by npm link: tend manages installed packages only") {
			t.Fatalf("plan: %v", err)
		}
		h.sh("rm /usr/local/lib/node_modules/tend-npm-test")
	})
}

func TestNpmPackageInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if npmEL8(h) {
			t.Skip("EL8 needs the nodejs:22 module stream enabled first")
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
  name = "nodejs"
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
		err := npmApplyErr(h, npmSemver(h, "7.6.3"))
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

// A failed adoption, update or trigger leaves the package as it was
// (conventions 3.11): the version it had, from a tarball the registry does
// not have, with only its own commands, also when a failed install script
// left a link to a command only the new version has.
func TestNpmPackageFailedChangePutsBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		npmChg(h)
		const nm = "/usr/local/lib/node_modules"
		const dir = nm + "/tend-npm-chg"
		cfg := func(version, tarball string) *graph.Graph {
			return h.graph(`
npm_package "chg" {
  name    = "tend-npm-chg"
  version = "` + version + `"
  source  = "` + npmFiles + `/tend-npm-chg-` + tarball + `.tgz"
}`)
		}
		// asItWas fails the test unless the host has 1.0.0, as before.
		asItWas := func(what string) {
			t.Helper()
			if got := h.sh("/usr/local/bin/tend-npm-chg; readlink /usr/local/bin/tend-npm-chg"); got != "1.0.0\n../lib/node_modules/tend-npm-chg/bin/cmd.js\n" || npmVersion(h, dir) != "1.0.0" {
				t.Fatalf("%s: %q, version %s", what, got, npmVersion(h, dir))
			}
			if npmPresent(h, "/usr/local/bin/tend-npm-chg-new") {
				t.Fatalf("%s left %s", what, h.sh("ls -l /usr/local/bin/tend-npm-chg-new"))
			}
			npmNoneAside(h, nm)
			npmLabels(h, dir, "/usr/local/bin/tend-npm-chg")
		}
		failing := []struct {
			g    *graph.Graph
			want string
		}{
			{cfg("9.0.0", "2.0.0"), "tend-npm-chg@" + npmFiles + "/tend-npm-chg-2.0.0.tgz installed version 2.0.0, not 9.0.0"}, // tend's check
			{cfg("3.0.0", "3.0.0"), "npm: exit status 3"}, // npm's own failure
		}
		fail := func(action string) {
			t.Helper()
			for _, f := range failing {
				if got := summary(h.plan(f.g)); got != "npm_package.chg:"+action {
					t.Fatalf("plan: %s, want %s", got, action)
				}
				if err := npmApplyErr(h, f.g); err == nil || !strings.Contains(err.Error(), f.want) {
					t.Fatalf("%s: err = %v, want %s", action, err, f.want)
				}
				asItWas("a failed " + action)
			}
		}

		// Installed by hand from a tarball: a failed adoption.
		h.fixture("cd / && npm install -g --prefix /usr/local --no-fund --no-audit --no-update-notifier "+npmFiles+"/tend-npm-chg-1.0.0.tgz >/dev/null 2>&1",
			"rm -rf "+dir+" "+nm+"/.tend-npm-chg-tend-* /usr/local/bin/tend-npm-chg /usr/local/bin/tend-npm-chg-new")
		asItWas("the fixture")
		fail("create(adopt)")
		// Adopted as it is, then a failed update.
		if got := summary(h.apply(cfg("1.0.0", "1.0.0"))); got != "npm_package.chg:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		fail("update")
		// Removal leaves it: tend never changed its version.
		if got := summary(h.apply(h.graph(""))); got != "npm_package.chg:delete" {
			t.Fatalf("got %s", got)
		}
		asItWas("removal")

		// Created by tend, then a failed update.
		npmBy(h, "uninstall tend-npm-chg")
		if got := summary(h.apply(cfg("1.0.0", "1.0.0"))); got != "npm_package.chg:create" {
			t.Fatalf("got %s", got)
		}
		fail("update")

		// A failed rebuild: a trigger installs a tarball rebuilt under the
		// same version, whose install script fails.
		withBuild := func(build string) *graph.Graph {
			return h.graph(`
file "build" {
  path    = "` + npmFiles + `/build-id"
  content = "` + build + `"
}
npm_package "chg" {
  name     = "tend-npm-chg"
  version  = "1.0.0"
  source   = "` + npmFiles + `/tend-npm-chg-1.0.0.tgz"
  triggers = [file.build]
}`)
		}
		h.apply(withBuild("1"))
		h.sh(npmPack("tend-npm-chg", "1.0.0", `{"tend-npm-chg":"bin/cmd.js","tend-npm-chg-new":"bin/cmd.js"}`, "1.0.0 rebuilt", `,"scripts":{"postinstall":"exit 3"}`))
		if err := npmApplyErr(h, withBuild("2")); err == nil || !strings.Contains(err.Error(), "npm: exit status 3") {
			t.Fatalf("trigger: err = %v", err)
		}
		asItWas("a failed trigger")

		h.apply(h.graph(""))
		if npmPresent(h, dir) || npmPresent(h, "/usr/local/bin/tend-npm-chg") {
			t.Fatal(h.sh("ls -l /usr/local/bin " + nm))
		}
	})
}

// An adopted package that tend replaces with another version is kept,
// hidden beside it, and removal puts it back as it was: also one from a
// private tarball, under a name and version the registry has for another
// package. For a user, an update keeps it, and it stays theirs.
func TestNpmPackageAdoptedIsKeptAndPutBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		npmTarballs(h)
		const nm = "/usr/local/lib/node_modules"
		const dir = nm + "/semver"
		// A private semver 7.6.2, whose command prints "private 7.6.2",
		// and its next release, 7.7.0-private.
		h.sh(npmPack("semver", "7.6.2", `{"semver":"bin/cmd.js"}`, "private 7.6.2", "") + " && " +
			npmPack("semver", "7.7.0-private", `{"semver":"bin/cmd.js"}`, "private 7.7.0", ""))
		h.fixture("cd / && npm install -g --prefix /usr/local --no-fund --no-audit --no-update-notifier "+npmFiles+"/semver-7.6.2.tgz >/dev/null 2>&1",
			"cd / && npm uninstall -g --prefix /usr/local semver >/dev/null 2>&1; rm -rf "+nm+"/.semver-tend-*")
		private := func(bin, dir, what string) {
			t.Helper()
			if got := h.sh(bin + "/semver 1.2.3; readlink " + bin + "/semver"); got != "private 7.6.2\n../lib/node_modules/semver/bin/cmd.js\n" || npmVersion(h, dir) != "7.6.2" {
				t.Fatalf("%s: %q, version %s", what, got, npmVersion(h, dir))
			}
		}
		private("/usr/local/bin", dir, "the fixture")
		pinned := func(user string) *graph.Graph {
			return h.graph(`
npm_package "semver" {
  name    = "semver"
  user    = "` + user + `"
  version = "7.7.0-private"
  source  = "` + npmFiles + `/semver-7.7.0-private.tgz"
}`)
		}
		if got := summary(h.apply(pinned(""))); got != "npm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/semver"); got != "private 7.7.0\n" {
			t.Fatalf("after adoption: %q", got)
		}
		// Kept hidden, which npm ignores.
		if got := h.sh("node -p 'require(\"" + nm + "/.semver-tend-adopted/package.json\").version'"); got != "7.6.2\n" {
			t.Fatalf("kept: %q", got)
		}
		if got := h.sh("cd / && npm ls --global --prefix /usr/local --parseable --no-update-notifier 2>/dev/null || true"); !strings.Contains(got, dir+"\n") || strings.Contains(got, "tend-adopted") {
			t.Fatalf("npm ls: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		private("/usr/local/bin", dir, "removal")
		npmNoneAside(h, nm)
		npmLabels(h, dir, "/usr/local/bin/semver")

		// For a user: adopted unpinned, then pinned to another version.
		h.user("tester")
		const local = "/home/tester/.local"
		const udir = local + "/lib/node_modules/semver"
		h.as("tester", "npm install -g --prefix $HOME/.local --no-fund --no-audit --no-update-notifier "+npmFiles+"/semver-7.6.2.tgz >/dev/null 2>&1")
		if got := summary(h.apply(h.graph(`
npm_package "semver" {
  name = "semver"
  user = "tester"
}`))); got != "npm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(pinned("tester"))); got != "npm_package.semver:update" {
			t.Fatalf("got %s", got)
		}
		owners := "stat -c %U " + udir + " " + udir + "/package.json " + local + "/bin/semver"
		if got := h.sh(owners + " " + local + "/lib/node_modules/.semver-tend-adopted | sort -u; " + local + "/bin/semver"); got != "tester\nprivate 7.7.0\n" {
			t.Fatalf("updated: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "npm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		private(local+"/bin", udir, "removal for tester")
		if got := h.sh(owners + " | sort -u"); got != "tester\n" {
			t.Fatalf("owners: %q", got)
		}
		npmNoneAside(h, local+"/lib/node_modules")
	})
}

// A user's ~/.local may be a link to another directory in their home, as
// npm, run as them, follows it. One that leads out of the home fails the
// plan: tend works there as root.
func TestNpmPackageLinkedLocal(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		h.user("tend-vlink")
		const home = "/home/tend-vlink"
		const real = home + "/dot-local"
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
		if got := h.sh(home + "/.local/bin/semver 1.2.3; readlink " + home + "/.local; stat -c %U " + real + "/lib/node_modules/semver " + real + "/bin/semver | sort -u"); got != "1.2.3\n"+real+"\ntend-vlink\n" {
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
		if npmVersion(h, real+"/lib/node_modules/semver") != "7.6.3" {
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
		const want = home + "/.local/lib/node_modules leads outside " + home + ": tend follows only links that stay inside the home"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("plan: %v", err)
		}
	})
}

// Read runs as root in a user's home: a package.json the user links to a
// file out of it, which only root can read, fails the plan, unread.
func TestNpmPackageUserLinkOutOfHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		npmTool(h)
		h.user("tester")
		const pkg = "/home/tester/.local/lib/node_modules/semver/package.json"
		cfg := h.graph(`
npm_package "semver" {
  name    = "semver"
  user    = "tester"
  version = "7.6.3"
}`)
		h.apply(cfg)
		h.fixture(`printf '{"name":"semver","version":"6.6.6-rootonly"}' > /root/tend-npm-secret.json && chmod 600 /root/tend-npm-secret.json`, "rm -f /root/tend-npm-secret.json")
		h.as("tester", "cp "+pkg+" "+pkg+".keep && ln -sf /root/tend-npm-secret.json "+pkg)
		_, err := h.target.Plan(context.Background(), cfg)
		const want = pkg + " leads outside /home/tester: tend follows only relative links inside the home"
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "rootonly") {
			t.Fatalf("plan: %v", err)
		}
		// coreutils 8's mv (EL8, EL9, Ubuntu 22.04) looks at its destination
		// first, here a link to a file tester may not read.
		h.as("tester", "rm "+pkg+" && mv "+pkg+".keep "+pkg)
		h.apply(h.graph(""))
	})
}
