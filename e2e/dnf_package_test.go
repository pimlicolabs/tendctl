package e2e

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// rpmRepo puts the packages of testdata/rpm (see its build.sh) on the host,
// as the repository tend-test in /var/tmp/tend-test-repo. It returns the
// path of the .repo file. Its undo removes every tend-test package, the
// repository and dnf's cache of it.
func (h *host) rpmRepo() string {
	h.t.Helper()
	h.fixture("mkdir -p /var/tmp/tend-test-repo/repodata",
		`p=$(rpm -qa 'tend-test*'); [ -z "$p" ] || rpm -e --nodeps $p; rm -rf /var/tmp/tend-test-repo /etc/yum.repos.d/tend-test.repo /var/cache/dnf/tend-test-* /var/cache/libdnf5/tend-test-*`)
	var files []string
	for _, pattern := range []string{"testdata/rpm/*.rpm", "testdata/rpm/repodata/*"} {
		m, err := filepath.Glob(pattern)
		if err != nil {
			h.t.Fatal(err)
		}
		files = append(files, m...)
	}
	// A command of 32 KiB at most: one argument of sh -c holds 128 KiB.
	var cmd strings.Builder
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			h.t.Fatal(err)
		}
		cmd.WriteString("echo " + base64.StdEncoding.EncodeToString(b) + " | base64 -d > /var/tmp/tend-test-repo/" + strings.TrimPrefix(f, "testdata/rpm/") + "\n")
		if i == len(files)-1 || cmd.Len() > 24<<10 {
			h.sh(cmd.String())
			cmd.Reset()
		}
	}
	dir := "/etc/yum.repos.d"
	if !h.shared {
		// These packages need only their own repository. A container lives
		// for this test alone, so dnf can skip refreshing the distribution's
		// metadata, which can take minutes when a mirror is down.
		dir = "/var/tmp/tend-test-repo"
		h.sh(`set -e
conf=/etc/dnf/dnf.conf
grep -qx '\[main\]' "$conf" || printf '\n[main]\n' >> "$conf"
sed -i '/^\[main\]/a reposdir=` + dir + `' "$conf"`)
	}
	file := dir + "/tend-test.repo"
	h.sh(`printf '[tend-test]\nname=tend test packages\nbaseurl=file:///var/tmp/tend-test-repo\nenabled=1\ngpgcheck=0\n' > ` + file)
	return file
}

// rpmEVR returns the installed EVRs of a package as rpm prints them, or ""
// when it is not installed.
func rpmEVR(h *host, pkg string) string {
	out, err := h.try("rpm -q --qf '%{EVR} ' " + pkg)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// rpmReason returns dnf's install reason for an installed package, lower
// case with "-" for spaces, as dnf 4 prints it.
func rpmReason(h *host, pkg string) string {
	out := h.sh("dnf -q repoquery --installed --disablerepo='*' --qf '%{reason}\n' " + pkg)
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(out)), " ", "-")
}

// markDependency gives an installed package dnf's reason for a dependency.
func (h *host) markDependency(pkg string) {
	h.t.Helper()
	h.sh(`verb=remove; [ "$(basename "$(readlink -f "$(command -v dnf)")")" != dnf5 ] || verb=dependency; dnf -y -q mark $verb ` + pkg)
}

// tendTestPackages lists the tend-test packages installed, sorted by name.
func tendTestPackages(h *host) string {
	return strings.TrimSpace(h.sh("rpm -qa --qf '%{NAME}\n' 'tend-test*' | sort"))
}

