package e2e

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// goProxyDir is where goProxy writes the test's module proxy.
const goProxyDir = "/var/tmp/tend-goproxy"

// goPrints is the main package of a program that prints what.
func goPrints(what string) string {
	return "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"" + what + "\") }\n"
}

// goModules are the modules of the test's proxy, each with its files
// besides go.mod, which says go 1.16 so that every Go builds them without
// a toolchain switch.
var goModules = []struct {
	path, version string
	files         map[string]string
}{
	{"example.com/hello", "v1.0.0", map[string]string{"main.go": goPrints("hello v1.0.0")}},
	{"example.com/hello", "v1.1.0", map[string]string{"main.go": goPrints("hello v1.1.0")}},
	{"example.com/hello/v2", "v2.0.0", map[string]string{"main.go": goPrints("hello v2.0.0")}},
	{"example.com/tools", "v1.0.0", map[string]string{"tools.go": "package tools\n", "cmd/greet/main.go": goPrints("greet v1.0.0")}},
	{"example.com/tagged", "v1.0.0", map[string]string{
		"main.go":     "package main\n\nimport \"fmt\"\n\nvar tag = \"none\"\n\nfunc main() { fmt.Println(tag) }\n",
		"postgres.go": "//go:build postgres\n// +build postgres\n\npackage main\n\nfunc init() { tag = \"postgres\" }\n",
	}},
	{"example.com/lib", "v1.0.0", map[string]string{"lib.go": "package lib\n"}},
	{"example.com/broken", "v1.0.0", map[string]string{"main.go": "package main\n\nfunc main() { undefined() }\n"}},
}

// goProxy writes goModules as a module proxy of files at goProxyDir, as a
// fixture: GOPROXY=file:///var/tmp/tend-goproxy serves them.
func goProxy(h *host) {
	h.t.Helper()
	write := func(path string, content []byte) string {
		return " && printf '%s' " + base64.StdEncoding.EncodeToString(content) + " | base64 -d > " + path
	}
	cmd := "rm -rf " + goProxyDir
	lists := map[string][]string{}
	var paths []string
	for _, m := range goModules {
		dir := goProxyDir + "/" + m.path + "/@v"
		gomod := "module " + m.path + "\n\ngo 1.16\n"
		var zipped bytes.Buffer
		z := zip.NewWriter(&zipped)
		files := map[string]string{"go.mod": gomod}
		for name, content := range m.files {
			files[name] = content
		}
		names := make([]string, 0, len(files))
		for name := range files {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			w, err := z.Create(m.path + "@" + m.version + "/" + name)
			if err != nil {
				h.t.Fatal(err)
			}
			w.Write([]byte(files[name]))
		}
		if err := z.Close(); err != nil {
			h.t.Fatal(err)
		}
		cmd += " && mkdir -p " + dir +
			write(dir+"/"+m.version+".mod", []byte(gomod)) +
			write(dir+"/"+m.version+".info", []byte(`{"Version":"`+m.version+`","Time":"2024-01-01T00:00:00Z"}`)) +
			write(dir+"/"+m.version+".zip", zipped.Bytes())
		if lists[m.path] == nil {
			paths = append(paths, m.path)
		}
		lists[m.path] = append(lists[m.path], m.version)
	}
	for _, p := range paths {
		cmd += write(goProxyDir+"/"+p+"/@v/list", []byte(strings.Join(lists[p], "\n")+"\n"))
	}
	h.fixture(cmd+" && chmod -R a+rX "+goProxyDir, "rm -rf "+goProxyDir)
}

// goTool installs go outside tend, unless it is on PATH: golang-go,
// without the C compiler it recommends, on the Debian family, golang on
// the RHEL family. It stays installed on a shared host.
func goTool(h *host) {
	h.t.Helper()
	if h.root("command -v go").Run() == nil {
		return
	}
	if h.family == "debian" {
		h.sh("export DEBIAN_FRONTEND=noninteractive; apt-get update -q >/dev/null && apt-get install -y -q -o DPkg::Lock::Timeout=300 --no-install-recommends golang-go ca-certificates >/dev/null")
		return
	}
	h.install("golang")
}

