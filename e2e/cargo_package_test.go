package e2e

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// cargoTool installs cargo and git outside tend, unless both are there:
// the cargo package pulls rustc and a C compiler on every family. They
// stay installed on a shared host.
func cargoTool(h *host) {
	h.t.Helper()
	if h.mac {
		h.macTool("cargo", "rust")
		return
	}
	if h.root("command -v cargo && command -v git").Run() == nil {
		return
	}
	if h.family == "debian" {
		h.install("cargo", "git", "ca-certificates")
		return
	}
	h.install("cargo", "git")
}

// cargoInstall runs cargo install in s, as a person would.
func cargoInstall(s langScope, args string) {
	s.h.t.Helper()
	s.run("cargo install --root " + s.prefix + " " + args)
}

// cargoUninstall is the undo of an install of the crate name in s.
func cargoUninstall(s langScope, name string) string {
	return "cargo uninstall --root " + s.prefix + " " + name + " >/dev/null 2>&1; true"
}

// cargoInstalled is the version cargo install --list shows for name in s,
// or "".
func cargoInstalled(s langScope, name string) string {
	s.h.t.Helper()
	return strings.TrimSpace(s.run("cargo install --list --root " + s.prefix + " | sed -n 's/^" + name + " v\\([^ :]*\\).*/\\1/p'"))
}

// cargoPresent reports whether anything is at path, a dangling link
// included.
func cargoPresent(h *host, path string) bool {
	return h.root("test -e "+path+" || test -L "+path).Run() == nil
}

// cargoApplyErr plans and applies g, and returns the apply's error.
func cargoApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// cargoProblemsIn is the problems a plan shows, as a list.
func cargoProblemsIn(v any) []string {
	var problems []string
	list, _ := v.([]any)
	for _, p := range list {
		if s, ok := p.(string); ok {
			problems = append(problems, s)
		}
	}
	return problems
}

// cargoHello is a cargo_package for helloworld-yliu, a crate without
// dependencies that builds in seconds, in s, pinned to version unless it is
// empty.
func cargoHello(s langScope, version string) *graph.Graph {
	s.h.t.Helper()
	extra := ""
	if version != "" {
		extra += "\n  version = \"" + version + "\""
	}
	return s.h.graph(`
cargo_package "hello" {
  name = "helloworld-yliu"` + extra + s.attr() + `
}`)
}

const cargoRepoDir = "/var/tmp/tend-cargo"

// cargoCrate writes the files of the crate tend-cargo-test at version into
// dir: executables tct and tct2 print the version, the features enabled
// and src/stamp.txt; features base (the default) and extra; a Cargo.lock
// of format lock.
func cargoCrate(dir, version string, lock int) string {
	manifest := `[package]
name = "tend-cargo-test"
version = "` + version + `"
edition = "2021"

[features]
default = ["base"]
base = []
extra = []

[[bin]]
name = "tct"
path = "src/main.rs"

[[bin]]
name = "tct2"
path = "src/bin/tct2.rs"
`
	main := `fn main() {
    let mut f = Vec::new();
    if cfg!(feature = "base") { f.push("base"); }
    if cfg!(feature = "extra") { f.push("extra"); }
    println!("{} {} {}", env!("CARGO_PKG_VERSION"), f.join(","), include_str!("STAMP").trim());
}
`
	lockfile := "version = " + strconv.Itoa(lock) + "\n\n[[package]]\nname = \"tend-cargo-test\"\nversion = \"" + version + "\"\n"
	return "mkdir -p " + dir + "/src/bin" +
		" && printf '%s' " + quote(manifest) + " > " + dir + "/Cargo.toml" +
		" && printf '%s' " + quote(lockfile) + " > " + dir + "/Cargo.lock" +
		" && printf '%s' " + quote(strings.ReplaceAll(main, "STAMP", "stamp.txt")) + " > " + dir + "/src/main.rs" +
		" && printf '%s' " + quote(strings.ReplaceAll(main, "STAMP", "../stamp.txt")) + " > " + dir + "/src/bin/tct2.rs" +
		" && echo none > " + dir + "/src/stamp.txt"
}

// cargoRepo makes the test's git repository at /var/tmp/tend-cargo, as a
// fixture: tend-cargo-test 1.0.0 tagged v1.0.0, then 2.0.0 tagged v2.0.0,
// checked out. It returns the tags' commits.
func cargoRepo(h *host) (v1, v2 string) {
	h.t.Helper()
	commits := cargoRepoIn(h, cargoRepoDir, false)
	return commits[0], commits[1]
}

// cargoRepoIn makes cargoRepo's repository at dir. With v3, it also holds
// 3.0.0, tagged v3.0.0, whose one executable is tct3: none of those of the
// versions before; v2.0.0 stays checked out. It returns the tags' commits.
func cargoRepoIn(h *host, dir string, v3 bool) []string {
	h.t.Helper()
	git := "git -C " + dir + " -c user.name=tend -c user.email=tend@example.com"
	cmd := "rm -rf " + dir + " && mkdir -p " + dir +
		" && git -c init.defaultBranch=main init -q " + dir +
		" && " + cargoCrate(dir, "1.0.0", 3) + " && " + git + " add -A && " + git + " commit -q -m v1 && " + git + " tag v1.0.0" +
		" && " + cargoCrate(dir, "2.0.0", 3) + " && " + git + " add -A && " + git + " commit -q -m v2 && " + git + " tag v2.0.0"
	tags := "v1.0.0^{commit} v2.0.0^{commit}"
	if v3 {
		manifest := "[package]\nname = \"tend-cargo-test\"\nversion = \"3.0.0\"\nedition = \"2021\"\n\n[[bin]]\nname = \"tct3\"\npath = \"src/main.rs\"\n"
		lock := "version = 3\n\n[[package]]\nname = \"tend-cargo-test\"\nversion = \"3.0.0\"\n"
		cmd += " && rm -rf " + dir + "/src/bin && printf '%s' " + quote(manifest) + " > " + dir + "/Cargo.toml" +
			" && printf '%s' " + quote(lock) + " > " + dir + "/Cargo.lock" +
			" && " + git + " add -A && " + git + " commit -q -m v3 && " + git + " tag v3.0.0 && " + git + " checkout -q v2.0.0"
		tags += " v3.0.0^{commit}"
	}
	h.fixture(cmd, "rm -rf "+dir)
	commits := strings.Fields(h.sh("git -C " + dir + " rev-parse " + tags))
	if want := strings.Count(tags, " ") + 1; len(commits) != want {
		h.t.Fatalf("commits: %q", commits)
	}
	return commits
}

// cargoSays checks what the executables at bin print.
func cargoSays(h *host, bin, want string) {
	h.t.Helper()
	if got := h.sh(bin + "/tct; " + bin + "/tct2"); got != want+"\n"+want+"\n" {
		h.t.Fatalf("tct: %q, want %s", got, want)
	}
}

func TestCargoPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		exe := s.bin + "/helloworld-yliu"

		if got := summary(h.apply(cargoHello(s, "0.1.0"))); got != "cargo_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		// Executables run by their path: EL's sudo leaves /usr/local/bin
		// out of PATH on a droplet.
		if got := h.sh(exe); got != "Hello, world!\n" || cargoInstalled(s, "helloworld-yliu") != "0.1.0" {
			t.Fatalf("%s: %q", exe, got)
		}

		// Another version: an update.
		p := h.apply(cargoHello(s, "0.1.1"))
		if got := summary(p); got != "cargo_package.hello:update" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "version" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.1" {
			t.Fatalf("version %q", v)
		}

		// A version installed by hand is drift, and the apply puts it back.
		cargoInstall(s, "helloworld-yliu@0.1.0")
		p = h.plan(cargoHello(s, "0.1.1"))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "version" || p.Drift[0].Diff[0].New != "0.1.0" || summary(p) != "cargo_package.hello:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cargoHello(s, "0.1.1"))
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.1" {
			t.Fatalf("version %q", v)
		}

		// An executable removed by hand is a problem; the apply puts it back.
		h.sh("rm " + exe)
		p = h.plan(cargoHello(s, "0.1.1"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "problems" || summary(p) != "cargo_package.hello:update" ||
			!slices.Equal(cargoProblemsIn(p.Drift[0].Diff[0].New), []string{exe + " is missing"}) {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cargoHello(s, "0.1.1"))
		if got := h.sh(exe); got != "Hello, world!\n" {
			t.Fatalf("%s: %q", exe, got)
		}

		// With the version in ignore_changes, one installed by hand stays,
		// through a repair too.
		ignored := h.graph(`
cargo_package "hello" {
  name    = "helloworld-yliu"
  version = "0.1.1"
  lifecycle {
    ignore_changes = ["version"]
  }` + s.attr() + `
}`)
		cargoInstall(s, "helloworld-yliu@0.1.0")
		if got := summary(h.plan(ignored)); got != "" {
			t.Fatalf("ignored: %s", got)
		}
		h.sh("rm " + exe)
		if got := summary(h.apply(ignored)); got != "cargo_package.hello:update" {
			t.Fatalf("repair: %s", got)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.0" || h.sh(exe) != "Hello, world!\n" {
			t.Fatalf("version %q", v)
		}

		// Unpinned: no update, and another version is no drift.
		if got := summary(h.apply(cargoHello(s, ""))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		cargoInstall(s, "helloworld-yliu@0.1.0")
		if p := h.plan(cargoHello(s, "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned: %+v", p)
		}
		// A repair keeps the version there: a bare name would upgrade it.
		h.sh("rm " + exe)
		if got := summary(h.apply(cargoHello(s, ""))); got != "cargo_package.hello:update" {
			t.Fatalf("repair: %s", got)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.0" || h.sh(exe) != "Hello, world!\n" {
			t.Fatalf("version %q", v)
		}

		// Removing it uninstalls it.
		if got := summary(h.apply(h.graph(""))); got != "cargo_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		if cargoPresent(h, exe) || cargoInstalled(s, "helloworld-yliu") != "" {
			t.Fatal("helloworld-yliu is left")
		}
	})
}

func TestCargoPackageForAUser(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		local := s.prefix
		cfg := cargoHello(userScope(h, "tend-tester"), "0.1.1")
		if got := summary(h.apply(cfg)); got != "cargo_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U " + local + " " + local + "/bin " + local + "/bin/helloworld-yliu " + local + "/.crates2.json | sort -u"); got != "tend-tester\n" {
			t.Fatalf("owners: %q", got)
		}
		if got := s.run(local + "/bin/helloworld-yliu"); got != "Hello, world!\n" {
			t.Fatalf("the user runs it: %q", got)
		}
		// A login shell finds it on Linux. On a Mac no shell looks there by
		// itself.
		if !h.mac {
			if got := h.sh("su -l tend-tester -c 'command -v helloworld-yliu'"); got != local+"/bin/helloworld-yliu\n" {
				t.Fatalf("in the user's login shell: %q", got)
			}
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.1" {
			t.Fatalf("version %q", v)
		}
		if cargoPresent(h, "/usr/local/bin/helloworld-yliu") || cargoPresent(h, "/usr/local/.crates2.json") && cargoInstalled(everyScope(h), "helloworld-yliu") != "" {
			t.Fatal("installed for every user")
		}
		// The build directory is gone; the build ran in the user's ~/.cargo.
		if got := h.sh("ls -A " + h.home("tend-tester") + "/.cargo | grep tend-build || true"); got != "" {
			t.Fatalf("left in ~/.cargo: %q", got)
		}

		// An executable removed by hand is drift of the user's resource.
		h.sh("rm " + local + "/bin/helloworld-yliu")
		p := h.plan(cfg)
		if len(p.Drift) != 1 || p.Drift[0].ID != "helloworld-yliu (user tend-tester)" ||
			!slices.Equal(cargoProblemsIn(p.Drift[0].Diff[0].New), []string{local + "/bin/helloworld-yliu is missing"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg)
		if got := h.sh("stat -c %U " + local + "/bin/helloworld-yliu"); got != "tend-tester\n" {
			t.Fatalf("owner: %q", got)
		}

		// Removing it uninstalls it; ~/.local/bin stays.
		if got := summary(h.apply(h.graph(""))); got != "cargo_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		if cargoPresent(h, local+"/bin/helloworld-yliu") || cargoInstalled(s, "helloworld-yliu") != "" || !h.exists(local+"/bin") {
			t.Fatal(h.sh("ls -lA " + local + " " + local + "/bin"))
		}
	})
}

func TestCargoPackageAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		exe := s.bin + "/helloworld-yliu"
		s.fixture("cargo install --root "+s.prefix+" helloworld-yliu@0.1.0",
			cargoUninstall(s, "helloworld-yliu"))

		// Unpinned, an adopted crate is left as it is; forget leaves it.
		before := h.sh("stat -c '%i %Y' " + exe + " " + s.prefix + "/.crates2.json")
		if got := summary(h.apply(cargoHello(s, ""))); got != "cargo_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("cargo_package.hello", "forget")))
		if after := h.sh("stat -c '%i %Y' " + exe + " " + s.prefix + "/.crates2.json"); after != before || cargoInstalled(s, "helloworld-yliu") != "0.1.0" {
			t.Fatalf("changed: %q, was %q", after, before)
		}

		if got := summary(h.apply(cargoHello(s, "0.1.1"))); got != "cargo_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.1" {
			t.Fatalf("version %q", v)
		}
		// Removing it needs a decision; delete uninstalls it.
		h.undecided(h.graph(""), "cargo_package.hello")
		if got := summary(h.apply(h.graph(removed("cargo_package.hello", "delete")))); got != "cargo_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "" || cargoPresent(h, exe) {
			t.Fatalf("left: version %q", v)
		}
	})
}

