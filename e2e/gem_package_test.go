package e2e

import (
	"context"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// gemRuby installs Ruby, with gem, outside tend: the RHEL family's ruby
// only recommends rubygems. It stays installed on a shared host.
func gemRuby(h *host) {
	h.t.Helper()
	if h.root("command -v gem").Run() == nil {
		return
	}
	if h.family == "rhel" {
		h.install("ruby", "rubygems")
	} else {
		h.install("ruby")
	}
}

// gemBuild installs Ruby and what native extensions build with. Ubuntu
// 26.04's gcc only recommends libc6-dev, and on the RHEL family
// RbConfig's flags name redhat-rpm-config's specs, which EL8's ruby-devel
// does not pull in.
func gemBuild(h *host) {
	h.t.Helper()
	if h.family == "debian" {
		h.install("ruby", "ruby-dev", "libc6-dev", "gcc", "make")
	} else {
		h.install("ruby", "ruby-devel", "redhat-rpm-config", "gcc", "make")
	}
}

// gemDir is where gem installs for every user: the RHEL family's local
// gem directory, else RubyGems' default.
func gemDir(h *host) string {
	h.t.Helper()
	return h.sh(`ruby -e 'l = Gem.respond_to?(:default_dirs) && Gem.default_dirs[:local]; print(l && !l[:gem_dir].to_s.empty? ? l[:gem_dir] : Gem.default_dir)'`)
}

// gemUserDir is RubyGems' user directory of user.
func gemUserDir(h *host, user string) string {
	h.t.Helper()
	return h.as(user, `ruby -e 'print Gem.user_dir'`)
}

// gemBy runs gem as root on the host, as a person would, in dir with the
// commands in /usr/local/bin: "install" or "uninstall" and its arguments.
func gemBy(h *host, dir, sub, args string) string {
	flags := " --no-user-install --install-dir " + dir + " --bindir /usr/local/bin"
	if sub == "install" {
		flags += " --no-document"
	} else {
		flags += " --executables --all --ignore-dependencies"
	}
	return "cd / && gem " + sub + flags + " " + args + " >/dev/null 2>&1"
}

// gemHas reports whether the spec of name at version is in dir.
func gemHas(h *host, dir, name, version string) bool {
	return h.exists(dir + "/specifications/" + name + "-" + version + ".gemspec")
}

// gemPresent reports whether anything is at path, a dangling link
// included.
func gemPresent(h *host, path string) bool {
	return h.root("test -e "+path+" || test -L "+path).Run() == nil
}

// gemLabels checks, on a host that runs SELinux, that what gem installed
// at paths has the labels the policy gives it.
func gemLabels(h *host, paths ...string) {
	h.t.Helper()
	if !h.selinux() {
		return
	}
	if out := h.sh("restorecon -R -n -v " + strings.Join(paths, " ")); out != "" {
		h.t.Fatalf("labels the policy would change: %s", out)
	}
}

// gemExtDir prints the extension directory of the copy of bcrypt 3.1.20
// in the directory that follows it.
const gemExtDir = `ruby -e 'print Gem::Specification.find_all_by_name("bcrypt", "3.1.20").find { |s| s.base_dir == ARGV[0] }.extension_dir' -- `

// gemGist is a gem_package for gist at version, for every user.
func gemGist(h *host, version string) *graph.Graph {
	h.t.Helper()
	return h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "` + version + `"
}`)
}

// gemApply plans and applies g, and returns what the resources logged
// and the apply's error.
func gemApply(h *host, g *graph.Graph) ([]string, error) {
	h.t.Helper()
	var logs []string
	_, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Message)
		}
	})
	return logs, err
}

// gemProblems is the problems a plan shows, as a list.
func gemProblems(v any) []string {
	var problems []string
	list, _ := v.([]any)
	for _, p := range list {
		if s, ok := p.(string); ok {
			problems = append(problems, s)
		}
	}
	return problems
}

// gemDrift checks that p shows one drift, of the problems of id, and the
// update that fixes it.
func gemDrift(h *host, p *engine.Plan, id string, want ...string) {
	h.t.Helper()
	if len(p.Drift) != 1 || p.Drift[0].ID != id || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "problems" ||
		!slices.Equal(gemProblems(p.Drift[0].Diff[0].New), want) || len(p.Changes) != 1 || p.Changes[0].Action != engine.Update {
		h.t.Fatalf("drift: %+v, changes: %s, want problems %q", p.Drift, summary(p), want)
	}
}

func TestGemPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		dir := gemDir(h)

		if got := summary(h.apply(gemGist(h, "5.1.0"))); got != "gem_package.gist:create" {
			t.Fatalf("got %s", got)
		}
		// Commands run by their path: EL's sudo leaves /usr/local/bin out
		// of PATH on a droplet.
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v5.1.0\n" || !gemHas(h, dir, "gist", "5.1.0") {
			t.Fatalf("gist --version: %q", got)
		}
		gemLabels(h, dir+"/gems/gist-5.1.0", dir+"/specifications/gist-5.1.0.gemspec", "/usr/local/bin/gist")

		// Another version is another resource: installed, then the old
		// one uninstalled.
		if got := summary(h.apply(gemGist(h, "6.0.0"))); got != "gem_package.gist:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v6.0.0\n" || gemHas(h, dir, "gist", "5.1.0") || !gemHas(h, dir, "gist", "6.0.0") {
			t.Fatalf("gist --version: %q, %s", got, h.sh("ls "+dir+"/specifications"))
		}

		// A command removed by hand is a problem, and the apply puts it back.
		h.sh("rm /usr/local/bin/gist")
		gemDrift(h, h.plan(gemGist(h, "6.0.0")), "gist 6.0.0", "/usr/local/bin/gist is missing")
		h.apply(gemGist(h, "6.0.0"))
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v6.0.0\n" {
			t.Fatalf("gist --version: %q", got)
		}

		// So is a command edited by hand so that it no longer loads gist.
		h.sh(`sed -i "s/('gist', 'gist', version)/('gist', 'gist', '>= 0')/" /usr/local/bin/gist`)
		gemDrift(h, h.plan(gemGist(h, "6.0.0")), "gist 6.0.0", "/usr/local/bin/gist is not gist's command")
		h.apply(gemGist(h, "6.0.0"))
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v6.0.0\n" {
			t.Fatalf("gist --version: %q", got)
		}

		// So are its files deleted by hand: the command no longer runs.
		h.sh("rm -rf " + dir + "/gems/gist-6.0.0")
		if h.root("/usr/local/bin/gist --version").Run() == nil {
			t.Fatal("gist runs without its files")
		}
		gemDrift(h, h.plan(gemGist(h, "6.0.0")), "gist 6.0.0", dir+"/gems/gist-6.0.0 is missing")
		h.apply(gemGist(h, "6.0.0"))
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v6.0.0\n" {
			t.Fatalf("gist --version: %q", got)
		}

		// Uninstalled by hand, it is gone, and the apply installs it.
		h.sh(gemBy(h, dir, "uninstall", "-v 6.0.0 gist"))
		p := h.plan(gemGist(h, "6.0.0"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "gem_package.gist:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(gemGist(h, "6.0.0"))
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v6.0.0\n" {
			t.Fatalf("gist --version: %q", got)
		}

		// Removing it uninstalls it, with its command.
		if got := summary(h.apply(h.graph(""))); got != "gem_package.gist:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "6.0.0") || gemPresent(h, "/usr/local/bin/gist") {
			t.Fatal("gist is left")
		}
	})
}

func TestGemPackageForAUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.user("tester")
		dir := gemUserDir(h, "tester")
		if !strings.HasPrefix(dir, "/home/tester/") {
			t.Fatalf("tester's gem directory: %q", dir)
		}
		const bin = "/home/tester/.local/bin"
		cfg := h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "5.1.0"
  user    = "tester"
}`)
		if got := summary(h.apply(cfg)); got != "gem_package.gist:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U " + bin + " " + bin + "/gist " + dir + "/specifications/gist-5.1.0.gemspec " + dir + "/gems/gist-5.1.0 | sort -u"); got != "tester\n" {
			t.Fatalf("owners: %q", got)
		}
		// tester's login shell, bash, has ~/.local/bin on PATH.
		if got := h.sh("su -l tester -c 'command -v gist; gist --version'"); got != bin+"/gist\ngist v5.1.0\n" {
			t.Fatalf("gist in tester's login shell: %q", got)
		}
		if gemPresent(h, "/usr/local/bin/gist") || gemHas(h, gemDir(h), "gist", "5.1.0") {
			t.Fatal("installed for every user")
		}

		// A command removed by hand is a problem; the apply puts it back.
		h.sh("rm " + bin + "/gist")
		gemDrift(h, h.plan(cfg), "gist 5.1.0 (user tester)", bin+"/gist is missing")
		h.apply(cfg)
		if got := h.sh("stat -c %U " + bin + "/gist"); got != "tester\n" {
			t.Fatalf("owner: %q", got)
		}

		// Removing it uninstalls it, as tester; ~/.local/bin stays.
		if got := summary(h.apply(h.graph(""))); got != "gem_package.gist:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "5.1.0") || gemPresent(h, bin+"/gist") || !h.exists(bin) {
			t.Fatal(h.sh("ls -lR /home/tester/.local"))
		}
	})
}

func TestGemPackageAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		dir := gemDir(h)
		h.fixture(gemBy(h, dir, "install", "-v 5.1.0 gist"), gemBy(h, dir, "uninstall", "-v 5.1.0 gist")+"; true")
		spec := dir + "/specifications/gist-5.1.0.gemspec"
		before := h.sh("stat -c '%i %Y' " + spec + " /usr/local/bin/gist")

		// Adopted as it is: nothing installed. forget leaves it.
		if got := summary(h.apply(gemGist(h, "5.1.0"))); got != "gem_package.gist:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(""), "gem_package.gist")
		h.apply(h.graph(removed("gem_package.gist", "forget")))
		if after := h.sh("stat -c '%i %Y' " + spec + " /usr/local/bin/gist"); after != before {
			t.Fatalf("changed: %q, was %q", after, before)
		}

		// Another version replaces it, which needs a decision too.
		h.apply(gemGist(h, "5.1.0"))
		h.undecided(gemGist(h, "6.0.0"), "gem_package.gist")
		if got := summary(h.apply(h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "6.0.0"
  lifecycle {
    on_remove = "delete"
  }
}`))); got != "gem_package.gist:replace" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "5.1.0") || h.sh("/usr/local/bin/gist --version") != "gist v6.0.0\n" {
			t.Fatal(h.sh("ls " + dir + "/specifications"))
		}
		if got := summary(h.apply(h.graph(""))); got != "gem_package.gist:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "6.0.0") || gemPresent(h, "/usr/local/bin/gist") {
			t.Fatal("gist is left")
		}

		// A version Ruby itself provides is adopted, for every user and for
		// one: nothing is installed, and delete leaves it.
		h.user("tester")
		json := h.sh(`ruby -e 'print Gem::Specification.find_all_by_name("json").find { |s| s.base_dir != ARGV[0] }.version' -- ` + dir)
		for _, user := range []string{"", "tester"} {
			if got := summary(h.apply(h.graph(`
gem_package "json" {
  name    = "json"
  version = "` + json + `"
  user    = "` + user + `"
}`))); got != "gem_package.json:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			logs, err := gemApply(h, h.graph(removed("gem_package.json", "delete")))
			if err != nil || !slices.Contains(logs, "keeping json "+json+": it belongs to Ruby or the distribution") {
				t.Fatalf("%v; logs: %q", err, logs)
			}
			if gemHas(h, dir, "json", json) || gemHas(h, gemUserDir(h, "tester"), "json", json) {
				t.Fatalf("json %s installed", json)
			}
			if got := h.sh(`ruby -e 'gem "json", ARGV[0]; require "json"; print JSON::VERSION' -- ` + json); got != json {
				t.Fatalf("json: %q, want %s", got, json)
			}
		}
	})
}

func TestGemPackageTwoVersions(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		dir := gemDir(h)
		both := h.graph(`
gem_package "old" {
  name    = "gist"
  version = "5.1.0"
}
gem_package "new" {
  name    = "gist"
  version = "6.0.0"
}`)
		if got := summary(h.apply(both)); got != "gem_package.new:create gem_package.old:create" && got != "gem_package.old:create gem_package.new:create" {
			t.Fatalf("got %s", got)
		}
		// The command runs the highest version, or the one asked for.
		if got := h.sh("/usr/local/bin/gist --version; /usr/local/bin/gist _5.1.0_ --version"); got != "gist v6.0.0\ngist v5.1.0\n" {
			t.Fatalf("gist --version: %q", got)
		}

		// Removing 6.0.0 keeps the command, which then runs 5.1.0.
		if got := summary(h.apply(h.graph(`
gem_package "old" {
  name    = "gist"
  version = "5.1.0"
}`))); got != "gem_package.new:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v5.1.0\n" || gemHas(h, dir, "gist", "6.0.0") {
			t.Fatalf("gist --version: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "gem_package.old:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "5.1.0") || gemPresent(h, "/usr/local/bin/gist") {
			t.Fatal("gist is left")
		}
	})
}

const gemFiles = "/var/tmp/tend-gem"

func TestGemPackageSource(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		dir := gemDir(h)
		h.fixture("mkdir -p "+gemFiles+" && cd "+gemFiles+" && gem fetch gist -v 5.1.0 >/dev/null 2>&1 && test -s gist-5.1.0.gem", "rm -rf "+gemFiles)
		const source = gemFiles + "/gist-5.1.0.gem"
		cfg := func(build string) *graph.Graph {
			return h.graph(`
file "build" {
  path    = "` + gemFiles + `/build-id"
  content = "` + build + `"
}
gem_package "gist" {
  name         = "gist"
  version      = "5.1.0"
  source       = "` + source + `"
  triggered_by = [file.build]
}`)
		}

		if got := summary(h.apply(cfg("1"))); got != "file.build:create gem_package.gist:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v5.1.0\n" || !gemHas(h, dir, "gist", "5.1.0") {
			t.Fatalf("gist --version: %q", got)
		}

		// A change in triggered_by installs the file again: what was changed
		// in the installed gem comes back.
		lib := dir + "/gems/gist-5.1.0/lib/gist.rb"
		h.sh("echo '# changed' >> " + lib)
		if got := summary(h.apply(cfg("2"))); got != "file.build:update gem_package.gist:trigger" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("tail -n 1 " + lib); got == "# changed\n" {
			t.Fatal("not installed again")
		}

		if got := summary(h.apply(h.graph(""))); got != "file.build:delete gem_package.gist:delete" && got != "gem_package.gist:delete file.build:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "5.1.0") || gemPresent(h, "/usr/local/bin/gist") {
			t.Fatal("gist is left")
		}

		// A source holding another gem or version fails before
		// installing anything.
		for _, tc := range []struct{ name, version, want string }{
			{"gist", "6.0.0", "source " + source + " holds gist 5.1.0, not gist 6.0.0"},
			{"other", "5.1.0", "source " + source + " holds gist 5.1.0, not other 5.1.0"},
		} {
			g := h.graph(`
gem_package "gist" {
  name    = "` + tc.name + `"
  version = "` + tc.version + `"
  source  = "` + source + `"
}`)
			if _, err := gemApply(h, g); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if gemHas(h, dir, "gist", "5.1.0") || gemHas(h, dir, "gist", "6.0.0") || gemPresent(h, "/usr/local/bin/gist") {
				t.Fatal(h.sh("ls " + dir + "/specifications"))
			}
			if got := summary(h.plan(g)); got != "gem_package.gist:create" {
				t.Fatalf("next plan: %s", got)
			}
		}
	})
}

func TestGemPackageNativeExtensions(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemBuild(h)
		h.user("tester")
		cfg := h.graph(`
gem_package "bcrypt" {
  name    = "bcrypt"
  version = "3.1.20"
}
gem_package "tester" {
  name    = "bcrypt"
  version = "3.1.20"
  user    = "tester"
}`)
		h.apply(cfg)
		const works = `ruby -e 'require "bcrypt"; print BCrypt::Password.create("x").size'`
		if h.sh(works) != "60" || h.as("tester", works) != "60" {
			t.Fatal("bcrypt does not load")
		}
		// Each copy's extension directory, as its owner sees it.
		root := h.sh(gemExtDir + gemDir(h))
		user := h.as("tester", gemExtDir+gemUserDir(h, "tester"))
		if !strings.HasSuffix(root, "bcrypt-3.1.20") || !strings.HasPrefix(user, "/home/tester/") {
			t.Fatalf("extension directories %q and %q", root, user)
		}
		gemLabels(h, root, gemDir(h)+"/gems/bcrypt-3.1.20")

		// Extensions whose build is not complete are a problem of each
		// copy; the apply builds them again.
		h.sh("rm " + root + "/gem.build_complete " + user + "/gem.build_complete")
		p := h.plan(cfg)
		if len(p.Drift) != 2 || len(p.Changes) != 2 {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		for _, d := range p.Drift {
			if got := gemProblems(d.Diff[0].New); !slices.Equal(got, []string{"extensions are not built"}) {
				t.Fatalf("%s: %q", d.ID, got)
			}
		}
		h.apply(cfg)
		if h.sh(works) != "60" || h.as("tester", works) != "60" || !h.exists(root+"/gem.build_complete") {
			t.Fatal("bcrypt does not load")
		}
		if got := summary(h.apply(h.graph(""))); got != "gem_package.bcrypt:delete gem_package.tester:delete" && got != "gem_package.tester:delete gem_package.bcrypt:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(root) || h.exists(user) {
			t.Fatal("extensions are left")
		}
	})
}

// A reinstall that fails puts back the copy it replaced: gem deletes a
// gem's files and extensions before it builds them again.
func TestGemPackageFailedReinstall(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemBuild(h)
		h.user("tester")
		dir, udir := gemDir(h), gemUserDir(h, "tester")
		h.fixture("mkdir -p /var/tmp/tend-gem-build", "rm -rf /var/tmp/tend-gem-build")
		// Each copy has its own trigger: an apply stops at its first error.
		cfg := func(build, tbuild string) *graph.Graph {
			return h.graph(`
file "build" {
  path    = "/var/tmp/tend-gem-build/id"
  content = "` + build + `"
}
file "tbuild" {
  path    = "/var/tmp/tend-gem-build/tester"
  content = "` + tbuild + `"
}
gem_package "bcrypt" {
  name         = "bcrypt"
  version      = "3.1.20"
  triggered_by = [file.build]
}
gem_package "tester" {
  name         = "bcrypt"
  version      = "3.1.20"
  user         = "tester"
  triggered_by = [file.tbuild]
}`)
		}
		h.apply(cfg("1", "1"))
		const works = `ruby -e 'require "bcrypt"; print BCrypt::Password.create("x").size'`
		if h.sh(works) != "60" || h.as("tester", works) != "60" {
			t.Fatal("bcrypt does not load")
		}

		// Without make, the reinstalls the trigger asks for fail, and
		// bcrypt works as before.
		make := strings.TrimSpace(h.sh("command -v make"))
		h.fixture("mv "+make+" "+make+".tend-off", "if test -e "+make+".tend-off; then mv "+make+".tend-off "+make+"; fi")
		for _, step := range []struct{ build, tbuild, addr string }{{"2", "1", "gem_package.bcrypt"}, {"2", "2", "gem_package.tester"}} {
			logs, err := gemApply(h, cfg(step.build, step.tbuild))
			if err == nil || !strings.HasPrefix(err.Error(), step.addr+": ") || !slices.Contains(logs, "putting bcrypt 3.1.20 back as it was") {
				t.Fatalf("%s: %v; logs: %q", step.addr, err, logs)
			}
		}
		if out, err := h.root(works).CombinedOutput(); err != nil || string(out) != "60" {
			t.Fatalf("every user's bcrypt after the failed reinstall: %s", out)
		}
		if got := h.as("tester", works); got != "60" {
			t.Fatalf("tester's bcrypt after the failed reinstall: %q", got)
		}
		if !gemHas(h, dir, "bcrypt", "3.1.20") || !gemHas(h, udir, "bcrypt", "3.1.20") {
			t.Fatal("a spec is gone")
		}
		// Nothing waits aside (the rockylinux:8 image has no find).
		ext, uext := path.Dir(h.sh(gemExtDir+dir)), path.Dir(h.as("tester", gemExtDir+udir))
		dirs := strings.Join([]string{dir + "/gems", dir + "/specifications", ext, udir + "/gems", udir + "/specifications", uext}, " ")
		h.sh("ls -d " + dirs)
		if got := h.sh("ls -a " + dirs + " | grep tend-replaced || true"); got != "" {
			t.Fatalf("left aside: %s", got)
		}

		// With make back, it converges.
		h.sh("mv " + make + ".tend-off " + make)
		h.apply(cfg("3", "3"))
		if h.sh(works) != "60" || h.as("tester", works) != "60" {
			t.Fatal("bcrypt does not load")
		}
	})
}

// A copy in root's own user directory is root's, not every user's: tend
// installs every user's beside it, sees both, and removing every user's
// leaves root's.
func TestGemPackageRootUserDir(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		dir, rdir := gemDir(h), gemUserDir(h, "root")
		flags := " --no-user-install --install-dir " + rdir + " --bindir /root/.local/bin "
		h.fixture("mkdir -p /root/.local/bin && cd / && gem install"+flags+"--no-document -v 5.1.0 gist >/dev/null 2>&1",
			"cd / && gem uninstall"+flags+"--executables --all --ignore-dependencies -v 5.1.0 gist >/dev/null 2>&1")
		cfg := h.graph(`
gem_package "all" {
  name    = "gist"
  version = "5.1.0"
}
gem_package "root" {
  name    = "gist"
  version = "5.1.0"
  user    = "root"
}`)
		if got := summary(h.apply(cfg)); got != "gem_package.all:create gem_package.root:create(adopt)" && got != "gem_package.root:create(adopt) gem_package.all:create" {
			t.Fatalf("got %s", got)
		}
		if !gemHas(h, dir, "gist", "5.1.0") || !gemHas(h, rdir, "gist", "5.1.0") || h.sh("/usr/local/bin/gist --version") != "gist v5.1.0\n" {
			t.Fatal(h.sh("ls " + dir + "/specifications " + rdir + "/specifications"))
		}
		if got := summary(h.apply(h.graph(removed("gem_package.root", "forget")))); got != "gem_package.all:delete gem_package.root:forget" && got != "gem_package.root:forget gem_package.all:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, dir, "gist", "5.1.0") || gemPresent(h, "/usr/local/bin/gist") || !gemHas(h, rdir, "gist", "5.1.0") || !gemPresent(h, "/root/.local/bin/gist") {
			t.Fatal(h.sh("ls " + dir + "/specifications " + rdir + "/specifications /usr/local/bin /root/.local/bin"))
		}
	})
}

// A user whose home is reached through a link: RubyGems resolves the link
// in its own paths, not in Gem.user_dir.
func TestGemPackageLinkedHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.fixture("mkdir -p /srv/tend-link && useradd -M -d /home/tend-link -s /bin/bash tend-link && ln -s /srv/tend-link /home/tend-link && chown tend-link: /srv/tend-link",
			"userdel tend-link; rm -rf /home/tend-link /srv/tend-link")
		cfg := h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "5.1.0"
  user    = "tend-link"
}`)
		if got := summary(h.apply(cfg)); got != "gem_package.gist:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-link", "~/.local/bin/gist --version"); got != "gist v5.1.0\n" {
			t.Fatalf("gist --version: %q", got)
		}
		h.sh("rm /srv/tend-link/.local/bin/gist")
		gemDrift(h, h.plan(cfg), "gist 5.1.0 (user tend-link)", "/home/tend-link/.local/bin/gist is missing")
		h.apply(cfg)
		if got := summary(h.apply(h.graph(""))); got != "gem_package.gist:delete" {
			t.Fatalf("got %s", got)
		}
		if udir := gemUserDir(h, "tend-link"); gemHas(h, udir, "gist", "5.1.0") || h.exists(udir+"/gems/gist-5.1.0") || gemPresent(h, "/home/tend-link/.local/bin/gist") {
			t.Fatal(h.sh("ls -R /srv/tend-link"))
		}
	})
}