// goEnvSet points go at the test's proxy, through the go env file of
// whoever runs it.
const goEnvSet = "go env -w GOPROXY=file://" + goProxyDir + " GONOSUMDB=example.com"

// goEnv sets up root's go configuration, or user's, to build from the
// test's proxy, as a fixture: a user's goes with their home.
func goEnv(h *host, user string) {
	h.t.Helper()
	if user != "" {
		h.as(user, goEnvSet)
		return
	}
	h.fixture(goAsRoot(goEnvSet), goAsRoot("go env -u GOPROXY GONOSUMDB"))
}

// goAsRoot runs a go command as root does, from / with root's home: sudo
// on a droplet may keep the login user's HOME.
func goAsRoot(cmd string) string {
	return "cd / && HOME=/root " + cmd
}

// goSetup gets a host ready for a test: go, the test's proxy, and root's
// go configuration pointing at it.
func goSetup(h *host) {
	h.t.Helper()
	goTool(h)
	goProxy(h)
	goEnv(h, "")
}

// goHello is a go_package "hello" for package, pinned to version unless
// it is empty, with extra attributes.
func goHello(h *host, pkg, version, extra string) *graph.Graph {
	h.t.Helper()
	if version != "" {
		extra += "\n  version = \"" + version + "\""
	}
	return h.graph(`
go_package "hello" {
  package = "` + pkg + `"` + extra + `
}`)
}

// goApplyErr plans and applies g, and returns the apply's error.
func goApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// goDrift is the drift a plan shows on attr of its only drifted
// resource.
func goDrift(p *engine.Plan, attr string) (engine.FieldDiff, bool) {
	if len(p.Drift) != 1 {
		return engine.FieldDiff{}, false
	}
	for _, d := range p.Drift[0].Diff {
		if d.Attr == attr {
			return d, true
		}
	}
	return engine.FieldDiff{}, false
}

// goRuns checks what the program at path prints.
func goRuns(h *host, path, want string) {
	h.t.Helper()
	if got := strings.TrimSpace(h.sh(path)); got != want {
		h.t.Fatalf("%s prints %q, want %q", path, got, want)
	}
}

// goStat is a file's mode, owner and group, inode and mtime.
func goStat(h *host, path string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("stat -c '%a %U %G %i %Y' " + path))
}

// goSum is a file's SHA-256.
func goSum(h *host, path string) string {
	h.t.Helper()
	return strings.Fields(h.sh("sha256sum " + path))[0]
}

// goBackups are tend's backups of the programs at /usr/local/bin.
func goBackups(h *host) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("ls -A /var/lib/tend/backups 2>/dev/null | grep -e '-hello$' -e '-greet$' || true"))
}

// TestGoPackageNeedsGo comes first: on a droplet, the tests after it
// install go.
func TestGoPackageNeedsGo(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.root("command -v go").Run() == nil {
			t.Skip("go is installed")
		}
		g := goHello(h, "example.com/hello", "v1.0.0", "")
		if got := summary(h.plan(g)); got != "go_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		err := goApplyErr(h, g)
		if want := `go is not installed: install it first, with apt_package "golang-go" (Debian family) or dnf_package "golang" (RHEL family) in depends_on`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v", err)
		}
		if h.exists("/usr/local/bin/hello") {
			t.Fatal("/usr/local/bin/hello is there")
		}
	})
}

