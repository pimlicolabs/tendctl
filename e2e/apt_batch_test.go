package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// aptPackages is one resource "t" for all the names.
func aptPackages(names ...string) string {
	return `
apt_package "t" {
  for_each = toset(["` + strings.Join(names, `", "`) + `"])
  name     = each.key
}
`
}

// applyLogged plans and applies g, and returns the plan, the messages of each
// resource as "<address>: <message>", and the apply's error.
func (h *host) applyLogged(ctx context.Context, g *graph.Graph) (*engine.Plan, []string, error) {
	h.t.Helper()
	p := h.plan(g)
	var logs []string
	_, err := h.target.Apply(ctx, g, p, func(e engine.Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Address+": "+e.Message)
		}
	})
	return p, logs, err
}

// TestAptPackageBatch installs the packages of one resource, one of them a
// dependency of another, and those next to it, one held and one at a version,
// in one transaction. A file after them starts another. Each package has its
// own change, record and log, and is tend's to remove.
func TestAptPackageBatch(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		g := h.graph(aptPackages("tend-test", "tend-test-needy") + `
apt_package "a" {
  name = "tend-test-mta-a"
  hold = true
}
apt_package "b" {
  name    = "tend-test-mta-b"
  version = "1.0"
}
file "between" {
  path    = "/tmp/tend-test-batch"
  content = "x"
}
apt_package "z" {
  name = "tend-test-mailer"
}`)
		p, logs, err := h.applyLogged(context.Background(), g)
		if err != nil {
			t.Fatal(err)
		}
		if got := summary(p); got != `apt_package.t["tend-test"]:create apt_package.t["tend-test-needy"]:create apt_package.a:create apt_package.b:create file.between:create apt_package.z:create` {
			t.Fatalf("plan: %s", got)
		}
		var installs []string
		for _, l := range logs {
			if _, pkgs, ok := strings.Cut(l, ": apt-get install "); ok {
				installs = append(installs, strings.ReplaceAll(pkgs, ":"+dpkgArch(h), ""))
			}
		}
		if want := []string{"tend-test tend-test-needy tend-test-mta-a tend-test-mta-b=1.0", "tend-test-mailer"}; !slices.Equal(installs, want) {
			t.Fatalf("installs %q, want %q", installs, want)
		}
		for _, name := range []string{`t["tend-test-needy"]`, "a", "b"} {
			if l := "apt_package." + name + ": installed together with tend-test"; !slices.Contains(logs, l) {
				t.Errorf("no %q in %q", l, logs)
			}
		}
		if again := h.plan(g); !again.Done() {
			t.Fatalf("not converged: %+v", again)
		}
		wantStatus(t, h, "tend-test-mta-a", "hi")
		h.apply(h.graph(""))
		for _, pkg := range []string{"tend-test", "tend-test-needy", "tend-test-mta-a", "tend-test-mta-b", "tend-test-mailer"} {
			if dpkgInstalled(h, pkg) {
				t.Errorf("%s is left", pkg)
			}
		}
	})
}

// TestAptPackageBatchPassesInstalled: a package that is installed already,
// between two that are not, is adopted, and their install stays one: most of
// the packages a config lists are on a new host.
func TestAptPackageBatchPassesInstalled(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo() // its undo purges the package installed here
		h.fixture(aptWait+"w apt-get install -y -q tend-test-mta-a >/dev/null", "")
		g := h.graph(aptPackages("tend-test", "tend-test-mta-a", "tend-test-mta-b"))
		p, logs, err := h.applyLogged(context.Background(), g)
		if err != nil {
			t.Fatal(err)
		}
		if got := summary(p); got != `apt_package.t["tend-test"]:create apt_package.t["tend-test-mta-a"]:create(adopt) apt_package.t["tend-test-mta-b"]:create` {
			t.Fatalf("plan: %s", got)
		}
		var installs []string
		for _, l := range logs {
			if _, pkgs, ok := strings.Cut(l, ": apt-get install "); ok {
				installs = append(installs, strings.ReplaceAll(pkgs, ":"+dpkgArch(h), ""))
			}
		}
		if want := []string{"tend-test tend-test-mta-b"}; !slices.Equal(installs, want) {
			t.Fatalf("installs %q, want %q", installs, want)
		}
		if l := `apt_package.t["tend-test-mta-b"]: installed together with tend-test`; !slices.Contains(logs, l) {
			t.Errorf("no %q in %q", l, logs)
		}
		if again := h.plan(g); !again.Done() {
			t.Fatalf("not converged: %+v", again)
		}
		for _, pkg := range []string{"tend-test", "tend-test-mta-a", "tend-test-mta-b"} {
			if !dpkgInstalled(h, pkg) {
				t.Errorf("%s is not installed", pkg)
			}
		}
	})
}

