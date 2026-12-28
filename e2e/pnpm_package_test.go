package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// pnpm 12.30.1's release for Linux on x86-64: the pnpm binary, which needs
// no Node.js, and its dist directory.
const (
	pnpmReleaseURL    = "https://github.com/pnpm/pnpm/releases/download/v12.30.1/pnpm-linux-x64.tar.gz"
	pnpmReleaseSHA256 = "49bb526fbc273538be733746d044ac016f20b12c74bf57dd35f5296c433ca2c2"
)

// pnpmPath sets the PATH tend's agent has, which sudo's secure_path on a
// droplet lacks /usr/local/bin from.
const pnpmPath = "export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin;"

// pnpmSetup installs Node.js and pnpm outside tend, as fixtures, so that
// pnpm is on the agent's PATH: pnpm 10, 11 and 12 on both families.
// Node.js stays installed on a shared host; pnpm goes.
func pnpmSetup(h *host) {
	h.t.Helper()
	major, _, _ := strings.Cut(h.os.VersionID, ".")
	switch {
	case h.mac:
		h.macTool("pnpm", "pnpm")
	case h.os.ID == "ubuntu" && h.os.VersionID == "22.04":
		// Node.js 12 runs no pnpm from npm: pnpm 12's own binary.
		pnpmApt(h, "nodejs", "ca-certificates", "curl")
		h.fixture("mkdir /opt/tend-pnpm && curl -fsSL -o /var/tmp/tend-pnpm.tgz "+pnpmReleaseURL+
			" && echo '"+pnpmReleaseSHA256+"  /var/tmp/tend-pnpm.tgz' | sha256sum -c --quiet"+
			" && tar -xzf /var/tmp/tend-pnpm.tgz -C /opt/tend-pnpm && rm /var/tmp/tend-pnpm.tgz"+
			" && ln -s /opt/tend-pnpm/pnpm /usr/local/bin/pnpm",
			"rm -rf /opt/tend-pnpm /var/tmp/tend-pnpm.tgz /usr/local/bin/pnpm")
	case h.os.ID == "fedora":
		// Fedora's own: pnpm 10, with Node.js 22.
		h.fixture("dnf install -y -q pnpm >/dev/null", "dnf remove -y -q pnpm >/dev/null")
	default:
		version := "12.30.1"
		switch {
		case h.os.ID == "debian":
			version = "10.34.10"
		case h.os.ID == "almalinux" && major == "10":
			version = "11.29.1"
		}
		switch {
		case h.family == "debian":
			pnpmApt(h, "nodejs", "npm")
		case major == "8" || major == "9":
			// Node.js 10 and 16 run no pnpm: the module stream of 22, whose
			// nodejs brings no npm, so the stream does not stay enabled.
			h.fixture("dnf module enable -y -q nodejs:22 >/dev/null", "dnf module reset -y -q nodejs >/dev/null")
			fallthrough
		default:
			h.install("nodejs", "npm")
		}
		h.fixture("npm install --global --no-audit --no-fund pnpm@"+version+" >/dev/null",
			pnpmPath+" npm uninstall --global pnpm >/dev/null")
	}
}

// pnpmApt installs packages with apt, without the packages they
// recommend: npm's, git and through node-gyp a compiler, nearly double
// what it installs. They stay installed on a shared host.
func pnpmApt(h *host, pkgs ...string) {
	h.t.Helper()
	h.sh(aptWait + "w apt-get update -q >/dev/null && w apt-get install -y -q --no-install-recommends " + strings.Join(pkgs, " ") + " >/dev/null")
}

// pnpmLeftovers removes, once the test is done, what pnpm leaves in a
// home: its store and global packages, cache and state, and the
// directories made for them.
func pnpmLeftovers(h *host, home string) {
	h.t.Helper()
	for _, dir := range []string{".local/share/pnpm", ".local/state/pnpm", ".cache/pnpm", ".config/pnpm"} {
		p := home
		for _, elem := range strings.Split(dir, "/") {
			p = path.Join(p, elem)
			if !h.exists(p) {
				h.fixture("true", "rm -rf "+p)
				break
			}
		}
	}
}

// pnpmHome is the PNPM_HOME that pnpm setup gives user.
func pnpmHome(h *host, user string) string {
	if h.mac {
		return h.home(user) + "/Library/pnpm"
	}
	return h.home(user) + "/.local/share/pnpm"
}

// pnpmOnPath is the pnpm on PATH, which is not the user's own.
func pnpmOnPath(h *host) string {
	h.t.Helper()
	if h.mac {
		return "/opt/homebrew/bin/pnpm"
	}
	return strings.TrimSpace(h.sh(pnpmPath + " command -v pnpm"))
}

// pnpmAs runs pnpm as user by hand, in a login shell with the environment
// pnpm setup gives it, and returns what it printed.
func pnpmAs(h *host, user, args string) string {
	h.t.Helper()
	return h.as(user, "export PNPM_HOME="+pnpmHome(h, user)+`; export PATH="$PNPM_HOME/bin:$PNPM_HOME:/usr/local/bin:$PATH"; pnpm `+args)
}

// pnpmGlobals is what pnpm list --global shows of user's packages: name →
// version and directory.
func pnpmGlobals(h *host, user string) map[string]struct{ Version, Path string } {
	h.t.Helper()
	out := pnpmAs(h, user, "list --global --depth=0 --json 2>/dev/null")
	var projects []struct {
		Dependencies map[string]struct{ Version, Path string }
	}
	i := strings.Index(out, "[")
	if i < 0 || json.NewDecoder(strings.NewReader(out[i:])).Decode(&projects) != nil {
		h.t.Fatalf("pnpm list: %q", out)
	}
	pkgs := map[string]struct{ Version, Path string }{}
	for _, p := range projects {
		for name, d := range p.Dependencies {
			pkgs[name] = d
		}
	}
	return pkgs
}

// pnpmVersion is the version of name pnpm lists for user, "" when none.
func pnpmVersion(h *host, user, name string) string {
	h.t.Helper()
	return pnpmGlobals(h, user)[name].Version
}

// pnpmBinDir is pnpm's global bin directory for user.
func pnpmBinDir(h *host, user string) string {
	h.t.Helper()
	return strings.TrimSpace(pnpmAs(h, user, "bin --global"))
}

// pnpmApplyErr plans and applies g, and returns the apply's error.
func pnpmApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// pnpmDiff is a change's or drift's diff as "attr: old -> new" lines.
func pnpmDiff(d []engine.FieldDiff) string {
	var out []string
	for _, f := range d {
		out = append(out, fmt.Sprintf("%s: %v -> %v", f.Attr, f.Old, f.New))
	}
	return strings.Join(out, "\n")
}

// pnpmSemver is a pnpm_package of semver for user, at version unless it is
// empty.
func pnpmSemver(h *host, user, version string) *graph.Graph {
	h.t.Helper()
	attr := ""
	if version != "" {
		attr = `version = "` + version + `"`
	}
	return h.graph(`
pnpm_package "semver" {
  user = "` + user + `"
  name = "semver"
  ` + attr + `
}`)
}