// TestGoPackageLinkedGo builds with a versioned Debian toolchain linked as
// /usr/local/bin/go, with no other go on PATH, linked in the same apply.
func TestGoPackageLinkedGo(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.root("test -e /usr/bin/go").Run() == nil {
			t.Skip("golang-go is installed")
		}
		h.sh("export DEBIAN_FRONTEND=noninteractive; apt-get update -q >/dev/null")
		minor := strings.TrimSpace(h.sh(`apt-cache depends golang-go | sed -n 's/.*Depends: golang-\(1\.[0-9]*\)-go$/\1/p' | head -n 1`))
		if minor == "" {
			t.Fatal("no golang-1.NN-go in golang-go's dependencies")
		}
		h.sh("export DEBIAN_FRONTEND=noninteractive; apt-get install -y -q -o DPkg::Lock::Timeout=300 --no-install-recommends golang-" + minor + "-go ca-certificates >/dev/null")
		if h.root("command -v go").Run() == nil {
			t.Fatal("go is on PATH")
		}
		goProxy(h)
		goBin := "/usr/lib/go-" + minor + "/bin/go"
		h.fixture(goAsRoot(goBin+" "+strings.TrimPrefix(goEnvSet, "go ")), goAsRoot(goBin+" env -u GOPROXY GONOSUMDB"))
		g := h.graph(`
symlink "go" {
  path   = "/usr/local/bin/go"
  target = "` + goBin + `"
}
go_package "hello" {
  package    = "example.com/hello"
  version    = "v1.0.0"
  depends_on = [symlink.go]
}`)
		if got := summary(h.apply(g)); got != "symlink.go:create go_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, "/usr/local/bin/hello", "hello v1.0.0")
		if got := h.sh(goBin + " version /usr/local/bin/hello"); !strings.Contains(got, ": go"+minor) {
			t.Fatalf("built by %q, want go%s", got, minor)
		}
		// Removal goes in reverse: the program, then the link.
		if got := summary(h.apply(h.graph(""))); got != "go_package.hello:delete symlink.go:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists("/usr/local/bin/hello") || h.exists("/usr/local/bin/go") {
			t.Fatal("left in /usr/local/bin")
		}
	})
}

func TestGoPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		const prog = "/usr/local/bin/hello"
		const pkg = "example.com/hello"
		pinned := func(v string) *graph.Graph { return goHello(h, pkg, v, "") }

		if got := summary(h.apply(pinned("v1.0.0"))); got != "go_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "hello v1.0.0")
		if got := goStat(h, prog); !strings.HasPrefix(got, "755 root root ") {
			t.Fatalf("stat %q", got)
		}

		// Another version: an update.
		p := h.apply(pinned("v1.1.0"))
		if got := summary(p); got != "go_package.hello:update" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "version" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		goRuns(h, prog, "hello v1.1.0")

		// Rebuilt by hand at another version: drift, put back.
		h.sh(goAsRoot("GOBIN=/usr/local/bin go install " + pkg + "@v1.0.0"))
		p = h.plan(pinned("v1.1.0"))
		if d, ok := goDrift(p, "version"); !ok || d.New != "v1.0.0" || summary(p) != "go_package.hello:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(pinned("v1.1.0"))
		goRuns(h, prog, "hello v1.1.0")

		// Replaced by another program: drift, put back.
		h.sh("cp /bin/true " + prog)
		p = h.plan(pinned("v1.1.0"))
		if d, ok := goDrift(p, "package"); !ok || d.New != "(not a Go program)" || summary(p) != "go_package.hello:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(pinned("v1.1.0"))
		goRuns(h, prog, "hello v1.1.0")

		// Deleted by hand: gone, made again.
		h.sh("rm " + prog)
		p = h.plan(pinned("v1.1.0"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "go_package.hello:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(pinned("v1.1.0"))
		goRuns(h, prog, "hello v1.1.0")

		// Unpinned: no change, and a version built by hand is no drift.
		if got := summary(h.apply(pinned(""))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		h.sh(goAsRoot("GOBIN=/usr/local/bin go install " + pkg + "@v1.0.0"))
		if p := h.plan(pinned("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned: %+v", p)
		}

		// Removed: deleted.
		if got := summary(h.apply(h.graph(""))); got != "go_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(prog) {
			t.Fatalf("%s is left", prog)
		}
	})
}

func TestGoPackageForAUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goTool(h)
		goProxy(h)
		h.user("tester")
		goEnv(h, "tester")
		const prog = "/home/tester/.local/bin/hello"
		g := goHello(h, "example.com/hello", "", `
  user = "tester"`)

		if got := summary(h.apply(g)); got != "go_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		// The latest version, tester's, built by them: their caches, in
		// their home, from their go configuration.
		if got := strings.TrimSpace(h.as("tester", prog)); got != "hello v1.1.0" {
			t.Fatalf("%s prints %q", prog, got)
		}
		if got := goStat(h, prog); !strings.HasPrefix(got, "755 tester tester ") {
			t.Fatalf("stat %q", got)
		}
		if got := strings.TrimSpace(h.sh("stat -c %U /home/tester/.local /home/tester/.local/bin /home/tester/go/pkg/mod/cache/download/example.com/hello")); got != "tester\ntester\ntester" {
			t.Fatalf("owners %q", got)
		}
		// A droplet's root may have built hello in an earlier test.
		if h.exists("/usr/local/bin/hello") || !h.shared && h.exists("/root/go/pkg/mod/cache/download/example.com/hello") {
			t.Fatal("built for every user")
		}

		// Deleted by hand: gone, made again.
		h.sh("rm " + prog)
		p := h.plan(g)
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "go_package.hello:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		goRuns(h, prog, "hello v1.1.0")

		// Removed: deleted; ~/.local/bin stays.
		if got := summary(h.apply(h.graph(""))); got != "go_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(prog) || !h.exists("/home/tester/.local/bin") {
			t.Fatal("not removed, or ~/.local/bin removed with it")
		}
	})
}

func TestGoPackageAdoptedIsRestored(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		const prog = "/usr/local/bin/hello"
		const pkg = "example.com/hello"

		// A build made by hand: replaced, then put back byte for byte.
		h.fixture(goAsRoot("GOBIN=/usr/local/bin go install "+pkg+"@v1.0.0"), "rm -f "+prog)
		sum, stat := goSum(h, prog), goStat(h, prog)
		if got := summary(h.apply(goHello(h, pkg, "v1.1.0", ""))); got != "go_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "hello v1.1.0")
		if got := summary(h.apply(h.graph(""))); got != "go_package.hello:delete" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "hello v1.0.0")
		if got, now := goSum(h, prog), goStat(h, prog); got != sum || strings.Fields(now)[4] != strings.Fields(stat)[4] || strings.Join(strings.Fields(now)[:3], " ") != strings.Join(strings.Fields(stat)[:3], " ") {
			t.Fatalf("restored %s %s, want %s %s", got, now, sum, stat)
		}
		if got := goBackups(h); got != "" {
			t.Fatalf("backups left: %s", got)
		}

		// A script, unpinned: replaced, then put back with its mode.
		h.fixture("printf '#!/bin/sh\\necho mine\\n' > "+prog+" && chmod 0700 "+prog, "rm -f "+prog)
		if got := summary(h.apply(goHello(h, pkg, "", ""))); got != "go_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "hello v1.1.0")
		h.apply(h.graph(""))
		goRuns(h, prog, "mine")
		if got := goStat(h, prog); !strings.HasPrefix(got, "700 root root ") {
			t.Fatalf("stat %q", got)
		}

		// The version asked for, built by hand: adopted as it is.
		h.sh("rm " + prog + " && " + goAsRoot("GOBIN=/usr/local/bin go install "+pkg+"@v1.0.0"))
		stat = goStat(h, prog)
		if got := summary(h.apply(goHello(h, pkg, "v1.0.0", ""))); got != "go_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := goStat(h, prog); got != stat {
			t.Fatalf("rebuilt: %s, was %s", got, stat)
		}
		h.apply(h.graph(""))
		goRuns(h, prog, "hello v1.0.0")
		if got := goBackups(h); got != "" {
			t.Fatalf("backups left: %s", got)
		}
	})
}

func TestGoPackageMajorVersionAndCmd(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		h.apply(goHello(h, "example.com/hello", "v1.0.0", ""))
		goRuns(h, "/usr/local/bin/hello", "hello v1.0.0")

		// /v2 is the same program: an update in place.
		p := h.apply(goHello(h, "example.com/hello/v2", "v2.0.0", ""))
		if got := summary(p); got != "go_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, "/usr/local/bin/hello", "hello v2.0.0")

		// Another program: a replace, the new one built, the old one
		// removed.
		p = h.apply(goHello(h, "example.com/tools/cmd/greet", "v1.0.0", ""))
		if got := summary(p); got != "go_package.hello:replace" || p.Changes[0].ID != "greet" || p.Changes[0].OldID != "hello" {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		goRuns(h, "/usr/local/bin/greet", "greet v1.0.0")
		if h.exists("/usr/local/bin/hello") {
			t.Fatal("/usr/local/bin/hello is left")
		}

		h.apply(h.graph(""))
		if h.exists("/usr/local/bin/greet") {
			t.Fatal("/usr/local/bin/greet is left")
		}
	})
}

