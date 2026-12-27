package resources

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestAptLocked(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		// apt-get's own locks.
		{"E: Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)\n",
			"Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)"},
		{"Reading package lists...\nE: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 4242 (apt-get)\nE: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?",
			"Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 4242 (apt-get)"},
		// dpkg's, as apt-mark passes them on: dpkg 1.21 and 1.22.6, then
		// 1.22.22 and 1.23, for the frontend and the database lock.
		{"dpkg: error: dpkg frontend lock was locked by another process with pid 4242\nNote: removing the lock file is always wrong, and can end up damaging the\nlocked area and the entire system. See <https://wiki.debian.org/Teams/Dpkg/FAQ#db-lock>.\nE: Executing dpkg failed. Are you root?\n",
			"dpkg: error: dpkg frontend lock was locked by another process with pid 4242"},
		{"dpkg: error: dpkg database lock was locked by another process with pid 4242\n",
			"dpkg: error: dpkg database lock was locked by another process with pid 4242"},
		{"dpkg: error: dpkg frontend lock was locked by /usr/bin/perl process with pid 4242\nE: Executing dpkg failed. Are you root?",
			"dpkg: error: dpkg frontend lock was locked by /usr/bin/perl process with pid 4242"},
		{"dpkg: error: dpkg database lock was locked by /usr/bin/perl process with pid 4242",
			"dpkg: error: dpkg database lock was locked by /usr/bin/perl process with pid 4242"},
		// debconf's, for its config and passwords databases.
		{"debconf: DbDriver \"config\": /var/cache/debconf/config.dat is locked by another process: Resource temporarily unavailable\n",
			"debconf: DbDriver \"config\": /var/cache/debconf/config.dat is locked by another process: Resource temporarily unavailable"},
		{"debconf: DbDriver \"passwords\": /var/cache/debconf/passwords.dat is locked by another process: Resource temporarily unavailable",
			"debconf: DbDriver \"passwords\": /var/cache/debconf/passwords.dat is locked by another process: Resource temporarily unavailable"},
		// Failures that are no lock.
		{"E: Held packages were changed and -y was used without --allow-change-held-packages.\n", ""},
		{"E: Unable to locate package tend-nope\n", ""},
		{"dpkg: error: cannot access archive '/tmp/x.deb': No such file or directory\n", ""},
		{"debconf: unable to initialize frontend: Dialog\ndebconf: (TERM is not set, so the dialog frontend is not usable.)\n", ""},
		{"debconf: DbDriver \"config\": could not write /var/cache/debconf/config.dat-new: Permission denied\n", ""},
		{"", ""},
	} {
		if got := aptLocked(tc.out); got != tc.want {
			t.Errorf("aptLocked(%q)\n got %q\nwant %q", tc.out, got, tc.want)
		}
	}
}

func TestAptRun(t *testing.T) {
	shortBusyInterval(t, 10*time.Millisecond)
	var logs []string
	c := busyCtx(context.Background(), &logs)

	// The command gets DEBIAN_FRONTEND after its own Env, and the seconds
	// left of aptLockWait.
	var waits []int
	out, err := aptRun(c, func(wait int) resource.Command {
		waits = append(waits, wait)
		return resource.Command{Name: "sh", Args: []string{"-c", `printf '%s %s' "$DEBIAN_FRONTEND" "$X"`}, Env: []string{"X=y"}}
	})
	if err != nil || out != "noninteractive y" {
		t.Fatalf("out %q, err %v", out, err)
	}
	if len(waits) != 1 || waits[0] < int(aptLockWait.Seconds())-60 || waits[0] > int(aptLockWait.Seconds()) {
		t.Fatalf("waits %v", waits)
	}

	// A lock line makes it run again; the first try's line is logged.
	count := filepath.Join(t.TempDir(), "count")
	script := `n=$(cat "$1" 2>/dev/null || echo 0); echo $((n+1)) > "$1"
if [ "$n" -lt 2 ]; then echo "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)"; exit 100; fi
echo done`
	out, err = aptRun(c, func(int) resource.Command {
		return resource.Command{Name: "sh", Args: []string{"-c", script, "sh", count}}
	})
	if err != nil || out != "done\n" {
		t.Fatalf("out %q, err %v", out, err)
	}
	if n, _ := os.ReadFile(count); strings.TrimSpace(string(n)) != strconv.Itoa(3) {
		t.Fatalf("ran %s times", n)
	}
	if !reflect.DeepEqual(logs, []string{"waiting: Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)"}) {
		t.Fatalf("logs %q", logs)
	}

	// Any other failure returns at once, with its output.
	logs = nil
	out, err = aptRun(c, func(int) resource.Command {
		return resource.Command{Name: "sh", Args: []string{"-c", "echo 'E: Unable to locate package tend-nope'; exit 100"}}
	})
	if err == nil || out != "E: Unable to locate package tend-nope" || len(logs) != 0 {
		t.Fatalf("out %q, err %v, logs %q", out, err, logs)
	}
}