// TestPnpmPackageLifecycle: install, upgrade, a version and a command
// changed by hand, and removal.
func TestPnpmPackageLifecycle(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")

		p := h.apply(pnpmSemver(h, "tend-tester", "7.6.0"))
		if got := summary(p); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if id := p.Changes[0].ID; id != "tend-tester: semver" {
			t.Fatalf("id %q", id)
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.0" {
			t.Fatalf("semver %q", v)
		}
		bin := pnpmBinDir(h, "tend-tester")
		if got := h.as("tend-tester", bin+"/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver 1.2.3: %q", got)
		}
		npmLabels(h, h.home("tend-tester"))

		// Another version is an update.
		p = h.apply(pnpmSemver(h, "tend-tester", "7.6.2"))
		if got := summary(p); got != "pnpm_package.semver:update" || pnpmDiff(p.Changes[0].Diff) != "version: 7.6.0 -> 7.6.2" {
			t.Fatalf("got %s %s", got, pnpmDiff(p.Changes[0].Diff))
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.2" {
			t.Fatalf("semver %q", v)
		}

		// A version changed by hand is drift, and set back.
		pnpmAs(h, "tend-tester", "add --global semver@7.6.0")
		p = h.plan(pnpmSemver(h, "tend-tester", "7.6.2"))
		if len(p.Drift) != 1 || pnpmDiff(p.Drift[0].Diff) != "version: 7.6.2 -> 7.6.0" || summary(p) != "pnpm_package.semver:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(pnpmSemver(h, "tend-tester", "7.6.2"))
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.2" {
			t.Fatalf("semver %q", v)
		}

		// A command deleted by hand is a problem, and linked again.
		h.sh("rm " + bin + "/semver")
		p = h.plan(pnpmSemver(h, "tend-tester", "7.6.2"))
		if want := "problems: <nil> -> [" + bin + "/semver is missing]"; len(p.Drift) != 1 || pnpmDiff(p.Drift[0].Diff) != want || summary(p) != "pnpm_package.semver:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(pnpmSemver(h, "tend-tester", "7.6.2"))
		if got := h.as("tend-tester", bin+"/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver 1.2.3: %q", got)
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.2" {
			t.Fatalf("semver %q", v)
		}

		// Removing it uninstalls it.
		if got := summary(h.apply(h.graph(""))); got != "pnpm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "" {
			t.Fatalf("semver %q still installed", v)
		}
		if h.exists(bin + "/semver") {
			t.Fatal("semver's command is still there")
		}
	})
}

// TestPnpmPackageUnpinned: without version, pnpm takes the latest, and
// another version installed by hand is no drift.
func TestPnpmPackageUnpinned(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		g := h.graph(`
pnpm_package "semver" {
  user = "tend-tester"
  name = "semver"
}
pnpm_package "types" {
  user = "tend-tester"
  name = "@types/semver"
}`)
		p := h.apply(g)
		if got := summary(p); got != "pnpm_package.semver:create pnpm_package.types:create" {
			t.Fatalf("got %s", got)
		}
		if id := p.Changes[1].ID; id != "tend-tester: @types/semver" {
			t.Fatalf("id %q", id)
		}
		pkgs := pnpmGlobals(h, "tend-tester")
		if pkgs["semver"].Version == "" || pkgs["@types/semver"].Version == "" {
			t.Fatalf("installed: %+v", pkgs)
		}

		// An older version, installed by hand, is no drift.
		pnpmAs(h, "tend-tester", "add --global semver@7.6.0")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		if got := summary(h.apply(h.graph(""))); got != "pnpm_package.semver:delete pnpm_package.types:delete" && got != "pnpm_package.types:delete pnpm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if pkgs := pnpmGlobals(h, "tend-tester"); len(pkgs) != 0 {
			t.Fatalf("still installed: %+v", pkgs)
		}
	})
}

// TestPnpmPackageAdopted: a package installed before tend is adopted;
// removing it needs a decision, and uninstalls it or leaves it.
func TestPnpmPackageAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmAs(h, "tend-tester", "add --global semver@7.6.0")

		// Unpinned: adopting it changes nothing, and forget leaves it.
		if got := summary(h.apply(pnpmSemver(h, "tend-tester", ""))); got != "pnpm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("pnpm_package.semver", "forget")))
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.0" {
			t.Fatalf("semver %q after forget", v)
		}

		if got := summary(h.apply(pnpmSemver(h, "tend-tester", "7.6.2"))); got != "pnpm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.2" {
			t.Fatalf("semver %q", v)
		}
		h.undecided(h.graph(""), "pnpm_package.semver")
		if got := summary(h.apply(h.graph(removed("pnpm_package.semver", "delete")))); got != "pnpm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "" || h.exists(pnpmBinDir(h, "tend-tester")+"/semver") {
			t.Fatalf("semver %q, or its command, is left", v)
		}
	})
}

// TestPnpmPackageGroup: pnpm 11 and later remove the whole group a package
// was installed in, also to install another version of it, so tend refuses
// to change or remove one that the user installed together with another.
func TestPnpmPackageGroup(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		if strings.HasPrefix(pnpmAs(h, "tend-tester", "--version"), "10.") {
			t.Skip("pnpm 10 has no groups")
		}
		pnpmAs(h, "tend-tester", "add --global semver@7.6.0,is-odd@3.0.0")
		if got := summary(h.apply(pnpmSemver(h, "tend-tester", "7.6.0"))); got != "pnpm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		gone := h.graph(removed("pnpm_package.semver", "delete"))
		for _, g := range []*graph.Graph{pnpmSemver(h, "tend-tester", "7.6.2"), gone} {
			if err := pnpmApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "pnpm installed semver in one group with is-odd") {
				t.Fatalf("err = %v", err)
			}
			if pkgs := pnpmGlobals(h, "tend-tester"); pkgs["semver"].Version != "7.6.0" || pkgs["is-odd"].Version != "3.0.0" {
				t.Fatalf("installed: %+v", pkgs)
			}
		}
		// As the error says: is-odd on its own, which drops its group. tend
		// then installs semver on its own.
		pnpmAs(h, "tend-tester", "add --global is-odd@3.0.0")
		h.apply(pnpmSemver(h, "tend-tester", "7.6.2"))
		if pkgs := pnpmGlobals(h, "tend-tester"); pkgs["semver"].Version != "7.6.2" || pkgs["is-odd"].Version != "3.0.0" {
			t.Fatalf("installed: %+v", pkgs)
		}
		h.apply(gone)
		if pkgs := pnpmGlobals(h, "tend-tester"); pkgs["semver"].Version != "" || pkgs["is-odd"].Version != "3.0.0" {
			t.Fatalf("installed: %+v", pkgs)
		}
	})
}