func TestCargoPackageGit(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		v1, _ := cargoRepo(h)
		cfg := func(name, git, rest string) *graph.Graph {
			return h.graph(`
cargo_package "t" {
  name = "` + name + `"
  git  = "` + git + `"
  ` + rest + `` + s.attr() + `
}`)
		}
		const url = "file://" + cargoRepoDir
		bin := s.bin

		// file://localhost/<dir> is the repository cargo records as
		// file:///<dir>: the install matches it, and the next plan is empty.
		if got := summary(h.apply(cfg("tend-cargo-test", "file://localhost"+cargoRepoDir, `tag = "v1.0.0"`))); got != "cargo_package.t:create" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "1.0.0 base none")
		p := h.apply(cfg("tend-cargo-test", url, `tag = "v2.0.0"`))
		if got := summary(p); got != "cargo_package.t:update" || p.Changes[0].Diff[0].Attr != "source" || p.Changes[0].Diff[0].New != "git "+url+" tag v2.0.0" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		cargoSays(h, bin, "2.0.0 base none")
		atV1 := `rev = "` + v1 + `"`
		if got := summary(h.apply(cfg("tend-cargo-test", url, atV1))); got != "cargo_package.t:update" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "1.0.0 base none")

		// Features: exactly these, without the default ones.
		extra := atV1 + "\n  features = [\"extra\"]\n  default_features = false"
		if got := summary(h.apply(cfg("tend-cargo-test", url, extra))); got != "cargo_package.t:update" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "1.0.0 extra none")

		// Reinstalled by hand without them: drift on both, fixed.
		cargoInstall(s, "--git "+url+" --rev "+v1+" tend-cargo-test")
		p = h.plan(cfg("tend-cargo-test", url, extra))
		var attrs []string
		for _, d := range p.Drift {
			for _, f := range d.Diff {
				attrs = append(attrs, f.Attr)
			}
		}
		if slices.Sort(attrs); !slices.Equal(attrs, []string{"default_features", "features"}) || summary(p) != "cargo_package.t:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("tend-cargo-test", url, extra))
		cargoSays(h, bin, "1.0.0 extra none")

		// One executable of two removed: cargo holds the crate up to date,
		// so tend forces the rebuild.
		h.sh("rm " + bin + "/tct2")
		p = h.plan(cfg("tend-cargo-test", url, extra))
		if len(p.Drift) != 1 || !slices.Equal(cargoProblemsIn(p.Drift[0].Diff[0].New), []string{bin + "/tct2 is missing"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("tend-cargo-test", url, extra))
		cargoSays(h, bin, "1.0.0 extra none")

		// The same repository written another way is no change.
		if p := h.plan(cfg("tend-cargo-test", url+"/", extra)); !p.Empty() || p.HasDrift() {
			t.Fatalf("trailing slash: %s %+v", summary(p), p.Drift)
		}

		// A package the repository lacks, or a version it does not hold:
		// cargo's errors, and the build there stays.
		for _, tc := range []struct {
			g    *graph.Graph
			want string
		}{
			{cfg("other", url, atV1), "could not find `other`"},
			{cfg("tend-cargo-test", url, atV1+"\n  version = \"3.0.0\""), "with version `=3.0.0`"},
		} {
			if err := cargoApplyErr(h, tc.g); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			cargoSays(h, bin, "1.0.0 extra none")
			if got := cargoInstalled(s, "other"); got != "" {
				t.Fatalf("other installed: %s", got)
			}
		}

		if got := summary(h.apply(h.graph(""))); got != "cargo_package.t:delete" {
			t.Fatalf("got %s", got)
		}
		if cargoPresent(h, bin+"/tct") || cargoPresent(h, bin+"/tct2") || cargoInstalled(s, "tend-cargo-test") != "" {
			t.Fatal("tend-cargo-test is left")
		}
	})
}

func TestCargoPackagePathAndTriggers(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		cargoRepo(h)
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		bin := s.bin
		crate := `
cargo_package "t" {
  name     = "tend-cargo-test"
  user     = "tend-tester"
  path     = "` + cargoRepoDir + `"
}`
		stamp := func(content string) string {
			return `
cargo_package "t" {
  name         = "tend-cargo-test"
  user         = "tend-tester"
  path         = "` + cargoRepoDir + `"
  triggered_by = [file.stamp]
}
file "stamp" {
  path    = "` + cargoRepoDir + `/src/stamp.txt"
  content = "` + content + `\n"
}`
		}
		// The user builds root's checkout, which stays as it was.
		if got := summary(h.apply(h.graph(crate))); got != "cargo_package.t:create" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "2.0.0 base none")
		if got := h.sh("stat -c %U " + bin + "/tct; git -C " + cargoRepoDir + " status --porcelain --ignored"); got != "tend-tester\n" {
			t.Fatalf("owner, and the checkout's changes: %q", got)
		}

		// The directory goes on to 2.0.1. Without a version that is no
		// change; the version it holds is installed, and with one it does
		// not hold, or no directory, the build there stays.
		h.sh("sed -i 's/^version = \"2.0.0\"/version = \"2.0.1\"/' " + cargoRepoDir + "/Cargo.toml " + cargoRepoDir + "/Cargo.lock")
		if p := h.plan(h.graph(crate)); !p.Empty() || p.HasDrift() {
			t.Fatalf("a newer directory: %s %+v", summary(p), p.Drift)
		}
		pinned := func(path, version string) *graph.Graph {
			return h.graph(`
cargo_package "t" {
  name    = "tend-cargo-test"
  user    = "tend-tester"
  path    = "` + path + `"
  version = "` + version + `"
}`)
		}
		if got := summary(h.apply(pinned(cargoRepoDir, "2.0.1"))); got != "cargo_package.t:update" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "2.0.1 base none")
		for _, g := range []*graph.Graph{pinned(cargoRepoDir, "2.0.2"), pinned(cargoRepoDir+"-missing", "2.0.1")} {
			if err := cargoApplyErr(h, g); err == nil {
				t.Fatal("a version the directory lacks, or no directory: no error")
			}
			cargoSays(h, bin, "2.0.1 base none")
		}
		h.sh("git -C " + cargoRepoDir + " checkout -q .")

		// A source changed under the same version is rebuilt when what
		// changes it does.
		if got := summary(h.apply(h.graph(stamp("one")))); got != "file.stamp:create(adopt) cargo_package.t:trigger" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "2.0.0 base one")
		if got := summary(h.apply(h.graph(stamp("two")))); got != "file.stamp:update cargo_package.t:trigger" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "2.0.0 base two")

		if got := summary(h.apply(h.graph(removed("file.stamp", "forget")))); !strings.Contains(got, "cargo_package.t:delete") {
			t.Fatalf("got %s", got)
		}
		if cargoPresent(h, bin+"/tct") {
			t.Fatal("not removed")
		}
	})
}

func TestCargoPackageRemovedWithExecutableMissing(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		cargoRepo(h)
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		local := s.prefix
		g := h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  user = "tend-tester"
  git  = "file://` + cargoRepoDir + `"
  tag  = "v2.0.0"
}`)
		h.apply(g)
		cargoSays(h, local+"/bin", "2.0.0 base none")
		h.sh("rm " + local + "/bin/tct2")
		if got := summary(h.apply(h.graph(""))); got != "cargo_package.t:delete" {
			t.Fatalf("got %s", got)
		}
		if cargoPresent(h, local+"/bin/tct") || cargoPresent(h, local+"/bin/tct2") || cargoInstalled(s, "tend-cargo-test") != "" {
			t.Fatal(h.sh("ls -lA " + local + "/bin; cat " + local + "/.crates2.json"))
		}
	})
}

func TestCargoPackageErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			err := cargoApplyErr(h, g)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %s", err, want)
			}
			// Nothing recorded: the next plan creates it again.
			if p := h.plan(g); len(p.Changes) != 1 || p.Changes[0].Action != "create" || p.Changes[0].Adopt {
				t.Fatalf("next plan: %s", summary(p))
			}
		}

		// Without cargo the plan works, and the apply says what to do. On the
		// Mac it is Homebrew's, which root does not run.
		if h.mac {
			fails(cargoHello(everyScope(h), "0.1.1"), `root has no cargo: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. Set user, such as user = host.user, and install cargo for that user first, with brew_package "rust" in depends_on`)
		} else if h.root("command -v cargo").Run() != nil {
			fails(cargoHello(everyScope(h), "0.1.1"), "cargo is not installed: install it first, with an apt_package or dnf_package in depends_on")
		}
		cargoTool(h)
		s := mainScope(h)

		// cargo's own errors: a crate the registry lacks, a library.
		fails(h.graph(`
