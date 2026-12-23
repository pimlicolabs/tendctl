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

// packageRepo puts the family's test repository on the host, and returns the
// family's package type.
func (h *host) packageRepo() string {
	h.t.Helper()
	if h.family == "debian" {
		h.debRepo()
		return "apt_package"
	}
	h.rpmRepo()
	return "dnf_package"
}

// packages is one resource "t" of the type for all the names.
func packages(typ string, names ...string) string {
	return "\n" + typ + ` "t" {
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

// installs returns the packages of each install command in logs.
func installs(logs []string) []string {
	var out []string
	for _, l := range logs {
		for _, cmd := range []string{": apt-get install ", ": dnf install "} {
			if _, pkgs, ok := strings.Cut(l, cmd); ok && !strings.HasPrefix(pkgs, "failed") {
				out = append(out, pkgs)
			}
		}
	}
	return out
}

// TestPackageBatch installs the packages of one resource, one of them a
// dependency of another, and those next to it, one held or at a version, in
// one transaction. A file after them starts another. Each package has its own
// change, record and log, and is tend's to remove.
func TestPackageBatch(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		typ := h.packageRepo()
		// dnf_package has no hold.
		version, hold := "1.0-1", ""
		want := "tend-test tend-test-needy tend-test-mta-a tend-test-mta-b-0:1.0-1"
		if h.family == "debian" {
			version, hold = "1.0", "hold = true"
			arch := ":" + dpkgArch(h)
			want = strings.Join([]string{"tend-test", "tend-test-needy", "tend-test-mta-a", "tend-test-mta-b"}, arch+" ") + arch + "=1.0"
		}
		g := h.graph(packages(typ, "tend-test", "tend-test-needy") + typ + ` "a" {
  name = "tend-test-mta-a"
  ` + hold + `
}
` + typ + ` "b" {
  name    = "tend-test-mta-b"
  version = "` + version + `"
}
file "between" {
  path    = "/tmp/tend-test-batch"
  content = "x"
}
` + typ + ` "z" {
  name = "tend-test-mailer"
}`)
		p, logs, err := h.applyLogged(context.Background(), g)
		if err != nil {
			t.Fatal(err)
		}
		if got := summary(p); got != typ+`.t["tend-test"]:create `+typ+`.t["tend-test-needy"]:create `+typ+".a:create "+typ+".b:create file.between:create "+typ+".z:create" {
			t.Fatalf("plan: %s", got)
		}
		if got := installs(logs); len(got) != 2 || got[0] != want || !strings.HasPrefix(got[1], "tend-test-mailer") {
			t.Fatalf("installs %q, want %q and the mailer", got, want)
		}
		for _, addr := range []string{`t["tend-test-needy"]`, "a", "b"} {
			if l := typ + "." + addr + ": installed together with tend-test"; !slices.Contains(logs, l) {
				t.Errorf("no %q in %q", l, logs)
			}
		}
		if again := h.plan(g); !again.Done() {
			t.Fatalf("not converged: %+v", again)
		}
		if h.family == "debian" {
			wantStatus(t, h, "tend-test-mta-a", "hi")
		}
		h.apply(h.graph(""))
		for _, pkg := range []string{"tend-test", "tend-test-needy", "tend-test-mta-a", "tend-test-mta-b", "tend-test-mailer"} {
			if h.hasPackage(pkg) {
				t.Errorf("%s is left", pkg)
			}
		}
	})
}

// hasPackage reports whether the package is installed.
func (h *host) hasPackage(pkg string) bool {
	if h.family == "debian" {
		return dpkgInstalled(h, pkg)
	}
	return rpmEVR(h, pkg) != ""
}

// TestPackageBatchFails: of packages installed together, the one at fault
// fails: no repository has it, or its script fails, or that of one it depends
// on or recommends. The others are as if each was installed by itself, and the
// state has those that are installed.
func TestPackageBatchFails(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		typ := h.packageRepo()
		// Each is between the two others in the order of for_each.
		const before, after = "tend-test", "tend-test-mta-a"
		bad := []string{"tend-test-a-nonesuch", "tend-test-badpre"}
		if h.family == "debian" {
			// dnf 4 ignores a failed %post.
			bad = append(bad, "tend-test-badpost", "tend-test-app", "tend-test-fan")
		}
		for _, name := range bad {
			g := h.graph(packages(typ, before, name, after))
			_, logs, err := h.applyLogged(context.Background(), g)
			if err == nil || !strings.Contains(err.Error(), typ+`.t["`+name+`"]: `) {
				t.Fatalf("%s: err = %v; logs %q", name, err, logs)
			}
			if !h.hasPackage(before) {
				t.Errorf("%s: %s is not installed", name, before)
			}
			// What is installed is recorded as tend's, and nothing else is.
			var want []string
			for _, pkg := range []string{name, after} {
				if !h.hasPackage(pkg) {
					want = append(want, typ+`.t["`+pkg+`"]:create`)
				}
			}
			if got := summary(h.plan(g)); got != strings.Join(want, " ") {
				t.Errorf("%s: next plan %s, want %s", name, got, want)
			}
			if h.family == "debian" {
				if name != bad[0] && !h.hasPackage(after) {
					t.Errorf("%s: %s, which nothing is wrong with, is not installed", name, after)
				}
				h.sh(aptWait + "w dpkg --purge tend-test-fan tend-test-app tend-test-badpre tend-test-badpost")
			}
			h.apply(h.graph(""))
			for _, pkg := range []string{before, after} {
				if h.hasPackage(pkg) {
					t.Errorf("%s: %s is left", name, pkg)
				}
			}
		}
	})
}

// TestPackageBatchStopped ends a run while one of several packages runs its
// install script: the package manager finishes them all, each is recorded, and
// nothing after them is applied.
func TestPackageBatchStopped(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		typ := h.packageRepo()
		h.fixture("rm -f /tmp/tend-test-slow.*", "rm -f /tmp/tend-test-slow.*")
		g := h.graph(packages(typ, "tend-test", "tend-test-needy", "tend-test-slow") + `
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
		if h.family == "debian" {
			if got := strings.TrimSpace(h.sh("dpkg --audit")); got != "" {
				t.Errorf("dpkg --audit: %s", got)
			}
		}
		h.apply(h.graph(""))
		if h.hasPackage("tend-test-slow") {
			t.Error("tend-test-slow is left")
		}
	})
}