// dnfApplyErr plans and applies g and returns the apply's error.
func dnfApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// dnfApplyLogs applies g as h.apply does, and returns what resources logged.
func dnfApplyLogs(h *host, g *graph.Graph) []string {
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

// TestDnfPackageLifecycle: create, pins up and down across an epoch,
// changes by hand as drift, and removal with the dependency dnf pulled in.
func TestDnfPackageLifecycle(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		cfg := func(version string) *graph.Graph {
			return h.graph(`
dnf_package "test" {
  name    = "tend-test"
  version = "` + version + `"
}
dnf_package "app" {
  name = "tend-test-app"
}`)
		}
		if got := summary(h.apply(cfg("1.0-1"))); got != "dnf_package.test:create dnf_package.app:create" {
			t.Fatalf("got %s", got)
		}
		if got := rpmEVR(h, "tend-test"); got != "1.0-1" {
			t.Fatalf("tend-test %q", got)
		}
		if got := rpmReason(h, "tend-test-lib"); got != "dependency" {
			t.Fatalf("tend-test-lib's reason %q", got)
		}

		// Up, across an epoch, and down.
		for _, v := range []string{"1.0-2", "1:2.0-1", "1.0-1"} {
			if got := summary(h.apply(cfg(v))); got != "dnf_package.test:update" {
				t.Fatalf("%s: got %s", v, got)
			}
			if got := rpmEVR(h, "tend-test"); got != v {
				t.Fatalf("pinned %s: tend-test %q", v, got)
			}
		}

		// Upgraded by hand: drift on version, put back.
		h.sh("dnf -y -q install tend-test-1:2.0-1")
		p := h.plan(cfg("1.0-1"))
		if len(p.Drift) != 1 || p.Drift[0].Address != "dnf_package.test" || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "version" || p.Drift[0].Diff[0].New != "1:2.0-1" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if got := summary(h.apply(cfg("1.0-1"))); got != "dnf_package.test:update" {
			t.Fatalf("got %s", got)
		}
		if got := rpmEVR(h, "tend-test"); got != "1.0-1" {
			t.Fatalf("tend-test %q", got)
		}

		// Removed by hand: gone, installed again.
		h.sh("dnf -y -q remove tend-test-app")
		p = h.plan(cfg("1.0-1"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || p.Drift[0].Address != "dnf_package.app" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if got := summary(h.apply(cfg("1.0-1"))); got != "dnf_package.app:create" {
			t.Fatalf("got %s", got)
		}

		// Removing them takes the dependency dnf pulled in.
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("left installed: %q", got)
		}
	})
}

func TestDnfPackageFromFile(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		repo := h.rpmRepo()
		// The files alone, without their repository.
		h.sh("sed -i 's/^enabled=1/enabled=0/' " + repo)
		cfg := func(name, file, version string) *graph.Graph {
			return h.graph(`
dnf_package "test" {
  name    = "` + name + `"
  rpm     = "/var/tmp/tend-test-repo/` + file + `.noarch.rpm"
  version = "` + version + `"
}`)
		}

		// A file of another version or package, or none: fails before dnf.
		for _, tc := range []struct{ name, file, version, err string }{
			{"tend-test", "tend-test-1.0-2", "1.0-1", "/var/tmp/tend-test-repo/tend-test-1.0-2.noarch.rpm is tend-test 1.0-2, not version 1.0-1"},
			{"tend-test-lib", "tend-test-1.0-2", "1.0-2", "/var/tmp/tend-test-repo/tend-test-1.0-2.noarch.rpm is package tend-test, not tend-test-lib"},
			{"tend-test", "tend-test-9.9-9", "9.9-9", "/var/tmp/tend-test-repo/tend-test-9.9-9.noarch.rpm failed: No such file or directory"},
		} {
			if err := dnfApplyErr(h, cfg(tc.name, tc.file, tc.version)); err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
			if got := tendTestPackages(h); got != "" {
				t.Fatalf("installed: %q", got)
			}
		}

		if got := summary(h.apply(cfg("tend-test", "tend-test-1.0-1", "1.0-1"))); got != "dnf_package.test:create" {
			t.Fatalf("got %s", got)
		}
		if got := rpmEVR(h, "tend-test"); got != "1.0-1" {
			t.Fatalf("tend-test %q", got)
		}
		// A newer file, then the older one again: upgraded, downgraded.
		for _, v := range []string{"1.0-2", "1.0-1", "1.0-2"} {
			if got := summary(h.apply(cfg("tend-test", "tend-test-"+v, v))); got != "dnf_package.test:update" {
				t.Fatalf("%s: got %s", v, got)
			}
			if got := rpmEVR(h, "tend-test"); got != v {
				t.Fatalf("file %s: tend-test %q", v, got)
			}
		}
		// Without a pin, an older file changes nothing.
		if got := summary(h.apply(h.graph(`
dnf_package "test" {
  name = "tend-test"
  rpm  = "/var/tmp/tend-test-repo/tend-test-1.0-1.noarch.rpm"
}`))); got != "" {
			t.Fatalf("got %s", got)
		}
		if got := rpmEVR(h, "tend-test"); got != "1.0-2" {
			t.Fatalf("tend-test %q", got)
		}

		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("left installed: %q", got)
		}
	})
}