// gemrc's own arguments change neither where tend installs nor what it
// writes there or keeps: --format-executable would name gist gist3.2 on
// the Debian family, --no-wrappers would link gist's own script in place
// of the wrapper, --force would overwrite other programs, and
// --ignore-dependencies would install tzinfo without concurrent-ruby and
// remove what other gems need.
func TestGemPackageGemrc(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		if h.root("test -e /etc/gemrc").Run() == nil {
			t.Skip("/etc/gemrc is the host's")
		}
		h.fixture("printf 'gem: --format-executable --user-install --no-wrappers --force --ignore-dependencies\\nuninstall: --ignore-dependencies\\n' > /etc/gemrc", "rm -f /etc/gemrc")
		dir := gemDir(h)
		// tzinfo's dependency stays after the removal (decision 2).
		h.fixture("true", gemBy(h, dir, "uninstall", "concurrent-ruby"))
		cfg := h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "5.1.0"
}
gem_package "rack" {
  name    = "rack"
  version = "2.2.9"
}
gem_package "tzinfo" {
  name    = "tzinfo"
  version = "2.0.6"
}`)
		if got := summary(h.apply(cfg)); strings.Count(got, ":create") != 3 || strings.Contains(got, "adopt") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/gist --version"); got != "gist v5.1.0\n" || !gemHas(h, dir, "gist", "5.1.0") || h.root("test -L /usr/local/bin/gist").Run() == nil {
			t.Fatalf("gist --version: %q, %s", got, h.sh("ls -l /usr/local/bin"))
		}
		if out, err := h.root(`ruby -e 'gem "tzinfo", "2.0.6"; require "tzinfo"; print TZInfo::VERSION'`).CombinedOutput(); err != nil || string(out) != "2.0.6" {
			t.Fatalf("tzinfo: %v: %s", err, out)
		}
		// A gem installed by hand needs rack; the undo also removes rack,
		// which the removal keeps.
		h.fixture(gemBy(h, dir, "install", "--ignore-dependencies -v 2.1.0 rack-test"),
			gemBy(h, dir, "uninstall", "-v 2.1.0 rack-test")+"; "+gemBy(h, dir, "uninstall", "-v 2.2.9 rack"))
		logs, err := gemApply(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(logs, "keeping rack 2.2.9: rack-test 2.1.0 needs it") || !gemHas(h, dir, "rack", "2.2.9") {
			t.Fatalf("logs: %q, %s", logs, h.sh("ls "+dir+"/specifications"))
		}
		if gemHas(h, dir, "gist", "5.1.0") || gemHas(h, dir, "tzinfo", "2.0.6") || h.sh("ls /usr/local/bin | grep ^gist || true") != "" {
			t.Fatal(h.sh("ls /usr/local/bin " + dir + "/specifications"))
		}
	})
}

func TestGemPackageRubyUpgrade(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.shared || h.os.ID != "rocky" || !strings.HasPrefix(h.os.VersionID, "9") {
			t.Skip("switches Ruby's module stream: rockylinux:9 containers only")
		}
		gemBuild(h)
		h.user("tester")
		cfg := h.graph(`