func TestGoPackageTags(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		const prog = "/usr/local/bin/tagged"
		tagged := func(extra string) *graph.Graph {
			return h.graph(`
go_package "tagged" {
  package = "example.com/tagged"
  version = "v1.0.0"` + extra + `
}`)
		}
		withTags := tagged(`
  tags    = ["postgres"]`)
		if got := summary(h.apply(withTags)); got != "go_package.tagged:create" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "postgres")

		// Rebuilt by hand without the tag: drift, put back.
		h.sh(goAsRoot("GOBIN=/usr/local/bin go install example.com/tagged@v1.0.0"))
		goRuns(h, prog, "none")
		p := h.plan(withTags)
		if d, ok := goDrift(p, "tags"); !ok || d.New != nil || summary(p) != "go_package.tagged:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(withTags)
		goRuns(h, prog, "postgres")

		// Tags no longer set: accepted as they are.
		if got := summary(h.apply(tagged(""))); got != "" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "postgres")

		// tags = []: exactly none, so the tag goes. An update, no drift.
		noTags := tagged(`
  tags    = []`)
		p = h.plan(noTags)
		if p.HasDrift() || summary(p) != "go_package.tagged:update" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "tags" || p.Changes[0].Diff[0].New != nil {
			t.Fatalf("drift: %+v, changes: %s %+v", p.Drift, summary(p), p.Changes)
		}
		h.apply(noTags)
		goRuns(h, prog, "none")
		h.apply(h.graph(""))
	})
}

// TestGoPackageGoFlags: GOFLAGS in the go configuration applies. Its -tags
// build a program whose spec sets no tags, which accepts any; tags a spec
// sets replace them, also when they are none: tags = [], or installed
// ones a trigger keeps.
func TestGoPackageGoFlags(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		h.fixture(goAsRoot("go env -w GOFLAGS=-tags=postgres"), goAsRoot("go env -u GOFLAGS"))
		const prog = "/usr/local/bin/tagged"
		tagged := func(stamp, extra string) *graph.Graph {
			return h.graph(`
file "stamp" {
  path    = "/etc/tend-go-stamp"
  content = "` + stamp + `"
}
go_package "tagged" {
  package = "example.com/tagged"
  version = "v1.0.0"` + extra + `
}`)
		}

		// tags = []: built without GOFLAGS' tags; a build with them is
		// drift, put back.
		noTags := `
  tags    = []`
		if got := summary(h.apply(tagged("1", noTags))); got != "file.stamp:create go_package.tagged:create" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "none")
		h.sh(goAsRoot("GOBIN=/usr/local/bin go install example.com/tagged@v1.0.0"))
		goRuns(h, prog, "postgres")
		p := h.plan(tagged("1", noTags))
		if d, ok := goDrift(p, "tags"); !ok || d.Old != nil || d.New == nil || summary(p) != "go_package.tagged:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(tagged("1", noTags))
		goRuns(h, prog, "none")
		h.apply(h.graph(""))

		// No tags: the go configuration's.
		if got := summary(h.apply(tagged("1", ""))); got != "file.stamp:create go_package.tagged:create" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "postgres")

		// tags = []: none, an update.
		if got := summary(h.apply(tagged("1", noTags))); got != "go_package.tagged:update" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "none")

		// Tags: exactly these, without GOFLAGS'.
		if got := summary(h.apply(tagged("1", `
  tags    = ["other"]`))); got != "go_package.tagged:update" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "none")

		// Built by hand without tags, kept by ignore_changes, then rebuilt
		// by a trigger as installed: with no tags, not GOFLAGS'.
		h.sh(goAsRoot("GOBIN=/usr/local/bin go install -tags= example.com/tagged@v1.0.0"))
		held := `
  tags     = ["other"]
  triggers = [file.stamp]
  lifecycle {
    ignore_changes = ["tags"]
  }`
		if p := h.plan(tagged("1", held)); !p.Empty() {
			t.Fatalf("ignored tags: %s", summary(p))
		}
		inode := strings.Fields(goStat(h, prog))[3]
		if got := summary(h.apply(tagged("2", held))); got != "file.stamp:update go_package.tagged:trigger" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, prog, "none")
		if now := strings.Fields(goStat(h, prog))[3]; now == inode {
			t.Fatal("not rebuilt: the same inode")
		}
		h.apply(h.graph(""))
	})
}