// TestDnfPackageFromDistroRepo installs a package of the distribution's
// own repositories and adopts one every host has.
func TestDnfPackageFromDistroRepo(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.absent("dos2unix")
		g := h.graph(`
dnf_package "dos2unix" {
  name = "dos2unix"
}
dnf_package "rpm" {
  name = "rpm"
}`)
		if got := summary(h.apply(g)); got != "dnf_package.dos2unix:create dnf_package.rpm:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("dos2unix --version | head -1"); !strings.HasPrefix(got, "dos2unix ") {
			t.Fatalf("dos2unix --version: %q", got)
		}
		h.apply(h.graph(removed("dnf_package.rpm", "forget")))
		if rpmEVR(h, "dos2unix") != "" {
			t.Fatal("dos2unix, which tend installed, was not removed")
		}
		if rpmEVR(h, "rpm") == "" {
			t.Fatal("rpm, which was forgotten, was removed")
		}
	})
}

// TestDnfPackageAdopted: adopting a package pins its version and makes a
// dependency user-installed; removing it needs a decision: forget leaves it
// as it is, delete uninstalls it with the dependencies nothing needs.
func TestDnfPackageAdopted(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		h.fixture("dnf -y -q install tend-test-1.0-2 tend-test-app", "") // rpmRepo's undo removes them
		if got := rpmReason(h, "tend-test-lib"); got != "dependency" {
			t.Fatalf("tend-test-lib's reason %q", got)
		}
		g := h.graph(`
dnf_package "test" {
  name    = "tend-test"
  version = "1.0-1"
}
dnf_package "lib" {
  name = "tend-test-lib"
}`)
		if got := summary(h.apply(g)); got != "dnf_package.test:create(adopt) dnf_package.lib:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := rpmEVR(h, "tend-test"); got != "1.0-1" {
			t.Fatalf("tend-test %q", got)
		}
		if got := rpmReason(h, "tend-test-lib"); got != "user" {
			t.Fatalf("tend-test-lib's reason %q", got)
		}

		h.undecided(h.graph(""), "dnf_package.lib", "dnf_package.test")
		h.apply(h.graph(removed("dnf_package.test", "delete") + removed("dnf_package.lib", "forget")))
		if got := tendTestPackages(h); got != "tend-test-app\ntend-test-lib" {
			t.Fatalf("installed: %q", got)
		}
		if got := rpmReason(h, "tend-test-lib"); got != "user" {
			t.Fatalf("tend-test-lib's reason %q", got)
		}

		// tend-test-lib as the dependency it was: it goes with app.
		h.sh("dnf -y -q remove tend-test-app && dnf -y -q remove tend-test-lib && dnf -y -q install tend-test-app")
		if got := summary(h.apply(h.graph(`
dnf_package "app" {
  name = "tend-test-app"
}`))); got != "dnf_package.app:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("dnf_package.app", "delete")))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("left installed: %q", got)
		}
	})
}