func TestAptPackageNormalize(t *testing.T) {
	for _, name := range []string{"hello", "g++", "python3.12", "libc6:i386", "linux-image-6.8.0-31-generic", "tend-test", "hello:hurd-i386", "anything:amd64"} {
		s := AptPackageSpec{Name: name}
		if err := s.Normalize(); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	if err := (&AptPackageSpec{Name: "hello", Absent: true}).Normalize(); err != nil {
		t.Errorf("absent alone: %v", err)
	}
	if err := (&AptPackageSpec{Name: "hello", Hold: true, Version: "2.10-3", Deb: "/tmp/hello.deb"}).Normalize(); err != nil {
		t.Errorf("hold with version and deb: %v", err)
	}
	for _, tc := range []struct {
		spec AptPackageSpec
		want string
	}{
		{AptPackageSpec{Name: ""}, "must be a package name as dpkg knows it"},
		{AptPackageSpec{Name: "h"}, "must be a package name"},
		{AptPackageSpec{Name: "Hello"}, "must be a package name"},
		{AptPackageSpec{Name: "hell*"}, "with no patterns"},
		{AptPackageSpec{Name: "hello?"}, "with no patterns"},
		{AptPackageSpec{Name: "[ab]c"}, "with no patterns"},
		{AptPackageSpec{Name: "nomad=1.9.7-1"}, "must be a package name"},
		{AptPackageSpec{Name: "nomad; rm -rf /"}, "must be a package name"},
		{AptPackageSpec{Name: "a b"}, "must be a package name"},
		{AptPackageSpec{Name: "/tmp/x.deb"}, "must be a package name"},
		{AptPackageSpec{Name: "-x"}, "must be a package name"},
		{AptPackageSpec{Name: "libc6:"}, "must be a package name"},
		{AptPackageSpec{Name: "libc6:i386:amd64"}, "must be a package name"},
		// apt reads these as the host's architecture or a pattern of them;
		// dpkg-query matches none of them as apt does.
		{AptPackageSpec{Name: "hello:any"}, `must be qualified with one architecture, such as "libc6:i386", not "any": leave the qualifier out for the host's`},
		{AptPackageSpec{Name: "hello:native"}, `not "native"`},
		{AptPackageSpec{Name: "hello:all"}, `not "all"`},
		{AptPackageSpec{Name: "hello:linux-any"}, `not "linux-any"`},
		{AptPackageSpec{Name: "hello:any-amd64"}, `not "any-amd64"`},
		{AptPackageSpec{Name: "hello:any", Absent: true}, `not "any"`},
		{AptPackageSpec{Name: "hello", Deb: "hello.deb"}, "deb:"},
		{AptPackageSpec{Name: "hello", Absent: true, Version: "1.0"}, "absent excludes version, deb and hold"},
		{AptPackageSpec{Name: "hello", Absent: true, Deb: "/tmp/hello.deb"}, "absent excludes version, deb and hold"},
		{AptPackageSpec{Name: "hello", Absent: true, Hold: true}, "absent excludes version, deb and hold"},
	} {
		err := tc.spec.Normalize()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err %v, want %q", tc.spec, err, tc.want)
		}
	}
}

func TestDpkgEntry(t *testing.T) {
	line := func(pkg, arch, status, version string) string {
		return pkg + "\t" + arch + "\t" + status + "\t" + version + "\n"
	}
	zlib := line("zlib1g:amd64", "amd64", "ii ", "1:1.3") + line("zlib1g:i386", "i386", "hi ", "1:1.3")
	for _, tc := range []struct {
		out, arch   string
		ok          bool
		pkg, status string
		installed   bool
		held        bool
	}{
		{line("hello", "amd64", "ii ", "2.10-3"), "amd64", true, "hello", "ii ", true, false},
		{line("hello", "amd64", "hi ", "2.10-3"), "amd64", true, "hello", "hi ", true, true},
		{line("hello", "amd64", "hn ", ""), "amd64", true, "hello", "hn ", false, true},
		{line("hello", "amd64", "rc ", "2.10-3"), "amd64", true, "hello", "rc ", false, false},
		{line("hello", "amd64", "ri ", "2.10-3"), "amd64", true, "hello", "ri ", true, false},
		{line("hello", "amd64", "iU ", "2.10-3"), "amd64", true, "hello", "iU ", false, false},
		{line("hello", "amd64", "hiR", "2.10-3"), "amd64", true, "hello", "hiR", true, true},
		{line("hello", "amd64", "un ", ""), "amd64", true, "hello", "un ", false, false},
		// Several architectures: the one asked for.
		{zlib, "amd64", true, "zlib1g:amd64", "ii ", true, false},
		{zlib, "i386", true, "zlib1g:i386", "hi ", true, true},
		{line("zlib1g:i386", "i386", "hi ", "1:1.3"), "i386", true, "zlib1g:i386", "hi ", true, true},
		// Architecture all is the host's, and no other's.
		{line("tzdata", "all", "ii ", "2025b"), "amd64", true, "tzdata", "ii ", true, false},
		{line("tzdata", "all", "ii ", "2025b"), "all", true, "tzdata", "ii ", true, false},
		{line("tzdata", "all", "ii ", "2025b"), "i386", false, "", "", false, false},
		// Another architecture's line is not the host's.
		{line("hello:i386", "i386", "ii ", "2.10-3"), "amd64", false, "", "", false, false},
		{line("zlib1g:arm64", "arm64", "ii ", "1:1.3") + line("zlib1g:i386", "i386", "ii ", "1:1.3"), "amd64", false, "", "", false, false},
		// Unknown to dpkg, and lines that are no entry.
		{"", "amd64", false, "", "", false, false},
		{"dpkg-query: warning: something\n" + line("hello", "amd64", "ii ", "2.10-3"), "amd64", true, "hello", "ii ", true, false},
	} {
		e, ok := dpkgEntry(dpkgLines(tc.out), tc.arch, "amd64")
		if ok != tc.ok || e.Package != tc.pkg || e.Status != tc.status || e.installed() != tc.installed || e.held() != tc.held {
			t.Errorf("dpkgEntry(%q, %q) = %+v, %v (installed %v, held %v)", tc.out, tc.arch, e, ok, e.installed(), e.held())
		}
	}
	if e, _ := dpkgEntry(dpkgLines(line("hello", "amd64", "ii ", "2.10-3build1")), "amd64", "amd64"); e.Version != "2.10-3build1" {
		t.Errorf("version %q", e.Version)
	}
}

