package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
)

// aptWait defines w, which runs an apt or dpkg command, again every 5
// seconds for up to 10 minutes while another process holds a lock it
// needs, as apt-daily does on a droplet, and prints its output. Commands
// made by hand go through it: apt-get waits for none of the package-list
// locks, apt-mark and dpkg for none at all.
const aptWait = `export DEBIAN_FRONTEND=noninteractive
w() { i=0; while ! out=$("$@" 2>&1); do
case $out in *"Could not get lock"*|*"lock was locked by"*) i=$((i+1)); if [ $i -lt 120 ]; then sleep 5; continue; fi;; esac
printf '%s\n' "$out"; return 1; done; printf '%s\n' "$out"; }
`

// dpkgStatus returns dpkg's ${db:Status-Abbrev} for pkg without the
// trailing space: selection, status and error flag, such as "hi" for
// installed and held; "" when dpkg does not know it.
func dpkgStatus(h *host, pkg string) string {
	out, _ := h.root("dpkg-query -W -f='${db:Status-Abbrev}' " + pkg).Output()
	return strings.TrimSpace(string(out))
}

// dpkgInstalled reports whether pkg is installed, whatever its selection.
func dpkgInstalled(h *host, pkg string) bool {
	s := dpkgStatus(h, pkg)
	return len(s) > 1 && s[1] == 'i'
}

// dpkgArch is dpkg's architecture of the host, the one apt takes an
// unqualified name for.
func dpkgArch(h *host) string {
	return strings.TrimSpace(h.sh("dpkg --print-architecture"))
}

// wantStatus fails the test unless pkg's status is want.
func wantStatus(t *testing.T, h *host, pkg, want string) {
	t.Helper()
	if got := dpkgStatus(h, pkg); got != want {
		t.Fatalf("%s: status %q, want %q", pkg, got, want)
	}
}

// wantDiff fails the test unless diff holds attr going from old to new.
func wantDiff(t *testing.T, diff []engine.FieldDiff, attr string, old, new any) {
	t.Helper()
	for _, d := range diff {
		if d.Attr == attr {
			if d.Old != old || d.New != new {
				t.Fatalf("%s: %v -> %v, want %v -> %v", attr, d.Old, d.New, old, new)
			}
			return
		}
	}
	t.Fatalf("no %s in %+v", attr, diff)
}

// debRepo makes a local apt repository, to install from by name, in a flat
// repository whose Packages index is written by hand (no dpkg-dev needed). Its
// packages are 1.0, Architecture all: tend-test; tend-test-needy, which depends
// on it; tend-test-mta-a and tend-test-mta-b, which provide tend-test-mta;
// tend-test-mailer, which depends on that; tend-test-badpost, whose postinst
// fails; tend-test-badpre, whose preinst fails; tend-test-app, which depends on
// that; tend-test-fan, which recommends tend-test-badpost; and tend-test-slow, whose postinst touches /tmp/tend-test-slow.started,
// then waits until /tmp/tend-test-slow.release exists, for 120 seconds at most.
// Its undo purges them and removes the repository.
func (h *host) debRepo() {
	h.t.Helper()
	h.fixture(`set -e
R=/var/tmp/tend-test-repo
rm -rf $R && mkdir -p $R/b
deb() {
	mkdir -p $R/b/$1/DEBIAN
	printf "Package: $1\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\n$2Description: test\n" > $R/b/$1/DEBIAN/control
	if [ -n "$3" ]; then printf '%s\n' '#!/bin/sh' "$4" > $R/b/$1/DEBIAN/$3; chmod 755 $R/b/$1/DEBIAN/$3; fi
	dpkg-deb -b $R/b/$1 $R/$1_1.0_all.deb >/dev/null
}
deb tend-test
deb tend-test-needy "Depends: tend-test\n"
deb tend-test-mta-a "Provides: tend-test-mta\n"
deb tend-test-mta-b "Provides: tend-test-mta\n"
deb tend-test-mailer "Depends: tend-test-mta\n"
deb tend-test-badpost "" postinst "exit 1"
deb tend-test-badpre "" preinst "exit 1"
deb tend-test-app "Depends: tend-test-badpre\n"
deb tend-test-fan "Recommends: tend-test-badpost\n"
deb tend-test-slow "" postinst 'touch /tmp/tend-test-slow.started; for i in $(seq 1200); do test ! -e /tmp/tend-test-slow.release || exit 0; sleep 0.1; done'
rm -rf $R/b
cd $R
for f in *.deb; do dpkg-deb -f $f; echo "Filename: ./$f"; echo "Size: $(stat -c %s $f)"; echo "SHA256: $(sha256sum $f | cut -d' ' -f1)"; echo; done > Packages
echo 'deb [trusted=yes] file:/var/tmp/tend-test-repo ./' > /etc/apt/sources.list.d/tend-test.list
`+aptWait+`w apt-get update -q >/dev/null`,
		aptWait+`p="tend-test-needy tend-test tend-test-mailer tend-test-mta-a tend-test-mta-b tend-test-fan tend-test-badpost tend-test-app tend-test-badpre tend-test-slow"
w apt-mark unhold $p >/dev/null; w dpkg --purge $p >/dev/null; rm -rf /tmp/tend-test-slow.* /var/tmp/tend-test-repo /etc/apt/sources.list.d/tend-test.list /var/lib/apt/lists/*tend-test-repo*`)
}