// TestDnfPackageRemovalTakesDependents removes a package that another needs.
// One that a person installed makes the plan fail, until the config forgets
// the first or keeps the other absent; those dnf installed as dependencies go
// along, and the plan says so. Two that leave the config together both go.
func TestDnfPackageRemovalTakesDependents(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		const base = `
dnf_package "base" {
  name = "tend-test"
}`
		installed := func(want string) {
			t.Helper()
			if got := tendTestPackages(h); got != want {
				t.Fatalf("installed: %q, want %q", got, want)
			}
		}
		h.apply(h.graph(base))
		h.fixture("dnf -y -q install tend-test-needy", "") // rpmRepo's undo removes it
		p := h.undecided(h.graph(""), "dnf_package.base")
		if got, want := p.Problems[0].Message, `removing it also removes tend-test-needy, which is marked as installed by hand. To let it go too, add
  dnf_package "tend-test-needy" {
    name   = "tend-test-needy"
    absent = true
  }
To leave tend-test on the host instead, set
  removed {
    from      = dnf_package.base
    on_remove = "forget"
  }`; got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
		installed("tend-test\ntend-test-needy")
		h.apply(h.graph(removed("dnf_package.base", "forget")))
		installed("tend-test\ntend-test-needy")

		// Adopted, and removed with the other one kept absent.
		h.apply(h.graph(base))
		p = h.apply(h.graph(removed("dnf_package.base", "delete") + `
dnf_package "needy" {
  name   = "tend-test-needy"
  absent = true
}`))
		if got := summary(p); got != "dnf_package.base:delete dnf_package.needy:create" || p.Changes[0].Takes != nil {
			t.Fatalf("got %s, %+v", got, p.Changes)
		}
		installed("")

		h.apply(h.graph(base))
		h.sh("dnf -y -q install tend-test-needy")
		h.markDependency("tend-test-needy")
		p = h.apply(h.graph(""))
		if got := summary(p); got != "dnf_package.base:delete" || !slices.Equal(p.Changes[0].Takes, []string{"tend-test-needy"}) {
			t.Fatalf("got %s, %+v", got, p.Changes)
		}
		installed("")

		// A dependency nothing else needs goes too, unless the config wants
		// it from now on.
		const app = `
dnf_package "app" {
  name = "tend-test-app"
}`
		const lib = `
dnf_package "lib" {
  name = "tend-test-lib"
}`
		h.apply(h.graph(app))
		if p := h.plan(h.graph(lib)); p.Changes[0].Address != "dnf_package.app" || p.Changes[0].Takes != nil {
			t.Fatalf("got %+v", p.Changes)
		}
		if p := h.apply(h.graph("")); !slices.Equal(p.Changes[0].Takes, []string{"tend-test-lib"}) {
			t.Fatalf("got %+v", p.Changes)
		}
		installed("")

		for _, src := range []string{app + lib, lib + app} {
			h.apply(h.graph(src))
			for _, ch := range h.apply(h.graph("")).Changes {
				if ch.Takes != nil {
					t.Fatalf("%s takes %q", ch.Address, ch.Takes)
				}
			}
			installed("")
		}
	})
}

// TestDnfPackageRemovalKeepsWhatTheConfigNeeds: a package that one in the
// config, or one the apply forgets, needs stays, as a dependency, which dnf
// removes with the last package needing it.
func TestDnfPackageRemovalKeepsWhatTheConfigNeeds(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		const base = `
dnf_package "test" {
  name = "tend-test"
}`
		const needy = `
dnf_package "needy" {
  name = "tend-test-needy"
}`
		for _, after := range []string{needy, removed("dnf_package.needy", "forget")} {
			h.apply(h.graph(base + needy))
			g := h.graph(after)
			for _, ch := range h.plan(g).Changes {
				if ch.Takes != nil {
					t.Fatalf("%s takes %q", ch.Address, ch.Takes)
				}
			}
			logs := dnfApplyLogs(h, g)
			if !strings.Contains(strings.Join(logs, "\n"), "keeping tend-test: tend-test-needy needs it") {
				t.Fatalf("logs: %q", logs)
			}
			if got := tendTestPackages(h); got != "tend-test\ntend-test-needy" {
				t.Fatalf("installed: %q", got)
			}
			if got := rpmReason(h, "tend-test"); got != "dependency" {
				t.Fatalf("tend-test's reason %q", got)
			}
			h.sh("dnf -y -q remove tend-test-needy")
			if got := tendTestPackages(h); got != "" {
				t.Fatalf("installed: %q", got)
			}
		}
	})
}