// TestPnpmPackageBuildScripts: build_scripts runs esbuild's install
// script, which puts its binary in place, without approving it in pnpm's
// configuration; without it, pnpm skips the script.
func TestPnpmPackageBuildScripts(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		if v := strings.TrimPrefix(strings.TrimSpace(h.as("tend-tester", "node --version")), "v"); func() bool {
			major, _, _ := strings.Cut(v, ".")
			n, err := strconv.Atoi(major)
			return err != nil || n < 18
		}() {
			t.Skipf("esbuild 0.24 needs Node.js 18; this host has %s", v)
		}
		cfg := func(build bool) *graph.Graph {
			return h.graph(`
pnpm_package "esbuild" {
  user          = "tend-tester"
  name          = "esbuild"
  version       = "0.24.0"
  build_scripts = ` + strconv.FormatBool(build) + `
}`)
		}
		start := func() string {
			t.Helper()
			dir := pnpmGlobals(h, "tend-tester")["esbuild"].Path
			if dir == "" {
				t.Fatal("esbuild is not installed")
			}
			return h.sh("head -c 4 " + dir + "/bin/esbuild | od -An -c | tr -d ' \\n'")
		}

		// Without build_scripts first: pnpm's side-effects cache would
		// otherwise put back the binary a build made.
		h.apply(cfg(false))
		if got := start(); !strings.HasPrefix(got, "#!") {
			t.Fatalf("bin/esbuild starts with %q: its install script ran", got)
		}
		h.apply(h.graph(""))

		h.apply(cfg(true))
		program := "177ELF"
		if h.mac {
			program = "317372355376" // Mach-O
		}
		if got := start(); got != program {
			t.Fatalf("bin/esbuild starts with %q, not a program's header", got)
		}
		// pnpm 10 keeps approvals in global/5/pnpm-workspace.yaml, 12 in
		// ~/.config/pnpm/config.yaml, on a Mac in ~/Library/Preferences/pnpm.
		home, global := h.home("tend-tester"), pnpmHome(h, "tend-tester")+"/global"
		if got := h.sh("grep -rl esbuild " + home + "/.config " + home + "/Library/Preferences/pnpm " + home + "/.npmrc " + global + "/*/pnpm-workspace.yaml " +
			global + "/*/*/pnpm-workspace.yaml 2>/dev/null || true"); got != "" {
			t.Fatalf("pnpm's configuration names esbuild: %s", got)
		}
	})
}

// pnpmInOneApply: one apply makes the user and their home, installs pnpm
// with the resources in tools and then the package; removing them all
// takes the package out first. addrs are the addresses of tools, all of
// which the package needs, and the last one is in its depends_on.
func pnpmInOneApply(h *host, tools string, addrs ...string) {
	h.t.Helper()
	h.install("ca-certificates")
	// The package comes first in the config: only its depends_on and its
	// reference to the user put it last.
	g := h.graph(`
pnpm_package "semver" {
  user       = user.dev.name
  name       = "semver"
  version    = "7.6.0"
  depends_on = [directory.home, ` + addrs[len(addrs)-1] + `]
}` + tools + `
user "dev" {
  name = "tend-dev"
  home = "/home/tend-dev"
}
directory "home" {
  path  = "/home/tend-dev"
  owner = user.dev.name
  group = user.dev.name
}`)
	// Every resource changes, pnpm_package last when they are created and
	// first when they are deleted.
	changes := func(p *engine.Plan, action string) {
		h.t.Helper()
		got := strings.Fields(summary(p))
		var want []string
		for _, a := range append([]string{"user.dev", "directory.home", "pnpm_package.semver"}, addrs...) {
			want = append(want, a+":"+action)
		}
		pkg := 0
		if action == "create" {
			pkg = len(got) - 1
		}
		if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) || got[pkg] != "pnpm_package.semver:"+action {
			h.t.Fatalf("got %s", got)
		}
	}
	changes(h.apply(g), "create")
	if v := pnpmVersion(h, "tend-dev", "semver"); v != "7.6.0" {
		h.t.Fatalf("semver %q", v)
	}
	changes(h.apply(h.graph("")), "delete")
	if h.root(pnpmPath+" command -v pnpm").Run() == nil || h.exists("/home/tend-dev") {
		h.t.Fatal("pnpm or the home is still there")
	}
}

// TestPnpmPackageInTheSameApply: pnpm from its release's archive.
func TestPnpmPackageInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pnpmInOneApply(h, `
download "pnpm" {
  url    = "`+pnpmReleaseURL+`"
  path   = "/var/tmp/tend-pnpm.tgz"
  sha256 = "`+pnpmReleaseSHA256+`"
}
archive "pnpm" {
  path   = "/opt/tend-pnpm"
  source = download.pnpm.path
  sha256 = download.pnpm.sha256
}
symlink "pnpm" {
  path   = "/usr/local/bin/pnpm"
  target = "${archive.pnpm.path}/pnpm"
}`, "download.pnpm", "archive.pnpm", "symlink.pnpm")
		if h.exists("/opt/tend-pnpm") {
			t.Fatal("the archive is still there")
		}
	})
}

// TestPnpmPackageInTheSameApplyNpm: pnpm from an npm_package, as the
// reference page shows, with an npm that is there already:
// TestNpmPackageInOneApply installs one in the same apply.
func TestPnpmPackageInTheSameApplyNpm(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.os.ID == "ubuntu" && h.os.VersionID == "22.04" {
			t.Skip("Ubuntu 22.04's Node.js 12 cannot run pnpm's install script")
		}
		if h.family == "debian" {
			pnpmApt(h, "npm")
		} else {
			npmTool(h)
		}
		pnpmInOneApply(h, `
npm_package "pnpm" {
  name    = "pnpm"
  version = "12.30.1"
}`, "npm_package.pnpm")
	})
}

// TestPnpmPackageInTheSameApplyDnf: pnpm from Fedora's own package.
func TestPnpmPackageInTheSameApplyDnf(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.os.ID != "fedora" {
			t.Skip("only Fedora packages pnpm")
		}
		pnpmInOneApply(h, `
dnf_package "pnpm" {
  name = "pnpm"
}`, "dnf_package.pnpm")
	})
}

// TestPnpmPackageFindsPnpmHome: the pnpm in the user's PNPM_HOME comes
// first, the one in its bin directory before the one in PNPM_HOME itself,
// as in the PATH pnpm setup gives; without them, the one on PATH.
func TestPnpmPackageFindsPnpmHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		real, home := pnpmOnPath(h), pnpmHome(h, "tend-tester")
		homeLog, binLog := h.home("tend-tester")+"/home.log", h.home("tend-tester")+"/bin.log"
		// A pnpm that logs how it is run, then runs the one on PATH.
		wrapper := func(at, log string) {
			t.Helper()
			h.as("tend-tester", "mkdir -p "+home+"/bin && "+
				"printf '#!/bin/sh\\necho \"$*\" >> "+log+"\\nexec "+real+" \"$@\"\\n' > "+at+" && chmod 0755 "+at)
		}
		logged := func(log string) string {
			t.Helper()
			return h.sh("cat " + log + " 2>/dev/null || true")
		}

		wrapper(home+"/pnpm", homeLog)
		h.apply(pnpmSemver(h, "tend-tester", "7.6.0"))
		if got := logged(homeLog); !strings.Contains(got, "list --global --depth=0 --json --config.global-bin-dir="+home+"\n") || !strings.Contains(got, "add --global semver@7.6.0\n") {
			t.Fatalf("PNPM_HOME/pnpm ran: %q", got)
		}

		wrapper(home+"/bin/pnpm", binLog)
		h.apply(h.graph(""))
		if got := logged(binLog); !strings.Contains(got, "remove --global semver\n") {
			t.Fatalf("PNPM_HOME/bin/pnpm ran: %q", got)
		}
		if got := logged(homeLog); strings.Contains(got, "remove") {
			t.Fatalf("PNPM_HOME/pnpm ran: %q", got)
		}

		h.sh("rm " + home + "/pnpm " + home + "/bin/pnpm " + homeLog + " " + binLog)
		h.apply(pnpmSemver(h, "tend-tester", "7.6.0"))
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "7.6.0" || h.exists(homeLog) || h.exists(binLog) {
			t.Fatalf("semver %q, or a wrapper ran", v)
		}
		h.apply(h.graph(""))
	})
}