func TestGoPackageTrigger(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		const prog = "/usr/local/bin/hello"
		cfg := func(stamp string) *graph.Graph {
			return h.graph(`
file "stamp" {
  path    = "/etc/tend-go-stamp"
  content = "` + stamp + `"
}
go_package "hello" {
  package  = "example.com/hello"
  triggers = [file.stamp]
}`)
		}
		// v1.0.0, unpinned: a version older than the latest, v1.1.0.
		h.apply(goHello(h, "example.com/hello", "v1.0.0", ""))
		h.apply(cfg("1"))
		inode := strings.Fields(goStat(h, prog))[3]

		p := h.apply(cfg("2"))
		if got := summary(p); got != "file.stamp:update go_package.hello:trigger" {
			t.Fatalf("got %s", got)
		}
		// Rebuilt, not upgraded.
		goRuns(h, prog, "hello v1.0.0")
		if now := strings.Fields(goStat(h, prog))[3]; now == inode {
			t.Fatal("not rebuilt: the same inode")
		}
		h.apply(h.graph(""))
	})
}

func TestGoPackageErrors(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goSetup(h)
		const prog = "/usr/local/bin/hello"
		// Every config keeps hello, so that no plan removes it.
		const hello = `
go_package "hello" {
  package = "example.com/hello"
  version = "v1.0.0"
}`
		with := func(src string) *graph.Graph { return h.graph(hello + src) }
		h.apply(with(""))
		sum := goSum(h, prog)

		// A version the proxy does not have: go's message, the program as
		// it was.
		if err := goApplyErr(h, goHello(h, "example.com/hello", "v9.9.9", "")); err == nil || !strings.Contains(err.Error(), "example.com/hello@v9.9.9") {
			t.Fatalf("got %v", err)
		}
		if goSum(h, prog) != sum {
			t.Fatal("the program changed")
		}

		// Not a main package, on an empty path: nothing there after.
		lib := with(`
go_package "lib" {
  package = "example.com/lib"
}`)
		if err := goApplyErr(h, lib); err == nil || !strings.Contains(err.Error(), "is not a main package") {
			t.Fatalf("got %v", err)
		}
		if h.exists("/usr/local/bin/lib") {
			t.Fatal("/usr/local/bin/lib is there")
		}

		// A compile error over a program there: it stays, without a backup.
		h.fixture("cp "+prog+" /usr/local/bin/broken", "rm -f /usr/local/bin/broken")
		broken := with(`
go_package "broken" {
  package = "example.com/broken"
}`)
		if got := summary(h.plan(broken)); got != "go_package.broken:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if err := goApplyErr(h, broken); err == nil || !strings.Contains(err.Error(), "undefined") {
			t.Fatalf("got %v", err)
		}
		if goSum(h, "/usr/local/bin/broken") != sum {
			t.Fatal("/usr/local/bin/broken changed")
		}
		if got := strings.TrimSpace(h.sh("ls -A /var/lib/tend/backups 2>/dev/null | grep -e '-broken$' || true")); got != "" {
			t.Fatalf("backup left: %s", got)
		}

		// A system user without a home: the plan creates, the apply says
		// why it cannot.
		h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
		svc := with(`
go_package "svc" {
  package = "example.com/hello"
  user    = "tend-svc"
}`)
		if got := summary(h.plan(svc)); got != "go_package.svc:create" {
			t.Fatalf("got %s", got)
		}
		if err := goApplyErr(h, svc); err == nil || !strings.Contains(err.Error(), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on") {
			t.Fatalf("got %v", err)
		}

		// A link at the path fails the plan.
		h.fixture("ln -s /bin/true /usr/local/bin/greet", "rm -f /usr/local/bin/greet")
		greet := with(`
go_package "greet" {
  package = "example.com/tools/cmd/greet"
}`)
		if _, err := h.target.Plan(context.Background(), greet); err == nil || !strings.Contains(err.Error(), "/usr/local/bin/greet is not a regular file: go_package manages the program go install writes there") {
			t.Fatalf("got %v", err)
		}

		if goSum(h, prog) != sum {
			t.Fatal("the program changed")
		}
		h.apply(h.graph(""))
		if h.exists(prog) {
			t.Fatalf("%s is left", prog)
		}
	})
}