gem_package "bcrypt" {
  name    = "bcrypt"
  version = "3.1.20"
}
gem_package "tester" {
  name    = "bcrypt"
  version = "3.1.20"
  user    = "tester"
}`)
		h.apply(cfg)
		h.sh("dnf module reset -y -q ruby && dnf module enable -y -q ruby:3.3 && dnf distro-sync -y -q >/dev/null")
		if got := h.sh("ruby -e 'print RUBY_VERSION'"); !strings.HasPrefix(got, "3.3.") {
			t.Fatalf("Ruby %s", got)
		}
		// Every user's extensions stay in /usr/local/lib64/gems, built for
		// the old libruby; the user's directory has one per Ruby version.
		p := h.plan(cfg)
		if len(p.Drift) != 2 || len(p.Changes) != 2 {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		want := map[string][]string{
			"bcrypt 3.1.20":               {"extensions built for libruby.so.3.0, not libruby.so.3.3"},
			"bcrypt 3.1.20 (user tester)": {"extensions are not built"},
		}
		for _, d := range p.Drift {
			if got := gemProblems(d.Diff[0].New); !slices.Equal(got, want[d.ID]) {
				t.Fatalf("%s: %q, want %q", d.ID, got, want[d.ID])
			}
		}
		h.apply(cfg)
		const works = `ruby -e 'require "bcrypt"; print BCrypt::Password.create("x").size'`
		if h.sh(works) != "60" || h.as("tester", works) != "60" {
			t.Fatal("bcrypt does not load")
		}
	})
}

func TestGemPackageKeepsWhatOthersNeed(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		dir := gemDir(h)
		cfg := h.graph(`