// TestPnpmPackageErrors: what cannot be done fails, and a failed install
// leaves nothing.
func TestPnpmPackageErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			if err := pnpmApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %q", err, want)
			}
		}

		if h.mac {
			// Root does not run Homebrew's pnpm.
			fails(pnpmSemver(h, "root", ""), `root has no pnpm: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. Set user, such as user = host.user, and install pnpm for that user first, with brew_package "pnpm" in depends_on`)
		} else {
			// A user without a home: the plan creates; the apply fails.
			h.fixture("useradd --no-create-home --home-dir /home/tend-nohome tend-nohome", "userdel tend-nohome")
			g := pnpmSemver(h, "tend-nohome", "7.6.0")
			if got := summary(h.plan(g)); got != "pnpm_package.semver:create" {
				t.Fatalf("got %s", got)
			}
			fails(g, "home directory /home/tend-nohome of tend-nohome does not exist: create it first, with a directory resource in depends_on")
		}

		// A version the registry lacks: pnpm's error, and nothing installed.
		g := pnpmSemver(h, "tend-tester", "99.0.0")
		fails(g, "ERR_PNPM_NO_MATCHING_VERSION")
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "" {
			t.Fatalf("semver %q installed", v)
		}
		if got := summary(h.plan(g)); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}

		if h.mac {
			return // pnpm stays where it is there
		}
		// Without pnpm, the package reads as absent, and installing it fails.
		pnpm := pnpmOnPath(h)
		hide := func() {
			t.Helper()
			h.fixture("mv "+pnpm+" "+pnpm+".tend-hidden && "+pnpmPath+" ! command -v pnpm",
				"if [ -L "+pnpm+".tend-hidden ] || [ -e "+pnpm+".tend-hidden ]; then mv "+pnpm+".tend-hidden "+pnpm+"; fi")
		}
		show := func() {
			t.Helper()
			h.sh("mv " + pnpm + ".tend-hidden " + pnpm)
		}
		hide()
		g = pnpmSemver(h, "tend-tester", "7.6.0")
		if got := summary(h.plan(g)); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		fails(g, "pnpm is not installed: install it first, with an apt_package or dnf_package in depends_on")
		show()

		// Removing a package without pnpm fails.
		h.apply(g)
		hide()
		h.unread(g, "pnpm is not installed", "pnpm_package.semver")
		fails(h.graph(""), `pnpm is needed to remove pnpm_package "tend-tester: semver": remove it before pnpm (depends_on), or forget it with a removed block (on_remove = "forget")`)
		show()
		h.apply(h.graph(""))
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "" {
			t.Fatalf("semver %q still installed", v)
		}
	})
}

// TestPnpmPackageRoot: root's own global packages, in /root. On a droplet
// tend runs under sudo, which sets SUDO_USER: pnpm 12 refuses to add
// global packages with it, and tend's commands do not pass it.
func TestPnpmPackageRoot(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		pnpmSetup(h)
		pnpmLeftovers(h, "/root")
		p := h.apply(pnpmSemver(h, "root", "7.6.0"))
		if got := summary(p); got != "pnpm_package.semver:create" || p.Changes[0].ID != "root: semver" {
			t.Fatalf("got %s %s", got, p.Changes[0].ID)
		}
		if v := pnpmVersion(h, "root", "semver"); v != "7.6.0" {
			t.Fatalf("semver %q", v)
		}
		bin := pnpmBinDir(h, "root")
		if !strings.HasPrefix(bin, "/root/.local/share/pnpm") {
			t.Fatalf("bin directory %q", bin)
		}
		if got := h.as("root", bin+"/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver 1.2.3: %q", got)
		}
		npmLabels(h, "/root/.local/share/pnpm")
		h.apply(h.graph(""))
		if v := pnpmVersion(h, "root", "semver"); v != "" {
			t.Fatalf("semver %q still installed", v)
		}
	})
}

// TestPnpmPackageFailedCreate: a Create whose check fails after pnpm add
// installed the package removes it, so the next plan does not adopt it.
func TestPnpmPackageFailedCreate(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		own := pnpmHome(h, "tend-tester") + "/bin"
		h.as("tend-tester", "mkdir -p "+own)
		bin := pnpmBinDir(h, "tend-tester")
		real := pnpmOnPath(h)
		// the user's own pnpm, found first: its add of semver 7.6.2 succeeds
		// but leaves the command unlinked, so tend's check fails.
		wrapper := own + "/pnpm"
		h.as("tend-tester", "cat > "+wrapper+" <<'EOF'\n"+
			"#!/bin/sh\n"+
			real+" \"$@\" || exit\n"+
			"if [ \"$*\" = \"add --global semver@7.6.2\" ]; then rm -f "+bin+"/semver; fi\n"+
			"EOF\n"+
			"chmod 0755 "+wrapper)
		g := pnpmSemver(h, "tend-tester", "7.6.2")
		if err := pnpmApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "pnpm did not link semver into "+bin) {
			t.Fatalf("err = %v", err)
		}
		if v := pnpmVersion(h, "tend-tester", "semver"); v != "" {
			t.Fatalf("semver %q left installed", v)
		}
		if got := summary(h.plan(g)); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}

		h.sh("rm " + wrapper)
		h.apply(h.graph(""))
	})
}

// TestPnpmPackageHomeGivenInTheSameApply: a plan creates nothing in the
// user's home, though pnpm 10 and 11 make PNPM_HOME to list global
// packages; so the plan of a user who cannot write their home yet shows
// the package, and one apply gives them the home and installs it.
func TestPnpmPackageHomeGivenInTheSameApply(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		if got := summary(h.plan(pnpmSemver(h, "tend-tester", "7.6.0"))); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if h.exists(pnpmHome(h, "tend-tester")) {
			t.Fatal("the plan made the user's PNPM_HOME")
		}

		if h.mac {
			return // its tools make a user with a home
		}
		h.fixture("useradd --no-create-home --home-dir /home/tend-rooted --shell /bin/bash tend-rooted && mkdir /home/tend-rooted",
			"userdel tend-rooted; rm -rf /home/tend-rooted")
		g := h.graph(`
directory "home" {
  path  = "/home/tend-rooted"
  owner = "tend-rooted"
  group = "tend-rooted"
}
pnpm_package "semver" {
  user       = "tend-rooted"
  name       = "semver"
  version    = "7.6.0"
  depends_on = [directory.home]
}`)
		if got := summary(h.apply(g)); !strings.Contains(" "+got+" ", " directory.home:create(adopt) ") || !strings.Contains(" "+got+" ", " pnpm_package.semver:create ") {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, "tend-rooted", "semver"); v != "7.6.0" {
			t.Fatalf("semver %q", v)
		}
		h.apply(h.graph(removed("directory.home", "forget")))
		if v := pnpmVersion(h, "tend-rooted", "semver"); v != "" {
			t.Fatalf("semver %q still installed", v)
		}
	})
}