// TestGoPackageFromTheModuleProxy builds Ansible's test program from
// the Go module proxy, over the network.
func TestGoPackageFromTheModuleProxy(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goTool(h)
		v := strings.TrimSpace(h.sh(goAsRoot("go env GOVERSION")))
		if minor, err := strconv.Atoi(strings.Split(strings.TrimPrefix(v, "go1."), ".")[0]); err != nil || minor < 19 {
			t.Skipf("%s: x/tools v0.24.1 needs Go 1.19", v)
		}
		g := h.graph(`
go_package "stringer" {
  package = "golang.org/x/tools/cmd/stringer"
  version = "v0.24.1"
}`)
		if got := summary(h.apply(g)); got != "go_package.stringer:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/stringer -h 2>&1 || true"); !strings.Contains(got, "stringer") {
			t.Fatalf("stringer -h: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists("/usr/local/bin/stringer") {
			t.Fatal("/usr/local/bin/stringer is left")
		}
	})
}

// TestGoPackageInOneApply installs go, makes a user with a home and a go
// configuration, and builds their program, in one apply.
func TestGoPackageInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goProxy(h)
		g := h.graph(`
apt_package "go" {
  when = host.os.family == "debian"
  name = "golang-go"
}
dnf_package "go" {
  when = host.os.family == "rhel"
  name = "golang"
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
directory "goenv" {
  path  = "${directory.home.path}/.config/go"
  owner = user.dev.name
  group = user.dev.name
}
file "goenv" {
  path    = "${directory.goenv.path}/env"
  owner   = user.dev.name
  group   = user.dev.name
  content = "GOPROXY=file://` + goProxyDir + `\nGONOSUMDB=example.com\n"
}
go_package "hello" {
  package    = "example.com/hello"
  version    = "v1.0.0"
  user       = user.dev.name
  depends_on = [apt_package.go, dnf_package.go, file.goenv]
}`)
		if got := summary(h.apply(g)); !strings.HasSuffix(got, "go_package.hello:create") {
			t.Fatalf("got %s", got)
		}
		goRuns(h, "/home/tend-dev/.local/bin/hello", "hello v1.0.0")
		// Removal goes in reverse: the program first, while go is there.
		if got := summary(h.apply(h.graph(""))); !strings.HasPrefix(got, "go_package.hello:delete") {
			t.Fatalf("got %s", got)
		}
		if h.exists("/home/tend-dev") {
			t.Fatal("/home/tend-dev is left")
		}
	})
}

// TestGoPackageInAPurgedDirectory keeps a user's program from a directory
// resource that purges ~/.local/bin.
func TestGoPackageInAPurgedDirectory(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		goTool(h)
		goProxy(h)
		h.user("tester")
		goEnv(h, "tester")
		h.as("tester", "mkdir -p ~/.local/bin && touch ~/.local/bin/tend-stray")
		g := h.graph(`
directory "bin" {
  path            = "/home/tester/.local/bin"
  owner           = "tester"
  group           = "tester"
  purge_unmanaged = true
}
go_package "hello" {
  package = "example.com/hello"
  user    = "tester"
}`)
		h.apply(g)
		goRuns(h, "/home/tester/.local/bin/hello", "hello v1.1.0")
		if h.exists("/home/tester/.local/bin/tend-stray") {
			t.Fatal("tend-stray is left")
		}
		h.apply(h.graph(""))
	})
}