gem_package "rack" {
  name    = "rack"
  version = "2.2.9"
}`)
		h.apply(cfg)
		// A gem installed by hand needs it; the undo also removes rack,
		// which the removal keeps.
		h.fixture(gemBy(h, dir, "install", "--ignore-dependencies -v 2.1.0 rack-test"),
			gemBy(h, dir, "uninstall", "-v 2.1.0 rack-test")+"; "+gemBy(h, dir, "uninstall", "-v 2.2.9 rack"))
		logs, err := gemApply(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(logs, "keeping rack 2.2.9: rack-test 2.1.0 needs it") {
			t.Fatalf("logs: %q", logs)
		}
		if !gemHas(h, dir, "rack", "2.2.9") || !gemHas(h, dir, "rack-test", "2.1.0") {
			t.Fatal(h.sh("ls " + dir + "/specifications"))
		}
		if got := h.sh(`ruby -e 'require "rack/test"; print Rack.release'`); got != "2.2.9" {
			t.Fatalf("rack %q", got)
		}
		if p := h.plan(h.graph("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("after: %s", summary(p))
		}
	})
}

func TestGemPackageErrors(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			_, err := gemApply(h, g)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %s", err, want)
			}
			// Nothing recorded: the next plan creates it again.
			if p := h.plan(g); len(p.Changes) != 1 || p.Changes[0].Action != engine.Create || p.Changes[0].Adopt {
				t.Fatalf("next plan: %s", summary(p))
			}
		}

		// No Ruby: the plan creates it, the apply says what is missing.
		if h.root("command -v ruby").Run() != nil {
			fails(gemGist(h, "5.1.0"), "ruby is not installed: install it first, with an apt_package or dnf_package in depends_on")
		}
		// Ruby without RubyGems, which the RHEL family's ruby only
		// recommends: the same. Fedora's ruby without its weak
		// dependencies has no ruby command at all.
		if h.family == "rhel" && !h.shared {
			h.sh("dnf install -y -q --setopt=install_weak_deps=False ruby >/dev/null")
			if h.root("command -v ruby").Run() == nil && h.root("rpm -q rubygems").Run() != nil {
				fails(gemGist(h, "5.1.0"), `gem is not installed: install it first, with apt_package "ruby" (Debian family) or dnf_package "rubygems" (RHEL family) in depends_on`)
			}
		}
		gemRuby(h)
		dir := gemDir(h)

		// gem's own error: a gem the sources lack.
		fails(h.graph(`