func TestDnfPackageAbsent(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		h.fixture("dnf -y -q install tend-test-1.0-2", "") // rpmRepo's undo removes it
		cfg := `
dnf_package "test" {
  name   = "tend-test"
  absent = true
}`
		if got := summary(h.apply(h.graph(cfg))); got != "dnf_package.test:create" {
			t.Fatalf("got %s", got)
		}
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("installed: %q", got)
		}

		// Back by hand: drift, removed again.
		h.sh("dnf -y -q install tend-test")
		p := h.plan(h.graph(cfg))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "absent" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if got := summary(h.apply(h.graph(cfg))); got != "dnf_package.test:update" {
			t.Fatalf("got %s", got)
		}
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("installed: %q", got)
		}

		// Needed by another package: fails, removing nothing.
		h.fixture("dnf -y -q install tend-test-app", "")
		err := dnfApplyErr(h, h.graph(cfg+`
dnf_package "lib" {
  name   = "tend-test-lib"
  absent = true
}`))
		if err == nil || !strings.Contains(err.Error(), "tend-test-lib is needed by tend-test-app: remove those too, or drop absent") {
			t.Fatalf("err = %v", err)
		}
		if got := tendTestPackages(h); got != "tend-test-app\ntend-test-lib" {
			t.Fatalf("installed: %q", got)
		}

		// Removing the resource needs no decision and installs nothing.
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "tend-test-app\ntend-test-lib" {
			t.Fatalf("installed: %q", got)
		}
	})
}

// TestDnfPackageAbsentSwitched: absent switched on and off converges the
// same resource. Switched off, the package is tend's own when tend installs
// it, and adopted when it is there; switched on, removal needs no decision.
func TestDnfPackageAbsentSwitched(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		cfg := func(absent string) *graph.Graph {
			return h.graph(`
dnf_package "test" {
  name   = "tend-test"
  absent = ` + absent + `
}`)
		}
		step := func(absent, plan, installed string) {
			t.Helper()
			if got := summary(h.apply(cfg(absent))); got != plan {
				t.Fatalf("got %s, want %s", got, plan)
			}
			if got := tendTestPackages(h); got != installed {
				t.Fatalf("installed: %q", got)
			}
		}
		step("true", "dnf_package.test:create", "")
		step("false", "dnf_package.test:update", "tend-test")
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("left installed: %q", got)
		}

		h.sh("dnf -y -q install tend-test")
		step("false", "dnf_package.test:create(adopt)", "tend-test")
		step("true", "dnf_package.test:update", "")
		h.sh("dnf -y -q install tend-test")
		// Nothing to change on the host, but the package is adopted.
		step("false", "", "tend-test")
		h.undecided(h.graph(""), "dnf_package.test")
		step("true", "dnf_package.test:update", "")
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("installed: %q", got)
		}
	})
}

// TestDnfPackageRejectsCapabilities: a failed create leaves nothing, also
// when dnf installed something for a name no package has, or installed the
// dependencies of a package whose %pre failed, or downgraded an installed
// package it read the name as a version of.
func TestDnfPackageRejectsCapabilities(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		for _, tc := range []struct{ spec, err string }{
			{`name = "tend-test-cap"`, `no package is named "tend-test-cap"; tend-test-lib provides it: set name to the package's own name`},
			{`name = "tend-test-1.0"`, `no package is named "tend-test-1.0"; dnf read it as a version of tend-test: set name to the package's own name, and version to pin one`},
			{`name = "tend-test-missing"`, "No match for argument: tend-test-missing"},
			{"name = \"tend-test\"\n  version = \"9.9-9\"", "No match for argument: tend-test-0:9.9-9"},
			// rpm installs tend-test-lib, then the %pre fails.
			{`name = "tend-test-badpre"`, "%prein(tend-test-badpre-1.0-1.noarch) scriptlet failed"},
		} {
			g := h.graph(`
dnf_package "x" {
  ` + tc.spec + `
}`)
			if err := dnfApplyErr(h, g); err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("%s: err = %v, want %q", tc.spec, err, tc.err)
			}
			if got := tendTestPackages(h); got != "" {
				t.Fatalf("%s: left installed: %q", tc.spec, got)
			}
			if got := summary(h.plan(g)); got != "dnf_package.x:create" {
				t.Fatalf("%s: next plan %s", tc.spec, got)
			}
		}

		// Read as a version of an installed package, which dnf downgrades:
		// put back.
		h.fixture("dnf -y -q install tend-test-1:2.0-1", "") // rpmRepo's undo removes it
		err := dnfApplyErr(h, h.graph(`
dnf_package "x" {
  name = "tend-test-1.0"
}`))
		if err == nil || !strings.Contains(err.Error(), `no package is named "tend-test-1.0"; dnf read it as a version of tend-test`) {
			t.Fatalf("err = %v", err)
		}
		if got := rpmEVR(h, "tend-test"); got != "1:2.0-1" {
			t.Fatalf("tend-test %q, want 1:2.0-1", got)
		}
		if got := tendTestPackages(h); got != "tend-test" {
			t.Fatalf("installed: %q", got)
		}

		// A package that conflicts with an installed one, which stays: dnf
		// may not erase it.
		if err := dnfApplyErr(h, h.graph(`
dnf_package "x" {
  name = "tend-test-rival"
}`)); err == nil || !strings.Contains(err.Error(), "conflicts with") {
			t.Fatalf("err = %v", err)
		}
		if got := tendTestPackages(h); got != "tend-test" {
			t.Fatalf("installed: %q", got)
		}
	})
}