func TestAptPackageHold(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		// hello is on no image or droplet.
		cfg := func(hold string) string {
			return `
apt_package "hello" {
  name = "hello"
  hold = ` + hold + `
}`
		}
		if got := summary(h.apply(h.graph(cfg("true")))); got != "apt_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "hello", "hi")

		// Released by hand: drift on hold, held again by the next apply.
		h.sh(aptWait + "w apt-mark unhold hello")
		p := h.plan(h.graph(cfg("true")))
		if len(p.Drift) != 1 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		wantDiff(t, p.Drift[0].Diff, "hold", true, false)
		if got := summary(h.apply(h.graph(cfg("true")))); got != "apt_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "hello", "hi")

		// Released, then held again, by the config.
		if got := summary(h.apply(h.graph(cfg("false")))); got != "apt_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "hello", "ii")
		h.apply(h.graph(cfg("true")))
		wantStatus(t, h, "hello", "hi")

		// Removing it uninstalls it, held or not.
		h.apply(h.graph(""))
		if dpkgInstalled(h, "hello") {
			t.Fatalf("hello not removed: %s", dpkgStatus(h, "hello"))
		}
		if strings.Contains(h.sh("apt-mark showhold"), "hello") {
			t.Fatal("hello still on hold")
		}
	})
}

func TestAptPackageHoldAdopted(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture(aptWait+"w apt-mark hold sed", aptWait+"w apt-mark unhold sed gzip")
		p := h.apply(h.graph(`
apt_package "sed" {
  name = "sed"
}
apt_package "gzip" {
  name = "gzip"
  hold = true
}`))
		if got := summary(p); got != "apt_package.sed:create(adopt) apt_package.gzip:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantDiff(t, p.Changes[0].Diff, "hold", true, false)
		wantDiff(t, p.Changes[1].Diff, "hold", false, true)
		wantStatus(t, h, "sed", "ii")
		wantStatus(t, h, "gzip", "hi")
	})
}

// TestAptPackageAdopted removes a held package that was there before tend:
// that needs a decision; forget leaves it, held, and delete uninstalls it.
func TestAptPackageAdopted(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.fixture(aptWait+"w apt-get install -y -q tend-test >/dev/null && w apt-mark hold tend-test", "")
		g := h.graph(`
apt_package "t" {
  name = "tend-test"
  hold = true
}`)
		adopt := func() {
			t.Helper()
			if got := summary(h.apply(g)); got != "apt_package.t:create(adopt)" {
				t.Fatalf("got %s", got)
			}
		}
		adopt()
		h.undecided(h.graph(""), "apt_package.t")
		wantStatus(t, h, "tend-test", "hi")
		h.apply(h.graph(removed("apt_package.t", "forget")))
		wantStatus(t, h, "tend-test", "hi")

		adopt()
		h.apply(h.graph(removed("apt_package.t", "delete")))
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}
	})
}

// aptAuto returns those of the test packages that apt has as installed
// automatically, which apt autoremove removes once nothing needs them.
func aptAuto(h *host) string {
	h.t.Helper()
	return strings.Join(strings.Fields(h.sh("apt-mark showauto 'tend-test*'")), " ")
}

// TestAptPackageAdoptedDependency adopts packages that apt installed for
// another one, in the same apply or by hand before it: autoremove leaves them
// from then on, as the config wants them. That stays so for one tend forgets,
// and a removal that would take it along asks first.
func TestAptPackageAdoptedDependency(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		const base = `
apt_package "base" {
  name       = "tend-test"
  depends_on = [apt_package.needy]
}`
		const needy = `
apt_package "needy" {
  name = "tend-test-needy"
}`
		const alone = `
apt_package "base" {
  name = "tend-test"
}`
		// autoremoved is what autoremove would remove of the test packages.
		autoremoved := func() string {
			t.Helper()
			out := h.sh(aptWait + "w apt-get -s autoremove")
			var pkgs []string
			for line := range strings.Lines(out) {
				if f := strings.Fields(line); len(f) > 1 && f[0] == "Remv" && strings.HasPrefix(f[1], "tend-test") {
					pkgs = append(pkgs, f[1])
				}
			}
			return strings.Join(pkgs, " ")
		}
		stays := func(pkg string) {
			t.Helper()
			if got := autoremoved(); got != "" {
				t.Fatalf("autoremove removes %s", got)
			}
			if got := aptAuto(h); got != "" {
				t.Fatalf("installed automatically: %s", got)
			}
			wantStatus(t, h, pkg, "ii")
		}

		// needy brings base in the apply that makes both.
		if got := summary(h.apply(h.graph(needy + base))); got != "apt_package.needy:create apt_package.base:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(alone))
		if dpkgInstalled(h, "tend-test-needy") {
			t.Fatalf("tend-test-needy not removed: %s", dpkgStatus(h, "tend-test-needy"))
		}
		stays("tend-test")
		h.apply(h.graph(""))

		// Someone installed needy before tend, at first with an older base:
		// apt-get install leaves the mark of a package it upgrades.
		const old = "/var/tmp/tend-test-old"
		h.fixture("set -e; mkdir -p "+old+"; dpkg-deb -R /var/tmp/tend-test-repo/tend-test_1.0_all.deb "+old+`/p
sed -i 's/^Version: .*/Version: 0.9/' `+old+"/p/DEBIAN/control; dpkg-deb -b "+old+"/p "+old+"/old.deb >/dev/null", "rm -rf "+old)
		const installNeedy = "w apt-get install -y -q tend-test-needy >/dev/null"
		for _, tc := range []struct{ before, version string }{
			{installNeedy, ""},
			{"w dpkg -i " + old + "/old.deb >/dev/null; " + installNeedy + "; w apt-mark auto tend-test", "\n  version = \"1.0\""},
		} {
			h.sh(aptWait + tc.before)
			if got := aptAuto(h); got != "tend-test" {
				t.Fatalf("installed automatically: %q", got)
			}
			if got := summary(h.apply(h.graph(strings.Replace(alone, "\n}", tc.version+"\n}", 1)))); got != "apt_package.base:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			if got := h.sh("dpkg-query -W -f='${Version}' tend-test"); got != "1.0" {
				t.Fatalf("version %s", got)
			}
			h.sh(aptWait + "w apt-get remove -y -q tend-test-needy")
			stays("tend-test")
			h.apply(h.graph(removed("apt_package.base", "delete")))
		}

		// Forgotten, needy is still not for autoremove, nor for the removal
		// of base to take along unasked.
		h.apply(h.graph(alone))
		h.sh(aptWait + installNeedy + "; w apt-mark auto tend-test-needy")
		if got := summary(h.apply(h.graph(alone + needy))); got != "apt_package.needy:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(alone + removed("apt_package.needy", "forget")))
		stays("tend-test-needy")
		p := h.undecided(h.graph(""), "apt_package.base")
		if got := p.Problems[0].Message; !strings.HasPrefix(got, "removing it also removes tend-test-needy, which is marked as installed by hand.") {
			t.Fatalf("message: %s", got)
		}
	})
}