func TestDpkgOf(t *testing.T) {
	line := func(pkg, arch string) string { return pkg + "\t" + arch + "\tii \t1.0\n" }
	pkgs := func(lines []dpkgLine) string {
		var names []string
		for _, l := range lines {
			names = append(names, l.Package)
		}
		return strings.Join(names, " ")
	}
	zlib := line("zlib1g:amd64", "amd64") + line("zlib1g:i386", "i386")
	for _, tc := range []struct{ out, name, want string }{
		// Unqualified: every architecture.
		{zlib, "zlib1g", "zlib1g:amd64 zlib1g:i386"},
		{line("tend-test", "all"), "tend-test", "tend-test"},
		// Qualified: that architecture's only.
		{zlib, "zlib1g:i386", "zlib1g:i386"},
		{zlib, "zlib1g:amd64", "zlib1g:amd64"},
		{zlib, "zlib1g:arm64", ""},
		// An Architecture: all package is the host's, as apt takes it,
		// though dpkg-query matches it only as "tend-test:all".
		{line("tend-test", "all"), "tend-test:amd64", "tend-test"},
		{line("tend-test", "all"), "tend-test:i386", ""},
		{"", "hello:amd64", ""},
	} {
		if got := pkgs(dpkgOf(dpkgLines(tc.out), tc.name, "amd64")); got != tc.want {
			t.Errorf("dpkgOf(%q, %q) = %q, want %q", tc.out, tc.name, got, tc.want)
		}
	}
}