// TestDnfPackageFailedPost: a %post that fails is a failed install on dnf5,
// which is undone with the dependency it pulled in; dnf 4 only warns.
func TestDnfPackageFailedPost(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		g := h.graph(`
dnf_package "x" {
  name = "tend-test-badpost"
}`)
		if h.sh("readlink -f /usr/bin/dnf") == "/usr/bin/dnf5\n" {
			err := dnfApplyErr(h, g)
			if err == nil || !strings.Contains(err.Error(), "%post(tend-test-badpost-1.0-1.noarch) scriptlet failed") {
				t.Fatalf("err = %v", err)
			}
			if got := tendTestPackages(h); got != "" {
				t.Fatalf("a failed create left installed: %q", got)
			}
			return
		}
		if got := summary(h.apply(g)); got != "dnf_package.x:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("left installed: %q", got)
		}
	})
}

// TestDnfPackageFailedUpdate: a pin moved to a version whose %pre or %post
// fails leaves the version that was there, without the dependency the new
// one pulled in. dnf 4 only warns about a %post.
func TestDnfPackageFailedUpdate(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		cfg := func(version string) *graph.Graph {
			return h.graph(`
dnf_package "x" {
  name    = "tend-test-badup"
  version = "` + version + `"
}`)
		}
		h.apply(cfg("1.0-1"))
		fails := map[string]string{"1.0-2": "%pre"}
		if h.sh("readlink -f /usr/bin/dnf") == "/usr/bin/dnf5\n" {
			fails["1.0-3"] = "%post"
		}
		for v, scriptlet := range fails {
			g := cfg(v)
			err := dnfApplyErr(h, g)
			if err == nil || !strings.Contains(err.Error(), scriptlet) || !strings.Contains(err.Error(), "scriptlet failed") {
				t.Fatalf("%s: err = %v", v, err)
			}
			if got := rpmEVR(h, "tend-test-badup"); got != "1.0-1" {
				t.Fatalf("%s: tend-test-badup %q, want 1.0-1", v, got)
			}
			if got := tendTestPackages(h); got != "tend-test-badup" {
				t.Fatalf("%s: installed: %q", v, got)
			}
			if got := summary(h.plan(g)); got != "dnf_package.x:update" {
				t.Fatalf("%s: next plan %s", v, got)
			}
		}
	})
}

// TestDnfPackageInstallonly: dnf installs a kernel's versions side by side,
// so a new pin is one version more, and a pin on one of those there is met.
// Removing the package removes them all.
func TestDnfPackageInstallonly(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		for _, step := range []struct{ version, plan, installed string }{
			{"1.0-1", "dnf_package.k:create", "1.0-1"},
			{"1.0-2", "dnf_package.k:update", "1.0-1 1.0-2"},
			{"1.0-1", "", "1.0-1 1.0-2"},
		} {
			p := h.apply(h.graph(`
dnf_package "k" {
  name    = "tend-test-kernel"
  version = "` + step.version + `"
}`))
			if got := summary(p); got != step.plan || p.HasDrift() {
				t.Fatalf("%s: got %s, drift %+v", step.version, got, p.Drift)
			}
			evrs := strings.Fields(rpmEVR(h, "tend-test-kernel"))
			slices.Sort(evrs)
			if got := strings.Join(evrs, " "); got != step.installed {
				t.Fatalf("%s: tend-test-kernel %q, want %q", step.version, got, step.installed)
			}
		}
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("left installed: %q", got)
		}
	})
}