// TestAptPackageAdoptedDuringInstall adopts a package while an apt-get that has
// read the marks has yet to run dpkg, as while it downloads. It writes the marks
// it read, so tend waits for it.
func TestAptPackageAdoptedDuringInstall(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.sh(aptWait + "w apt-get install -y -q tend-test-needy")
		if got := aptAuto(h); got != "tend-test" {
			t.Fatalf("installed automatically: %q", got)
		}
		g := h.graph(`
apt_package "base" {
  name = "tend-test"
}`)
		p := h.plan(g)
		const release = "touch /tmp/tend-test-apt.release"
		h.fixture(`rm -f /tmp/tend-test-apt.*
nohup apt-get install -y -q tend-test-mta-a -o DPkg::Lock::Timeout=600 -o DPkg::Pre-Invoke::='touch /tmp/tend-test-apt.started
for i in $(seq 1200); do test ! -e /tmp/tend-test-apt.release || exit 0; sleep 0.1; done' >/tmp/tend-test-apt.log 2>&1 &
for i in $(seq 6000); do test -e /tmp/tend-test-apt.started && exit; sleep 0.1; done; cat /tmp/tend-test-apt.log; exit 1`,
			release+"; "+aptWait+"w dpkg --configure --pending; rm -f /tmp/tend-test-apt.*")
		var logs []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "log" {
				logs = append(logs, e.Message)
				if strings.HasPrefix(e.Message, "waiting: ") {
					h.root(release).Run()
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		h.sh(release + `
for i in $(seq 600); do dpkg-query -W -f='${db:Status-Abbrev}' tend-test-mta-a 2>/dev/null | grep -q ii && exit; sleep 0.1; done; cat /tmp/tend-test-apt.log; exit 1`)
		if got := aptAuto(h); got != "" {
			t.Errorf("installed automatically: %s; logs %q", got, logs)
		}
		if len(logs) == 0 || !strings.HasPrefix(logs[0], "waiting: dpkg's frontend lock is held by apt-get (pid ") {
			t.Errorf("logs %q", logs)
		}
	})
}

func TestAptPackageHoldVersion(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const dir = "/var/tmp/tend-test-hold"
		h.fixture(`set -e; for v in 1.0 2.0; do mkdir -p `+dir+`/$v/DEBIAN
printf 'Package: tend-test\nVersion: %s\nArchitecture: all\nMaintainer: tend\nDescription: test\n' $v > `+dir+`/$v/DEBIAN/control
dpkg-deb -b `+dir+`/$v `+dir+`/tend-test_$v.deb >/dev/null; done`,
			aptWait+"w apt-mark unhold tend-test >/dev/null; w dpkg --purge tend-test >/dev/null; rm -rf "+dir)
		cfg := func(v string) string {
			return `
apt_package "t" {
  name    = "tend-test"
  deb     = "` + dir + `/tend-test_` + v + `.deb"
  version = "` + v + `"
  hold    = true
}`
		}
		version := func() string { return h.sh("dpkg-query -W -f='${Version}' tend-test") }
		if got := summary(h.apply(h.graph(cfg("1.0")))); got != "apt_package.t:create" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test", "hi")
		if v := version(); v != "1.0" {
			t.Fatalf("version %s", v)
		}

		// A new version: tend lifts the hold to install it, then holds it.
		if got := summary(h.apply(h.graph(cfg("2.0")))); got != "apt_package.t:update" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test", "hi")
		if v := version(); v != "2.0" {
			t.Fatalf("version %s", v)
		}

		// Downgraded by hand over the hold, which apt-get then drops: drift
		// on version and hold, and the apply puts both back.
		h.sh(aptWait + "w apt-get install -y -q --allow-downgrades --allow-change-held-packages " + dir + "/tend-test_1.0.deb")
		p := h.plan(h.graph(cfg("2.0")))
		if len(p.Drift) != 1 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		wantDiff(t, p.Drift[0].Diff, "version", "2.0", "1.0")
		wantDiff(t, p.Drift[0].Diff, "hold", true, false)
		h.apply(h.graph(cfg("2.0")))
		wantStatus(t, h, "tend-test", "hi")
		if v := version(); v != "2.0" {
			t.Fatalf("version %s", v)
		}

		h.apply(h.graph(""))
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}
	})
}

func TestAptPackageInstallsOverHold(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		// A hold on a package that is not installed keeps apt-get from
		// installing it.
		h.fixture(aptWait+"w apt-get update -q >/dev/null && w apt-mark hold hello", aptWait+"w apt-mark unhold hello")
		wantStatus(t, h, "hello", "hn")
		if got := summary(h.apply(h.graph(`
apt_package "hello" {
  name = "hello"
}`))); got != "apt_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "hello", "ii")

		h.apply(h.graph(""))
		if dpkgInstalled(h, "hello") {
			t.Fatalf("hello not removed: %s", dpkgStatus(h, "hello"))
		}
	})
}