cargo_package "missing" {
  name = "tend-cargo-no-such-crate-4f1c"`+s.attr()+`
}`), "could not find `tend-cargo-no-such-crate-4f1c`")
		fails(h.graph(`
cargo_package "itoa" {
  name    = "itoa"
  version = "1.0.11"`+s.attr()+`
}`), "because it has no binaries")
		if got := cargoInstalled(s, "itoa"); got != "" {
			t.Fatalf("itoa recorded: %s", got)
		}
		fails(h.graph(`
cargo_package "nodir" {
  name = "tend-cargo-test"
  path = "/var/tmp/tend-cargo-nosuch"`+s.attr()+`
}`), "/var/tmp/tend-cargo-nosuch")

		// An executable another file holds: cargo refuses, and the file
		// stays.
		s.fixture("mkdir -p "+s.bin+" && printf keep > "+s.bin+"/helloworld-yliu", "rm -f "+s.bin+"/helloworld-yliu")
		fails(cargoHello(s, "0.1.1"), "already exists in destination")
		if got := h.sh("cat " + s.bin + "/helloworld-yliu"); got != "keep" || cargoInstalled(s, "helloworld-yliu") != "" {
			t.Fatalf("%s/helloworld-yliu: %q", s.bin, got)
		}
		h.sh("rm " + s.bin + "/helloworld-yliu")

		// A user without a home, or no user at all.
		if !h.mac {
			h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
			fails(cargoHello(userScope(h, "tend-svc"), "0.1.1"), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on")
		}
		fails(cargoHello(userScope(h, "tend-nobody"), "0.1.1"), "user tend-nobody does not exist")

		// A user whose ~/.local is a link out of the home: tend follows
		// none, as the doc says, and the plan says why.
		h.user("tend-away")
		home, elsewhere := h.home("tend-away"), h.scratch("cargo-local")
		h.sh("chown tend-away " + elsewhere + " && ln -s " + elsewhere + " " + home + "/.local")
		_, err := h.target.Plan(context.Background(), cargoHello(userScope(h, "tend-away"), "0.1.1"))
		if want := home + "/.local/.crates2.json leads outside " + home + ": tend follows only relative links inside the home"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %s", err, want)
		}
	})
}

func TestCargoPackageFindsRustup(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		h.user("tend-tester")
		s, home := userScope(h, "tend-tester"), h.home("tend-tester")
		cargo := strings.TrimSpace(s.run("command -v cargo"))
		// rustup's cargo in the user's ~/.cargo/bin, standing in: it logs
		// its arguments, then runs the distribution's.
		log := home + "/.cargo/rustup.log"
		script := "#!/bin/sh\necho \"$*\" >> " + log + "\nexec " + cargo + " \"$@\"\n"
		own := home + "/.cargo/bin/cargo"
		s.run("mkdir -p " + home + "/.cargo/bin && printf '%s' " + quote(script) + " > " + own + " && chmod 755 " + own)

		h.apply(cargoHello(userScope(h, "tend-tester"), "0.1.1"))
		if got := h.sh("cat " + log); !strings.HasPrefix(got, "install --root "+s.prefix+" --target-dir "+home+"/.cargo/tend-build ") ||
			!strings.HasSuffix(got, " --locked helloworld-yliu@0.1.1\n") || strings.Count(got, "\n") != 1 {
			t.Fatalf("rustup's cargo ran: %q", got)
		}
		// Every user's crate is root's: the user's cargo is not run.
		if !h.mac {
			h.apply(h.graph(`
cargo_package "hello" {
  name    = "helloworld-yliu"
  version = "0.1.1"
  user    = "tend-tester"
}
cargo_package "root" {
  name    = "helloworld-yliu"
  version = "0.1.1"
}`))
			if got := strings.Count(h.sh("cat "+log), "\n"); got != 1 {
				t.Fatalf("the user's cargo ran %d times", got)
			}
		}
		// Without it, the cargo on PATH.
		h.sh("rm " + own)
		for _, c := range h.apply(h.graph("")).Changes {
			if c.Action != engine.Delete {
				t.Fatalf("got %s of %s", c.Action, c.Address)
			}
		}
		if cargoInstalled(s, "helloworld-yliu") != "" || !h.mac && cargoInstalled(everyScope(h), "helloworld-yliu") != "" {
			t.Fatal("left installed")
		}
	})
}

func TestCargoPackageOldCargoLockfile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		const dir = "/var/tmp/tend-cargo-v4"
		h.fixture("rm -rf "+dir+" && "+cargoCrate(dir, "4.0.0", 4), "rm -rf "+dir)
		crate := func(deps string) string {
			return `
cargo_package "t" {
  name       = "tend-cargo-test"
  path       = "` + dir + `"
  depends_on = [` + deps + `]` + s.attr() + `
}`
		}
		// cargo reads a Cargo.lock of version 4 from 1.78.
		v := strings.Fields(s.run("cargo --version"))
		minor := 0
		if parts := strings.Split(v[1], "."); len(parts) > 1 {
			minor, _ = strconv.Atoi(parts[1])
		}
		if minor >= 78 {
			h.apply(h.graph(crate("")))
			cargoSays(h, s.bin, "4.0.0 base none")
			return
		}
		if h.os.ID != "ubuntu" {
			t.Fatalf("cargo %s on %s", v[1], h.os.ID)
		}
		cargo := strings.TrimSpace(h.sh("command -v cargo"))
		err := cargoApplyErr(h, h.graph(crate("")))
		if want := cargo + " is too old for this crate's Cargo.lock (it needs cargo 1.78 or later): link a newer cargo into " + s.bin + " with a symlink resource, such as Ubuntu's /usr/bin/cargo-1.91, with its rustc-1.91 as " + s.bin + "/rustc, or use rustup"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		// With Ubuntu's cargo-1.91 and its rustc linked first on PATH.
		h.apply(h.graph(crate("symlink.cargo, symlink.rustc") + `
apt_package "cargo_191" {
  name = "cargo-1.91"
}
symlink "cargo" {
  path       = "` + s.bin + `/cargo"
  target     = "/usr/bin/cargo-1.91"
  depends_on = [apt_package.cargo_191]
}
symlink "rustc" {
  path       = "` + s.bin + `/rustc"
  target     = "/usr/bin/rustc-1.91"
  depends_on = [apt_package.cargo_191]
}`))
		cargoSays(h, s.bin, "4.0.0 base none")
		if got := h.sh("grep -o '\"rustc\":\"rustc [0-9.]*' " + s.prefix + "/.crates2.json"); !strings.HasPrefix(got, `"rustc":"rustc 1.91.`) {
			t.Fatalf("built by %q", got)
		}
	})
}

func TestCargoPackageInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.absent("cargo")
		// The tool of each family in depends_on: the other family's adds
		// nothing.
		g := h.graph(`
apt_package "cargo" {
  when = host.os.family == "debian"
  name = "cargo"
}
dnf_package "cargo" {
  when = host.os.family == "rhel"
  name = "cargo"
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
cargo_package "hello" {
  name       = "helloworld-yliu"
  user       = "tend-dev"
  version    = "0.1.1"
  depends_on = [apt_package.cargo, dnf_package.cargo, directory.home]
}`)
		if got := summary(h.apply(g)); !strings.HasSuffix(got, "cargo_package.hello:create") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U /home/tend-dev/.local/bin/helloworld-yliu; /home/tend-dev/.local/bin/helloworld-yliu"); got != "tend-dev\nHello, world!\n" {
			t.Fatalf("got %q", got)
		}
		// Removal goes in reverse: the crate first, while cargo is there.
		if got := summary(h.apply(h.graph(""))); !strings.Contains(got, "cargo_package.hello:delete") {
			t.Fatalf("got %s", got)
		}
		if h.exists("/home/tend-dev") {
			t.Fatal("/home/tend-dev is left")
		}
	})
}