// TestPnpmPackageReadsAsTheUser: tend reads a package's package.json with
// the user's rights, wherever pnpm says the package is. The user puts a link
// in its place: one to a file only root can read shows nothing of the file
// (pnpm 10 lists the package, and tend sees no package.json; pnpm 11 and
// later read the manifest themselves, as the user, and fail the plan), one
// to a file anybody can read is read like the user's own.
func TestPnpmPackageReadsAsTheUser(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		g := pnpmSemver(h, "tend-tester", "7.6.0")
		h.apply(g)
		dir := pnpmGlobals(h, "tend-tester")["semver"].Path
		bin := pnpmBinDir(h, "tend-tester")
		const leak = `{"name":"semver","bin":{"tend-root-only-word":"bin/semver.js"}}`
		secret := h.home("root") + "/tend-leak.json"
		h.fixture("printf '"+leak+"' > "+secret+" && chmod 600 "+secret+" && "+
			"printf '"+leak+"' > /etc/tend-leak.json && chmod 644 /etc/tend-leak.json",
			"rm -f "+secret+" /etc/tend-leak.json")
		kept := h.home("tend-tester") + "/pj.bak"
		h.as("tend-tester", "cp "+dir+"/package.json "+kept)
		for _, target := range []string{secret, "/etc/tend-leak.json"} {
			h.as("tend-tester", "rm "+dir+"/package.json && ln -s "+target+" "+dir+"/package.json")
			p, err := h.target.Plan(t.Context(), g)
			shown := ""
			if err != nil {
				shown = err.Error()
			} else {
				for _, d := range p.Drift {
					shown += pnpmDiff(d.Diff) + "\n"
				}
				for _, c := range p.Changes {
					shown += pnpmDiff(c.Diff) + "\n"
				}
			}
			h.as("tend-tester", "rm "+dir+"/package.json && cp "+kept+" "+dir+"/package.json")
			switch want := bin + "/tend-root-only-word is missing"; {
			case target == secret && strings.Contains(shown, "tend-root-only-word"):
				t.Errorf("the plan shows the content of %s, through the user's link:\n%s", target, shown)
			case target == "/etc/tend-leak.json" && !strings.Contains(shown, want):
				t.Errorf("link to %s, which the user can read: the plan shows %q, not %q", target, shown, want)
			}
		}
		h.as("tend-tester", "rm "+kept)
		h.apply(h.graph(""))
	})
}

// TestPnpmPackageLinkedHome: a user whose home is a link to another volume
// (/home/x on /srv/x, as /home on /var/home on Fedora's atomic editions).
// pnpm prints the package's directory with the link resolved, and tend
// reads it there; pnpm 10, which fails every command after the first in a
// PNPM_HOME reached through a link, gets the home's real path, so an
// update and the removal work too.
func TestPnpmPackageLinkedHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pnpmSetup(h)
		const user = "tend-pnpm-linked"
		h.fixture("mkdir -p /srv/"+user+" && useradd --no-create-home --home-dir /home/"+user+" --shell /bin/bash "+user+
			" && ln -s /srv/"+user+" /home/"+user+" && chown "+user+":"+user+" /srv/"+user,
			"userdel "+user+"; rm -rf /home/"+user+" /srv/"+user)
		g := pnpmSemver(h, user, "7.6.0")
		if got := summary(h.apply(g)); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, user, "semver"); v != "7.6.0" {
			t.Fatalf("semver %q", v)
		}
		bin := pnpmBinDir(h, user)
		if got := h.as(user, bin+"/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver 1.2.3: %q", got)
		}

		// Its commands are checked: one deleted by hand is drift, linked
		// again.
		h.sh("rm " + bin + "/semver")
		p := h.plan(g)
		if len(p.Drift) != 1 || !strings.HasSuffix(pnpmDiff(p.Drift[0].Diff), "/semver is missing]") {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		if got := h.as(user, bin+"/semver 1.2.3"); got != "1.2.3\n" {
			t.Fatalf("semver 1.2.3: %q", got)
		}

		if got := summary(h.apply(pnpmSemver(h, user, "7.6.2"))); got != "pnpm_package.semver:update" {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, user, "semver"); v != "7.6.2" {
			t.Fatalf("semver %q", v)
		}
		if got := summary(h.apply(h.graph(""))); got != "pnpm_package.semver:delete" {
			t.Fatalf("got %s", got)
		}
		if v := pnpmVersion(h, user, "semver"); v != "" {
			t.Fatalf("semver %q still installed", v)
		}
	})
}

// TestPnpmPackageLinkedPnpmHome: the user's ~/.local/share/pnpm, with pnpm's
// global directory and store, is a link to another volume. A package
// installed by hand is adopted and its commands checked there, then
// forgotten. (pnpm 10 fails a second change made through such a link, as
// the user's own pnpm does: the test changes nothing with pnpm after
// the user's install.)
func TestPnpmPackageLinkedPnpmHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		volume, home := h.scratch("pnpm-home"), pnpmHome(h, "tend-tester")
		h.sh("chown tend-tester " + volume)
		h.as("tend-tester", "mkdir -p "+path.Dir(home)+" && ln -s "+volume+" "+home)
		pnpmAs(h, "tend-tester", "add --global semver@7.6.0")
		if dir := pnpmGlobals(h, "tend-tester")["semver"].Path; !strings.HasPrefix(dir, volume+"/") {
			t.Fatalf("pnpm lists semver in %s", dir)
		}
		g := pnpmSemver(h, "tend-tester", "7.6.0")
		if got := summary(h.apply(g)); got != "pnpm_package.semver:create(adopt)" {
			t.Fatalf("got %s", got)
		}

		bin := pnpmBinDir(h, "tend-tester")
		h.as("tend-tester", "mv "+bin+"/semver "+bin+"/semver.bak")
		p := h.plan(g)
		if want := "problems: <nil> -> [" + bin + "/semver is missing]"; len(p.Drift) != 1 || pnpmDiff(p.Drift[0].Diff) != want {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.as("tend-tester", "mv "+bin+"/semver.bak "+bin+"/semver")

		h.apply(h.graph(removed("pnpm_package.semver", "forget")))
	})
}

// TestPnpmPackagePlanLeavesPnpmHome: a plan creates nothing in a PNPM_HOME
// that holds only pnpm's store, as using pnpm in projects leaves it, where
// pnpm 11 would make its global bin directory to list global packages.
func TestPnpmPackagePlanLeavesPnpmHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		h.as("tend-tester", "mkdir -p "+pnpmHome(h, "tend-tester")+"/store")
		version := strings.TrimSpace(pnpmAs(h, "tend-tester", "--version"))
		list := func() string { return h.sh("ls -1aR " + pnpmHome(h, "tend-tester")) }
		before := list()
		if got := summary(h.plan(pnpmSemver(h, "tend-tester", "7.6.0"))); got != "pnpm_package.semver:create" {
			t.Fatalf("got %s", got)
		}
		if after := list(); after != before {
			t.Errorf("pnpm %s: the plan changed the user's PNPM_HOME:\nbefore:\n%s\nafter:\n%s", version, before, after)
		}
	})
}