gem_package "missing" {
  name    = "tend-no-such-gem-4f1c"
  version = "1.0.0"
}`), "Could not find a valid gem 'tend-no-such-gem-4f1c' (= 1.0.0)")

		// A version gem lists otherwise: what it installed is removed.
		fails(gemGist(h, "6.0"), "gem installed gist 6.0.0, not 6.0: write version as gem list shows it")
		if gemHas(h, dir, "gist", "6.0.0") || gemPresent(h, "/usr/local/bin/gist") {
			t.Fatal("gist 6.0.0 is left")
		}

		// A user without a home, or no user at all.
		h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
		fails(h.graph(`
gem_package "svc" {
  name    = "gist"
  version = "5.1.0"
  user    = "tend-svc"
}`), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on")
		fails(h.graph(`
gem_package "nobody" {
  name    = "gist"
  version = "5.1.0"
  user    = "tend-nobody"
}`), "user tend-nobody does not exist")
	})
}

// Another program at a command's path is never overwritten, whatever
// RubyGems' own directory for commands, nor removed: the create fails with
// gem's error and leaves nothing, and the removal keeps a program put
// there after the install.
func TestGemPackageForeignCommand(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.user("tester")
		dir, udir := gemDir(h), gemUserDir(h, "tester")
		user := h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "5.1.0"
  user    = "tester"
}`)
		refused := func(g *graph.Graph, path, dir string) {
			t.Helper()
			if _, err := gemApply(h, g); err == nil || !strings.Contains(err.Error(), `"gist" from gist conflicts with `+path) {
				t.Fatalf("err = %v", err)
			}
			// Nothing extracted, downloaded or recorded: the next plan
			// creates it again (the rockylinux:8 image has no find).
			if got := h.sh("ls -a " + dir + "/gems " + dir + "/cache " + dir + "/specifications 2>/dev/null | grep gist-5.1.0 || true"); got != "" {
				t.Fatalf("the failed create left %s in %s", got, dir)
			}
			if p := h.plan(g); len(p.Changes) != 1 || p.Changes[0].Action != engine.Create || p.Changes[0].Adopt {
				t.Fatalf("next plan: %s", summary(p))
			}
		}

		// For every user: RubyGems' own directory for commands is
		// /usr/local/bin, or /usr/bin on EL8 and EL9.
		h.fixture("printf keep > /usr/local/bin/gist", "rm -f /usr/local/bin/gist")
		refused(gemGist(h, "5.1.0"), "/usr/local/bin/gist", dir)
		if got := h.sh("cat /usr/local/bin/gist"); got != "keep" {
			t.Fatalf("/usr/local/bin/gist: %q", got)
		}
		h.sh("rm /usr/local/bin/gist")

		// For a user, in ~/.local/bin.
		const mine = "/home/tester/.local/bin/gist"
		h.as("tester", "mkdir -p ~/.local/bin && printf '#!/bin/sh\\necho mine\\n' > ~/.local/bin/gist && chmod 755 ~/.local/bin/gist")
		refused(user, mine, udir)
		if got := h.as("tester", "~/.local/bin/gist"); got != "mine\n" {
			t.Fatalf("%s: %q", mine, got)
		}

		// Installed, then another program put at the command's path: a
		// problem the apply cannot fix, and the removal keeps the program.
		h.sh("rm " + mine)
		h.apply(user)
		h.as("tester", "printf '#!/bin/sh\\necho mine\\n' > ~/.local/bin/gist")
		gemDrift(h, h.plan(user), "gist 5.1.0 (user tester)", mine+" is not gist's command")
		if _, err := gemApply(h, user); err == nil || !strings.Contains(err.Error(), `"gist" from gist conflicts with `+mine) {
			t.Fatalf("err = %v", err)
		}
		if got := summary(h.apply(h.graph(""))); got != "gem_package.gist:delete" {
			t.Fatalf("got %s", got)
		}
		if gemHas(h, udir, "gist", "5.1.0") || h.as("tester", "~/.local/bin/gist") != "mine\n" {
			t.Fatal(h.sh("ls -la /home/tester/.local/bin " + udir + "/specifications"))
		}
	})
}

// A create whose native extensions fail to build leaves none of what gem
// extracted, built or downloaded for it.
func TestGemPackageFailedBuild(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemBuild(h)
		h.user("tester")
		make := strings.TrimSpace(h.sh("command -v make"))
		h.fixture("mv "+make+" "+make+".tend-off", "if test -e "+make+".tend-off; then mv "+make+".tend-off "+make+"; fi")
		// Where gem builds the extensions of what it installs in a directory.
		const extensions = `ruby -e 'd = ARGV[0]; print Gem.default_ext_dir_for(d) || File.join(d, "extensions", Gem::Platform.local.to_s, Gem.extension_api_version)' -- `
		for _, user := range []string{"", "tester"} {
			src, dir, ext := `
gem_package "bcrypt" {
  name    = "bcrypt"
  version = "3.1.19"`, gemDir(h), ""
			if user == "" {
				ext = h.sh(extensions + dir)
			} else {
				src += `
  user    = "` + user + `"`
				dir = gemUserDir(h, user)
				ext = h.as(user, extensions+dir)
			}
			g := h.graph(src + "\n}")
			if _, err := gemApply(h, g); err == nil || !strings.Contains(err.Error(), "Failed to build gem native extension") {
				t.Fatalf("%s: err = %v", user, err)
			}
			if got := h.sh("ls -a " + dir + "/gems " + dir + "/cache " + dir + "/specifications " + ext + " 2>/dev/null | grep bcrypt-3.1.19 || true"); got != "" {
				t.Fatalf("%s: the failed create left %s in %s or %s", user, got, dir, ext)
			}
			if p := h.plan(g); len(p.Changes) != 1 || p.Changes[0].Action != engine.Create || p.Changes[0].Adopt {
				t.Fatalf("%s: next plan: %s", user, summary(p))
			}
		}
	})
}