func TestCargoPackageSELinuxLabels(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("needs SELinux")
		}
		cargoTool(h)
		h.user("tend-tester")
		const exe = "/usr/local/bin/helloworld-yliu"
		const userExe = "/home/tend-tester/.local/bin/helloworld-yliu"
		// A service runs the every-user executable: a confined domain
		// that a label kept from the build directory would stop.
		h.apply(h.graph(`
cargo_package "hello" {
  name    = "helloworld-yliu"
  version = "0.1.1"
}
cargo_package "mine" {
  name    = "helloworld-yliu"
  version = "0.1.1"
  user    = "tend-tester"
}
systemd_service "hello" {
  name       = "tend-cargo-hello"
  enabled    = false
  unit_file  = <<-EOT
    [Service]
    Type=oneshot
    RemainAfterExit=yes
    ExecStart=` + exe + `
  EOT
  depends_on = [cargo_package.hello]
}`))
		if got := h.sh("stat -c %C " + exe); !strings.Contains(got, ":bin_t:") {
			t.Fatalf("label %q", got)
		}
		if got := h.sh("restorecon -n -v " + exe + " " + userExe); got != "" {
			t.Fatalf("labels the policy would change: %s", got)
		}
		if got := h.sh("systemctl show -p ActiveState --value tend-cargo-hello; systemctl show -p ExecMainStatus --value tend-cargo-hello"); got != "active\n0\n" {
			t.Fatalf("the service: %q", got)
		}
	})
}

// cargoListed is cargo install --list's versions of name in s, one per
// line.
func cargoListed(s langScope, name string) string {
	s.h.t.Helper()
	return s.run("cargo install --list --root " + s.prefix + " | sed -n 's/^" + name + " v\\([^ :]*\\).*/\\1/p'")
}

// A version with none of the executables of the one before: cargo keeps
// the old install, its record and executables, beside the new one. tend
// keeps one install: it uninstalls the old one after its own update, and
// as a problem when a person's install left it.
func TestCargoPackageExecutablesRenamed(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		const dir = "/var/tmp/tend-cargo-ren"
		const url = "file://" + dir
		bin := s.bin
		cargoRepoIn(h, dir, true)
		// Whatever a failure leaves.
		s.fixture("true", "for v in 1.0.0 3.0.0; do cargo uninstall --root "+s.prefix+" tend-cargo-test@$v; done >/dev/null 2>&1; true")
		cfg := func(tag string) *graph.Graph {
			return h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  git  = "` + url + `"
  tag  = "` + tag + `"` + s.attr() + `
}`)
		}
		byHand := func() {
			t.Helper()
			cargoInstall(s, "--git "+url+" --tag v1.0.0 tend-cargo-test")
			if got := cargoListed(s, "tend-cargo-test"); got != "1.0.0\n3.0.0\n" {
				t.Fatalf("installs %q", got)
			}
		}
		// Only 3.0.0, whose tct3 prints its version and no features.
		only3 := func() {
			t.Helper()
			if got := cargoListed(s, "tend-cargo-test"); got != "3.0.0\n" || cargoPresent(h, bin+"/tct") || cargoPresent(h, bin+"/tct2") || h.sh(bin+"/tct3") != "3.0.0  none\n" {
				t.Fatalf("installs %q: %s", got, h.sh("ls "+bin))
			}
		}

		h.apply(cfg("v1.0.0"))
		cargoSays(h, bin, "1.0.0 base none")
		if got := summary(h.apply(cfg("v3.0.0"))); got != "cargo_package.t:update" {
			t.Fatalf("got %s", got)
		}
		only3()

		// 1.0.0 installed by hand stays beside it: a problem, fixed.
		byHand()
		p := h.plan(cfg("v3.0.0"))
		if len(p.Drift) != 1 || summary(p) != "cargo_package.t:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		problems := cargoProblemsIn(p.Drift[0].Diff[0].New)
		if len(problems) != 1 || !strings.HasPrefix(problems[0], "tend-cargo-test 1.0.0 (git+"+url+"?tag=v1.0.0#") || !strings.HasSuffix(problems[0], ") is installed too") {
			t.Fatalf("problems %q", problems)
		}
		h.apply(cfg("v3.0.0"))
		only3()

		// Removal takes both.
		byHand()
		if got := summary(h.apply(h.graph(""))); got != "cargo_package.t:delete" {
			t.Fatalf("got %s", got)
		}
		if got := cargoListed(s, "tend-cargo-test"); got != "" || cargoPresent(h, bin+"/tct") || cargoPresent(h, bin+"/tct3") {
			t.Fatalf("left: %q", got)
		}
	})
}

// features is "exactly these, besides the default ones": a build with
// every feature on (--all-features) differs from it, and is drift. tend
// builds for release, whatever profile a build by hand used.
func TestCargoPackageAllFeatures(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		cargoRepo(h)
		const url = "file://" + cargoRepoDir
		bin := s.bin
		s.fixture("cargo install --root "+s.prefix+" --git "+url+" --tag v1.0.0 --all-features --debug tend-cargo-test",
			cargoUninstall(s, "tend-cargo-test"))
		cargoSays(h, bin, "1.0.0 base,extra none")
		profileIs := func() string {
			t.Helper()
			return h.sh(`grep -o '"tend-cargo-test [^"]*":{[^}]*}' ` + s.prefix + `/.crates2.json | grep -o '"profile":"[a-z]*"'`)
		}
		// "dev" for cargo 1.75, "debug" for 1.100.
		if got := profileIs(); got != `"profile":"dev"`+"\n" && got != `"profile":"debug"`+"\n" {
			t.Fatalf("profile of a debug build: %q", got)
		}
		cfg := func(tag string) *graph.Graph {
			return h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  git  = "` + url + `"
  tag  = "` + tag + `"` + s.attr() + `
}`)
		}

		// Adopted under another tag: rebuilt with the default features
		// alone, for release.
		if got := summary(h.apply(cfg("v2.0.0"))); got != "cargo_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "2.0.0 base none")
		if got := profileIs(); got != `"profile":"release"`+"\n" {
			t.Fatalf("profile %q", got)
		}

		// Rebuilt by hand with every feature: drift, fixed.
		cargoInstall(s, "--git "+url+" --tag v2.0.0 --all-features tend-cargo-test")
		cargoSays(h, bin, "2.0.0 base,extra none")
		p := h.plan(cfg("v2.0.0"))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "all_features" || summary(p) != "cargo_package.t:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("v2.0.0"))
		cargoSays(h, bin, "2.0.0 base none")
		h.apply(h.graph(removed("cargo_package.t", "delete")))
	})
}