// pnpmRegistry serves four packages to tend-tester, as a registry on this
// host, each in 1.0.0, which is the latest, 2.0.0, and 3.0.0 without its command
// -b. The commands print the version, and are
//   - the files of a directory (directories.bin) of tend-pnpm-dir:
//     tend-pnpm-dir-a and -b;
//   - in bin of tend-pnpm-bin: tend-pnpm-bin-a, -b, and tend-pnpm-two, which
//     pnpm gives to the next package when that is there too, for its name;
//   - in bin of tend-pnpm-two: tend-pnpm-two-a, -b, and tend-pnpm-two;
//   - in bin of tend-pnpm-core: tend-pnpm-core-a, -b, and pnpm's own, as corepack
//     has them.
func pnpmRegistry(h *host) {
	h.t.Helper()
	const dir = "/var/tmp/tend-pnpm-registry"
	const server = `const fs = require("fs"), http = require("http"), crypto = require("crypto");
const url = "http://127.0.0.1:47873/", old = "2020-01-01T00:00:00.000Z";
const docs = {};
for (const name of ["tend-pnpm-dir", "tend-pnpm-bin", "tend-pnpm-two", "tend-pnpm-core"]) {
  const doc = docs["/" + name] = {name, modified: old, time: {created: old, modified: old}, "dist-tags": {latest: "1.0.0"}, versions: {}};
  for (const v of ["1.0.0", "2.0.0", "3.0.0"]) {
    const at = name + "-" + v, tgz = fs.readFileSync(at + ".tgz");
    doc.time[v] = old;
    doc.versions[v] = Object.assign(JSON.parse(fs.readFileSync(at + "/package/package.json")), {dist: {tarball: url + at + ".tgz",
      shasum: crypto.createHash("sha1").update(tgz).digest("hex"), integrity: "sha512-" + crypto.createHash("sha512").update(tgz).digest("base64")}});
  }
}
http.createServer((req, res) => {
  if (/^\/tend-pnpm-[a-z]+-\d\.0\.0\.tgz$/.test(req.url)) { res.end(fs.readFileSync("." + req.url)); return; }
  if (docs[req.url]) { res.setHeader("content-type", "application/json"); res.end(JSON.stringify(docs[req.url])); return; }
  res.statusCode = 404; res.end("{}");
}).listen(47873, "127.0.0.1", () => fs.writeFileSync("ready", ""));
`
	more := map[string][]string{"tend-pnpm-bin": {"tend-pnpm-two"}, "tend-pnpm-two": {"tend-pnpm-two"}, "tend-pnpm-core": {"pn", "pnpm", "pnpx", "pnx"}}
	pack := "cd " + dir
	for _, name := range []string{"tend-pnpm-dir", "tend-pnpm-bin", "tend-pnpm-two", "tend-pnpm-core"} {
		for _, v := range []string{"1.0.0", "2.0.0", "3.0.0"} {
			at := name + "-" + v
			cmds, bins := at+"/package/cmds", []string{`"` + name + `-a":"cmds/` + name + `-a"`}
			for _, cmd := range more[name] {
				bins = append(bins, `"`+cmd+`":"cmds/`+name+`-a"`)
			}
			if v != "3.0.0" {
				bins = append(bins, `"`+name+`-b":"cmds/`+name+`-b"`)
			}
			has := `"bin":{` + strings.Join(bins, ",") + "}"
			if name == "tend-pnpm-dir" {
				has = `"directories":{"bin":"./cmds"}`
			}
			pack += " && mkdir -p " + cmds + ` && printf '{"name":"` + name + `","version":"` + v + `",` + has + `}' > ` + at + "/package/package.json"
			for _, f := range []string{name + "-a", name + "-b", "." + name + "-c"} {
				if v == "3.0.0" && f == name+"-b" {
					continue
				}
				pack += ` && printf '#!/bin/sh\necho ` + v + `\n' > ` + cmds + "/" + f
			}
			pack += " && chmod -R 755 " + cmds + " && tar -czf " + at + ".tgz -C " + at + " package"
		}
	}
	h.fixture("mkdir "+dir+" && chown tend-tester "+dir, "kill $(cat "+dir+"/pid); rm -rf "+dir)
	h.as("tend-tester", pack+" && printf '%s' "+quote(server)+" > server.js"+
		" && { nohup node server.js >log 2>&1 </dev/null & echo $! > pid; }"+
		" && for i in $(seq 50); do test -e ready && exit 0; sleep 0.2; done; cat log; exit 1")
	h.as("tend-tester", "echo 'registry=http://127.0.0.1:47873/' > .npmrc")
}

// pnpmLocal is a pnpm_package of pnpmRegistry's package tend-pnpm-<name> for
// tend-tester, at version unless it is empty, with lifecycle.
func pnpmLocal(name, version, lifecycle string) string {
	if version != "" {
		version = `version = "` + version + `"`
	}
	return `
pnpm_package "` + name + `" {
  user = "tend-tester"
  name = "tend-pnpm-` + name + `"
  ` + version + `
  ` + lifecycle + `
}`
}

// pnpmIgnoring is a lifecycle that ignores the problems of a pnpm_package.
const pnpmIgnoring = "lifecycle {\n    ignore_changes = [\"problems\"]\n  }"

// pnpmDir is pnpmLocal of tend-pnpm-dir.
func pnpmDir(h *host, version, lifecycle string) *graph.Graph {
	h.t.Helper()
	return h.graph(pnpmLocal("dir", version, lifecycle))
}

// TestPnpmPackageDirectoriesBin: a command of a package that declares them
// with directories.bin, deleted by hand, is a problem, and linked again. Its
// commands go with the version that has them, and with the package.
func TestPnpmPackageDirectoriesBin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		if h.os.ID == "fedora" {
			// Fedora's pnpm 10.33 leaves these commands behind when Node.js 22
			// runs it, not with the Node.js 26 it brings.
			npmTool(h)
		}
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmRegistry(h)
		cfg := pnpmDir(h, "", "")
		h.apply(cfg)
		bin := pnpmBinDir(h, "tend-tester")
		a, b := bin+"/tend-pnpm-dir-a", bin+"/tend-pnpm-dir-b"
		works := func(version string) {
			t.Helper()
			if got := h.as("tend-tester", a+"; "+b); got != version+"\n"+version+"\n" {
				t.Fatalf("commands: %q", got)
			}
		}
		works("1.0.0")
		h.sh("rm " + a + " " + b)
		p := h.plan(cfg)
		if want := "problems: <nil> -> [" + a + " is missing " + b + " is missing]"; len(p.Drift) != 1 || pnpmDiff(p.Drift[0].Diff) != want {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg)
		works("1.0.0")
		h.apply(pnpmDir(h, "2.0.0", ""))
		works("2.0.0")
		h.apply(pnpmDir(h, "3.0.0", ""))
		if got := h.as("tend-tester", a); got != "3.0.0\n" || h.exists(b) {
			t.Fatalf("3.0.0: %q, %s", got, h.sh("ls -lA "+bin))
		}
		h.apply(pnpmDir(h, "2.0.0", ""))
		works("2.0.0")
		h.apply(h.graph(""))
		if h.exists(a) || h.exists(b) {
			t.Fatal(h.sh("ls -lA " + bin))
		}
	})
}

