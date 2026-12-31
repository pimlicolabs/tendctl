package e2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// The Mac's Homebrew is its people's: the tests install only what brewTest
// matches. That is what the tap of brewSetup has, and hello, which is small, needs
// nothing, and is Homebrew's own.
var brewTest = regexp.MustCompile(`^(?:tend/e2e|tend/e2e/hello|(?:tend/e2e/)?tend-[a-z]+|hello)$`)

// brewSettings keep brew, run by hand, from upgrading or removing what is not
// a test's.
const brewSettings = "HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_UPGRADE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 HOMEBREW_NO_AUTOREMOVE=1 " +
	"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=1 HOMEBREW_NO_ANALYTICS=1 HOMEBREW_NO_ENV_HINTS=1 HOMEBREW_NO_GITHUB_API=1 NONINTERACTIVE=1"

// brewHost is the Mac with its Homebrew, and a tap that is not added yet.
type brewHost struct {
	*host
	prefix, owner string
	dir           string // the test's directory
	tap           string // the git repository of the tap tend/e2e
}

// brewTool is what every formula of the tap installs, under its own name.
const brewTool = "#!/bin/sh\necho tend test\n"

// brewFormula is a formula of the tap; more goes in its class. %DIR% is the
// test's directory.
func brewFormula(name, bin, more string) string {
	class := ""
	for _, part := range strings.Split(name, "-") {
		class += strings.ToUpper(part[:1]) + part[1:]
	}
	return fmt.Sprintf(`class %s < Formula
  desc "Test formula of tend"
  homepage "https://example.com"
  url "file://%%DIR%%/tend-tool"
  version "1.0"
  sha256 "%x"
  %s
  def install
    bin.install "tend-tool" => "%s"
  end
end
`, class, sha256.Sum256([]byte(brewTool)), more, bin)
}

// brewCaskFile is a cask of the tap, of an archive with tend-test.app in it.
func brewCaskFile(name, more string) string {
	return fmt.Sprintf(`cask "%s" do
  version "1.0"
  sha256 :no_check
  url "file://%%DIR%%/tend-app.zip"
  name "Tend test"
  desc "Test cask of tend"
  homepage "https://example.com/"
  %s
end
`, name, more)
}

// brewWait is a command that a formula or a cask runs until the test stops it.
const brewWait = `system "/bin/sleep", "471"`

// brewCaskWait has a cask run it once its app is in place.
const brewCaskWait = "postflight do\n    system_command \"/bin/sleep\", args: [\"471\"]\n  end"

// brewFiles are the files of the tap.
func brewFiles() map[string]string {
	files := map[string]string{
		"Formula/hello.rb":      strings.Replace(brewFormula("hello", "hello", ""), `version "1.0"`, `version "9.9"`, 1),
		"Formula/tend-lib.rb":   brewFormula("tend-lib", "tend-lib", ""),
		"Formula/tend-app.rb":   brewFormula("tend-app", "tend-app", `depends_on "tend/e2e/tend-lib"`),
		"Formula/tend-clash.rb": brewFormula("tend-clash", "tend-lib", ""),
		"Formula/tend-post.rb":  brewFormula("tend-post", "tend-post", "def post_install\n    system \"false\"\n  end"),
		"Formula/tend-late.rb":  brewFormula("tend-late", "tend-late", "def post_install\n    "+brewWait+"\n  end"),
		"Formula/tend-fail.rb":  strings.Replace(brewFormula("tend-fail", "x", `depends_on "tend/e2e/tend-lib"`), "bin.install", `system "false" #`, 1),
		"Formula/tend-slow.rb":  strings.Replace(brewFormula("tend-slow", "tend-slow", ""), "bin.install", brewWait+"\n    bin.install", 1),
		"Formula/tend-old.rb":   brewFormula("tend-old", "tend-renamed", ""),

		"Casks/tend-test.rb":  brewCaskFile("tend-test", `app "tend-test.app"`),
		"Casks/tend-auto.rb":  brewCaskFile("tend-auto", "auto_updates true\n  app \"tend-test.app\", target: \"tend-auto.app\""),
		"Casks/tend-needs.rb": brewCaskFile("tend-needs", "depends_on formula: \"tend/e2e/tend-lib\"\n  app \"tend-test.app\", target: \"tend-needs.app\""),
		"Casks/tend-pair.rb":  brewCaskFile("tend-pair", "depends_on cask: \"tend/e2e/tend-test\"\n  app \"tend-test.app\", target: \"tend-pair.app\""),
		"Casks/tend-twin.rb":  brewCaskFile("tend-twin", `app "tend-test.app"`),
		"Casks/tend-cmd.rb":   brewCaskFile("tend-cmd", `binary "tend-test.app/Contents/MacOS/tend-test", target: "tend-cmd"`),
		"Casks/tend-stop.rb":  brewCaskFile("tend-stop", "app \"tend-test.app\", target: \"tend-stop.app\"\n  "+brewCaskWait),
		"Casks/tend-bad.rb":   strings.Replace(brewCaskFile("tend-bad", `app "tend-test.app"`), ":no_check", `"`+strings.Repeat("0", 64)+`"`, 1),
		"Casks/tend-was.rb":   brewCaskFile("tend-was", `app "tend-test.app", target: "tend-was.app"`),
		"Casks/tend-pkg.rb": strings.Replace(brewCaskFile("tend-pkg", "pkg \"tend-pkg.pkg\"\n  uninstall pkgutil: \"dev.tend.e2e.brew\""),
			"tend-app.zip", "tend-pkg.pkg", 1),
	}
	return files
}

const brewPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>dev.tend.e2e.brew</string><key>CFBundleName</key><string>tend-test</string><key>CFBundleShortVersionString</key><string>1.0</string><key>CFBundleExecutable</key><string>tend-test</string></dict></plist>
`

// brewSetup makes the tap. After the test it removes what the tests' packages
// left, and fails the test when Homebrew is not as it was before.
func brewSetup(h *host) *brewHost {
	h.t.Helper()
	b := &brewHost{host: h, prefix: "/opt/homebrew"}
	if !h.exists(b.prefix + "/bin/brew") {
		b.prefix = "/usr/local"
	}
	b.owner = strings.TrimSpace(h.sh("stat -c %U " + b.prefix + "/bin/brew"))
	home := h.home(b.owner)
	b.dir = h.scratch("brew")
	b.tap = b.dir + "/tap"

	// What is installed, linked, asked for and trusted.
	list := "(cd " + b.prefix + " && ls -d Cellar/*/* Caskroom/* Library/Taps/*/* opt/* bin/* var/homebrew/pinned/* 2>/dev/null; " +
		"grep -l '\"installed_on_request\": *true' Cellar/*/*/INSTALL_RECEIPT.json; cat " + home + "/.homebrew/trust.json 2>/dev/null; ls -d /Applications/*) >" + b.dir
	h.fixture(list+"/before || true", list+"/after; diff "+b.dir+"/before "+b.dir+"/after")
	if found := strings.TrimSpace(h.sh("grep -E 'tend|hello' " + b.dir + "/before || true")); found != "" {
		h.t.Fatalf("on the Mac already, and not this test's:\n%s", found)
	}

	run := func(cmd string) string { return b.asOwner("cd / && " + cmd) }
	names := func(dir string) string {
		return "$(ls " + b.prefix + "/" + dir + " 2>/dev/null | grep -E '^(tend-[a-z]+|hello)$')"
	}
	brew := b.prefix + "/bin/brew "
	// The casks first: brew keeps the formulae that they need.
	h.fixture("true", run("c=\""+names("Caskroom")+"\"; [ -z \"$c\" ] || "+brew+"uninstall --cask --force $c >/dev/null")+"\n"+
		run("f=\""+names("Cellar")+"\"; [ -z \"$f\" ] || "+brew+"uninstall --formula --force $f >/dev/null")+"\n"+
		"rm -rf /Applications/tend-*.app\n"+
		run("test ! -d "+b.prefix+"/Library/Taps/tend/homebrew-e2e || { "+brew+"untrust --tap tend/e2e; "+brew+"untap --force tend/e2e; } >/dev/null 2>&1")+"\n"+
		run(brew+"cleanup --prune=all hello >/dev/null 2>&1")+"\n"+
		"rm -rf "+home+"/Library/Caches/Homebrew/tend-* "+home+"/Library/Caches/Homebrew/Cask/tend-* "+home+"/Library/Caches/Homebrew/downloads/*--tend-* "+
		home+"/Library/Logs/Homebrew/tend-* "+b.prefix+"/var/homebrew/locks/tend-* "+b.prefix+"/opt/tend-* "+b.prefix+"/bin/tend-*")

	var script strings.Builder
	fmt.Fprintf(&script, "chown %s %s && mkdir -p %s/tend-test.app/Contents/MacOS %s/Formula %s/Casks %s/Aliases\n", b.owner, b.dir, b.dir, b.tap, b.tap, b.tap)
	put := func(path, content string) { fmt.Fprintf(&script, "printf %%s %s >%s\n", quote(content), path) }
	put(b.dir+"/tend-tool", brewTool)
	put(b.dir+"/tend-test.app/Contents/Info.plist", brewPlist)
	put(b.dir+"/tend-test.app/Contents/MacOS/tend-test", "#!/bin/sh\nexit 0\n")
	for name, content := range brewFiles() {
		put(b.tap+"/"+name, strings.ReplaceAll(content, "%DIR%", b.dir))
	}
	fmt.Fprintf(&script, "cd %s && chmod +x tend-test.app/Contents/MacOS/tend-test && zip -qr tend-app.zip tend-test.app\n", b.dir)
	script.WriteString("mkdir payload && echo installed >payload/tend-file && pkgbuild --root payload --install-location " + b.dir +
		"/installed --identifier dev.tend.e2e.brew --version 1.0 tend-pkg.pkg >/dev/null\n")
	fmt.Fprintf(&script, "ln -s ../Formula/tend-lib.rb %s/Aliases/tend-alias && chown -R %s %s\n", b.tap, b.owner, b.dir)
	h.sh("set -e\n" + script.String())
	b.asSh("git init -q -b main " + b.tap)
	b.commit()
	return b
}

// asOwner is the command that runs cmd in sh as Homebrew's owner.
func (b *brewHost) asOwner(cmd string) string {
	return "sudo -u " + b.owner + " -H env " + brewSettings + " /bin/sh -c " + quote(cmd)
}

// asSh runs a shell command as Homebrew's owner.
func (b *brewHost) asSh(cmd string) string {
	b.t.Helper()
	return b.sh(b.asOwner("cd / && " + cmd))
}

// changes gives a file of the tap another content, also in the tap on the host,
// as brew update does.
func (b *brewHost) changes(file, content string) {
	b.t.Helper()
	b.asSh("printf %s " + quote(strings.ReplaceAll(content, "%DIR%", b.dir)) + " >" + b.tap + "/" + file)
	b.commit()
	b.asSh("cd " + b.prefix + "/Library/Taps/tend/homebrew-e2e && git pull -q")
}

// commit commits what is in the tap's repository.
func (b *brewHost) commit() {
	b.t.Helper()
	b.asSh("cd " + b.tap + " && git add -A && git -c user.name=tend -c user.email=tend@example.com commit -qm test")
}

// brew runs brew by hand on packages of the tests.
func (b *brewHost) brew(verb string, args ...string) string {
	b.t.Helper()
	ours := 0
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "-"):
		case brewTest.MatchString(a), verb == "tap" && a == b.tap:
			ours++
		default:
			b.t.Fatalf("brew %s %s: the tests leave alone what is not theirs", verb, a)
		}
	}
	if ours == 0 {
		b.t.Fatalf("brew %s without the name of a package of the tests", verb)
	}
	return b.asSh(b.prefix + "/bin/brew " + verb + " " + strings.Join(args, " ") + " 2>&1")
}

// tapped adds the tap by hand, trusted.
func (b *brewHost) tapped() {
	b.t.Helper()
	b.brew("tap", "tend/e2e", b.tap)
	b.brew("trust", "--tap", "tend/e2e")
}

// cellar lists the tests' formulae that are installed, one that came only as a
// dependency in brackets.
func (b *brewHost) cellar() string {
	b.t.Helper()
	return strings.Join(strings.Fields(b.sh(`cd `+b.prefix+`/Cellar && for f in *; do
	case $f in tend-*|hello) ;; *) continue ;; esac
	[ ! -h $f ] || continue # the old name of one that was renamed
	if grep -q '"installed_on_request": *true' $f/*/INSTALL_RECEIPT.json; then echo $f; else echo "($f)"; fi
done`)), " ")
}

// caskroom lists the tests' casks that are installed, and their apps.
func (b *brewHost) caskroom() string {
	b.t.Helper()
	return strings.Join(strings.Fields(b.sh(`cd `+b.prefix+`/Caskroom && ls | grep tend; cd /Applications && ls | grep tend || true`)), " ")
}

func (b *brewHost) wantCellar(want string) {
	b.t.Helper()
	if got := b.cellar(); got != want {
		b.t.Fatalf("formulae: %q, want %q", got, want)
	}
}

func (b *brewHost) wantCaskroom(want string) {
	b.t.Helper()
	if got := b.caskroom(); got != want {
		b.t.Fatalf("casks and apps: %q, want %q", got, want)
	}
}

// pinned reports whether brew says that the formula is pinned.
func (b *brewHost) pinned(name string) bool {
	b.t.Helper()
	return slices.Contains(strings.Fields(b.asSh(b.prefix+"/bin/brew list --pinned")), name)
}

// applies checks what an apply does.
func (b *brewHost) applies(cfg, want string) *engine.Plan {
	b.t.Helper()
	p := b.apply(b.graph(cfg))
	if got := summary(p); got != want {
		b.t.Fatalf("plan: %q, want %q", got, want)
	}
	return p
}

// fails applies cfg, whose error must have each of want in it, and returns
// what the apply logged.
func (b *brewHost) fails(cfg string, want ...string) {
	b.t.Helper()
	g := b.graph(cfg)
	_, err := b.target.Apply(context.Background(), g, b.plan(g), nil)
	if err == nil {
		b.t.Fatalf("applied, want an error with %q", want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			b.t.Fatalf("error: %v\nwant %q in it", err, w)
		}
	}
}

// logs applies g, and returns what the resources logged.
func (b *brewHost) logs(g *graph.Graph) string {
	b.t.Helper()
	var log strings.Builder
	p := b.plan(g)
	if err := p.Err(); err != nil {
		b.t.Fatal(err)
	}
	if _, err := b.target.Apply(context.Background(), g, p, func(e engine.Event) {
		if e.Kind == "log" {
			log.WriteString(e.Address + ": " + e.Message + "\n")
		}
	}); err != nil {
		b.t.Fatal(err)
	}
	return log.String()
}

// stopped applies cfg and stops the run while brew runs brewWait.
func (b *brewHost) stopped(cfg string) {
	b.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := make(chan bool, 1)
	go func() {
		defer cancel()
		for range 120 {
			if b.root("pgrep -f '^/bin/sleep 471'").Run() == nil {
				seen <- true
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		seen <- false
	}()
	g := b.graph(cfg)
	_, err := b.target.Apply(ctx, g, nil, nil)
	if !<-seen {
		b.t.Fatalf("brew did not come to the command that waits: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		b.t.Fatalf("err = %v", err)
	}
	if out, err := b.try("pgrep -fl '^/bin/sleep 471'"); err == nil {
		b.t.Fatalf("still running: %s", out)
	}
}

// brewed is a config of one Homebrew resource, whose name in the config is the
// package's without its tap.
func brewed(typ, name, more string) string {
	label := name[strings.LastIndex(name, "/")+1:]
	return fmt.Sprintf("%s %q {\n  name = %q\n  %s\n}\n", typ, label, name, more)
}

func TestBrewPackageLifecycle(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		cfg := brewed("brew_package", "hello", "")
		b.applies(cfg, "brew_package.hello:create")
		b.wantCellar("hello")
		if out := b.asSh(b.prefix + "/bin/hello"); out != "Hello, world!\n" {
			t.Fatalf("hello says %q", out)
		}
		held := brewed("brew_package", "hello", "hold = true")
		b.applies(held, "brew_package.hello:update")
		if !b.pinned("hello") {
			t.Fatal("not pinned")
		}

		// By hand: unpinned, then uninstalled.
		b.brew("unpin", "hello")
		if p := b.applies(held, "brew_package.hello:update"); !p.HasDrift() || !b.pinned("hello") {
			t.Fatalf("not pinned again: %+v", p)
		}
		b.brew("uninstall", "--force", "hello")
		if p := b.applies(held, "brew_package.hello:create"); !p.HasDrift() || !b.pinned("hello") {
			t.Fatalf("not installed and pinned again: %+v", p)
		}
		b.applies(cfg, "brew_package.hello:update")
		if b.pinned("hello") {
			t.Fatal("still pinned")
		}

		// A pinned one is removed too.
		b.applies(held, "brew_package.hello:update")
		b.applies("", "brew_package.hello:delete")
		b.wantCellar("")
	})
}

// TestBrewPackageAdopted: a formula that was there is tend's only by a
// decision. One that came as a dependency counts as installed on request while
// the config has it.
func TestBrewPackageAdopted(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		b.brew("install", "--formula", "tend/e2e/tend-app")
		b.brew("pin", "tend/e2e/tend-lib")
		b.wantCellar("tend-app (tend-lib)")
		lib, app := brewed("brew_package", "tend/e2e/tend-lib", ""), brewed("brew_package", "tend/e2e/tend-app", "")
		b.applies(lib+app, "brew_package.tend-lib:create(adopt) brew_package.tend-app:create(adopt)")
		b.wantCellar("tend-app tend-lib")
		if b.pinned("tend-lib") {
			t.Fatal("still pinned")
		}

		b.undecided(b.graph(""), "brew_package.tend-app", "brew_package.tend-lib")
		// app, which stays, needs lib: it stays as a dependency.
		log := b.logs(b.graph(removed("brew_package.tend-app", "forget") + removed("brew_package.tend-lib", "forget")))
		b.wantCellar("tend-app tend-lib")
		b.applies(lib+app, "brew_package.tend-lib:create(adopt) brew_package.tend-app:create(adopt)")
		log = b.logs(b.graph(app + removed("brew_package.tend-lib", "delete")))
		if !strings.Contains(log, "keeping tend/e2e/tend-lib: tend/e2e/tend-app needs it") {
			t.Fatalf("log: %s", log)
		}
		b.wantCellar("tend-app (tend-lib)")
		b.applies(removed("brew_package.tend-app", "delete"), "brew_package.tend-app:delete")
		b.wantCellar("(tend-lib)")
	})
}

// TestBrewPackageDependents: what needs a formula that is removed decides about
// it when a person asked for it, and goes along when nobody did.
func TestBrewPackageDependents(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		lib := brewed("brew_package", "tend/e2e/tend-lib", "")
		b.applies(lib, "brew_package.tend-lib:create")
		b.brew("install", "--formula", "tend/e2e/tend-app")
		p := b.undecided(b.graph(""), "brew_package.tend-lib")
		if want := "removing it also removes tend/e2e/tend-app, which is marked as installed by hand"; !strings.Contains(p.Problems[0].Message, want) {
			t.Fatalf("problem: %s", p.Problems[0].Message)
		}
		// Kept off the host while something needs it.
		b.fails(brewed("brew_package", "tend/e2e/tend-lib", "absent = true"), "tend/e2e/tend-lib is needed by tend/e2e/tend-app: remove those too, or drop absent")
		b.wantCellar("tend-app tend-lib")

		b.brew("tab", "--no-installed-on-request", "tend/e2e/tend-app")
		p = b.applies("", "brew_package.tend-lib:delete")
		if !slices.Equal(p.Changes[0].Takes, []string{"tend/e2e/tend-app"}) {
			t.Fatalf("takes %q", p.Changes[0].Takes)
		}
		b.wantCellar("")
	})
}

func TestBrewPackageAbsent(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		none := brewed("brew_package", "tend/e2e/tend-lib", "absent = true")
		b.apply(b.graph(none))
		b.brew("install", "--formula", "tend/e2e/tend-lib")
		if p := b.applies(none, "brew_package.tend-lib:update"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		b.wantCellar("")
		// Two that go together, one of which needs the other.
		b.brew("install", "--formula", "tend/e2e/tend-app")
		b.apply(b.graph(`
brew_package "gone" {
  names  = ["tend/e2e/tend-lib", "tend/e2e/tend-app"]
  absent = true
}`))
		b.wantCellar("")
		b.apply(b.graph(""))
		b.wantCellar("")
	})
}

// TestBrewPackageOfTwoTaps: Homebrew has one place for a name, whichever tap it
// is from.
func TestBrewPackageOfTwoTaps(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		says := func(want string) {
			t.Helper()
			if got := b.asSh(b.prefix + "/bin/hello"); got != want {
				t.Fatalf("hello says %q, want %q", got, want)
			}
		}
		b.applies(brewed("brew_package", "hello", ""), "brew_package.hello:create")
		says("Hello, world!\n")
		b.applies(brewed("brew_package", "tend/e2e/hello", ""), "brew_package.hello:replace")
		says("tend test\n")
		b.applies("", "brew_package.hello:delete")
		b.wantCellar("")
	})
}

// TestBrewPackageUnlinked: a formula without its commands on the PATH is linked
// again, also one that is adopted.
func TestBrewPackageUnlinked(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_package", "tend/e2e/tend-lib", "")
		runs := func() {
			t.Helper()
			if out := b.asSh(b.prefix + "/bin/tend-lib"); out != "tend test\n" {
				t.Fatalf("tend-lib says %q", out)
			}
		}
		b.applies(cfg, "brew_package.tend-lib:create")
		b.brew("unlink", "tend/e2e/tend-lib")
		if p := b.applies(cfg, "brew_package.tend-lib:update"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		runs()

		b.brew("unlink", "tend/e2e/tend-lib")
		b.apply(b.graph(removed("brew_package.tend-lib", "forget")))
		b.applies(cfg, "brew_package.tend-lib:create(adopt)")
		runs()

		// Another formula has the place by now.
		b.brew("unlink", "tend/e2e/tend-lib")
		b.brew("install", "--formula", "tend/e2e/tend-clash")
		b.fails(cfg, "Could not symlink bin/tend-lib")
		b.wantCellar("tend-clash tend-lib")
	})
}

// TestBrewPackageFailures: a create that fails says what helps, and leaves
// nothing of the formula. The dependencies that brew installed first stay, and
// the error says so.
func TestBrewPackageFailures(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		pkg := func(name string) string { return brewed("brew_package", name, "") }
		b.fails(pkg("tend/e2e/tend-lib"), "tap tend/e2e is not on the host: add it first, with a brew_tap in depends_on")
		b.brew("tap", "tend/e2e", b.tap)
		b.fails(pkg("tend/e2e/tend-app"), "Refusing to load formula tend/e2e/tend-lib from untrusted tap tend/e2e", "set trust = true on its brew_tap")
		b.brew("trust", "--tap", "tend/e2e")
		b.fails(pkg("tend/e2e/tend-alias"), `tend/e2e/tend-alias is an alias of the formula tend/e2e/tend-lib: write name = "tend/e2e/tend-lib"`)
		b.fails(pkg("tend-none"), "No available formula")
		b.fails(pkg("tend/e2e/tend-none"), "No available formula", "tend does not update a tap that is on the host")
		b.wantCellar("")
		b.fails(pkg("tend/e2e/tend-fail"), "exit status 1", "What brew installed before that for tend/e2e/tend-fail stays: tend/e2e/tend-lib. brew autoremove removes")
		b.wantCellar("(tend-lib)")
		b.brew("uninstall", "tend/e2e/tend-lib")

		b.applies(pkg("tend/e2e/tend-lib"), "brew_package.tend-lib:create")
		for name, want := range map[string]string{
			"tend/e2e/tend-post":  "post-install step did not complete",
			"tend/e2e/tend-clash": "brew link",
			"tend/e2e/tend-fail":  "exit status 1",
		} {
			b.fails(pkg("tend/e2e/tend-lib")+pkg(name), want)
			b.wantCellar("tend-lib")
		}
		// The link that the clash was about is still the other formula's.
		if got := b.sh("readlink " + b.prefix + "/bin/tend-lib"); !strings.Contains(got, "/Cellar/tend-lib/") {
			t.Fatalf("bin/tend-lib leads to %s", got)
		}
	})
}

// TestBrewPackageStopped: a run that is stopped while brew builds, and one
// while it runs the post-install step of what it has installed by then, leave
// nothing.
func TestBrewPackageStopped(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		for _, name := range []string{"tend/e2e/tend-slow", "tend/e2e/tend-late"} {
			cfg := brewed("brew_package", name, "")
			b.stopped(cfg)
			b.wantCellar("")
			if got := summary(b.plan(b.graph(cfg))); !strings.HasSuffix(got, ":create") {
				t.Fatalf("next plan: %s", got)
			}
		}
	})
}

// TestBrewPackageWaitsForALock: another brew at work on the formula is waited for.
func TestBrewPackageWaitsForALock(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		held := b.dir + "/held"
		b.asSh("touch " + held + "; nohup perl -MFcntl=:flock -e 'alarm 300; open F, \">>\", $ARGV[0] or die; flock F, LOCK_EX or die; sleep 1 while -e $ARGV[1]' " +
			b.prefix + "/var/homebrew/locks/tend-lib.formula.lock " + held + " >/dev/null 2>&1 & sleep 1")
		g := b.graph(brewed("brew_package", "tend/e2e/tend-lib", ""))
		waited := false
		_, err := b.target.Apply(context.Background(), g, nil, func(e engine.Event) {
			if strings.HasPrefix(e.Message, "waiting: ") && strings.Contains(e.Message, " process has already locked ") && !waited {
				waited = true
				b.sh("rm " + held)
			}
		})
		if err != nil || !waited {
			t.Fatalf("waited: %t, err = %v", waited, err)
		}
		b.wantCellar("tend-lib")
	})
}

// renames has the tap give a package another name, as brew update brings it to
// the host: the tap's new commit, without the move of what is installed.
func (b *brewHost) renames(dir, file, from, to string) {
	b.t.Helper()
	class := func(name string) string { return strings.Fields(brewFormula(name, "x", ""))[1] }
	b.asSh("cd " + b.tap + " && git mv " + dir + "/" + from + ".rb " + dir + "/" + to + ".rb" +
		" && sed -i '' -e 's/class " + class(from) + "/class " + class(to) + "/' -e 's/cask \"" + from + "\"/cask \"" + to + "\"/' " + dir + "/" + to + ".rb" +
		" && printf '{\"" + from + "\": \"" + to + "\"}' >" + file)
	b.commit()
	b.asSh("cd " + b.prefix + "/Library/Taps/tend/homebrew-e2e && git pull -q")
}

// TestBrewPackageRenamed: a formula that Homebrew renamed stays the resource's
// under its old name, until the config takes the new one.
func TestBrewPackageRenamed(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_package", "tend/e2e/tend-old", "")
		b.applies(cfg, "brew_package.tend-old:create")
		b.renames("Formula", "formula_renames.json", "tend-old", "tend-new")
		b.applies(cfg, "")
		b.brew("migrate", "tend/e2e/tend-old")
		b.applies(cfg, "")

		renamed := strings.Replace(cfg, `name = "tend/e2e/tend-old"`, `name = "tend/e2e/tend-new"`, 1)
		log := b.logs(b.graph(renamed))
		if !strings.Contains(log, "keeping tend/e2e/tend-old: it is called tend/e2e/tend-new now") || strings.Contains(log, "brew uninstall") {
			t.Fatalf("log: %s", log)
		}
		b.applies(renamed, "")
		b.wantCellar("tend-new")
		// The new name was there before the config had it: adopted.
		b.undecided(b.graph(""), "brew_package.tend-old")
		b.applies(removed("brew_package.tend-old", "delete"), "brew_package.tend-old:delete")
		b.wantCellar("")
		b.fails(cfg, `the formula tend/e2e/tend-old is called tend/e2e/tend-new now: write name = "tend/e2e/tend-new"`)
	})
}

// TestBrewPackageRenamedDependency: a formula that Homebrew renamed is still what
// the formula needs that was installed before.
func TestBrewPackageRenamedDependency(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		lib, app := brewed("brew_package", "tend/e2e/tend-lib", ""), brewed("brew_package", "tend/e2e/tend-app", "")
		b.applies(lib, "brew_package.tend-lib:create")
		b.brew("install", "--formula", "tend/e2e/tend-app")
		b.asSh("cd " + b.tap + " && git rm -q Aliases/tend-alias") // it leads to the old name
		b.renames("Formula", "formula_renames.json", "tend-lib", "tend-moved")
		b.brew("migrate", "tend/e2e/tend-lib")
		b.applies(lib, "")

		p := b.undecided(b.graph(""), "brew_package.tend-lib")
		if want := "removing it also removes tend/e2e/tend-app, which is marked as installed by hand"; !strings.Contains(p.Problems[0].Message, want) {
			t.Fatalf("problem: %s", p.Problems[0].Message)
		}
		b.applies(lib+app, "brew_package.tend-app:create(adopt)")
		if log := b.logs(b.graph(app)); !strings.Contains(log, "keeping tend/e2e/tend-lib: tend/e2e/tend-app needs it") {
			t.Fatalf("log: %s", log)
		}
		b.wantCellar("tend-app (tend-moved)")
		b.apply(b.graph(brewed("brew_package", "tend/e2e/tend-moved", "absent = true") + brewed("brew_package", "tend/e2e/tend-app", "absent = true")))
		b.wantCellar("")
	})
}

// TestBrewGoTogether: packages that need each other and that leave the config, or
// are kept absent, in one apply all go, also when the one that is needed comes
// first.
func TestBrewGoTogether(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		// The last one that was made is removed first.
		b.apply(b.graph(brewed("brew_cask", "tend/e2e/tend-pair", "") + brewed("brew_cask", "tend/e2e/tend-test", "") +
			brewed("brew_cask", "tend/e2e/tend-needs", "") + brewed("brew_package", "tend/e2e/tend-lib", "")))
		b.wantCellar("tend-lib")
		b.wantCaskroom("tend-needs tend-pair tend-test tend-needs.app tend-pair.app tend-test.app")
		b.apply(b.graph(""))
		b.wantCellar("")
		b.wantCaskroom("")

		b.brew("install", "--cask", "tend/e2e/tend-pair", "tend/e2e/tend-needs")
		none := func(typ, name string) string { return brewed(typ, name, "absent = true") }
		b.fails(none("brew_cask", "tend/e2e/tend-test"), "tend/e2e/tend-test is needed by the cask tend/e2e/tend-pair: remove those too, or drop absent")
		b.wantCaskroom("tend-needs tend-pair tend-test tend-needs.app tend-pair.app tend-test.app")
		b.apply(b.graph(none("brew_cask", "tend/e2e/tend-test") + none("brew_cask", "tend/e2e/tend-pair") +
			none("brew_package", "tend/e2e/tend-lib") + none("brew_cask", "tend/e2e/tend-needs")))
		b.wantCellar("")
		b.wantCaskroom("")
	})
}

// madeByHand puts the app of the tap's casks in /Applications as name, at a
// version.
func (b *brewHost) madeByHand(name, version string) {
	b.t.Helper()
	b.asSh("cp -R " + b.dir + "/tend-test.app /Applications/" + name +
		" && /usr/libexec/PlistBuddy -c 'Set :CFBundleShortVersionString " + version + "' /Applications/" + name + "/Contents/Info.plist")
}

func TestBrewCaskLifecycle(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_cask", "tend/e2e/tend-test", "")
		b.applies(cfg, "brew_cask.tend-test:create")
		b.wantCaskroom("tend-test tend-test.app")

		// The app deleted by hand, then the cask uninstalled.
		b.sh("rm -rf /Applications/tend-test.app")
		if p := b.applies(cfg, "brew_cask.tend-test:update"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		b.wantCaskroom("tend-test tend-test.app")
		b.brew("uninstall", "--cask", "tend-test")
		if p := b.applies(cfg, "brew_cask.tend-test:create"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		b.applies("", "brew_cask.tend-test:delete")
		b.wantCaskroom("")

		// Kept off the host.
		none := brewed("brew_cask", "tend/e2e/tend-test", "absent = true")
		b.apply(b.graph(none))
		b.brew("install", "--cask", "tend/e2e/tend-test")
		b.applies(none, "brew_cask.tend-test:update")
		b.wantCaskroom("")
		b.apply(b.graph(""))
	})
}

// TestBrewCaskAdoptsAnApp: brew takes over an app that a person installed, when
// it is the cask's version or updates itself.
func TestBrewCaskAdoptsAnApp(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_cask", "tend/e2e/tend-test", "")
		b.madeByHand("tend-test.app", "0.9")
		b.fails(cfg, "is different from the one being installed", "Update the app that is there to the cask's version, or remove it, and apply again")
		b.wantCaskroom("tend-test.app")
		if v := b.sh("/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' /Applications/tend-test.app/Contents/Info.plist"); v != "0.9\n" {
			t.Fatalf("the app that was there is now %s", v)
		}
		b.apply(b.graph(brewed("brew_cask", "tend/e2e/tend-test", "absent = true"))) // it stays
		b.wantCaskroom("tend-test.app")
		b.sh("rm -rf /Applications/tend-test.app")
		b.apply(b.graph(""))

		b.madeByHand("tend-test.app", "1.0")
		b.madeByHand("tend-auto.app", "0.9")
		auto := brewed("brew_cask", "tend/e2e/tend-auto", "")
		b.applies(cfg+auto, "brew_cask.tend-test:create(adopt) brew_cask.tend-auto:create(adopt)")
		b.wantCaskroom("tend-auto tend-test tend-auto.app tend-test.app")
		b.undecided(b.graph(""), "brew_cask.tend-auto", "brew_cask.tend-test")
		b.apply(b.graph(removed("brew_cask.tend-auto", "forget") + removed("brew_cask.tend-test", "delete")))
		b.wantCaskroom("tend-auto tend-auto.app")
	})
}

// TestBrewCaskOfAnothersApp: a cask does not take over the app of another one, but
// has its place once that one goes.
func TestBrewCaskOfAnothersApp(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		b.applies(brewed("brew_cask", "tend/e2e/tend-test", ""), "brew_cask.tend-test:create")
		twin := brewed("brew_cask", "tend/e2e/tend-twin", "")
		b.fails(brewed("brew_cask", "tend/e2e/tend-test", "")+twin, "/Applications/tend-test.app belongs to the cask tend/e2e/tend-test: remove that one first, or drop tend/e2e/tend-twin")
		b.wantCaskroom("tend-test tend-test.app")
		b.applies(twin, "brew_cask.tend-test:delete brew_cask.tend-twin:create")
		b.wantCaskroom("tend-twin tend-test.app")
		b.applies("", "brew_cask.tend-twin:delete") // it is tend's
		b.wantCaskroom("")
	})
}

// TestBrewCaskCommand: a cask whose command was deleted by hand is installed again.
func TestBrewCaskCommand(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_cask", "tend/e2e/tend-cmd", "")
		// Not run: macOS would ask on the screen whether to open what was downloaded.
		there := func() {
			t.Helper()
			b.sh("test -x " + b.prefix + "/bin/tend-cmd")
		}
		b.applies(cfg, "brew_cask.tend-cmd:create")
		there()
		b.sh("rm " + b.prefix + "/bin/tend-cmd")
		if p := b.applies(cfg, "brew_cask.tend-cmd:update"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		there()
		b.applies("", "brew_cask.tend-cmd:delete")
		b.wantCaskroom("")
	})
}

// TestBrewCaskNeeds: a cask brings the formula and the cask that it needs, and
// keeps them on the host while it is there.
func TestBrewCaskNeeds(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		needs, pair := brewed("brew_cask", "tend/e2e/tend-needs", ""), brewed("brew_cask", "tend/e2e/tend-pair", "")
		b.applies(needs+pair, "brew_cask.tend-needs:create brew_cask.tend-pair:create")
		b.wantCellar("(tend-lib)")
		b.wantCaskroom("tend-needs tend-pair tend-test tend-needs.app tend-pair.app tend-test.app")
		b.fails(needs+pair+brewed("brew_package", "tend/e2e/tend-lib", "absent = true"), "tend/e2e/tend-lib is needed by the cask tend/e2e/tend-needs: remove those too, or drop absent")

		b.apply(b.graph(needs + pair + brewed("brew_package", "tend/e2e/tend-lib", "") + brewed("brew_cask", "tend/e2e/tend-test", "")))
		b.wantCellar("tend-lib")
		log := b.logs(b.graph(needs + pair + removed("brew_package.tend-lib", "delete") + removed("brew_cask.tend-test", "delete")))
		for _, want := range []string{
			"keeping tend/e2e/tend-lib: the cask tend/e2e/tend-needs needs it",
			"keeping tend/e2e/tend-test: tend/e2e/tend-pair needs it",
		} {
			if !strings.Contains(log, want) {
				t.Fatalf("log: %s\nwant %q in it", log, want)
			}
		}
		b.wantCellar("(tend-lib)")
		b.wantCaskroom("tend-needs tend-pair tend-test tend-needs.app tend-pair.app tend-test.app")

		b.apply(b.graph(""))
		b.wantCellar("(tend-lib)")
		b.wantCaskroom("tend-test tend-test.app")
	})
}

// TestBrewCaskInstaller: the installer of a cask runs as root by the sudo of
// Homebrew's owner, which asks for no password on the test's Mac.
func TestBrewCaskInstaller(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		b.applies(brewed("brew_cask", "tend/e2e/tend-pkg", ""), "brew_cask.tend-pkg:create")
		if got := b.sh("cat " + b.dir + "/installed/tend-file && stat -c %U " + b.dir + "/installed/tend-file"); got != "installed\nroot\n" {
			t.Fatalf("installed: %q", got)
		}
		b.sh("pkgutil --pkg-info dev.tend.e2e.brew")
		b.applies("", "brew_cask.tend-pkg:delete")
		if out, err := b.try("pkgutil --pkg-info dev.tend.e2e.brew"); err == nil {
			t.Fatalf("left: %s", out)
		}
	})
}

func TestBrewCaskFailures(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		cask := func(name string) string { return brewed("brew_cask", name, "") }
		b.fails(cask("tend/e2e/tend-test"), "tap tend/e2e is not on the host: add it first, with a brew_tap in depends_on")
		b.tapped()
		b.fails(cask("tend-none"), "tend-none")
		b.fails(cask("tend/e2e/tend-none"), "tend-none", "tend does not update a tap that is on the host")
		b.fails(cask("tend/e2e/tend-bad"), "reports different checksum")
		b.wantCaskroom("")
	})
}

// TestBrewCaskStopped: a run that is stopped once brew has moved the app in
// place leaves neither the app nor the cask.
func TestBrewCaskStopped(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_cask", "tend/e2e/tend-stop", "")
		b.stopped(cfg)
		b.wantCaskroom("")
		if got := summary(b.plan(b.graph(cfg))); got != "brew_cask.tend-stop:create" {
			t.Fatalf("next plan: %s", got)
		}
	})
}

// TestBrewCaskRepairStopped: a run that is stopped while brew brings back an app
// leaves no cask that looks installed.
func TestBrewCaskRepairStopped(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_cask", "tend/e2e/tend-test", "")
		b.applies(cfg, "brew_cask.tend-test:create")
		plain := brewFiles()["Casks/tend-test.rb"]
		b.changes("Casks/tend-test.rb", brewCaskFile("tend-test", "app \"tend-test.app\"\n  "+brewCaskWait))
		b.sh("rm -rf /Applications/tend-test.app")
		b.stopped(cfg)
		b.wantCaskroom("")
		b.changes("Casks/tend-test.rb", plain)
		b.applies(cfg, "brew_cask.tend-test:create")

		// One without a receipt, as a killed brew and an old Homebrew leave.
		b.sh("rm -rf /Applications/tend-test.app " + b.prefix + "/Caskroom/tend-test/.metadata/INSTALL_RECEIPT.json")
		b.applies(cfg, "brew_cask.tend-test:update")
		b.wantCaskroom("tend-test tend-test.app")
	})
}

// TestBrewCaskRenamed: like TestBrewPackageRenamed.
func TestBrewCaskRenamed(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		cfg := brewed("brew_cask", "tend/e2e/tend-was", "")
		b.applies(cfg, "brew_cask.tend-was:create")
		b.renames("Casks", "cask_renames.json", "tend-was", "tend-is")
		b.applies(cfg, "")
		b.brew("migrate", "--cask", "tend/e2e/tend-was")
		b.applies(cfg, "")

		renamed := strings.Replace(cfg, `name = "tend/e2e/tend-was"`, `name = "tend/e2e/tend-is"`, 1)
		log := b.logs(b.graph(renamed))
		if !strings.Contains(log, "keeping tend/e2e/tend-was: it is called tend/e2e/tend-is now") || strings.Contains(log, "brew uninstall") {
			t.Fatalf("log: %s", log)
		}
		b.applies(renamed, "")
		b.undecided(b.graph(""), "brew_cask.tend-was")
		b.applies(removed("brew_cask.tend-was", "delete"), "brew_cask.tend-was:delete")
		b.wantCaskroom("")
		// Where its app goes is asked for the plan, which says so already.
		want := `the cask tend/e2e/tend-was is called tend/e2e/tend-is now: write name = "tend/e2e/tend-is"`
		if _, err := b.target.Plan(t.Context(), b.graph(cfg)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q in it", err, want)
		}
	})
}

// tapState is the URL of the tap tend/e2e and whether Homebrew trusts it.
func (b *brewHost) tapState() string {
	b.t.Helper()
	out := b.asSh(b.prefix + "/bin/brew tap-info --json tend/e2e 2>/dev/null")
	remote := regexp.MustCompile(`"remote": *"([^"]*)"`).FindStringSubmatch(out)
	if remote == nil {
		return "none"
	}
	return fmt.Sprintf("%s %t", remote[1], regexp.MustCompile(`"trusted": *true`).MatchString(out))
}

func (b *brewHost) wantTap(want string) {
	b.t.Helper()
	if got := b.tapState(); got != want {
		b.t.Fatalf("tap: %q, want %q", got, want)
	}
}

func TestBrewTapLifecycle(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		tap := func(more string) string { return brewed("brew_tap", "tend/e2e", more) }
		url := func(dir string) string { return fmt.Sprintf("url = %q\n", dir) }
		b.applies(tap(url(b.tap)), "brew_tap.e2e:create")
		b.wantTap(b.tap + " false")
		trusted := tap(url(b.tap) + "trust = true")
		b.applies(trusted, "brew_tap.e2e:update")
		b.wantTap(b.tap + " true")

		// By hand: the trust taken back, then the tap removed.
		b.brew("untrust", "--tap", "tend/e2e")
		if p := b.applies(trusted, "brew_tap.e2e:update"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		b.wantTap(b.tap + " true")
		b.brew("untap", "tend/e2e")
		if p := b.applies(trusted, "brew_tap.e2e:create"); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		b.wantTap(b.tap + " true")

		// To another URL, with its trust; one that git cannot fetch from
		// changes nothing.
		b.asSh("cp -R " + b.tap + " " + b.dir + "/tap2")
		b.applies(tap(url(b.dir+"/tap2")+"trust = true"), "brew_tap.e2e:update")
		b.wantTap(b.dir + "/tap2 true")
		b.fails(tap(url(b.dir+"/nowhere")+"trust = true"), b.dir+"/nowhere")
		b.wantTap(b.dir + "/tap2 true")

		b.applies("", "brew_tap.e2e:delete")
		b.wantTap("none")
		b.fails(tap(url(b.dir+"/nowhere")), b.dir+"/nowhere")
		b.wantTap("none")
	})
}

// TestBrewTapCredentials: a token in the URL that a tap has on the host is not
// shown, also when the move to another URL fails.
func TestBrewTapCredentials(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		const token = "tend-t0ken"
		old := "https://tendbot:" + token + "@127.0.0.1:1/homebrew-e2e.git"
		setURL := "git -C " + b.prefix + "/Library/Taps/tend/homebrew-e2e remote set-url origin "
		// brew keeps the trust by the URL: the undo of brewSetup needs the one it had.
		b.fixture("true", b.asOwner(setURL+b.tap))
		b.asSh(setURL + old)
		tap := func(url string) *graph.Graph {
			return b.graph(brewed("brew_tap", "tend/e2e", fmt.Sprintf("url = %q", url)))
		}
		bad, shown := tap(b.dir+"/nowhere"), ""
		p := b.plan(bad)
		_, err := b.target.Apply(t.Context(), bad, p, func(e engine.Event) { shown += e.Message + "\n" })
		if err == nil || !strings.Contains(err.Error(), b.dir+"/nowhere") {
			t.Fatalf("err = %v", err)
		}
		if got := b.tapState(); !strings.HasPrefix(got, old+" ") {
			t.Fatalf("the tap has another URL now: %s", got)
		}
		for _, text := range []string{fmt.Sprintf("%+v", p), shown, err.Error()} {
			if strings.Contains(text, token) {
				t.Fatalf("shows the token: %s", text)
			}
		}
		if got := fmt.Sprint(p.Changes[0].Diff[0].Old); got != "https://****@127.0.0.1:1/homebrew-e2e.git" {
			t.Fatalf("shows %s", got)
		}
		b.apply(tap(b.tap))
		b.wantTap(b.tap + " true")
	})
}

func TestBrewTapAdopted(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		b.tapped()
		// Without url and trust, any are accepted.
		cfg := brewed("brew_tap", "tend/e2e", "")
		b.applies(cfg, "brew_tap.e2e:create(adopt)")
		b.wantTap(b.tap + " true")
		b.undecided(b.graph(""), "brew_tap.e2e")
		b.apply(b.graph(removed("brew_tap.e2e", "forget")))
		b.wantTap(b.tap + " true")
		b.applies(cfg, "brew_tap.e2e:create(adopt)")
		b.apply(b.graph(removed("brew_tap.e2e", "delete")))
		b.wantTap("none")
	})
}

// TestBrewTapInUse: a tap stays while something from it does, and leaves after
// the packages that the same apply removes.
func TestBrewTapInUse(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		tap := brewed("brew_tap", "tend/e2e", fmt.Sprintf("url = %q\n  trust = true", b.tap))
		after := "depends_on = [brew_tap.e2e]"
		b.applies(tap+brewed("brew_package", "tend/e2e/tend-app", after)+brewed("brew_cask", "tend/e2e/tend-test", after),
			"brew_tap.e2e:create brew_package.tend-app:create brew_cask.tend-test:create")
		p := b.plan(b.graph(""))
		if i := slices.IndexFunc(p.Changes, func(c engine.Change) bool { return c.Type == "brew_tap" }); i < 0 || !slices.Equal(p.Changes[i].Takes, []string{"tend/e2e/tend-lib"}) {
			t.Fatalf("the tap does not take tend-lib along: %+v", p)
		}
		b.apply(b.graph(""))
		b.wantCellar("")
		b.wantCaskroom("")
		b.wantTap("none")

		// What a person installed from it keeps it, until the config keeps
		// that off the host.
		b.apply(b.graph(tap))
		b.brew("install", "--formula", "tend/e2e/tend-app")
		b.brew("install", "--cask", "tend/e2e/tend-test")
		p = b.undecided(b.graph(""), "brew_tap.e2e")
		if want := "the tap cannot be removed: tend/e2e/tend-app, tend/e2e/tend-lib, tend/e2e/tend-test are installed from it"; !strings.Contains(p.Problems[0].Message, want) {
			t.Fatalf("problem: %s", p.Problems[0].Message)
		}
		b.apply(b.graph(brewed("brew_package", "tend/e2e/tend-app", "absent = true") + brewed("brew_cask", "tend/e2e/tend-test", "absent = true")))
		b.wantCellar("")
		b.wantCaskroom("")
		b.wantTap("none")
	})
}

// others declares everything that Homebrew has before the test installs
// anything, by brew's own lists and not by tend's: a purge that a test applies
// must find nothing by hand but the test's packages. Removing these resources
// only forgets them.
func (b *brewHost) others() string {
	b.t.Helper()
	list := func(args string) []string {
		return strings.Fields(b.asSh(b.prefix + "/bin/brew " + args))
	}
	formulae := slices.Concat(list("leaves --installed-on-request"), list("list --formula --installed-on-request --full-name"))
	// Many a Mac is reached through the first, and builds its unit tests with the
	// second: declared also when they came as dependencies.
	installed := list("list --formula")
	for _, name := range []string{"tailscale", "go"} {
		if slices.Contains(installed, name) {
			formulae = append(formulae, name)
		}
	}
	slices.Sort(formulae)
	pinned := list("list --pinned")
	var cfg strings.Builder
	declare := func(typ string, names []string, more func(name string) string) {
		for i, name := range names {
			fmt.Fprintf(&cfg, "%s \"other%d\" {\n  name = %q\n  %s\n  lifecycle {\n    on_remove = \"forget\"\n  }\n}\n", typ, i, name, more(name))
		}
	}
	none := func(string) string { return "" }
	declare("brew_package", slices.Compact(formulae), func(name string) string {
		return fmt.Sprintf("hold = %t", slices.Contains(pinned, name[strings.LastIndex(name, "/")+1:]))
	})
	declare("brew_cask", list("list --cask --full-name"), none)
	declare("brew_tap", list("tap"), none)
	return cfg.String()
}

// homebrewed is a homebrew resource.
func homebrewed(more string) string { return "homebrew \"mac\" {\n  " + more + "\n}\n" }

// careful plans cfg and fails the test unless the plan leaves alone what is not
// the test's: such a package may only be adopted, as it is. Then it checks what
// the plan does to the test's own packages, as "casks: a, formulae: b c" for
// what is purged, applies this very plan, and checks that the host converged.
// It returns what the plan notes.
func (b *brewHost) careful(cfg, changes, purged string) []string {
	b.t.Helper()
	g := b.graph(cfg)
	p := b.plan(g)
	if err := p.Err(); err != nil {
		b.t.Fatal(err)
	}
	var ours, lists []string
	for _, c := range p.Changes {
		switch {
		case c.Type == "homebrew":
			for _, d := range c.Diff {
				names, ok := d.Old.([]any)
				if !ok || d.New != nil {
					b.t.Fatalf("homebrew would change %+v", d)
				}
				var list []string
				for _, n := range names {
					name := fmt.Sprint(n)
					if !brewTest.MatchString(name) {
						b.t.Fatalf("NOT APPLIED: the plan removes %s, which is not the test's", name)
					}
					list = append(list, name)
				}
				lists = append(lists, d.Attr+": "+strings.Join(list, " "))
			}
		case !brewTest.MatchString(c.ID):
			if c.Action != engine.Create || !c.Adopt || len(c.Diff)+len(c.Takes) > 0 {
				b.t.Fatalf("NOT APPLIED: the plan changes %s, which is not the test's: %+v", c.ID, c)
			}
		default:
			ours = append(ours, c.Address+":"+string(c.Action))
		}
		for _, name := range c.Takes {
			if !brewTest.MatchString(name) {
				b.t.Fatalf("NOT APPLIED: the plan takes %s along, which is not the test's", name)
			}
		}
	}
	if got := strings.Join(ours, " "); got != changes {
		b.t.Fatalf("NOT APPLIED: changes %q, want %q", got, changes)
	}
	if got := strings.Join(lists, ", "); got != purged {
		b.t.Fatalf("NOT APPLIED: purges %q, want %q", got, purged)
	}
	if _, err := b.target.Apply(context.Background(), g, p, nil); err != nil {
		b.t.Fatal(err)
	}
	if again := b.plan(g); !again.Empty() || again.HasDrift() {
		b.t.Fatalf("not converged after apply: %+v", again)
	}
	var notes []string
	for _, n := range p.Notes {
		if n.Address != "homebrew.mac" {
			b.t.Fatalf("a note of %s", n.Address)
		}
		notes = append(notes, n.Message)
	}
	return notes
}

func (b *brewHost) wantNotes(got []string, want ...string) {
	b.t.Helper()
	if !slices.Equal(got, want) {
		b.t.Fatalf("notes:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestHomebrewNotes: without purge_unmanaged the plan says what is there by
// hand, and an apply leaves it.
func TestHomebrewNotes(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		others := b.others()
		list := others + homebrewed("")
		b.wantNotes(b.careful(list, "", ""))

		b.tapped()
		b.brew("install", "--formula", "hello", "tend/e2e/tend-app")
		b.brew("install", "--cask", "tend/e2e/tend-pair")
		notes := []string{
			"no resource declares hello, tend/e2e/tend-app, the cask tend/e2e/tend-pair; purge_unmanaged = true would remove what is listed here",
			"no resource declares these, but a purge leaves them: the tap tend/e2e (the cask tend/e2e/tend-test is from it)",
		}
		b.wantNotes(b.careful(list, "", ""), notes...)
		b.wantCellar("hello tend-app (tend-lib)")
		b.wantCaskroom("tend-pair tend-test tend-pair.app tend-test.app")
		b.wantTap(b.tap + " true")

		// Declared or excluded, they are no longer noted.
		b.wantNotes(b.careful(list+brewed("brew_package", "hello", "lifecycle {\n    on_remove = \"forget\"\n  }"), "brew_package.hello:create", ""),
			"no resource declares tend/e2e/tend-app, the cask tend/e2e/tend-pair; purge_unmanaged = true would remove what is listed here", notes[1])
		b.wantNotes(b.careful(others+homebrewed(`purge_exclude = ["hel*", "tend/*", "tend/e2e/*"]`), "brew_package.hello:forget", ""))
		b.wantCellar("hello tend-app (tend-lib)")
	})
}

// TestHomebrewLifecycle: a purge removes what a person installed, together
// with what of it needs each other, and nothing that is declared.
func TestHomebrewLifecycle(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		others := b.others()
		purge := others + homebrewed("purge_unmanaged = true")
		b.wantNotes(b.careful(purge, "", ""))

		b.tapped()
		b.brew("install", "--formula", "hello", "tend/e2e/tend-app")
		b.brew("install", "--cask", "tend/e2e/tend-pair", "tend/e2e/tend-needs")
		if p := b.plan(b.graph(purge)); !p.HasDrift() {
			t.Fatalf("no drift: %+v", p)
		}
		// Dependencies stay, and with them their tap.
		stays := "no resource declares these, but a purge leaves them: the tap tend/e2e (the cask tend/e2e/tend-test is from it)"
		b.wantNotes(b.careful(purge, "", "casks: tend/e2e/tend-needs tend/e2e/tend-pair, formulae: hello tend/e2e/tend-app"), stays)
		b.wantCellar("(tend-lib)")
		b.wantCaskroom("tend-test tend-test.app")
		b.brew("uninstall", "--formula", "tend/e2e/tend-lib")
		b.brew("uninstall", "--cask", "tend/e2e/tend-test")
		b.wantNotes(b.careful(purge, "", "taps: tend/e2e"))
		b.wantTap("none")

		// Installed by hand once more, and left alone from now on.
		b.brew("install", "--formula", "hello")
		b.wantNotes(b.careful(others, "", ""))
		b.wantCellar("hello")
	})
}

// TestHomebrewAndAbsent: a formula that the config keeps absent goes with what
// needs it and the purge removes, also when it comes first.
func TestHomebrewAndAbsent(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		others := b.others() + brewed("brew_tap", "tend/e2e", "")
		b.tapped()
		b.brew("install", "--formula", "tend/e2e/tend-app")
		b.careful(others+brewed("brew_package", "tend/e2e/tend-lib", "absent = true")+homebrewed("purge_unmanaged = true"),
			"brew_tap.e2e:create brew_package.tend-lib:create", "formulae: tend/e2e/tend-app")
		b.wantCellar("")
	})
}

// TestHomebrewIgnores: casks that the lifecycle ignores stay, with what they need.
func TestHomebrewIgnores(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		others := b.others()
		b.careful(others+homebrewed(""), "", "")
		cfg := others + homebrewed("purge_unmanaged = true\n  lifecycle {\n    ignore_changes = [\"casks\"]\n  }")
		b.tapped()
		b.brew("install", "--cask", "tend/e2e/tend-needs")
		b.brew("tab", "--formula", "--installed-on-request", "tend/e2e/tend-lib")
		b.brew("install", "--formula", "hello")
		b.wantNotes(b.careful(cfg, "", "formulae: hello"), "no resource declares these, but a purge leaves them: "+
			"tend/e2e/tend-lib (the cask tend/e2e/tend-needs needs it), the cask tend/e2e/tend-needs (ignore_changes has casks), the tap tend/e2e (the cask tend/e2e/tend-needs is from it)")
		b.wantCellar("tend-lib")
		b.wantCaskroom("tend-needs tend-needs.app")
	})
}

// TestHomebrewKeeps: what a purge leaves on the host, and says so.
func TestHomebrewKeeps(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		b := brewSetup(h)
		others := b.others() + brewed("brew_tap", "tend/e2e", "")
		b.tapped()
		app := brewed("brew_package", "tend/e2e/tend-app", "")
		purge := homebrewed("purge_unmanaged = true")
		b.brew("install", "--formula", "hello", "tend/e2e/tend-lib")
		b.brew("pin", "hello")
		stays := func(what string) string { return "no resource declares these, but a purge leaves them: " + what }

		// The config installs what needs one of them.
		b.careful(others+app, "brew_tap.e2e:create brew_package.tend-app:create", "")
		b.wantNotes(b.careful(others+app+purge, "", ""), stays("hello (pinned), tend/e2e/tend-lib (tend/e2e/tend-app needs it)"))
		b.wantCellar("hello tend-app tend-lib")
		b.brew("unpin", "hello")
		b.wantNotes(b.careful(others+app+purge, "", "formulae: hello"), stays("tend/e2e/tend-lib (tend/e2e/tend-app needs it)"))
		b.wantCellar("tend-app tend-lib")

		// The package leaves the config: its own removal takes it, not the purge,
		// and the next plan has what it needed.
		g := b.graph(others + purge)
		p := b.plan(g)
		if got := summary(p); got != "brew_package.tend-app:delete" || p.HasDrift() {
			t.Fatalf("NOT APPLIED: %s, %+v", got, p)
		}
		if _, err := b.target.Apply(t.Context(), g, p, nil); err != nil {
			t.Fatal(err)
		}
		b.wantCellar("tend-lib")
		b.wantNotes(b.careful(others+purge, "", "formulae: tend/e2e/tend-lib"))
		b.wantCellar("")
	})
}