func TestAptPackageAbsent(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.fixture(aptWait+"w apt-get install -y -q tend-test >/dev/null && w apt-mark hold tend-test", "")
		g := h.graph(`
apt_package "tend_test" {
  name   = "tend-test"
  absent = true
}`)
		if got := summary(h.apply(g)); got != "apt_package.tend_test:create" {
			t.Fatalf("got %s", got)
		}
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}

		// Installed again by hand: drift on absent, removed again.
		h.sh(aptWait + "w apt-get install -y -q tend-test")
		p := h.plan(g)
		if len(p.Drift) != 1 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		wantDiff(t, p.Drift[0].Diff, "absent", true, nil)
		if got := summary(h.apply(g)); got != "apt_package.tend_test:update" {
			t.Fatalf("got %s", got)
		}
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}

		// Brought back by a package that depends on it: the apply fails,
		// removing nothing.
		h.sh(aptWait + "w apt-get install -y -q tend-test-needy")
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), "tend-test is needed by tend-test-needy: remove those too, or drop absent") {
			t.Fatalf("err = %v", err)
		}
		wantStatus(t, h, "tend-test", "ii")
		wantStatus(t, h, "tend-test-needy", "ii")
		h.sh(aptWait + "w apt-get remove -y -q tend-test-needy")
		h.apply(g)
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}

		// Removing the resource needs no decision, and leaves it off.
		h.apply(h.graph(""))
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test installed: %s", dpkgStatus(h, "tend-test"))
		}
	})
}

// TestAptPackageAbsentPair keeps two packages absent that a person installed
// and that depend on each other, one of them held: they go together,
// whichever comes first.
func TestAptPackageAbsentPair(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const dir = "/var/tmp/tend-test-pair"
		h.fixture(`set -e; mkdir -p `+dir+`/a/DEBIAN `+dir+`/b/DEBIAN
printf 'Package: tend-test-pair-a\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDepends: tend-test-pair-b\nDescription: test\n' > `+dir+`/a/DEBIAN/control
printf 'Package: tend-test-pair-b\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDepends: tend-test-pair-a\nDescription: test\n' > `+dir+`/b/DEBIAN/control
dpkg-deb -b `+dir+`/a `+dir+`/a.deb >/dev/null; dpkg-deb -b `+dir+`/b `+dir+`/b.deb >/dev/null`,
			aptWait+"w apt-mark unhold tend-test-pair-a tend-test-pair-b >/dev/null; w dpkg --purge tend-test-pair-a tend-test-pair-b >/dev/null; rm -rf "+dir)
		const a = "apt_package \"a\" {\n  name   = \"tend-test-pair-a\"\n  absent = true\n}\n"
		const b = "apt_package \"b\" {\n  name   = \"tend-test-pair-b\"\n  absent = true\n}\n"
		for _, src := range []string{a + b, b + a} {
			h.sh(aptWait + "w dpkg -i " + dir + "/a.deb " + dir + "/b.deb >/dev/null; w apt-mark hold tend-test-pair-b")
			h.apply(h.graph(src))
			if dpkgInstalled(h, "tend-test-pair-a") || dpkgInstalled(h, "tend-test-pair-b") {
				t.Fatalf("a %q, b %q", dpkgStatus(h, "tend-test-pair-a"), dpkgStatus(h, "tend-test-pair-b"))
			}
		}
	})
}

// TestAptPackageAbsentFailsLeavingNothing makes absent remove a held
// package whose removal script fails: apt-get remove fails after tend lifted
// the hold, which comes back, and nothing is recorded.
func TestAptPackageAbsentFailsLeavingNothing(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const dir = "/var/tmp/tend-test-stuck"
		h.fixture(`set -e; mkdir -p `+dir+`/p/DEBIAN
printf 'Package: tend-test-stuck\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDescription: test\n' > `+dir+`/p/DEBIAN/control
printf '#!/bin/sh\n[ -e `+dir+`/fail ] && exit 1\nexit 0\n' > `+dir+`/p/DEBIAN/prerm
chmod 755 `+dir+`/p/DEBIAN/prerm
dpkg-deb -b `+dir+`/p `+dir+`/tend-test-stuck_1.0.deb >/dev/null
`+aptWait+`w dpkg -i `+dir+`/tend-test-stuck_1.0.deb >/dev/null; w apt-mark hold tend-test-stuck; touch `+dir+`/fail`,
			"rm -f "+dir+"/fail; "+aptWait+"w apt-mark unhold tend-test-stuck >/dev/null; w dpkg --purge tend-test-stuck >/dev/null; rm -rf "+dir)
		g := h.graph(`
apt_package "stuck" {
  name   = "tend-test-stuck"
  absent = true
}`)
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), "Sub-process /usr/bin/dpkg returned an error code") {
			t.Fatalf("err = %v", err)
		}
		wantStatus(t, h, "tend-test-stuck", "hi")
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("recorded: %s", summary(p))
		}
	})
}

// TestAptPackageHoldWaitsForDpkgLock holds dpkg's frontend lock, which
// apt-mark does not wait for: its dpkg --set-selections fails at once.
func TestAptPackageHoldWaitsForDpkgLock(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		g := h.graph(`
apt_package "sed" {
  name = "sed"
  hold = true
}`)
		p := h.plan(g)
		// Held for 5 seconds from now, as dpkg holds it: an fcntl write
		// lock. /tmp/tend-locked says it is held.
		h.fixture(`rm -f /tmp/tend-locked; nohup perl -MFcntl -e '
open(my $f, ">>", "/var/lib/dpkg/lock-frontend") or die; my $l = pack("ssx4qqix4", F_WRLCK, 0, 0, 0, 0); fcntl($f, F_SETLK, $l) or die "lock: $!";
open(my $m, ">", "/tmp/tend-locked"); close($m); sleep 5;' >/tmp/tend-lock.log 2>&1 &
for i in $(seq 50); do test -e /tmp/tend-locked && exit; sleep 0.1; done; cat /tmp/tend-lock.log; exit 1`,
			"pkill -f 'perl -[M]Fcntl'; rm -f /tmp/tend-locked /tmp/tend-lock.log; "+aptWait+"w apt-mark unhold sed")
		var waits []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "log" && strings.HasPrefix(e.Message, "waiting: ") {
				waits = append(waits, e.Message)
			}
		}); err != nil {
			t.Fatal(err)
		}
		// One line per holder: on a droplet, apt-daily may hold it too.
		held := 0
		for _, w := range waits {
			if strings.HasPrefix(w, "waiting: dpkg: error: dpkg frontend lock was locked by ") {
				held++
			}
		}
		if held == 0 || !h.shared && len(waits) != 1 {
			t.Fatalf("waits: %q", waits)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged after apply: %+v", again)
		}
		wantStatus(t, h, "sed", "hi")
	})
}