// pnpmOwn has the commands -a and -b of pnpmRegistry's package tend-pnpm-<name>
// for tend-tester, the second with a program or a link of the user's own at its
// name.
type pnpmOwn struct {
	h          *host
	name, a, b string
}

func newPnpmOwn(h *host, name string) pnpmOwn {
	h.t.Helper()
	at := pnpmBinDir(h, "tend-tester") + "/tend-pnpm-" + name
	return pnpmOwn{h, name, at + "-a", at + "-b"}
}

// cfg is the package at version, with problems ignored or not.
func (o pnpmOwn) cfg(version string, ignore bool) *graph.Graph {
	o.h.t.Helper()
	lifecycle := ""
	if ignore {
		lifecycle = pnpmIgnoring
	}
	return o.h.graph(pnpmLocal(o.name, version, lifecycle))
}

// kept is where what is at b waits.
func (o pnpmOwn) kept() string {
	return path.Dir(o.b) + "/.tend-kept-" + path.Base(o.b)
}

// look shows what is at b, and which programs wait.
func (o pnpmOwn) look() string {
	o.h.t.Helper()
	return o.h.sh("ls -li " + o.b + " 2>&1; cat " + o.b + " 2>/dev/null; ls -A " + path.Dir(o.b) + " | grep tend-kept || true")
}

// put installs 1.0.0 and has own make the user's in the place of b, from the
// package's directory pkg. It returns what look shows.
func (o pnpmOwn) put(own func(b, pkg string) string) string {
	o.h.t.Helper()
	o.h.apply(o.cfg("1.0.0", false))
	o.h.as("tend-tester", "rm "+o.b+" && "+own(o.b, pnpmGlobals(o.h, "tend-tester")["tend-pnpm-"+o.name].Path))
	return o.look()
}

// isProblem fails the test unless a plan shows what is at b as a problem.
func (o pnpmOwn) isProblem() {
	o.h.t.Helper()
	p := o.h.plan(o.cfg("1.0.0", false))
	if want := "problems: <nil> -> [" + o.b + " is not tend-pnpm-" + o.name + "'s command]"; len(p.Drift) != 1 || pnpmDiff(p.Drift[0].Diff) != want || summary(p) != "pnpm_package."+o.name+":update" {
		o.h.t.Fatalf("%q: drift: %+v, changes: %s", o.look(), p.Drift, summary(p))
	}
}

func pnpmOwnScript(b, _ string) string {
	return `printf '#!/bin/sh\necho mine\n' > ` + b + " && chmod 700 " + b
}

// pnpmOwnWrapper runs the package's own file.
func pnpmOwnWrapper(b, pkg string) string {
	return `printf '#!/bin/sh\nexec %s --mine "$@"\n' ` + pkg + "/cmds/" + path.Base(b) + " > " + b + " && chmod 755 " + b
}

func pnpmOwnLink(b, _ string) string { return "ln -s /usr/bin/true " + b }

// TestPnpmPackageOwnPrograms: a program or a link of the user's own at the name
// of a command, also a script that runs the package's file, is a problem that
// the plan shows. It stays when the lifecycle ignores problems, whatever else
// the apply changes, and at a removal.
func TestPnpmPackageOwnPrograms(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		if h.os.ID == "fedora" {
			npmTool(h) // as in TestPnpmPackageDirectoriesBin
		}
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmRegistry(h)
		for _, v := range []struct {
			name, to string
			own      func(b, pkg string) string
		}{
			{"bin", "2.0.0", pnpmOwnScript},
			{"bin", "2.0.0", pnpmOwnWrapper},
			{"bin", "2.0.0", pnpmOwnLink},
			{"bin", "3.0.0", pnpmOwnScript}, // without the command
			{"dir", "2.0.0", pnpmOwnWrapper},
		} {
			o := newPnpmOwn(h, v.name)
			was := o.put(v.own)
			o.isProblem()
			h.apply(o.cfg(v.to, true))
			if a, got := h.as("tend-tester", o.a), o.look(); a != v.to+"\n" || got != was {
				t.Fatalf("%s: %q, %q, was %q", v.to, a, got, was)
			}
			h.apply(h.graph(""))
			if got := o.look(); got != was || h.exists(o.a) || pnpmVersion(h, "tend-tester", "tend-pnpm-"+v.name) != "" {
				t.Fatalf("%s removed: %q, was %q", v.to, got, was)
			}
			h.sh("rm " + o.b)
		}
	})
}

// TestPnpmPackageOwnProgramReplaced: where problems are not ignored, the apply
// puts the command in the place of the user's program, as the plan says. A
// removal gives a program its name back that a killed run left aside.
func TestPnpmPackageOwnProgramReplaced(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmRegistry(h)
		o := newPnpmOwn(h, "bin")
		for _, v := range []string{"1.0.0", "2.0.0"} {
			o.put(pnpmOwnScript)
			h.apply(o.cfg(v, false))
			if got := h.as("tend-tester", o.a+"; "+o.b); got != v+"\n"+v+"\n" {
				t.Fatalf("%s: %q", v, got)
			}
		}

		// The run was killed before pnpm removed the package, and after.
		for _, removed := range []bool{false, true} {
			was := o.put(pnpmOwnScript)
			h.sh("mv " + o.b + " " + o.kept())
			if removed {
				pnpmAs(h, "tend-tester", "remove --global tend-pnpm-bin")
			}
			h.apply(h.graph(""))
			if got := o.look(); got != was || h.exists(o.a) {
				t.Fatalf("removed before: %v: %q, was %q", removed, got, was)
			}
			h.sh("rm " + o.b)
		}

		// With another program at its name since, both stay until one goes.
		was := o.put(pnpmOwnScript)
		h.sh("echo old > " + o.kept())
		if err := pnpmApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), o.kept()+" was at "+o.b+" before an interrupted run, and another program is there now: move one of them elsewhere first") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + o.kept()); got != "old\n" || pnpmVersion(h, "tend-tester", "tend-pnpm-bin") != "1.0.0" {
			t.Fatalf("%s: %q", o.kept(), got)
		}
		h.sh("rm " + o.kept())
		h.apply(h.graph(""))
		if got := o.look(); got != was {
			t.Fatalf("removed: %q, was %q", got, was)
		}
	})
}