// TestGoPackageSELinux checks the labels of the programs tend writes, and
// of one it puts back.
func TestGoPackageSELinux(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("needs SELinux")
		}
		goSetup(h)
		h.user("tester")
		goEnv(h, "tester")
		const prog = "/usr/local/bin/hello"
		const userProg = "/home/tester/.local/bin/hello"
		// A program built by hand, with a label of its own, adopted.
		h.fixture(goAsRoot("GOBIN=/usr/local/bin go install example.com/hello@v1.0.0")+" && chcon -t usr_t "+prog, "rm -f "+prog)
		label := strings.TrimSpace(h.sh("stat -c %C " + prog))
		h.apply(h.graph(`
go_package "hello" {
  package = "example.com/hello"
  version = "v1.1.0"
}
go_package "mine" {
  package = "example.com/hello"
  user    = "tester"
}`))
		// The adopted file's label is kept; the user's new one is what
		// policy gives.
		if got := strings.TrimSpace(h.sh("stat -c %C " + prog)); got != label {
			t.Fatalf("label %q, want %q", got, label)
		}
		if got := h.sh("restorecon -n -v " + userProg); got != "" {
			t.Fatalf("restorecon: %s", got)
		}
		h.apply(h.graph(""))
		goRuns(h, prog, "hello v1.0.0")
		if got := strings.TrimSpace(h.sh("stat -c %C " + prog)); got != label {
			t.Fatalf("restored label %q, want %q", got, label)
		}
		// A new program for every user gets /usr/local/bin's: bin_t.
		h.sh("rm " + prog)
		h.apply(goHello(h, "example.com/hello", "", ""))
		if got := h.sh("restorecon -n -v " + prog + "; stat -c %C " + prog); !strings.Contains(got, ":bin_t:") || strings.Contains(got, "Would relabel") {
			t.Fatalf("label: %s", got)
		}
		h.apply(h.graph(""))
	})
}

// TestGoPackagePrivateTmpdir builds a user's program on a host whose
// sessions get a TMPDIR of their own (libpam-tmpdir: /tmp/user/<uid>,
// 0700), as hardened Debian hosts do: the agent's, root's, is closed to the
// user who builds.
func TestGoPackagePrivateTmpdir(t *testing.T) {
	onHosts(t, hosts{family: "debian", droplet: true}, func(t *testing.T, h *host) {
		goTool(h)
		goProxy(h)
		h.user("tester")
		goEnv(h, "tester")
		apt := "export DEBIAN_FRONTEND=noninteractive; apt-get -q -o DPkg::Lock::Timeout=300 "
		h.fixture(apt+"update >/dev/null && "+apt+"install -y libpam-tmpdir >/dev/null", apt+"purge -y libpam-tmpdir >/dev/null")
		if got := strings.TrimSpace(h.sh(`echo "$TMPDIR"; stat -c %a "$TMPDIR"`)); got != "/tmp/user/0\n700" {
			t.Fatalf("root's TMPDIR: %q", got)
		}
		g := goHello(h, "example.com/hello", "", `
  user = "tester"`)
		if got := summary(h.apply(g)); got != "go_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		goRuns(h, "/home/tester/.local/bin/hello", "hello v1.1.0")
		h.apply(h.graph(""))
	})
}

// TestGoPackageLabelFails: a new program that cannot get its label, as
// where a home takes no labels, is removed: the failed Create leaves
// nothing, and the next plan creates rather than adopts tend's own build. A
// failing restorecon first on the agent's PATH stands in.
func TestGoPackageLabelFails(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("needs SELinux")
		}
		goSetup(h)
		const prog = "/usr/local/bin/hello"
		const fake = "/usr/local/sbin/restorecon"
		h.fixture(`printf '#!/bin/sh\necho "restorecon: cannot label" >&2\nexit 1\n' > `+fake+" && chmod 755 "+fake, "rm -f "+fake)
		g := goHello(h, "example.com/hello", "v1.0.0", "")
		if err := goApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "restorecon: cannot label") {
			t.Fatalf("got %v", err)
		}
		if h.exists(prog) {
			t.Fatalf("the failed Create left %s", prog)
		}
		h.sh("rm " + fake)
		if got := summary(h.apply(g)); got != "go_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
	})
}