// A crate a person installed from a URL with a token in it, as for a
// private repository: cargo records the URL as given. tend's plans, state
// and logs never show the token: it reads the source
// without it and builds from there, with git's own credentials.
func TestCargoPackageAdoptedCredentials(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		if h.root("command -v python3").Run() != nil {
			h.install("python3")
		}
		cargoRepo(h)
		const srv = "/var/tmp/tend-cargo-http"
		const remote = "127.0.0.1:18999/r.git"
		const secret = "s3cret-tok3n"
		// A git server over dumb HTTP, which takes any user and password.
		// Its shell keeps none of the session's descriptors: bash waits in
		// it for python, and the session would not end.
		h.fixture("rm -rf "+srv+" && mkdir -p "+srv+" && git clone -q --bare "+cargoRepoDir+" "+srv+"/r.git && git -C "+srv+"/r.git update-server-info",
			"pkill -f 'http[.]server 18999'; rm -rf "+srv)
		s.run("{ (cd " + srv + " && exec python3 -m http.server 18999 --bind 127.0.0.1) </dev/null >/dev/null 2>&1 & }" +
			" && for i in $(seq 20); do git ls-remote -q http://" + remote + " >/dev/null 2>&1 && break; sleep 0.5; done && git ls-remote -q http://" + remote + " >/dev/null")
		// git's own fetch, as a private repository needs (and
		// cargo's own does not speak dumb HTTP).
		s.fixture("test ! -e ~/.cargo/config.toml && mkdir -p ~/.cargo && printf '[net]\\ngit-fetch-with-cli = true\\n' > ~/.cargo/config.toml",
			"rm -f ~/.cargo/config.toml")
		s.fixture("cargo install -q --root "+s.prefix+" --git http://tend:"+secret+"@"+remote+" --tag v1.0.0 tend-cargo-test",
			cargoUninstall(s, "tend-cargo-test"))
		if got := h.sh("cat " + s.prefix + "/.crates2.json"); !strings.Contains(got, secret) {
			t.Fatalf("cargo did not record the token: %s", got)
		}

		g := h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  git  = "http://` + remote + `"
  tag  = "v2.0.0"` + s.attr() + `
}`)
		p := h.plan(g)
		if b, _ := json.Marshal(p); strings.Contains(string(b), secret) || summary(p) != "cargo_package.t:create(adopt)" ||
			p.Changes[0].Diff[0].Old != "git http://127.0.0.1:18999/r tag v1.0.0" {
			t.Fatalf("plan: %s", b)
		}
		var logs []string
		apply := func(g *graph.Graph) {
			t.Helper()
			if _, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) { logs = append(logs, e.Message) }); err != nil {
				t.Fatal(err)
			}
		}
		apply(g)
		cargoSays(h, s.bin, "2.0.0 base none")
		if got := h.sh("grep -rl " + secret + " " + h.stateDir() + " || true"); got != "" {
			t.Errorf("the state keeps the token: %s", got)
		}
		apply(h.graph(removed("cargo_package.t", "delete")))
		for _, l := range logs {
			if strings.Contains(l, secret) {
				t.Errorf("a log shows the token: %s", l)
			}
		}
	})
}

// On SELinux hosts, every executable cargo builds for tend gets the
// policy's label: after an adoption's rebuild and a trigger's, a service can
// still run it.
func TestCargoPackageSELinuxRebuilds(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("needs SELinux")
		}
		cargoTool(h)
		s := everyScope(h)
		const exe = "/usr/local/bin/helloworld-yliu"
		const dir = "/var/tmp/tend-cargo-se"
		cargoRepoIn(h, dir, false)
		s.fixture("cargo install -q --root "+s.prefix+" helloworld-yliu@0.1.0",
			cargoUninstall(s, "helloworld-yliu"))
		runs := func(what, path string) {
			t.Helper()
			if got := h.sh("stat -c %C " + path); !strings.Contains(got, ":bin_t:") {
				t.Errorf("%s: label %q", what, got)
			}
			if out, err := h.try("systemd-run --wait --quiet -p Type=oneshot " + path); err != nil {
				t.Errorf("%s: a service running %s: %v: %s", what, path, err, out)
			}
		}
		cfg := func(content string) *graph.Graph {
			return h.graph(`
cargo_package "hello" {
  name    = "helloworld-yliu"
  version = "0.1.1"
}
cargo_package "t" {
  name         = "tend-cargo-test"
  path         = "` + dir + `"
  triggered_by = [file.stamp]
}
file "stamp" {
  path    = "` + dir + `/src/stamp.txt"
  content = "` + content + `\n"
}`)
		}
		if got := summary(h.apply(cfg("one"))); !strings.Contains(got, "cargo_package.hello:create(adopt)") {
			t.Fatalf("got %s", got)
		}
		runs("adopted and rebuilt", exe)
		runs("created", "/usr/local/bin/tct")
		if got := summary(h.apply(cfg("two"))); !strings.Contains(got, "cargo_package.t:trigger") {
			t.Fatalf("got %s", got)
		}
		runs("triggered", "/usr/local/bin/tct")
		h.apply(h.graph(removed("cargo_package.hello", "delete") + removed("file.stamp", "forget")))
	})
}

// A source as cargo records it: a tag with "+" (semver's build metadata,
// as v1.0.0+b), which cargo writes raw, not as a URL query, and a git URL
// written "file:///" + an absolute path, as "file:///${dir}" makes it,
// whose four slashes cargo records as three. Both install, converge and
// are adopted as written.
func TestCargoPackageSourcesAsRecorded(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		v1, _ := cargoRepo(h)
		h.sh("git -C " + cargoRepoDir + " tag 'v1.0.0+b' " + v1)
		bin := s.bin
		s.fixture("true", cargoUninstall(s, "tend-cargo-test"))
		// cargo's record, as cargo wrote it: cargo 1.75's install --list
		// reads the tag back as a URL query, "v1.0.0 b".
		recorded := func() {
			t.Helper()
			key := `"tend-cargo-test 1.0.0 (git+file://` + cargoRepoDir + `?tag=v1.0.0+b#` + v1 + `)"`
			if h.root("grep -qF "+quote(key)+" "+s.prefix+"/.crates2.json").Run() != nil {
				t.Fatalf("no %s in %s", key, h.sh("cat "+s.prefix+"/.crates2.json"))
			}
		}
		cfg := h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  git  = "file:///` + cargoRepoDir + `"
  tag  = "v1.0.0+b"` + s.attr() + `
}`)
		if got := summary(h.apply(cfg)); got != "cargo_package.t:create" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "1.0.0 base none")
		recorded()
		if got := summary(h.apply(h.graph(""))); got != "cargo_package.t:delete" {
			t.Fatalf("got %s", got)
		}

		// Installed by hand from that tag: adopted with nothing to change.
		cargoInstall(s, "-q --git file://"+cargoRepoDir+" --tag 'v1.0.0+b' tend-cargo-test")
		p := h.plan(cfg)
		if got := summary(p); got != "cargo_package.t:create(adopt)" || len(p.Changes[0].Diff) != 0 {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		h.apply(cfg)
		// A trigger's rebuild asks cargo for the tag it recorded.
		h.apply(h.graph(`
cargo_package "t" {
  name         = "tend-cargo-test"
  git          = "file:///` + cargoRepoDir + `"
  tag          = "v1.0.0+b"
  triggered_by = [file.stamp]` + s.attr() + `
}
file "stamp" {
  path    = "/var/tmp/tend-cargo-stamp"
  content = "one\n"
}`))
		cargoSays(h, bin, "1.0.0 base none")
		recorded()
		h.apply(h.graph(removed("cargo_package.t", "delete")))
	})
}