// TestDnfPackageKeepsDeclaredDependency: one apply drops the resource of
// tend-test-app and adds one for tend-test-lib, its dependency. The removal
// runs first, and takes the dependencies nothing needs any more, but not
// lib, which the new resource manages: it stays installed and is adopted.
func TestDnfPackageKeepsDeclaredDependency(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		h.apply(h.graph(`
dnf_package "app" {
  name = "tend-test-app"
}`))
		installed := h.sh("rpm -q --qf '%{INSTALLTIME}' tend-test-lib")
		g := h.graph(`
dnf_package "lib" {
  name = "tend-test-lib"
}`)
		if got := summary(h.plan(g)); got != "dnf_package.app:delete dnf_package.lib:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("sleep 1.1") // so that an install again shows in INSTALLTIME
		logs := dnfApplyLogs(h, g)
		if got := tendTestPackages(h); got != "tend-test-lib" {
			t.Fatalf("installed: %q", got)
		}
		if got := h.sh("rpm -q --qf '%{INSTALLTIME}' tend-test-lib"); got != installed || strings.Contains(strings.Join(logs, "\n"), "dnf install") {
			t.Fatalf("tend-test-lib was removed and installed again (install time %s, then %s); logs: %q", installed, got, logs)
		}
		if got := rpmReason(h, "tend-test-lib"); got != "user" {
			t.Fatalf("tend-test-lib's reason %q", got)
		}
		h.apply(h.graph(removed("dnf_package.lib", "delete")))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("installed: %q", got)
		}
	})
}

// TestDnfPackageRemovesDependencyDeclaredAbsent: one apply drops the
// resource of tend-test-app, which tend installed with tend-test-lib, and
// adds absent for lib. The removal takes lib, as the absent resource asks,
// so that resource finds nothing to remove.
func TestDnfPackageRemovesDependencyDeclaredAbsent(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		h.apply(h.graph(`
dnf_package "app" {
  name = "tend-test-app"
}`))
		g := h.graph(`
dnf_package "lib" {
  name   = "tend-test-lib"
  absent = true
}`)
		if got := summary(h.plan(g)); got != "dnf_package.app:delete dnf_package.lib:create" {
			t.Fatalf("got %s", got)
		}
		if logs := dnfApplyLogs(h, g); !slices.Equal(logs, []string{"dnf remove tend-test-app"}) {
			t.Fatalf("logs: %q", logs)
		}
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("installed: %q", got)
		}
	})
}

// TestDnfPackageAbsentPair: absent on a package and on the package that
// needs it removes both, whichever comes first.
func TestDnfPackageAbsentPair(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		for _, dependsOn := range []string{"", "depends_on = [dnf_package.app]"} {
			h.sh("dnf -y -q install tend-test-app") // rpmRepo's undo removes them
			g := h.graph(`
dnf_package "lib" {
  name   = "tend-test-lib"
  absent = true
  ` + dependsOn + `
}
dnf_package "app" {
  name   = "tend-test-app"
  absent = true
}`)
			h.apply(g)
			if got := tendTestPackages(h); got != "" {
				t.Fatalf("%q: installed: %q", dependsOn, got)
			}
		}
	})
}