// TestAptPackageNameIsNoPattern names a package that does not exist, with
// a "." that apt reads as any character in a name no package has: apt
// would take it for tend-test-needy, from the local repository, install
// it and hold it. tend gives apt only names it reads as they are, so the
// apply fails, changing nothing.
func TestAptPackageNameIsNoPattern(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		g := h.graph(`
apt_package "x" {
  name = "tend-test.needy"
  hold = true
}`)
		p := h.plan(g)
		if got := summary(p); got != "apt_package.x:create" {
			t.Fatalf("got %s", got)
		}
		_, err := h.target.Apply(context.Background(), g, p, nil)
		if err == nil || !strings.Contains(err.Error(), "unable to locate package tend-test.needy") {
			t.Fatalf("err = %v", err)
		}
		wantStatus(t, h, "tend-test-needy", "")
		wantStatus(t, h, "tend-test", "")
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("recorded: %s", summary(p))
		}
	})
}

// TestAptPackageNameTrailingMinus names "hello-", which no package is:
// apt-get install reads its "-" as the remove modifier, and would remove
// hello. The apply fails, and hello stays.
func TestAptPackageNameTrailingMinus(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture(aptWait+"w apt-get update -q >/dev/null && w apt-get install -y -q hello >/dev/null",
			aptWait+"w apt-get remove -y -q hello >/dev/null")
		g := h.graph(`
apt_package "x" {
  name = "hello-"
}`)
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), "unable to locate package hello-") {
			t.Fatalf("err = %v", err)
		}
		wantStatus(t, h, "hello", "ii")
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("recorded: %s", summary(p))
		}
	})
}

// TestAptPackageForeignArchitectureOnly installs a package built only for
// i386, as Ubuntu's steam is: apt takes the unqualified name for it, and so
// does tend.
func TestAptPackageForeignArchitectureOnly(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if a := dpkgArch(h); a != "amd64" {
			t.Skipf("host is %s", a)
		}
		h.fixture(`set -e
R=/var/tmp/tend-test-fa
rm -rf $R && mkdir -p $R/b/DEBIAN
printf 'Package: tend-test-fa\nVersion: 1.0\nArchitecture: i386\nMaintainer: tend\nDescription: test\n' > $R/b/DEBIAN/control
dpkg-deb -b $R/b $R/tend-test-fa_1.0_i386.deb >/dev/null
rm -rf $R/b; cd $R
for f in *.deb; do dpkg-deb -f $f; echo "Filename: ./$f"; echo "Size: $(stat -c %s $f)"; echo "SHA256: $(sha256sum $f | cut -d' ' -f1)"; echo; done > Packages
echo 'deb [trusted=yes] file:/var/tmp/tend-test-fa ./' > /etc/apt/sources.list.d/tend-test-fa.list
dpkg --add-architecture i386
`+aptWait+`w apt-get update -q >/dev/null`,
			aptWait+"w apt-mark unhold tend-test-fa:i386 >/dev/null; w dpkg --purge tend-test-fa:i386 >/dev/null; rm -rf /var/tmp/tend-test-fa /etc/apt/sources.list.d/tend-test-fa.list /var/lib/apt/lists/*tend-test-fa*; dpkg --remove-architecture i386; w apt-get update -q >/dev/null")
		g := h.graph(`
apt_package "fa" {
  name = "tend-test-fa"
  hold = true
}`)
		if got := summary(h.apply(g)); got != "apt_package.fa:create" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test-fa:i386", "hi")

		// Released by hand: drift on hold, held again.
		h.sh(aptWait + "w apt-mark unhold tend-test-fa:i386")
		p := h.plan(g)
		if len(p.Drift) != 1 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		wantDiff(t, p.Drift[0].Diff, "hold", true, false)
		h.apply(g)
		wantStatus(t, h, "tend-test-fa:i386", "hi")

		h.apply(h.graph(""))
		if dpkgInstalled(h, "tend-test-fa:i386") {
			t.Fatalf("tend-test-fa not removed: %s", dpkgStatus(h, "tend-test-fa:i386"))
		}
	})
}

// TestAptPackageAbsentSwitched switches absent on for a package tend
// installed, and off again: tend installs it again, so removing the resource
// uninstalls it. One installed by hand while absent was on was not tend's:
// it is adopted when absent goes off.
func TestAptPackageAbsentSwitched(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		cfg := func(absent string) string {
			return `
apt_package "t" {
  name   = "tend-test"
  absent = ` + absent + `
}`
		}
		if got := summary(h.apply(h.graph(cfg("false")))); got != "apt_package.t:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(cfg("true")))); got != "apt_package.t:update" {
			t.Fatalf("got %s", got)
		}
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}
		if got := summary(h.apply(h.graph(cfg("false")))); got != "apt_package.t:update" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test", "ii")
		h.apply(h.graph(""))
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}

		h.apply(h.graph(cfg("true")))
		h.sh(aptWait + "w apt-get install -y -q tend-test")
		h.apply(h.graph(cfg("false")))
		h.undecided(h.graph(""), "apt_package.t")
		wantStatus(t, h, "tend-test", "ii")
	})
}