// gemFailing builds local gems: app needs native, whose extension never builds,
// and native needs lib 2.0, whose command lib 1.0 has too.
func gemFailing(h *host) {
	h.t.Helper()
	h.fixture("mkdir -p "+gemFiles+" && cd "+gemFiles+` && mkdir exe && for exe in lib only; do echo "puts Gem.loaded_specs['tend-gem-lib'].version" > exe/tend-gem-$exe; done
echo 'abort "no compiler"' > extconf.rb
gemspec() {
	echo "Gem::Specification.new { |s| s.name = 'tend-gem-$1'; s.version = '$2'; s.summary = 's'; s.authors = ['a']; $3 }" > $1.gemspec
	gem build $1.gemspec >/dev/null 2>&1 && test -s tend-gem-$1-$2.gem
}
gemspec lib 1.0 "s.bindir = 'exe'; s.executables = ['tend-gem-lib']; s.files = ['exe/tend-gem-lib']" &&
gemspec lib 2.0 "s.bindir = 'exe'; s.executables = ['tend-gem-lib', 'tend-gem-only']; s.files = ['exe/tend-gem-lib', 'exe/tend-gem-only']" &&
gemspec native 1.0 "s.extensions = ['extconf.rb']; s.files = ['extconf.rb']; s.add_dependency 'tend-gem-lib', '2.0'" &&
gemspec app 1.0 "s.add_dependency 'tend-gem-native', '1.0'" && chmod -R a+rX .`, "rm -rf "+gemFiles)
}

// A create that fails on a dependency leaves none of the dependencies gem
// installed before it, nor their commands, and keeps the older version of
// one that was there.
func TestGemPackageFailedDependency(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.user("tester")
		gemFailing(h)
		for _, user := range []string{"", "tester"} {
			src, dir, bin := "", gemDir(h), "/usr/local/bin"
			run := h.sh
			if user != "" {
				src, dir, bin = `user = "`+user+`"`, gemUserDir(h, user), "/home/"+user+"/.local/bin"
				run = func(cmd string) string { return h.as(user, cmd) }
			}
			by := " --no-user-install --install-dir " + dir + " --bindir " + bin + " "
			run("mkdir -p " + bin + " && gem install" + by + "--no-document --local " + gemFiles + "/tend-gem-lib-1.0.gem >/dev/null 2>&1")
			if user == "" {
				h.fixture("true", "gem uninstall"+by+"--executables --all tend-gem-lib")
			}
			list := func() string {
				return h.sh("cd " + dir + " && ls -d specifications/* gems/* cache/* extensions/*/*/* /usr/local/lib64/gems/ruby/* " + bin + "/* 2>/dev/null || true")
			}
			before := list()
			g := h.graph(`
gem_package "app" {
  name    = "tend-gem-app"
  version = "1.0"
  source  = "` + gemFiles + `/tend-gem-app-1.0.gem"
  ` + src + `
}`)
			if _, err := gemApply(h, g); err == nil || !strings.Contains(err.Error(), "Failed to build gem native extension") {
				t.Fatalf("%s: err = %v", user, err)
			}
			if after := list(); after != before {
				t.Fatalf("%s: before:\n%s\nafter:\n%s", user, before, after)
			}
			if got := run(bin + "/tend-gem-lib"); got != "1.0\n" {
				t.Fatalf("%s: the older version prints %q", user, got)
			}
			if p := h.plan(g); len(p.Changes) != 1 || p.Changes[0].Action != engine.Create || p.Changes[0].Adopt {
				t.Fatalf("%s: next plan: %s", user, summary(p))
			}
		}
	})
}

// Another version of a gem, with its command, comes from the distribution: a
// failed install and a removal both leave the scope's bin directory as it was,
// so that the distribution's command is not shadowed.
func TestGemPackageDistributionCommand(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.user("tester")
		gemFailing(h)
		distro := "/usr/share/gems"
		if h.family == "debian" {
			distro = "/usr/share/rubygems-integration/all"
		}
		by := " --no-user-install --install-dir " + distro + " --bindir /usr/bin "
		h.fixture("gem install"+by+"--no-document --local "+gemFiles+"/tend-gem-lib-1.0.gem 2>&1", "gem uninstall"+by+"--executables --all tend-gem-lib")
		for _, user := range []string{"", "tester"} {
			src, bin, run := "", "/usr/local/bin", h.sh
			if user != "" {
				src, bin = `user = "`+user+`"`, "/home/"+user+"/.local/bin"
				run = func(cmd string) string { return h.as(user, cmd) }
			}
			commands := func() string { return h.sh("ls -A " + bin + " 2>/dev/null || true") }
			cfg := func(name, version string) *graph.Graph {
				return h.graph(`
gem_package "a" {
  name    = "` + name + `"
  version = "` + version + `"
  source  = "` + gemFiles + `/` + name + `-` + version + `.gem"
  ` + src + `
}`)
			}
			before := commands()
			if _, err := gemApply(h, cfg("tend-gem-app", "1.0")); err == nil || !strings.Contains(err.Error(), "Failed to build gem native extension") {
				t.Fatalf("%q: err = %v", user, err)
			}
			if after := commands(); after != before {
				t.Errorf("%q: a failed install: before:\n%s\nafter:\n%s", user, before, after)
			}
			h.sh("rm -f " + bin + "/tend-gem-*")
			h.apply(cfg("tend-gem-lib", "2.0"))
			if got := run(bin + "/tend-gem-lib"); got != "2.0\n" {
				t.Errorf("%q: the command prints %q", user, got)
			}
			h.apply(h.graph(""))
			if after := commands(); after != before {
				t.Errorf("%q: a removal: before:\n%s\nafter:\n%s", user, before, after)
			}
			if got := h.sh("/usr/bin/tend-gem-lib"); got != "1.0\n" {
				t.Errorf("%q: the distribution's command prints %q", user, got)
			}
		}
	})
}