func TestAptPackageID(t *testing.T) {
	// The host's architecture names the same package as no qualifier, so a
	// rename between the two goes on with the resource, and two resources
	// for one package are one ID too many.
	for _, tc := range []struct{ name, want string }{
		{"hello", "hello"},
		{"hello:" + runtime.GOARCH, "hello"},
		{"zlib1g:s390x", "zlib1g:s390x"},
	} {
		if got := (aptImpl{}).ID(&AptPackageSpec{Name: tc.name}); got != tc.want {
			t.Errorf("ID(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPolicyArch(t *testing.T) {
	for _, tc := range []struct {
		out, name, arch string
		ok              bool
	}{
		// The host's architecture is not named; another's is.
		{"tend-test:\n  Installed: (none)\n  Candidate: 1.0\n  Version table:\n     1.0 500\n        500 file:/var/tmp/tend-test-repo ./ Packages\n", "tend-test", "amd64", true},
		{"tend-test-fa:i386:\n  Installed: 1.0\n  Candidate: 1.0\n  Version table:\n *** 1.0 100\n", "tend-test-fa", "i386", true},
		{"zlib1g:i386:\n  Installed: 1:1.3\n", "zlib1g:i386", "i386", true},
		{"hello:\n  Installed: 2.10-3\n", "hello:amd64", "amd64", true},
		// Nothing printed: apt knows no such package.
		{"", "hello-", "", false},
		{"N: Unable to locate package hello-\n", "hello-", "", false},
		// Another package, as an expanded pattern would print, is not it.
		{"tend-test-needy:\n  Installed: (none)\n  Version table:\n", "tend-test.needy", "", false},
	} {
		arch, ok := policyArch(tc.out, tc.name, "amd64")
		if arch != tc.arch || ok != tc.ok {
			t.Errorf("policyArch(%q, %q) = %q, %v, want %q, %v", tc.out, tc.name, arch, ok, tc.arch, tc.ok)
		}
	}
}

func TestAptTarget(t *testing.T) {
	for _, tc := range []struct{ name, arch, want string }{
		{"hello", "amd64", "hello:amd64"},
		{"zlib1g:i386", "i386", "zlib1g:i386"},
		{"tzdata", "all", "tzdata:" + runtime.GOARCH},
		// A trailing "-" or "+" is no modifier any more.
		{"hello-", "amd64", "hello-:amd64"},
		{"g++", "arm64", "g++:arm64"},
	} {
		if got := aptTarget(tc.name, tc.arch); got != tc.want {
			t.Errorf("aptTarget(%q, %q) = %q, want %q", tc.name, tc.arch, got, tc.want)
		}
	}
}

func TestAptDeclared(t *testing.T) {
	c := &resource.Ctx{Declared: map[string]any{
		"apt_package tend-test-needy": &AptPackageSpec{Name: "tend-test-needy"},
		"apt_package zlib1g:i386":     &AptPackageSpec{Name: "zlib1g:i386"},
		"apt_package libncursesw6":    &AptPackageSpec{Name: "libncursesw6", Absent: true},
		"dnf_package procps":          &DnfPackageSpec{Name: "procps"},
	}}
	got := aptDeclared(c, []string{"procps", "tend-test-needy", "zlib1g", "libncursesw6"})
	if want := []string{"tend-test-needy", "zlib1g"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := aptDeclared(&resource.Ctx{}, []string{"procps"}); got != nil {
		t.Fatalf("no config: %q", got)
	}
}

func TestAptAbsent(t *testing.T) {
	c := &resource.Ctx{Declared: map[string]any{
		"apt_package tend-test-needy": &AptPackageSpec{Name: "tend-test-needy", Absent: true},
		"apt_package zlib1g:i386":     &AptPackageSpec{Name: "zlib1g:i386", Absent: true},
		"apt_package g++":             &AptPackageSpec{Name: "g++:" + runtime.GOARCH, Absent: true},
		"apt_package procps":          &AptPackageSpec{Name: "procps"},
	}}
	got := aptAbsent(c, []string{"procps", "tend-test-needy", "tend-test-needy:i386", "zlib1g", "zlib1g:i386", "g++", "g++:i386", "other"})
	if want := []string{"tend-test-needy", "tend-test-needy:i386", "zlib1g:i386", "g++"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := aptTargets(got), []string{"tend-test-needy:" + runtime.GOARCH, "tend-test-needy:i386", "zlib1g:i386", "g++:" + runtime.GOARCH}; !reflect.DeepEqual(got, want) {
		t.Fatalf("targets %q, want %q", got, want)
	}
}

func TestDpkgPresent(t *testing.T) {
	line := func(pkg, arch, status string) string { return pkg + "\t" + arch + "\t" + status + "\t1.0\n" }
	for _, tc := range []struct {
		out                string
		installed, present bool
	}{
		{"", false, false},
		{line("hello", "amd64", "rc "), false, false},
		{line("hello", "amd64", "un "), false, false},
		{line("hello", "amd64", "hn "), false, false},
		{line("hello", "amd64", "ii "), true, true},
		{line("hello", "amd64", "hi "), true, true},
		{line("hello", "amd64", "ri "), true, true},
		// A script failed: unpacked, not configured, half removed.
		{line("hello", "amd64", "iU "), false, true},
		{line("hello", "amd64", "hF "), false, true},
		{line("hello", "amd64", "rH "), false, true},
		{line("zlib1g:amd64", "amd64", "rc ") + line("zlib1g:i386", "i386", "ii "), true, true},
	} {
		lines := dpkgLines(tc.out)
		if got := anyInstalled(lines); got != tc.installed {
			t.Errorf("anyInstalled(%q) = %v", tc.out, got)
		}
		if got := anyPresent(lines); got != tc.present {
			t.Errorf("anyPresent(%q) = %v", tc.out, got)
		}
	}
}

func TestAptSteps(t *testing.T) {
	type steps struct {
		unhold, install bool
		mark            string
	}
	for _, tc := range []struct {
		what string
		spec AptPackageSpec
		cur  *aptObserved
		held bool
		want steps
	}{
		{"not installed", AptPackageSpec{Name: "hello"}, nil, false, steps{false, true, ""}},
		{"not installed, to hold", AptPackageSpec{Name: "hello", Hold: true}, nil, false, steps{false, true, "hold"}},
		{"not installed and held", AptPackageSpec{Name: "hello"}, nil, true, steps{true, true, ""}},
		{"not installed and held, to hold", AptPackageSpec{Name: "hello", Hold: true}, nil, true, steps{true, true, "hold"}},
		{"held, version changed", AptPackageSpec{Name: "hello", Version: "2.0", Hold: true}, &aptObserved{Version: "1.0", Hold: true}, true, steps{true, true, "hold"}},
		{"version changed", AptPackageSpec{Name: "hello", Version: "2.0"}, &aptObserved{Version: "1.0"}, false, steps{false, true, ""}},
		{"hold only", AptPackageSpec{Name: "hello", Hold: true}, &aptObserved{}, false, steps{false, false, "hold"}},
		{"release only", AptPackageSpec{Name: "hello"}, &aptObserved{Hold: true}, true, steps{false, false, "unhold"}},
		{"nothing to do", AptPackageSpec{Name: "hello", Version: "1.0", Hold: true}, &aptObserved{Version: "1.0", Hold: true}, true, steps{false, false, ""}},
		{"nothing to do, unpinned", AptPackageSpec{Name: "hello"}, &aptObserved{}, false, steps{false, false, ""}},
		// ignore_changes = ["hold"]: cur shows the hold settled at the
		// spec's value; the host's hold stays, and comes back after an
		// install.
		{"ignored hold", AptPackageSpec{Name: "hello"}, &aptObserved{}, true, steps{false, false, ""}},
		{"ignored hold, version changed", AptPackageSpec{Name: "hello", Version: "2.0"}, &aptObserved{Version: "1.0"}, true, steps{true, true, "hold"}},
		// ignore_changes = ["version"]: settled, no install.
		{"ignored version", AptPackageSpec{Name: "hello", Version: "2.0", Hold: true}, &aptObserved{Version: "2.0"}, false, steps{false, false, "hold"}},
	} {
		var got steps
		got.unhold, got.install, got.mark = aptSteps(&tc.spec, tc.cur, tc.held)
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.what, got, tc.want)
		}
	}
}

func TestRemovedOthers(t *testing.T) {
	sim := `Reading package lists...
Building dependency tree...
The following packages will be REMOVED:
  libncursesw6 procps
0 upgraded, 0 newly installed, 2 to remove and 4 not upgraded.
Remv procps [2:4.0.4-4ubuntu3.3]
Remv libncursesw6 [6.4+20240113-1ubuntu2.2]
`
	for _, tc := range []struct {
		out, pkgs string
		want      []string
	}{
		{sim, "libncursesw6:amd64", []string{"procps"}},
		{sim, "libncursesw6", []string{"procps"}},
		{"Remv hello [2.10-3build1]\n", "hello", nil},
		{"Remv tend-test-needy [1.0]\nRemv tend-test [1.0]\n", "tend-test", []string{"tend-test-needy"}},
		{"Remv zlib1g:i386 [1:1.3]\nRemv zlib1g [1:1.3]\n", "zlib1g", nil},
		{"Remv a [1]\nRemv b:i386 [1]\nRemv a [1]\nRemv x [1]\n", "x", []string{"a", "b:i386"}},
		{"Remv a [1]\nRemv b [1]\nRemv x [1]\n", "x:amd64 b:amd64", []string{"a"}},
		{"", "hello", nil},
	} {
		if got := removedOthers(tc.out, strings.Fields(tc.pkgs)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("removedOthers(%q, %q) = %q, want %q", tc.out, tc.pkgs, got, tc.want)
		}
	}
}

// fakeApt puts dpkg-query, apt-cache, apt-get and apt-mark first on PATH.
// Each logs "<tool> <args>" to the returned log. dpkg-query prints the file
// dpkg-query.out of dir, exiting 1 when it is empty; apt-cache prints
// policy.out; apt-get -s prints sim.out; apt-mark showhold prints held.out,
// apt-mark showmanual manual.out and apt-mark showauto auto.out.
// apt-get install and remove fail while dir has a file "fail", and make
// after.out, if there, what dpkg-query prints.
// Other runs print nothing.
func fakeApt(t *testing.T) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "log")
	for name, body := range map[string]string{
		"dpkg-query": `test -s "$D/dpkg-query.out" || exit 1; cat "$D/dpkg-query.out"`,
		"apt-cache":  `cat "$D/policy.out"`,
		"apt-get":    `case " $* " in *" -s "*) cat "$D/sim.out";; esac; if [ -e "$D/fail" ] && [ "$5" = install -o "$5" = remove ]; then test ! -e "$D/after.out" || cp "$D/after.out" "$D/dpkg-query.out"; echo "E: failed"; exit 100; fi`,
		"apt-mark":   `case " $* " in *" showhold "*) cat "$D/held.out";; *" showmanual "*) cat "$D/manual.out";; *" showauto "*) cat "$D/auto.out"; echo "W: a warning" >&2;; esac`,
	} {
		script := "#!/bin/sh\nD=" + dir + "\nprintf '%s\\n' \"" + name + " $*\" >> " + log + "\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"dpkg-query.out", "policy.out", "sim.out", "held.out", "manual.out", "auto.out"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	onPath(t, dir)
	ownDpkgLock(t, dir)
	return dir, log
}

// ownDpkgLock makes dpkg's frontend lock a file in dir for one test.
func ownDpkgLock(t *testing.T, dir string) {
	old := dpkgLock
	dpkgLock = filepath.Join(dir, "lock-frontend")
	t.Cleanup(func() { dpkgLock = old })
}

// TestAptPackageCommands runs Create, Update and Delete against fakeApt and
// checks the commands they run, in order.
func TestAptPackageCommands(t *testing.T) {
	opts := regexp.MustCompile(`-o DPkg::Lock::Timeout=[0-9]+ |-o APT::Cmd::Pattern-Only=true `)
	arch := runtime.GOARCH
	// q is name as tend gives it to apt.
	q := func(name string) string { return name + ":" + arch }
	line := func(pkg, status, version string) string {
		return pkg + "\t" + arch + "\t" + status + "\t" + version + "\n"
	}
	policy := func(name string) string { return name + ":\n  Installed: (none)\n  Candidate: 1.0\n" }
	// install is apt-get install, which keeps a configuration file someone
	// changed rather than ask.
	const install = "apt-get install -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold --allow-downgrades "
	type step struct {
		files    map[string]string // dir's files, set before f runs
		declared []string          // names of the config's apt_package resources, for Ctx.Declared
		f        func(c *resource.Ctx) error
		want     []string // commands run, without dpkg-query and apt-cache, and without apt's options
		err      string   // a substring of f's error, or "" for none
		log      string   // a line f logs
	}
	// commands returns the commands in log, checking that apt reads no
	// patterns in the names it is given.
	commands := func(t *testing.T, log string) []string {
		t.Helper()
		var got []string
		if _, err := os.Stat(log); err != nil {
			return nil
		}
		for _, l := range readLines(t, log) {
			if strings.HasPrefix(l, "apt-") && !strings.Contains(l, " -o APT::Cmd::Pattern-Only=true ") {
				t.Fatalf("%s: apt reads patterns", l)
			}
			if !strings.HasPrefix(l, "dpkg-query ") && !strings.HasPrefix(l, "apt-cache ") {
				got = append(got, opts.ReplaceAllString(l, ""))
			}
		}
		return got
	}
	// run runs steps against fake tools that last the subtest.
	fakes := map[*testing.T][2]string{}
	run := func(t *testing.T, steps ...step) {
		t.Helper()
		f, ok := fakes[t]
		if !ok {
			dir, log := fakeApt(t)
			f = [2]string{dir, log}
			fakes[t] = f
		}
		dir, log := f[0], f[1]
		for i, st := range steps {
			os.Remove(log)
			os.Remove(filepath.Join(dir, "fail"))
			for name, content := range st.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var logs []string
			c := busyCtx(context.Background(), &logs)
			c.Declared = map[string]any{}
			for _, name := range st.declared {
				c.Declared["apt_package "+name] = &AptPackageSpec{Name: name}
			}
			err := st.f(c)
			if st.err == "" && err != nil || st.err != "" && (err == nil || !strings.Contains(err.Error(), st.err)) {
				t.Fatalf("step %d: err %v, want %q", i, err, st.err)
			}
			if got := commands(t, log); !reflect.DeepEqual(got, st.want) {
				t.Fatalf("step %d: commands\n got %q\nwant %q", i, got, st.want)
			}
			if st.log != "" && !slices.Contains(logs, st.log) {
				t.Fatalf("step %d: logs %q, want %q", i, logs, st.log)
			}
		}
	}
	impl := aptImpl{}
	create := func(s *AptPackageSpec, existing *aptObserved) func(c *resource.Ctx) error {
		return func(c *resource.Ctx) error {
			_, err := impl.Create(c, s, existing)
			return err
		}
	}
	update := func(s *AptPackageSpec, current aptObserved) func(c *resource.Ctx) error {
		return func(c *resource.Ctx) error { return impl.Update(c, s, current, struct{}{}) }
	}
	remove := func(s *AptPackageSpec) func(c *resource.Ctx) error {
		return func(c *resource.Ctx) error { return impl.Delete(c, s, struct{}{}) }
	}

	t.Run("not installed and held", func(t *testing.T) {
		s := &AptPackageSpec{Name: "hello", Hold: true}
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("hello", "hn ", ""), "policy.out": policy("hello")}, f: create(s, nil),
				want: []string{"apt-get update -q", "apt-mark unhold " + q("hello"), install + q("hello"), "apt-mark hold " + q("hello")}},
			// A failed install leaves the hold as it found it.
			step{files: map[string]string{"fail": ""}, f: create(s, nil),
				want: []string{"apt-get update -q", "apt-mark unhold " + q("hello"), install + q("hello"), "apt-mark hold " + q("hello")}, err: "E: failed"},
		)
	})

	t.Run("installed", func(t *testing.T) {
		// A hold-only change runs no apt-get.
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("sed", "hi ", "4.9")}, f: update(&AptPackageSpec{Name: "sed"}, aptObserved{Hold: true}),
				want: []string{"apt-mark unhold " + q("sed")}},
			step{files: map[string]string{"dpkg-query.out": line("sed", "ii ", "4.9")}, f: update(&AptPackageSpec{Name: "sed", Hold: true}, aptObserved{}),
				want: []string{"apt-mark hold " + q("sed")}},
			step{files: map[string]string{"dpkg-query.out": line("hello", "hi ", "1.0")},
				f:    update(&AptPackageSpec{Name: "hello", Version: "2.0", Hold: true}, aptObserved{Version: "1.0", Hold: true}),
				want: []string{"apt-get update -q", "apt-mark unhold " + q("hello"), install + q("hello") + "=2.0", "apt-mark hold " + q("hello")}},
			// A version that cannot be installed leaves the hold.
			step{files: map[string]string{"dpkg-query.out": line("hello", "hi ", "1.0"), "fail": ""},
				f:    update(&AptPackageSpec{Name: "hello", Version: "9.9", Hold: true}, aptObserved{Version: "1.0", Hold: true}),
				want: []string{"apt-get update -q", "apt-mark unhold " + q("hello"), install + q("hello") + "=9.9", "apt-mark hold " + q("hello")}, err: "E: failed"},
		)
	})

	t.Run("adopted", func(t *testing.T) {
		// One that apt has as installed automatically is marked as installed by
		// hand, whatever else has to change: apt-get install leaves the mark of a
		// package that is there.
		show, manual := "apt-mark showauto hello", "apt-mark manual "+q("hello")
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("hello", "ii ", "1.0")}, f: create(&AptPackageSpec{Name: "hello"}, &aptObserved{}),
				want: []string{show}},
			step{files: map[string]string{"auto.out": "hello\n"}, f: create(&AptPackageSpec{Name: "hello"}, &aptObserved{}),
				want: []string{show, manual}},
			step{f: create(&AptPackageSpec{Name: "hello", Hold: true}, &aptObserved{}),
				want: []string{"apt-mark hold " + q("hello"), show, manual}},
			step{f: create(&AptPackageSpec{Name: "hello", Version: "2.0"}, &aptObserved{Version: "1.0"}),
				want: []string{"apt-get update -q", install + q("hello") + "=2.0", show, manual}},
			step{files: map[string]string{"fail": ""}, f: create(&AptPackageSpec{Name: "hello", Version: "9.9"}, &aptObserved{Version: "1.0"}),
				want: []string{"apt-get update -q", install + q("hello") + "=9.9"}, err: "E: failed"},
			// Another architecture's, the only one there is.
			step{files: map[string]string{"dpkg-query.out": "hello:i386\ti386\tii \t1.0\n", "policy.out": "hello:i386:\n  Installed: 1.0\n", "auto.out": "hello:i386\n"},
				f: create(&AptPackageSpec{Name: "hello"}, &aptObserved{}), want: []string{show, "apt-mark manual hello:i386"}},
		)
	})

	t.Run("delete", func(t *testing.T) {
		s := &AptPackageSpec{Name: "hello"}
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("hello", "ii ", "2.10"), "sim.out": "Remv hello [2.10]\n"}, f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("hello"), "apt-get remove -y -q -o APT::Solver=internal " + q("hello")}},
			// Held, by tend or by hand: the hold is lifted, and comes back
			// when the removal fails.
			step{files: map[string]string{"dpkg-query.out": line("hello", "hi ", "2.10"), "fail": ""}, f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("hello"), "apt-mark unhold " + q("hello"), "apt-get remove -y -q -o APT::Solver=internal " + q("hello"), "apt-mark hold " + q("hello")}, err: "E: failed"},
			step{f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("hello"), "apt-mark unhold " + q("hello"), "apt-get remove -y -q -o APT::Solver=internal " + q("hello")}},
			// Gone already, also from the package lists, as a removed
			// .deb's.
			step{files: map[string]string{"dpkg-query.out": line("hello", "rc ", "2.10"), "policy.out": policy("hello")}, f: remove(s)},
			step{files: map[string]string{"dpkg-query.out": "", "policy.out": ""}, f: remove(s)},
		)
	})

	t.Run("a name apt does not know", func(t *testing.T) {
		// Neither a pattern ("." matches any character) nor a trailing
		// "-" (apt-get's remove modifier) reaches apt: the name is no
		// package, and tend says so before changing anything.
		for _, name := range []string{"tend-test.needy", "hello-", "hello+"} {
			s := &AptPackageSpec{Name: name, Hold: true}
			run(t,
				step{files: map[string]string{"dpkg-query.out": "", "policy.out": ""}, f: create(s, nil),
					want: []string{"apt-get update -q"}, err: "unable to locate package " + name + ": no package of that name is installed or in the package lists"},
				step{f: create(&AptPackageSpec{Name: name, Absent: true}, &aptObserved{Absent: true})},
			)
		}
	})

	t.Run("another architecture's only", func(t *testing.T) {
		// apt takes the name for the package built only for i386.
		s := &AptPackageSpec{Name: "tend-test-fa", Hold: true}
		fa := "tend-test-fa:i386"
		run(t, step{files: map[string]string{"dpkg-query.out": "", "policy.out": fa + ":\n  Installed: (none)\n"}, f: create(s, nil),
			want: []string{"apt-get update -q", install + fa, "apt-mark hold " + fa}})
		run(t, step{files: map[string]string{"dpkg-query.out": fa + "\ti386\thi \t1.0\n", "sim.out": "Remv " + fa + " [1.0]\n"}, f: remove(s),
			want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + fa, "apt-mark unhold " + fa, "apt-get remove -y -q -o APT::Solver=internal " + fa}})
		// Offered for the host's architecture too: apt takes the name for
		// the host's, which is not installed.
		run(t, step{files: map[string]string{"dpkg-query.out": "hello:i386\ti386\tii \t1.0\n", "policy.out": policy("hello")}, f: create(&AptPackageSpec{Name: "hello"}, nil),
			want: []string{"apt-get update -q", install + q("hello")}})
	})

	t.Run("absent", func(t *testing.T) {
		s := &AptPackageSpec{Name: "tend-test", Absent: true}
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("tend-test", "hi ", "1.0"), "sim.out": "Remv tend-test [1.0]\n"}, f: create(s, &aptObserved{}),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark unhold " + q("tend-test"), "apt-get remove -y -q -o APT::Solver=internal " + q("tend-test")}},
			// It came back: removed again.
			step{files: map[string]string{"dpkg-query.out": line("tend-test", "ii ", "1.0")}, f: update(s, aptObserved{}),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-get remove -y -q -o APT::Solver=internal " + q("tend-test")}},
			// Another package depends on it: nothing is removed.
			step{files: map[string]string{"sim.out": "Remv tend-test-needy [1.0]\nRemv tend-test [1.0]\n"}, f: update(s, aptObserved{}),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test")},
				err:  "tend-test is needed by tend-test-needy: remove those too, or drop absent"},
			// Removing the resource does nothing, also while the package is
			// installed.
			step{f: remove(s)},
			step{files: map[string]string{"dpkg-query.out": line("tend-test", "rc ", "1.0")}, f: remove(s)},
		)
		// The config wants that one gone too: both go, held or not.
		run(t, step{files: map[string]string{"dpkg-query.out": line("tend-test", "ii ", "1.0"), "sim.out": "Remv tend-test-needy [1.0]\nRemv tend-test [1.0]\n", "held.out": "tend-test-needy\n"},
			f: func(c *resource.Ctx) error {
				c.Declared["apt_package tend-test-needy"] = &AptPackageSpec{Name: "tend-test-needy", Absent: true}
				return create(s, &aptObserved{})(c)
			},
			want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark showhold tend-test-needy", "apt-mark unhold " + q("tend-test-needy"), "apt-get remove -y -q -o APT::Solver=internal " + q("tend-test") + " " + q("tend-test-needy")}})
		// Every architecture goes, each with its hold lifted.
		run(t, step{
			files: map[string]string{
				"dpkg-query.out": "zlib1g:amd64\tamd64\tii \t1:1.3\nzlib1g:i386\ti386\thi \t1:1.3\n",
				"sim.out":        "Remv zlib1g:amd64 [1:1.3]\nRemv zlib1g:i386 [1:1.3]\n",
			},
			f:    create(&AptPackageSpec{Name: "zlib1g", Absent: true}, &aptObserved{}),
			want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove zlib1g:amd64 zlib1g:i386", "apt-mark unhold zlib1g:i386", "apt-get remove -y -q -o APT::Solver=internal zlib1g:amd64 zlib1g:i386"},
		})
	})

	t.Run("a dependent another resource manages", func(t *testing.T) {
		s := &AptPackageSpec{Name: "tend-test"}
		held := &AptPackageSpec{Name: "tend-test", Hold: true}
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("tend-test", "ii ", "1.0"), "sim.out": "Remv tend-test-needy [1.0]\nRemv tend-test [1.0]\n"},
				declared: []string{"tend-test-needy"}, f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test")}, log: "keeping tend-test: tend-test-needy needs it"},
			// Installed by hand since the plan was made: nothing is removed.
			step{files: map[string]string{"manual.out": "tend-test-needy\n"}, declared: []string{"other"}, f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark showhold tend-test-needy", "apt-mark showmanual tend-test-needy"},
				err:  "removing it also removes tend-test-needy, which is marked as installed by hand"},
			// Installed as a dependency: it goes, as apt-get remove takes it.
			step{files: map[string]string{"manual.out": ""}, declared: []string{"other"}, f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark showhold tend-test-needy", "apt-mark showmanual tend-test-needy", "apt-get remove -y -q -o APT::Solver=internal " + q("tend-test")},
				log:  "removing tend-test takes along tend-test-needy"},
			// Kept, it loses the hold of its resource, not one that
			// resource did not make.
			step{files: map[string]string{"dpkg-query.out": line("tend-test", "hi ", "1.0")}, declared: []string{"tend-test-needy"}, f: remove(held),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark unhold " + q("tend-test")}},
			step{declared: []string{"tend-test-needy"}, f: remove(s),
				want: []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test")}},
		)
	})

	t.Run("half removed", func(t *testing.T) {
		s := &AptPackageSpec{Name: "hello"}
		want := []string{"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("hello"), "apt-get remove -y -q -o APT::Solver=internal " + q("hello")}
		run(t,
			step{files: map[string]string{"dpkg-query.out": line("hello", "rH ", "2.10"), "sim.out": "Remv hello [2.10]\n"}, f: remove(s), want: want},
			step{f: create(&AptPackageSpec{Name: "hello", Absent: true}, &aptObserved{}), want: want},
			// Another package's trigger fails apt-get once this one is gone:
			// it gets no hold back, which would keep a later install out.
			step{files: map[string]string{"dpkg-query.out": line("hello", "hi ", "2.10"), "after.out": line("hello", "rc ", "2.10"), "fail": ""}, f: remove(s),
				want: []string{want[0], "apt-mark unhold " + q("hello"), want[1]}, err: "E: failed"},
		)
	})

	t.Run("a held dependent", func(t *testing.T) {
		// apt takes no held package along: tend-test stays, without the
		// hold of its resource, and goes after the next package removed in
		// the run, unless the held one is still there.
		run(t, step{
			files: map[string]string{
				"dpkg-query.out": line("tend-test", "hi ", "1.0"),
				"sim.out":        "Remv tend-test-needy [1.0]\nRemv tend-test [1.0]\n",
				"held.out":       "tend-test-needy\n",
				"manual.out":     "tend-test-needy\n",
			},
			f: func(c *resource.Ctx) error {
				if err := remove(&AptPackageSpec{Name: "tend-test", Hold: true})(c); err != nil {
					return err
				}
				for _, f := range []string{"held.out", "manual.out", "auto.out"} {
					if err := os.WriteFile(filepath.Join(fakes[t][0], f), nil, 0o644); err != nil {
						return err
					}
				}
				return remove(&AptPackageSpec{Name: "hello"})(c)
			},
			want: []string{
				"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark showhold tend-test-needy", "apt-mark unhold " + q("tend-test"),
				"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("hello"), "apt-mark showhold tend-test-needy tend-test", "apt-mark showmanual tend-test-needy tend-test", "apt-mark unhold " + q("hello"), "apt-get remove -y -q -o APT::Solver=internal " + q("hello"),
				"apt-get -s --ignore-hold -o APT::Solver=internal remove " + q("tend-test"), "apt-mark showhold tend-test-needy", "apt-mark showmanual tend-test-needy", "apt-mark unhold " + q("tend-test"), "apt-get remove -y -q -o APT::Solver=internal " + q("tend-test"),
			},
			log: "keeping tend-test: tend-test-needy is on hold and needs it",
		})
	})
}

// TestAptPackageAdoptedWaits marks a package while another process, such as an
// apt-get that would undo it, holds dpkg's lock: tend waits for it, and holds the
// lock itself while apt-mark runs.
func TestAptPackageAdoptedWaits(t *testing.T) {
	shortBusyInterval(t, 10*time.Millisecond)
	dir, log := fakeApt(t)
	writeFiles(t, dir, map[string]string{"dpkg-query.out": "hello\t" + runtime.GOARCH + "\tii \t1.0\n", "auto.out": "hello\n"})
	pid, release := holdLock(t, dpkgLock, false)
	held := "dpkg's frontend lock is held by " + processName(pid)
	create := func(c *resource.Ctx) error {
		_, err := aptImpl{}.Create(c, &AptPackageSpec{Name: "hello"}, &aptObserved{})
		return err
	}
	show := "apt-mark -o APT::Cmd::Pattern-Only=true showauto hello"

	// Stopped while it waits, it changes nothing and says what it waited for.
	ctx, cancel := context.WithCancel(context.Background())
	var logs []string
	c := &resource.Ctx{Context: ctx, Log: func(m string) {
		logs = append(logs, m)
		cancel()
	}}
	if err := create(c); err == nil || err.Error() != held {
		t.Fatalf("err %v, want %q", err, held)
	}
	if got := readLines(t, log); !slices.Contains(got, show) || slices.ContainsFunc(got, func(l string) bool { return strings.Contains(l, " manual ") }) {
		t.Fatalf("runs %q", got)
	}

	// The lock goes once tend has said it waits for it.
	logs = nil
	c = &resource.Ctx{Context: context.Background(), Log: func(m string) {
		logs = append(logs, m)
		release()
	}}
	if err := create(c); err != nil {
		t.Fatal(err)
	}
	if want := []string{"waiting: " + held, "apt-mark manual hello:" + runtime.GOARCH}; !reflect.DeepEqual(logs, want) {
		t.Fatalf("logs %q, want %q", logs, want)
	}

	if err := dpkgLocked(c, func() error {
		other := exec.Command(os.Args[0], "-test.run=^TestFcntlLockHelper$")
		other.Env = append(os.Environ(), "TEND_TEST_FCNTL_LOCK="+dpkgLock)
		if out, err := other.Output(); err == nil {
			t.Errorf("another process gets the lock: %s", out)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAptPackageSetting(t *testing.T) {
	for _, absent := range []bool{false, true} {
		if got := (aptImpl{}).Setting(nil, &AptPackageSpec{Name: "hello", Absent: absent}); got != absent {
			t.Errorf("absent %v: setting %v", absent, got)
		}
	}
}