// TestAptPackageRemovalKeepsManagedDependent removes the resource of a
// package that another resource's package depends on: apt-get remove would
// take that one along, so tend keeps the package, saying why, without the
// hold it had for its resource.
func TestAptPackageRemovalKeepsManagedDependent(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.apply(h.graph(`
apt_package "base" {
  name = "tend-test"
  hold = true
}
apt_package "needy" {
  name       = "tend-test-needy"
  depends_on = [apt_package.base]
}`))
		wantStatus(t, h, "tend-test", "hi")
		wantStatus(t, h, "tend-test-needy", "ii")
		g := h.graph(`
apt_package "needy" {
  name = "tend-test-needy"
}`)
		p := h.plan(g)
		if got := summary(p); got != "apt_package.base:delete" {
			t.Fatalf("got %s", got)
		}
		var logs []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "log" {
				logs = append(logs, e.Message)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(logs, "keeping tend-test: tend-test-needy needs it") {
			t.Fatalf("logs: %q", logs)
		}
		wantStatus(t, h, "tend-test", "ii")
		wantStatus(t, h, "tend-test-needy", "ii")
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged: %s %+v", summary(again), again.Drift)
		}

		// Removing the last one removes only what tend still manages.
		h.apply(h.graph(""))
		if dpkgInstalled(h, "tend-test-needy") {
			t.Fatalf("tend-test-needy not removed: %s", dpkgStatus(h, "tend-test-needy"))
		}
		wantStatus(t, h, "tend-test", "ii")
	})
}

// TestAptPackageRemovalOfHeldGroup removes held packages that need each
// other, the needed one first: records go in the reverse order of their
// creation, and the needy one, made first, brought the other in. apt takes no
// held package along, so that one goes last.
func TestAptPackageRemovalOfHeldGroup(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		cfg := func(needy string) string {
			return `
apt_package "group" {
  for_each = [` + needy + `"tend-test"]
  name     = each.value
  hold     = true
}`
		}
		h.apply(h.graph(cfg(`"tend-test-needy", `)))
		wantStatus(t, h, "tend-test", "hi")
		wantStatus(t, h, "tend-test-needy", "hi")
		if got := summary(h.apply(h.graph(""))); got != `apt_package.group["tend-test"]:delete apt_package.group["tend-test-needy"]:delete` {
			t.Fatalf("got %s", got)
		}
		if dpkgInstalled(h, "tend-test") || dpkgInstalled(h, "tend-test-needy") {
			t.Fatalf("not removed: tend-test %q, tend-test-needy %q", dpkgStatus(h, "tend-test"), dpkgStatus(h, "tend-test-needy"))
		}

		// A person's hold on the needy one keeps both, and asks for no
		// decision, though it was installed by hand.
		h.apply(h.graph(cfg("")))
		h.sh(aptWait + "w apt-get install -y -q tend-test-needy >/dev/null && w apt-mark hold tend-test-needy")
		if p := h.apply(h.graph("")); len(p.Changes) != 1 || p.Changes[0].Takes != nil {
			t.Fatalf("got %+v", p.Changes)
		}
		wantStatus(t, h, "tend-test", "ii")
		wantStatus(t, h, "tend-test-needy", "hi")

		// absent says who needs it, held or not.
		g := h.graph("apt_package \"t\" {\n  name   = \"tend-test\"\n  absent = true\n}")
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "tend-test is needed by tend-test-needy: remove those too, or drop absent") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestAptPackageRemovalKeepsForgottenDependent removes the resources of a
// package and of a held one that depends on it, which is forgotten: it stays,
// so the package it needs does too.
func TestAptPackageRemovalKeepsForgottenDependent(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.apply(h.graph(`
apt_package "base" {
  name = "tend-test"
}
apt_package "needy" {
  name       = "tend-test-needy"
  hold       = true
  depends_on = [apt_package.base]
}`))
		p := h.apply(h.graph(removed("apt_package.needy", "forget")))
		if got := summary(p); got != "apt_package.needy:forget apt_package.base:delete" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test", "ii")
		wantStatus(t, h, "tend-test-needy", "hi")
	})
}

// TestAptPackageRemovalTakesDependents removes a package that another
// depends on. One that a person installed makes the plan fail, until the
// config forgets the first or keeps the other absent; one that apt installed
// as a dependency goes along, and the plan says so. Two that leave the
// config together both go.
func TestAptPackageRemovalTakesDependents(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		const base = `
apt_package "base" {
  name = "tend-test"
}`
		const needy = `
apt_package "needy" {
  name = "tend-test-needy"
}`
		const install = aptWait + "w apt-get install -y -q tend-test-needy >/dev/null"
		status := func(want string) {
			t.Helper()
			wantStatus(t, h, "tend-test", want)
			wantStatus(t, h, "tend-test-needy", want)
		}
		gone := func(how string) {
			t.Helper()
			if dpkgInstalled(h, "tend-test") || dpkgInstalled(h, "tend-test-needy") {
				t.Fatalf("%s: tend-test %q, tend-test-needy %q", how, dpkgStatus(h, "tend-test"), dpkgStatus(h, "tend-test-needy"))
			}
		}
		h.apply(h.graph(base))
		h.sh(install)
		p := h.undecided(h.graph(""), "apt_package.base")
		if got, want := p.Problems[0].Message, `removing it also removes tend-test-needy, which is marked as installed by hand. To let it go too, add
  apt_package "tend-test-needy" {
    name   = "tend-test-needy"
    absent = true
  }
To leave tend-test on the host instead, set
  removed {
    from      = apt_package.base
    on_remove = "forget"
  }`; got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
		status("ii")
		h.apply(h.graph(removed("apt_package.base", "forget")))
		status("ii")

		// Adopted, and removed with the other one kept absent.
		h.apply(h.graph(base))
		h.undecided(h.graph(removed("apt_package.base", "delete")), "apt_package.base")
		p = h.apply(h.graph(removed("apt_package.base", "delete") + strings.Replace(needy, "\n}", "\n  absent = true\n}", 1)))
		if got := summary(p); got != "apt_package.base:delete apt_package.needy:create" || p.Changes[0].Takes != nil {
			t.Fatalf("got %s, %+v", got, p.Changes)
		}
		gone("kept absent")

		h.apply(h.graph(base))
		h.sh(install + "; w apt-mark auto tend-test-needy")
		p = h.apply(h.graph(""))
		if got := summary(p); got != "apt_package.base:delete" || !slices.Equal(p.Changes[0].Takes, []string{"tend-test-needy"}) {
			t.Fatalf("got %s, %+v", got, p.Changes)
		}
		gone("a dependency")

		for _, src := range []string{base + needy, needy + base} {
			h.apply(h.graph(src))
			for _, ch := range h.apply(h.graph("")).Changes {
				if ch.Takes != nil {
					t.Fatalf("%s takes %q", ch.Address, ch.Takes)
				}
			}
			gone(src)
		}
	})
}