// A user whose ~/.local/bin is an absolute link inside their home, and one
// whose ~/.local leads out of it: gem installs as them, through the links,
// and tend checks their files as them.
func TestGemPackageLocalLinked(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.user("tester")
		h.as("tester", "mkdir -p ~/bin ~/.local && ln -s /home/tester/bin ~/.local/bin")
		h.fixture("useradd --create-home --shell /bin/bash tend-out && rm -rf /home/tend-out/.local && mkdir -p /srv/tend-out && chown tend-out: /srv/tend-out && ln -s /srv/tend-out /home/tend-out/.local && chown -h tend-out: /home/tend-out/.local",
			"userdel --remove tend-out; rm -rf /srv/tend-out /home/tend-out")
		cfg := h.graph(`
gem_package "tester" {
  name    = "gist"
  version = "5.1.0"
  user    = "tester"
}
gem_package "out" {
  name    = "gist"
  version = "5.1.0"
  user    = "tend-out"
}`)
		if got := summary(h.apply(cfg)); got != "gem_package.out:create gem_package.tester:create" && got != "gem_package.tester:create gem_package.out:create" {
			t.Fatalf("got %s", got)
		}
		for _, u := range []string{"tester", "tend-out"} {
			if got := h.as(u, "~/.local/bin/gist --version"); got != "gist v5.1.0\n" {
				t.Fatalf("%s's gist --version: %q", u, got)
			}
		}
		if !h.exists("/home/tester/bin/gist") || !h.exists("/srv/tend-out/bin/gist") {
			t.Fatal(h.sh("ls -l /home/tester/bin /srv/tend-out/bin"))
		}

		// A command removed by hand, behind the link, is a problem.
		h.sh("rm /home/tester/bin/gist")
		gemDrift(h, h.plan(cfg), "gist 5.1.0 (user tester)", "/home/tester/.local/bin/gist is missing")
		h.apply(cfg)

		h.apply(h.graph(""))
		for _, u := range []string{"tester", "tend-out"} {
			if gemHas(h, gemUserDir(h, u), "gist", "5.1.0") || gemPresent(h, "/home/"+u+"/.local/bin/gist") {
				t.Fatalf("%s's gist is left", u)
			}
		}
	})
}

// A gem a user installed with gem's own defaults, which put its command in
// their gem directory or in ~/bin, is adopted for them: the adoption puts
// its command in ~/.local/bin, and delete removes both.
func TestGemPackageAdoptedForAUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gemRuby(h)
		h.user("tester")
		h.as("tester", "gem install --user-install --no-document -v 5.1.0 gist >/dev/null 2>&1")
		udir := gemUserDir(h, "tester")
		// The names of tester's files of gist and commands, but RubyGems'
		// caches and the directories' own entries (the rockylinux:8 image
		// has no find).
		files := func() string {
			return h.sh(`ruby -e 'puts Dir.glob("**/*", File::FNM_DOTMATCH, base: "/home/tester").grep(/gist|bin\//).reject { |f| f.start_with?(".cache/", ".gem/specs/", ".local/share/gem/specs/") || f.end_with?("/.") }.sort'`)
		}
		before := files()
		if !strings.Contains(before, "gems/gist-5.1.0") || gemPresent(h, "/home/tester/.local/bin/gist") {
			t.Fatalf("tester's own install: %s", before)
		}
		cfg := h.graph(`
gem_package "gist" {
  name    = "gist"
  version = "5.1.0"
  user    = "tester"
}`)
		if got := summary(h.apply(cfg)); got != "gem_package.gist:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tester", "~/.local/bin/gist --version"); got != "gist v5.1.0\n" {
			t.Fatalf("gist --version: %q", got)
		}
		if got := summary(h.apply(h.graph(removed("gem_package.gist", "delete")))); got != "gem_package.gist:delete" {
			t.Fatalf("got %s", got)
		}
		if after := files(); strings.Contains(after, "gist") || gemHas(h, udir, "gist", "5.1.0") {
			t.Fatalf("tester's files after the removal:\n%s", after)
		}
	})
}

func TestGemPackageInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		// Ruby of each family in depends_on: the other family's adds
		// nothing. The RHEL family's ruby brings rubygems, which it
		// recommends. What gemRuby and gemBuild installed on a shared host goes
		// first: the removal of ruby would ask about a rubygems or a ruby-dev
		// installed by hand.
		if h.shared && h.family == "rhel" {
			h.sh("! rpm -q rubygems >/dev/null || dnf -q -y remove ruby rubygems >/dev/null")
		} else if h.shared {
			h.sh(aptWait + "! dpkg -s ruby-dev >/dev/null 2>&1 || w apt-get remove -y -q ruby-dev >/dev/null")
		}
		g := h.graph(`
apt_package "ruby" {
  when = host.os.family == "debian"
  name = "ruby"
  lifecycle {
    on_remove = "delete" # a shared host may have it already
  }
}
dnf_package "ruby" {
  when = host.os.family == "rhel"
  name = "ruby"
  lifecycle {
    on_remove = "delete" # a shared host may have it already
  }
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
gem_package "gist" {
  name       = "gist"
  version    = "5.1.0"
  user       = "tend-dev"
  depends_on = [apt_package.ruby, dnf_package.ruby, directory.home]
}`)
		if got := summary(h.apply(g)); !strings.HasSuffix(got, "gem_package.gist:create") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U /home/tend-dev/.local/bin/gist") + h.as("tend-dev", "~/.local/bin/gist --version"); got != "tend-dev\ngist v5.1.0\n" {
			t.Fatalf("got %q", got)
		}
		if got := summary(h.apply(h.graph(""))); !strings.Contains(got, "gem_package.gist:delete") {
			t.Fatalf("got %s", got)
		}
		if h.exists("/home/tend-dev") {
			t.Fatal("/home/tend-dev is left")
		}
	})
}