// A version with build metadata names the release cargo installs for it:
// helloworld-yliu@0.1.1+meta is recorded as 0.1.1.
func TestCargoPackageVersionMetadata(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		s := mainScope(h)
		s.fixture("cargo install -q --root "+s.prefix+" helloworld-yliu@0.1.0",
			cargoUninstall(s, "helloworld-yliu"))
		p := h.apply(cargoHello(s, "0.1.1+meta"))
		if got := summary(p); got != "cargo_package.hello:create(adopt)" || len(p.Changes[0].Diff) != 1 ||
			p.Changes[0].Diff[0].Old != "0.1.0" || p.Changes[0].Diff[0].New != "0.1.1" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.1" {
			t.Fatalf("version %q", v)
		}
		// The same release written without it: no change.
		if p := h.plan(cargoHello(s, "0.1.1")); !p.Empty() || p.HasDrift() {
			t.Fatalf("0.1.1: %s %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(removed("cargo_package.hello", "delete")))
	})
}

// A create that cargo completes but whose result tend's check refuses
// leaves nothing, so that the next plan does not adopt tend's own build; an
// update leaves the build, which the next apply fixes. The user's rustup cargo
// stands in for a build that goes wrong: it runs the distribution's, then,
// after a build of the tag in ~/tend-break, deletes tct2.
func TestCargoPackageRefusedBuild(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		cargoRepo(h)
		h.user("tend-tester")
		s, home := userScope(h, "tend-tester"), h.home("tend-tester")
		bin := s.bin
		cargo := strings.TrimSpace(s.run("command -v cargo"))
		script := "#!/bin/sh\n" + cargo + " \"$@\" || exit\n" +
			"b=$(cat " + home + "/tend-break 2>/dev/null) || exit 0\n" +
			"case \" $* \" in *\" --tag $b \"*) rm -f " + bin + "/tct2 ;; esac\n"
		own := home + "/.cargo/bin/cargo"
		s.run("mkdir -p " + home + "/.cargo/bin && printf '%s' " + quote(script) + " > " + own + " && chmod 755 " + own)
		breaks := func(tag string) {
			t.Helper()
			h.sh("echo " + tag + " > " + home + "/tend-break")
		}
		cfg := func(tag string) *graph.Graph {
			return h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  user = "tend-tester"
  git  = "file://` + cargoRepoDir + `"
  tag  = "` + tag + `"
}`)
		}
		fails := func(g *graph.Graph) {
			t.Helper()
			if err := cargoApplyErr(h, g); err == nil || !strings.Contains(err.Error(), bin+"/tct2 is missing") {
				t.Fatalf("err = %v", err)
			}
		}
		says := func(want string) {
			t.Helper()
			cargoSays(h, bin, want)
			if got := cargoListed(s, "tend-cargo-test"); got != strings.Fields(want)[0]+"\n" {
				t.Fatalf("installs %q", got)
			}
		}

		breaks("v1.0.0")
		fails(cfg("v1.0.0"))
		if got := cargoListed(s, "tend-cargo-test"); got != "" || cargoPresent(h, bin+"/tct") {
			t.Fatalf("left: %q", got)
		}
		if got := summary(h.plan(cfg("v1.0.0"))); got != "cargo_package.t:create" {
			t.Fatalf("next plan: %s", got)
		}

		breaks("none")
		h.apply(cfg("v1.0.0"))
		says("1.0.0 base none")
		breaks("v2.0.0")
		fails(cfg("v2.0.0"))
		breaks("none")
		if got := summary(h.apply(cfg("v2.0.0"))); got != "cargo_package.t:update" {
			t.Fatalf("got %s", got)
		}
		says("2.0.0 base none")
		h.apply(h.graph(""))
	})
}

// root's ~/.cargo a link to a directory elsewhere, as when /root is
// small: cargo builds there (it is cargo's home too), and so does tend for
// every user: only root makes links in /root.
func TestCargoPackageRootCargoLink(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cargoTool(h)
		s := everyScope(h)
		const elsewhere = "/var/tmp/tend-root-cargo"
		h.fixture("test ! -e /root/.cargo.tend-aside && { test ! -e /root/.cargo || mv /root/.cargo /root/.cargo.tend-aside; } && rm -rf "+elsewhere+" && mkdir "+elsewhere+" && ln -s "+elsewhere+" /root/.cargo",
			"rm -f /root/.cargo; rm -rf "+elsewhere+"; test ! -e /root/.cargo.tend-aside || mv /root/.cargo.tend-aside /root/.cargo")
		if got := summary(h.apply(cargoHello(s, "0.1.1"))); got != "cargo_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "0.1.1" {
			t.Fatalf("version %q", v)
		}
		if got := h.sh("ls -A " + elsewhere); strings.Contains(got, "tend-build") {
			t.Fatalf("build directory left: %s", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "cargo_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		if v := cargoInstalled(s, "helloworld-yliu"); v != "" {
			t.Fatalf("left: %q", v)
		}
	})
}

// cargoScript puts a script of a person's own, which prints mine, at path.
func cargoScript(path string) string {
	return "rm -f " + path + " && printf '#!/bin/sh\necho mine\n' > " + path + " && chmod 755 " + path
}

// A rebuild, for a trigger or a repair, builds the executables cargo
// installed: a crate a person installed with only some of them keeps those,
// and a program of theirs at the path of another stays. A directory is
// built with all of its executables, which may be others by now; cargo then
// refuses to overwrite what is not the crate's.
func TestCargoPackageSomeExecutables(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		cargoRepo(h)
		h.user("tend-tester")
		s := userScope(h, "tend-tester")
		local, bin := s.prefix, s.bin
		// some: the user has tct alone from source, and a script at tct2.
		some := func(source string) {
			t.Helper()
			h.as("tend-tester", "cd && cargo uninstall -q --root "+local+" tend-cargo-test 2>/dev/null; rm -rf "+bin+"; cp -r "+cargoRepoDir+" src-copy 2>/dev/null; "+
				"cargo install -q --root "+local+" "+source+" --bin tct tend-cargo-test && "+cargoScript(bin+"/tct2"))
		}
		cfg := func(source, build string) *graph.Graph {
			return h.graph(`
file "build" {
  path    = "/var/tmp/tend-cargo-build"
  content = "` + build + `"
}
cargo_package "t" {
  name     = "tend-cargo-test"
  user     = "tend-tester"
  ` + source + `
  triggered_by = [file.build]
  lifecycle {
    on_remove = "forget"
  }
}`)
		}
		kept := func(what string) {
			t.Helper()
			if got := h.sh(bin + "/tct; " + bin + "/tct2"); !strings.HasSuffix(got, " base none\nmine\n") {
				t.Fatalf("%s: %q", what, got)
			}
		}

		const git = `git = "file://` + cargoRepoDir + `"
  tag = "v1.0.0"`
		some("--git file://" + cargoRepoDir + " --tag v1.0.0")
		h.apply(cfg(git, "1"))
		kept("adopted")
		if got := summary(h.apply(cfg(git, "2"))); got != "file.build:update cargo_package.t:trigger" {
			t.Fatalf("got %s", got)
		}
		kept("a trigger")
		h.sh("rm " + bin + "/tct")
		if got := summary(h.apply(cfg(git, "2"))); got != "cargo_package.t:update" {
			t.Fatalf("got %s", got)
		}
		kept("a repair")
		h.apply(h.graph(""))

		// An example, which cargo records like the others.
		h.sh("mkdir " + cargoRepoDir + "/examples && cp " + cargoRepoDir + "/src/bin/tct2.rs " + cargoRepoDir + "/examples/tce.rs" +
			" && sed -i 's|[.][.]/stamp.txt|../src/stamp.txt|' " + cargoRepoDir + "/examples/tce.rs" +
			" && git -C " + cargoRepoDir + " add -A && git -C " + cargoRepoDir + " -c user.name=tend -c user.email=tend@example.com commit -q -m example" +
			" && git -C " + cargoRepoDir + " tag example")
		some("--git file://" + cargoRepoDir + " --tag example --example tce")
		example := func(build string) *graph.Graph { return cfg(strings.Replace(git, "v1.0.0", "example", 1), build) }
		h.apply(example("2"))
		h.apply(example("3"))
		kept("an example's trigger")
		h.sh("rm " + bin + "/tce")
		if got := summary(h.apply(example("3"))); got != "cargo_package.t:update" || h.sh(bin+"/tce") != "2.0.0 base none\n" {
			t.Fatalf("got %s", got)
		}
		kept("an example's repair")
		h.apply(h.graph(""))

		path := `path = "` + h.home("tend-tester") + `/src-copy"`
		refused := func(what, build string) {
			t.Helper()
			if err := cargoApplyErr(h, cfg(path, build)); err == nil || !strings.Contains(err.Error(), "binary `tct2` already exists in destination") {
				t.Fatalf("%s: err = %v", what, err)
			}
			kept(what)
		}
		// The apply makes what the crate is built from, so the build that was
		// there before is older: it is adopted and built again, and that is
		// due until it works.
		some("--path src-copy")
		refused("adopted, with its source made", "1")
		h.sh("rm " + bin + "/tct2")
		if got := summary(h.apply(cfg(path, "1"))); got != "cargo_package.t:trigger" {
			t.Fatalf("got %s", got)
		}
		cargoSays(h, bin, "2.0.0 base none")
		h.apply(h.graph(""))

		// With that there as it should be, adopting builds nothing.
		some("--path src-copy")
		h.sh("printf 1 > /var/tmp/tend-cargo-build && chmod 644 /var/tmp/tend-cargo-build")
		h.apply(cfg(path, "1"))
		kept("adopted, with its source")
		refused("a directory's trigger", "2")
		h.sh("rm " + bin + "/tct2")
		h.apply(cfg(path, "3"))
		cargoSays(h, bin, "2.0.0 base none")
		h.apply(h.graph(removed("file.build", "delete")))
	})
}

// What is at an executable's path and cargo did not build, a script or a
// link, is someone else's: a problem the plan shows. An apply that would
// overwrite it fails and names it, and removal leaves it.
func TestCargoPackageForeignProgram(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		cargoRepo(h)
		for _, s := range bothScopes(h) {
			bin := s.bin
			cfg := func(tag, build string) *graph.Graph {
				return h.graph(`
file "build" {
  path    = "/var/tmp/tend-cargo-build"
  content = "` + build + `"
}
cargo_package "t" {
  name         = "tend-cargo-test"
  user         = "` + s.user + `"
  git          = "file://` + cargoRepoDir + `"
  tag          = "` + tag + `"
  triggered_by = [file.build]
}`)
			}
			h.apply(cfg("v1.0.0", "1"))
			script := cargoScript(bin + "/tct")
			h.fixture(script, "rm -f "+bin+"/tct "+bin+"/tct2")
			foreign := bin + "/tct is not tend-cargo-test's executable"
			p := h.plan(cfg("v1.0.0", "1"))
			if len(p.Drift) != 1 || summary(p) != "cargo_package.t:update" || !slices.Equal(cargoProblemsIn(p.Drift[0].Diff[0].New), []string{foreign}) {
				t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
			}
			fails := func(what string, g *graph.Graph) {
				t.Helper()
				if err := cargoApplyErr(h, g); err == nil || !strings.Contains(err.Error(), foreign) {
					t.Fatalf("%s: err = %v", what, err)
				}
				if got := h.sh(bin + "/tct"); got != "mine\n" || cargoInstalled(s, "tend-cargo-test") != "1.0.0" {
					t.Fatalf("%s: tct: %q", what, got)
				}
			}
			fails("as it is", cfg("v1.0.0", "1"))
			fails("a trigger", cfg("v1.0.0", "2"))
			fails("another version", cfg("v2.0.0", "2"))
			h.sh("rm " + bin + "/tct2")
			fails("a repair", cfg("v1.0.0", "2"))

			// Out of the way, the apply goes ahead.
			h.sh("mv " + bin + "/tct " + bin + "/tend-cargo-mine")
			h.apply(cfg("v1.0.0", "2"))
			cargoSays(h, bin, "1.0.0 base none")

			// A link is no more cargo's than a script is.
			h.sh("mv " + bin + "/tend-cargo-mine " + bin + "/tct && ln -sf /usr/bin/env " + bin + "/tct2")
			before := h.sh("stat -c '%i %a %U' " + bin + "/tct " + bin + "/tct2")
			h.apply(h.graph(""))
			if got := h.sh("stat -c '%i %a %U' " + bin + "/tct " + bin + "/tct2"); got != before || cargoInstalled(s, "tend-cargo-test") != "" {
				t.Fatalf("%s: %q, was %q", bin, got, before)
			}
			if got := h.sh(bin + "/tct; readlink " + bin + "/tct2; ls -A " + bin + " | grep tend || true"); got != "mine\n/usr/bin/env\n" {
				t.Fatalf("%s: %q", bin, got)
			}
			h.sh("rm " + bin + "/tct " + bin + "/tct2")

			// Killed once cargo had uninstalled the crate, before the
			// script was back: the next apply, a removal or another
			// install, gives it its name.
			killed := func() {
				t.Helper()
				h.sh("rm -f " + bin + "/tct " + bin + "/tct2")
				h.apply(cfg("v1.0.0", "2"))
				h.sh(script + " && mv " + bin + "/tct " + bin + "/.tend-kept-tct && touch " + bin + "/tct")
				s.run("cargo uninstall -q --root " + s.prefix + " tend-cargo-test")
			}
			back := func(what string) {
				t.Helper()
				if got := h.sh("ls -A " + bin + " | grep tct; " + bin + "/tct"); got != "tct\nmine\n" {
					t.Fatalf("%s: %s: %q", what, bin, got)
				}
			}
			killed()
			h.apply(h.graph(""))
			back("removed")
			killed()
			if err := cargoApplyErr(h, cfg("v1.0.0", "2")); err == nil || !strings.Contains(err.Error(), "binary `tct` already exists in destination") {
				t.Fatalf("installed again: err = %v", err)
			}
			back("installed again")
			h.apply(h.graph(""))
			h.sh("rm " + bin + "/tct")
		}
	})
}

// A user's ~/.local/bin may be an absolute link inside their home: removal
// goes ahead with a script in place of one executable and the other missing.
func TestCargoPackageLinkedBin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cargoTool(h)
		cargoRepo(h)
		h.user("tend-tester")
		s, bin := userScope(h, "tend-tester"), h.home("tend-tester")+"/bin"
		h.as("tend-tester", "cd && mkdir bin .local && ln -s "+bin+" .local/bin")
		h.apply(h.graph(`
cargo_package "t" {
  name = "tend-cargo-test"
  user = "tend-tester"
  git  = "file://` + cargoRepoDir + `"
  tag  = "v1.0.0"
}`))
		cargoSays(h, bin, "1.0.0 base none")
		h.sh(cargoScript(bin+"/tct") + " && rm " + bin + "/tct2")
		h.apply(h.graph(""))
		if got := h.sh("ls -A " + bin + "; " + bin + "/tct"); got != "tct\nmine\n" || cargoInstalled(s, "tend-cargo-test") != "" {
			t.Fatalf("%s: %q", bin, got)
		}
	})
}