// TestAptPackageRemovalFailsHalfway makes a package's removal script fail
// after its files are gone, which leaves it half installed: neither the
// removal nor absent takes that for done, and the next apply finishes it.
func TestAptPackageRemovalFailsHalfway(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const dir = "/var/tmp/tend-test-half"
		h.fixture(`set -e; mkdir -p `+dir+`/p/DEBIAN
printf 'Package: tend-test-half\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDescription: test\n' > `+dir+`/p/DEBIAN/control
printf '#!/bin/sh\n[ -e `+dir+`/fail ] && exit 1\nexit 0\n' > `+dir+`/p/DEBIAN/postrm
chmod 755 `+dir+`/p/DEBIAN/postrm
dpkg-deb -b `+dir+`/p `+dir+`/tend-test-half_1.0.deb >/dev/null`,
			"rm -f "+dir+"/fail; "+aptWait+"w apt-mark unhold tend-test-half >/dev/null; w dpkg --purge tend-test-half >/dev/null; rm -rf "+dir)
		fails := func(src string) {
			t.Helper()
			h.sh("touch " + dir + "/fail")
			for range 2 {
				g := h.graph(src)
				if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "Sub-process /usr/bin/dpkg returned an error code") {
					t.Fatalf("status %q, err = %v", dpkgStatus(h, "tend-test-half"), err)
				}
			}
			h.sh("rm " + dir + "/fail")
			h.apply(h.graph(src))
			if s := dpkgStatus(h, "tend-test-half"); s != "" && s != "rc" {
				t.Fatalf("status %q", s)
			}
		}
		h.apply(h.graph(`
apt_package "half" {
  name = "tend-test-half"
  deb  = "` + dir + `/tend-test-half_1.0.deb"
  hold = true
}`))
		fails("")
		h.sh(aptWait + "w dpkg -i " + dir + "/tend-test-half_1.0.deb")
		fails("apt_package \"half\" {\n  name   = \"tend-test-half\"\n  absent = true\n}")
	})
}

// TestAptPackageReplaced changes the name of a resource to that of the
// package its old one brought in: on_remove says whether the old one goes.
func TestAptPackageReplaced(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		for _, onRemove := range []string{"delete", "forget"} {
			cfg := func(name string) string {
				return `
apt_package "t" {
  name = "` + name + `"
  lifecycle {
    on_remove = "` + onRemove + `"
  }
}`
			}
			h.apply(h.graph(cfg("tend-test-needy")))
			if got := summary(h.apply(h.graph(cfg("tend-test")))); got != "apt_package.t:replace(adopt)" {
				t.Fatalf("got %s", got)
			}
			wantStatus(t, h, "tend-test", "ii")
			if got := dpkgInstalled(h, "tend-test-needy"); got != (onRemove == "forget") {
				t.Fatalf("on_remove %s: tend-test-needy %q", onRemove, dpkgStatus(h, "tend-test-needy"))
			}
			h.apply(h.graph(""))
			if got := dpkgInstalled(h, "tend-test"); got != (onRemove == "forget") {
				t.Fatalf("on_remove %s: tend-test %q", onRemove, dpkgStatus(h, "tend-test"))
			}
		}
	})
}

// TestAptPackageHostArchitectureQualifier names the Architecture: all
// tend-test with the host's architecture, as "tend-test:amd64", which apt
// takes for it and dpkg-query matches only as "tend-test:all". tend reads it
// as installed: it adopts, holds and uninstalls it, and keeps it absent.
func TestAptPackageHostArchitectureQualifier(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.fixture(aptWait+"w apt-get install -y -q tend-test >/dev/null", "")
		cfg := func(attr string) string {
			return `
apt_package "t" {
  name = "tend-test:` + dpkgArch(h) + `"
  ` + attr + `
}`
		}
		if got := summary(h.apply(h.graph(cfg("hold = true")))); got != "apt_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test", "hi")
		h.apply(h.graph(removed("apt_package.t", "delete")))
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}

		h.sh(aptWait + "w apt-get install -y -q tend-test")
		if got := summary(h.apply(h.graph(cfg("absent = true")))); got != "apt_package.t:create" {
			t.Fatalf("got %s", got)
		}
		if dpkgInstalled(h, "tend-test") {
			t.Fatalf("tend-test not removed: %s", dpkgStatus(h, "tend-test"))
		}
	})
}

// TestAptPackageRenameToHostArchitecture renames "hello" to "hello:<the
// host's architecture>", the same package, and so the same resource: the
// plan is empty, and hello stays installed until the resource goes.
func TestAptPackageRenameToHostArchitecture(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture("true", aptWait+"w apt-get remove -y -q hello >/dev/null")
		h.apply(h.graph(`
apt_package "h" {
  name = "hello"
}`))
		wantStatus(t, h, "hello", "ii")
		g := h.graph(`
apt_package "h" {
  name = "hello:` + dpkgArch(h) + `"
}`)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("renamed: %s %+v", summary(p), p.Drift)
		}
		h.apply(g)
		wantStatus(t, h, "hello", "ii")
		h.apply(h.graph(""))
		if dpkgInstalled(h, "hello") {
			t.Fatalf("hello not removed: %s", dpkgStatus(h, "hello"))
		}
	})
}

// TestAptPackageOnePackageTwoNames manages hello as "hello" and as
// "hello:<the host's architecture>", with different holds, which would
// rewrite each other on every apply: the plan fails, changing nothing.
func TestAptPackageOnePackageTwoNames(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		g := h.graph(`
apt_package "a" {
  name = "hello"
}
apt_package "b" {
  name = "hello:` + dpkgArch(h) + `"
  hold = true
}`)
		_, err := h.target.Plan(context.Background(), g)
		if want := `apt_package.a and apt_package.b both manage apt_package "hello": keep one`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if dpkgInstalled(h, "hello") {
			t.Fatalf("hello installed: %s", dpkgStatus(h, "hello"))
		}
	})
}