// TestAptPackageBatchFails: of packages installed together, the one at fault
// fails: no repository has it, or its script fails, or that of one it depends
// on or recommends. The others are as if each was installed by itself, and the
// state has those that are installed.
func TestAptPackageBatchFails(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		// Each is between the two others in the order of for_each.
		const before, after = "tend-test", "tend-test-mta-a"
		const nonesuch = "tend-test-a-nonesuch"
		for _, name := range []string{nonesuch, "tend-test-badpre", "tend-test-badpost", "tend-test-app", "tend-test-fan"} {
			g := h.graph(aptPackages(before, name, after))
			_, logs, err := h.applyLogged(context.Background(), g)
			if err == nil || !strings.Contains(err.Error(), `apt_package.t["`+name+`"]: `) {
				t.Fatalf("%s: err = %v; logs %q", name, err, logs)
			}
			if !dpkgInstalled(h, before) {
				t.Errorf("%s: %s is not installed", name, before)
			}
			// What is installed is recorded as tend's, and nothing else is.
			var want []string
			for _, pkg := range []string{name, after} {
				if !dpkgInstalled(h, pkg) {
					want = append(want, `apt_package.t["`+pkg+`"]:create`)
				}
			}
			if got := summary(h.plan(g)); got != strings.Join(want, " ") {
				t.Errorf("%s: next plan %s, want %s", name, got, want)
			}
			if name != nonesuch && !dpkgInstalled(h, after) {
				t.Errorf("%s: %s, which nothing is wrong with, is not installed", name, after)
			}
			h.sh(aptWait + "w dpkg --purge tend-test-fan tend-test-app tend-test-badpre tend-test-badpost")
			h.apply(h.graph(""))
			for _, pkg := range []string{before, after} {
				if dpkgInstalled(h, pkg) {
					t.Errorf("%s: %s is left", name, pkg)
				}
			}
		}
	})
}

// TestAptPackageBatchStopped ends a run while one of several packages runs its
// install script: apt-get finishes them all, each is recorded, and
// nothing after them is applied.
func TestAptPackageBatchStopped(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.debRepo()
		h.fixture("rm -f /tmp/tend-test-slow.*", "rm -f /tmp/tend-test-slow.*")
		g := h.graph(aptPackages("tend-test", "tend-test-needy", "tend-test-slow") + `
file "after" {
  path    = "/tmp/tend-test-batch-after"
  content = "x"
}`)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if h.root("test -e /tmp/tend-test-slow.started").Run() == nil {
					cancel()
					time.Sleep(time.Second)
					h.root("touch /tmp/tend-test-slow.release").Run()
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
		_, logs, err := h.applyLogged(ctx, g)
		if err == nil || !strings.Contains(err.Error(), "stopped before file.after") {
			t.Fatalf("err = %v; logs %q", err, logs)
		}
		if got := summary(h.plan(g)); got != "file.after:create" {
			t.Fatalf("next plan: %s", got)
		}
		if got := strings.TrimSpace(h.sh("dpkg --audit")); got != "" {
			t.Errorf("dpkg --audit: %s", got)
		}
		h.apply(h.graph(""))
		if dpkgInstalled(h, "tend-test-slow") {
			t.Error("tend-test-slow is left")
		}
	})
}