// TestDnfPackageAbsentCycle keeps cronie absent, which needs cronie-anacron
// and which cronie-anacron needs: alone, when dnf brought that one in, and
// both of them, in either order, when a person installed both.
func TestDnfPackageAbsentCycle(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		undo := ""
		if rpmEVR(h, "cronie") != "" {
			undo = "dnf -y -q install cronie"
		}
		h.fixture("dnf -y -q install cronie", undo)
		const cron = `
dnf_package "cron" {
  name   = "cronie"
  absent = true
}`
		const anacron = `
dnf_package "anacron" {
  name   = "cronie-anacron"
  absent = true
}`
		gone := func(how string) {
			t.Helper()
			for _, pkg := range []string{"cronie", "cronie-anacron"} {
				if got := rpmEVR(h, pkg); got != "" {
					t.Fatalf("%s: %s %s is installed", how, pkg, got)
				}
			}
		}
		// crontabs, which cronie-anacron needs, needs cronie on RHEL 10.
		// AlmaLinux's image does not record why either is installed.
		h.markDependency("cronie-anacron crontabs")
		if logs := dnfApplyLogs(h, h.graph(cron)); !strings.Contains(strings.Join(logs, "\n"), "dnf remove cronie cronie-anacron") {
			t.Fatalf("logs: %q", logs)
		}
		gone("cronie alone")
		for _, src := range []string{cron + anacron, anacron + cron} {
			h.sh("dnf -y -q install cronie cronie-anacron")
			h.apply(h.graph(src))
			gone(src)
		}
	})
}

// TestDnfPackageAbsentOnCreated: absent switched on for a package tend
// installed removes it with the dependency dnf pulled in, as its removal
// would.
func TestDnfPackageAbsentOnCreated(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		cfg := func(absent string) *graph.Graph {
			return h.graph(`
dnf_package "app" {
  name   = "tend-test-app"
  absent = ` + absent + `
}`)
		}
		if got := summary(h.apply(cfg("false"))); got != "dnf_package.app:create" {
			t.Fatalf("got %s", got)
		}
		if got := tendTestPackages(h); got != "tend-test-app\ntend-test-lib" {
			t.Fatalf("installed: %q", got)
		}
		if got := summary(h.apply(cfg("true"))); got != "dnf_package.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("installed: %q", got)
		}
		h.apply(h.graph(""))
		if got := tendTestPackages(h); got != "" {
			t.Fatalf("after removing the resource, installed: %q", got)
		}
	})
}

// TestDnfPackageWaitsForLock: while another dnf installs, tend waits for
// it, says so once, and installs after it.
func TestDnfPackageWaitsForLock(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.rpmRepo()
		// tend-test-slow's %pre holds dnf's transaction until the test
		// releases it, once tend says it waits (120 seconds at most): a
		// slow host's refresh and install still find the lock taken. The
		// metadata is fetched first, so that tend's refresh of it is quick.
		h.fixture(`dnf -q makecache >/dev/null; rm -f /tmp/tend-test-slow.*; nohup dnf -y -q install tend-test-slow </dev/null >/tmp/tend-test-slow.log 2>&1 & echo $! > /tmp/tend-test-slow.pid
for i in $(seq 300); do test -e /tmp/tend-test-slow.started && exit; sleep 0.1; done; cat /tmp/tend-test-slow.log; exit 1`,
			`touch /tmp/tend-test-slow.release; while test -e /proc/$(cat /tmp/tend-test-slow.pid); do sleep 1; done; rm -f /tmp/tend-test-slow.*`)
		g := h.graph(`
dnf_package "test" {
  name = "tend-test"
}`)
		var waits []string
		var release string
		var releaseErr error
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
			if e.Kind == "log" && strings.HasPrefix(e.Message, "waiting: ") {
				if waits = append(waits, e.Message); len(waits) == 1 {
					release, releaseErr = h.try("touch /tmp/tend-test-slow.release")
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		if releaseErr != nil {
			t.Fatalf("release: %v: %s", releaseErr, release)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged after apply: %+v", again)
		}
		want := "already locked by"
		if h.sh("readlink -f /usr/bin/dnf") == "/usr/bin/dnf5\n" {
			want = "the system repository is locked by"
		}
		if len(waits) != 1 || !strings.Contains(waits[0], want) {
			t.Fatalf("waits: %q, want one with %q", waits, want)
		}
		if got := h.sh("rpm -q --qf '%{INSTALLTIME} ' tend-test-slow tend-test"); func() bool {
			f := strings.Fields(got)
			return len(f) != 2 || f[1] < f[0]
		}() {
			t.Fatalf("install times of tend-test-slow and tend-test: %q", got)
		}
	})
}

func TestDnfPackageNeedsRHEL(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		planFails(t, h, `
dnf_package "test" {
  name = "tend-test"
}`, []string{"dnf_package works only on the rhel family, and this host is ", `guard it with when = host.os.family == "rhel"`})
	})
}