// TestPnpmPackageProjectAware: from pnpm 12.3 on, the commands of a package that
// the setting globalShims names, as it does node, bun and npm by default, are
// copies of pnpm itself. They are the package's as others are: no problem, and gone
// with the package or in a version without them; and a program of the user's own in
// the place of one is a problem and stays.
func TestPnpmPackageProjectAware(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		if v := strings.TrimSpace(pnpmAs(h, "tend-tester", "--version")); !strings.HasPrefix(v, "12.") {
			t.Skipf("pnpm %s has only scripts", v)
		}
		pnpmRegistry(h)
		pnpmAs(h, "tend-tester", `config set --global --json globalShims '{"tend-pnpm-bin":true}'`)
		o := newPnpmOwn(h, "bin")
		left := func() string { return h.sh("ls -A " + path.Dir(o.b)) }

		h.apply(o.cfg("1.0.0", false))
		if target := path.Dir(o.b) + "/.pnpm-shim-v1-" + path.Base(o.b) + "-target"; !h.exists(target) {
			t.Fatalf("no %s: %s", target, left())
		}
		h.apply(o.cfg("2.0.0", false))
		if got := h.as("tend-tester", o.a+"; "+o.b); got != "2.0.0\n2.0.0\n" {
			t.Fatalf("2.0.0: %q", got)
		}
		h.apply(o.cfg("3.0.0", false)) // without b
		if got := h.as("tend-tester", o.a); got != "3.0.0\n" || h.exists(o.b) {
			t.Fatalf("3.0.0: %q, %s", got, left())
		}
		h.apply(h.graph(""))
		if got := left(); got != "" {
			t.Fatalf("left after a removal: %s", got)
		}

		was := o.put(pnpmOwnScript)
		o.isProblem()
		h.apply(o.cfg("2.0.0", true))
		if a, got := h.as("tend-tester", o.a), o.look(); a != "2.0.0\n" || got != was {
			t.Fatalf("problems ignored: %q, %q, was %q", a, got, was)
		}
		h.apply(h.graph(""))
		if got := o.look(); got != was || left() != path.Base(o.b)+"\n" {
			t.Fatalf("removed: %q, was %q, left: %s", got, was, left())
		}
		h.sh("rm " + o.b)

		// Another package's command stays as pnpm has it, with the file beside it.
		two := path.Dir(o.b) + "/tend-pnpm-two"
		for _, aware := range []string{`{"tend-pnpm-bin":true,"tend-pnpm-two":true}`, `{"tend-pnpm-two":true}`} {
			pnpmAs(h, "tend-tester", "config set --global --json globalShims '"+aware+"'")
			for _, bin := range []string{pnpmLocal("bin", "1.0.0", pnpmIgnoring), pnpmLocal("bin", "2.0.0", pnpmIgnoring), ""} {
				h.apply(h.graph(pnpmLocal("two", "3.0.0", "") + bin))
				if got := h.as("tend-tester", two); got != "3.0.0\n" {
					t.Fatalf("%s, %s: %s: %q, %s", aware, bin, two, got, left())
				}
			}
			h.apply(h.graph(""))
			if got := left(); got != "" {
				t.Fatalf("%s: left after a removal: %s", aware, got)
			}
		}
	})
}

// TestPnpmPackageNamesOfPnpm: what is at the names of pnpm's own commands is no
// problem of a package that has them too, and stays at its removal, also the pnpm
// that tend runs.
func TestPnpmPackageNamesOfPnpm(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmRegistry(h)
		pnpm, bin := pnpmOnPath(h), pnpmBinDir(h, "tend-tester")
		// By hand: tend's create fails, since it then finds the package's pnpm.
		pnpmAs(h, "tend-tester", "add --global tend-pnpm-core@1.0.0")
		h.as("tend-tester", "rm "+bin+"/pnpm "+bin+"/pnpx && ln -s "+pnpm+" "+bin+"/pnpm && "+pnpmOwnScript(bin+"/pnpx", ""))
		cfg := h.graph(pnpmLocal("core", "1.0.0", "lifecycle {\n    on_remove = \"delete\"\n  }"))
		if p := h.apply(cfg); len(p.Drift) > 0 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(h.graph(""))
		if got := h.sh("readlink " + bin + "/pnpm; " + bin + "/pnpx"); got != pnpm+"\nmine\n" {
			t.Fatalf("removed: %q, %s", got, h.sh("ls -lA "+bin))
		}
		for _, f := range []string{"pn", "pnx", "tend-pnpm-core-a", ".tend-kept-pnpm", ".tend-kept-pnpx", ".tend-copy-pnpm"} {
			if h.exists(bin + "/" + f) {
				t.Errorf("%s is left", f)
			}
		}
		if v := pnpmVersion(h, "tend-tester", "tend-pnpm-core"); v != "" {
			t.Errorf("tend-pnpm-core %s is left", v)
		}
	})
}

// TestPnpmPackageSharedCommand: of two packages with a command of one name, pnpm
// gives it to the one that has that name itself. That is no problem of the
// other, whose removal leaves it.
func TestPnpmPackageSharedCommand(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmRegistry(h)
		h.apply(h.graph(pnpmLocal("bin", "2.0.0", "")))
		two := pnpmBinDir(h, "tend-tester") + "/tend-pnpm-two"
		says := func(want string) {
			t.Helper()
			if got := h.as("tend-tester", two); got != want+"\n" {
				t.Fatalf("%s: %q, want %s", two, got, want)
			}
		}
		says("2.0.0")
		h.apply(h.graph(pnpmLocal("bin", "2.0.0", "") + pnpmLocal("two", "1.0.0", "")))
		says("1.0.0")
		h.apply(h.graph(pnpmLocal("bin", "1.0.0", "") + pnpmLocal("two", "2.0.0", "")))
		says("2.0.0")
		h.apply(h.graph(pnpmLocal("two", "2.0.0", "")))
		says("2.0.0")
		h.apply(h.graph(""))
		if h.exists(two) {
			t.Fatalf("%s is left", two)
		}
	})
}

// TestPnpmPackageIgnoreChanges: a command deleted by hand, which the
// lifecycle ignores, stays away when the version changes; a version set by
// hand, which it ignores, stays when a command is linked again.
func TestPnpmPackageIgnoreChanges(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pnpmSetup(h)
		h.user("tend-tester")
		pnpmRegistry(h)
		cfg := func(version string) *graph.Graph {
			return pnpmDir(h, version, "lifecycle {\n    ignore_changes = [\"problems\"]\n  }")
		}
		version := pnpmDir(h, "1.0.0", "lifecycle {\n    ignore_changes = [\"version\"]\n  }")
		h.apply(cfg("1.0.0"))
		bin := pnpmBinDir(h, "tend-tester")
		a, b := bin+"/tend-pnpm-dir-a", bin+"/tend-pnpm-dir-b"
		h.sh("rm " + b)
		if p := h.plan(cfg("1.0.0")); !p.Empty() || p.HasDrift() {
			t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
		}
		if got := summary(h.apply(cfg("2.0.0"))); got != "pnpm_package.dir:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-tester", a); got != "2.0.0\n" || h.exists(b) {
			t.Fatalf("%q, %s", got, h.sh("ls -lA "+bin))
		}

		h.apply(version)
		pnpmAs(h, "tend-tester", "add --global tend-pnpm-dir@2.0.0")
		h.sh("rm " + b)
		if got := summary(h.apply(version)); got != "pnpm_package.dir:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-tester", a+"; "+b); got != "2.0.0\n2.0.0\n" {
			t.Fatalf("%q, %s", got, h.sh("ls -lA "+bin))
		}
		h.apply(h.graph(""))
		if h.exists(a) || h.exists(b) {
			t.Fatal(h.sh("ls -lA " + bin))
		}
	})
}