// TestAptPackageKeepsChangedConffile changes the pinned version of a held
// package whose configuration file was changed by hand, which the new
// version changes too: dpkg would ask what to do, and fail with no one to
// answer. tend has it keep the changed file, as Ansible and pyinfra do.
func TestAptPackageKeepsChangedConffile(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const dir = "/var/tmp/tend-test-conf"
		h.fixture(`set -e; for v in 1.0 2.0; do mkdir -p `+dir+`/$v/DEBIAN `+dir+`/$v/etc
printf 'Package: tend-test-conf\nVersion: %s\nArchitecture: all\nMaintainer: tend\nDescription: test\n' $v > `+dir+`/$v/DEBIAN/control
echo /etc/tend-test-conf.conf > `+dir+`/$v/DEBIAN/conffiles; echo "v=$v" > `+dir+`/$v/etc/tend-test-conf.conf
dpkg-deb -b `+dir+`/$v `+dir+`/tend-test-conf_$v.deb >/dev/null; done`,
			aptWait+"w apt-mark unhold tend-test-conf >/dev/null; w dpkg --purge tend-test-conf >/dev/null; rm -rf "+dir+" /etc/tend-test-conf.conf")
		cfg := func(v string) string {
			return `
apt_package "t" {
  name    = "tend-test-conf"
  deb     = "` + dir + `/tend-test-conf_` + v + `.deb"
  version = "` + v + `"
  hold    = true
}`
		}
		h.apply(h.graph(cfg("1.0")))
		wantStatus(t, h, "tend-test-conf", "hi")
		h.sh("echo mine > /etc/tend-test-conf.conf")
		if got := summary(h.apply(h.graph(cfg("2.0")))); got != "apt_package.t:update" {
			t.Fatalf("got %s", got)
		}
		wantStatus(t, h, "tend-test-conf", "hi")
		if v := h.sh("dpkg-query -W -f='${Version}' tend-test-conf"); v != "2.0" {
			t.Fatalf("version %s", v)
		}
		if conf := h.sh("cat /etc/tend-test-conf.conf"); conf != "mine\n" {
			t.Fatalf("conffile: %q", conf)
		}
	})
}

// TestAptPackageRemovalTakesAbsentDependent removes the resource of a
// package tend installed, while the only resource naming a package that
// depends on it keeps that one absent: the dependent is no reason to keep
// it, and both go.
func TestAptPackageRemovalTakesAbsentDependent(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.apply(h.graph(`
apt_package "base" {
  name = "tend-test"
}`))
		h.sh(aptWait + "w apt-get install -y -q tend-test-needy >/dev/null")
		g := h.graph(`
apt_package "needy" {
  name   = "tend-test-needy"
  absent = true
}`)
		p := h.plan(g)
		if got := summary(p); got != "apt_package.base:delete apt_package.needy:create" {
			t.Fatalf("got %s", got)
		}
		var logs []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "log" {
				logs = append(logs, e.Message)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if dpkgInstalled(h, "tend-test") || dpkgInstalled(h, "tend-test-needy") {
			t.Fatalf("tend-test %q, tend-test-needy %q; logs %q", dpkgStatus(h, "tend-test"), dpkgStatus(h, "tend-test-needy"), logs)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged: %s %+v", summary(again), again.Drift)
		}
	})
}

// TestAptPackageAbsentForeignArchitecture keeps absent a Multi-Arch: same
// package offered for the host's architecture and i386, but installed, and
// held, for i386 only.
func TestAptPackageAbsentForeignArchitecture(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if a := dpkgArch(h); a != "amd64" {
			t.Skipf("host is %s", a)
		}
		h.fixture(`set -e
R=/var/tmp/tend-test-ma
rm -rf $R && mkdir -p $R
for a in amd64 i386; do mkdir -p $R/b/$a/DEBIAN
printf 'Package: tend-test-ma\nVersion: 1.0\nArchitecture: %s\nMulti-Arch: same\nMaintainer: tend\nDescription: test\n' $a > $R/b/$a/DEBIAN/control
dpkg-deb -b $R/b/$a $R/tend-test-ma_1.0_$a.deb >/dev/null; done
rm -rf $R/b; cd $R
for f in *.deb; do dpkg-deb -f $f; echo "Filename: ./$f"; echo "Size: $(stat -c %s $f)"; echo "SHA256: $(sha256sum $f | cut -d' ' -f1)"; echo; done > Packages
echo 'deb [trusted=yes] file:/var/tmp/tend-test-ma ./' > /etc/apt/sources.list.d/tend-test-ma.list
dpkg --add-architecture i386
`+aptWait+`w apt-get update -q >/dev/null; w apt-get install -y -q tend-test-ma:i386 >/dev/null`,
			aptWait+"w apt-mark unhold tend-test-ma:amd64 tend-test-ma:i386 >/dev/null; w dpkg --purge tend-test-ma:amd64 tend-test-ma:i386 >/dev/null; rm -rf /var/tmp/tend-test-ma /etc/apt/sources.list.d/tend-test-ma.list /var/lib/apt/lists/*tend-test-ma*; dpkg --remove-architecture i386; w apt-get update -q >/dev/null")
		h.sh(aptWait + "w apt-mark hold tend-test-ma:i386")
		if dpkgInstalled(h, "tend-test-ma:amd64") {
			t.Fatalf("fixture: tend-test-ma:amd64 is %q", dpkgStatus(h, "tend-test-ma:amd64"))
		}
		wantStatus(t, h, "tend-test-ma:i386", "hi")
		h.apply(h.graph(`
apt_package "ma" {
  name   = "tend-test-ma"
  absent = true
}`))
		if dpkgInstalled(h, "tend-test-ma:i386") {
			t.Fatalf("tend-test-ma:i386 not removed: %s", dpkgStatus(h, "tend-test-ma:i386"))
		}
	})
}
