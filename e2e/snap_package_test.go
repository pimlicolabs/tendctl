package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// snapd installs snapd and starts it, outside tend, unless it runs
// already, links /snap on the RHEL family for classic snaps, and waits
// until snapd has seeded the system. The packages stay; the rest is undone.
func (h *host) snapd() {
	h.t.Helper()
	if !h.exists("/usr/bin/snap") {
		if h.family == "rhel" && h.os.ID != "fedora" {
			h.install("epel-release")
		}
		h.install("snapd")
	}
	if h.root("systemctl is-active -q snapd.socket").Run() != nil {
		h.fixture("systemctl enable --now snapd.socket", "systemctl disable --now snapd.socket snapd.service")
	}
	if h.family == "rhel" && !h.exists("/snap") {
		h.fixture("ln -s /var/lib/snapd/snap /snap", "rm -f /snap")
	}
	h.sh("snap wait system seed.loaded")
}

// snapRetry runs snap commands made by hand again where tend would: while
// another change on the snap is in progress, such as an auto-refresh on a
// new droplet, or after snapd stopped while it served the command, as a
// snapd without snaps does when it goes into standby.
func snapRetry(cmd string) string {
	return `(for i in $(seq 120); do
  if out=$(` + cmd + ` 2>&1); then printf '%s\n' "$out"; exit 0; fi
  printf '%s' "$out" | tr -s '\n ' ' ' | grep -Eq 'in progress|: context canceled' || { printf '%s\n' "$out" >&2; exit 1; }
  sleep 5
done; exit 1)`
}

// snapForget forgets the snapshots that removing the snaps saved, once the
// test is done.
func snapForget(h *host, snaps ...string) {
	h.t.Helper()
	h.fixture("true", "for s in $(snap saved "+strings.Join(snaps, " ")+" 2>/dev/null | awk 'NR > 1 {print $1}' | sort -u); do snap forget $s >/dev/null; done")
}

// snapState is a snap as snap list shows it.
type snapState struct {
	rev, tracking string
	held, classic bool
}

// snapList reads a snap with snap list; ok is false when it is not
// installed.
func snapList(h *host, name string) (s snapState, ok bool) {
	h.t.Helper()
	out, err := h.root("snap list " + name).CombinedOutput()
	if err != nil {
		if !strings.Contains(string(out), "no matching snaps installed") {
			h.t.Fatalf("snap list %s: %v: %s", name, err, out)
		}
		return s, false
	}
	// Name  Version  Rev  Tracking  Publisher  Notes
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(lines) != 2 || len(f) != 6 || f[0] != name {
		h.t.Fatalf("snap list %s: %s", name, out)
	}
	return snapState{rev: f[2], tracking: f[3], held: strings.Contains(f[5], "held"), classic: strings.Contains(f[5], "classic")}, true
}

func snapGet(h *host, name, key string) (string, bool) {
	out, err := h.root("snap get " + name + " " + key).CombinedOutput()
	return strings.TrimSpace(string(out)), err == nil
}

// snapApplyErr applies g and returns its error.
func snapApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

func snapDrift(t *testing.T, h *host, g *graph.Graph, attr string) {
	t.Helper()
	p := h.plan(g)
	if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != attr {
		t.Fatalf("drift: %+v", p.Drift)
	}
	if got := summary(p); !strings.HasSuffix(got, ":update") {
		t.Fatalf("got %s", got)
	}
}

// TestSnapPackageInTheSameApply installs snapd and a snap in one apply,
// where snapd is not installed yet (Debian, Fedora, EL; EL takes it from
// EPEL).
func TestSnapPackageInTheSameApply(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.exists("/usr/bin/snap") {
			t.Skip("snapd is installed already")
		}
		snapForget(h, "hello-world")
		g := h.graph(`
apt_package "snapd" {
  when = host.os.family == "debian"
  name = "snapd"
}
dnf_package "epel" {
  when = host.os.family == "rhel" && host.os.id != "fedora"
  name = "epel-release"
}
dnf_package "snapd" {
  when       = host.os.family == "rhel"
  name       = "snapd"
  depends_on = [dnf_package.epel]
}
symlink "snap" {
  when   = host.os.family == "rhel"
  path   = "/snap"
  target = "/var/lib/snapd/snap"
}
systemd_service "snapd" {
  name       = "snapd.socket"
  depends_on = [apt_package.snapd, dnf_package.snapd]
}
snap_package "hello" {
  name       = "hello-world"
  depends_on = [systemd_service.snapd, symlink.snap]
}`)
		h.apply(g)
		if _, ok := snapList(h, "hello-world"); !ok {
			t.Fatal("hello-world not installed")
		}
		h.apply(h.graph(""))
		if h.exists("/usr/bin/snap") {
			t.Fatal("snapd not removed")
		}
		if out := h.sh("ls /var/lib/snapd/snaps 2>/dev/null || true"); strings.Contains(out, "hello-world") {
			t.Fatalf("hello-world left: %s", out)
		}
	})
}

func TestSnapPackageLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture("true", "snap remove --purge hello-world >/dev/null")
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
snap_package "hello" {
  name = "hello-world"
` + attrs + `
}`)
		}
		want := func(rev, tracking string, held bool) {
			t.Helper()
			s, ok := snapList(h, "hello-world")
			if !ok || (rev != "" && s.rev != rev) || s.tracking != tracking || s.held != held {
				t.Fatalf("hello-world: %+v %v", s, ok)
			}
		}

		g := cfg(`channel = "latest/stable"`)
		if got := summary(h.apply(g)); got != "snap_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		want("", "latest/stable", false)
		if out := h.sh("/snap/bin/hello-world"); !strings.Contains(out, "Hello World!") {
			t.Fatalf("hello-world: %q", out)
		}

		g = cfg(`channel = "latest/edge"`)
		if got := summary(h.apply(g)); got != "snap_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		want("", "latest/edge", false)
		h.sh(snapRetry("snap refresh --channel=latest/beta hello-world"))
		snapDrift(t, h, g, "channel")
		h.apply(g)
		want("", "latest/edge", false)

		g = cfg(`channel = "latest/edge"
  hold    = true`)
		if got := summary(h.apply(g)); got != "snap_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		want("", "latest/edge", true)
		h.sh(snapRetry("snap refresh --unhold hello-world"))
		snapDrift(t, h, g, "hold")
		h.apply(g)
		want("", "latest/edge", true)

		g = cfg(`channel  = "latest/edge"
  revision = 28
  hold     = true`)
		if got := summary(h.apply(g)); got != "snap_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		want("28", "latest/edge", true)
		h.sh(snapRetry("snap refresh --revision=27 hello-world"))
		want("27", "latest/edge", true)
		snapDrift(t, h, g, "revision")
		h.apply(g)
		want("28", "latest/edge", true)

		// hold = false releases a hold made by hand, a timed one too.
		g = cfg(`channel = "latest/edge"`)
		if got := summary(h.apply(g)); got != "snap_package.hello:update" {
			t.Fatalf("got %s", got)
		}
		want("", "latest/edge", false)
		h.sh(snapRetry("snap refresh --hold=24h hello-world"))
		want("", "latest/edge", true)
		snapDrift(t, h, g, "hold")
		h.apply(g)
		want("", "latest/edge", false)

		// Removed, with a snapshot of its data kept.
		h.apply(h.graph(""))
		if _, ok := snapList(h, "hello-world"); ok {
			t.Fatal("hello-world not removed")
		}
		if out := h.sh("snap saved hello-world"); !strings.Contains(out, "hello-world") {
			t.Fatalf("no snapshot: %s", out)
		}
	})
}

func TestSnapPackageClassicAndOptions(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "certbot")
		h.fixture("true", "snap remove --purge certbot >/dev/null")

		// Without classic: snapd's error, and nothing installed.
		g := h.graph(`
snap_package "certbot" {
  name = "certbot"
}`)
		if err := snapApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "--classic") {
			t.Fatalf("err = %v", err)
		}
		if _, ok := snapList(h, "certbot"); ok {
			t.Fatal("certbot installed")
		}
		if got := summary(h.plan(g)); got != "snap_package.certbot:create" {
			t.Fatalf("got %s", got)
		}

		// snapd drops the null members of an object value: the plan after the
		// apply is empty all the same.
		g = h.graph(`
snap_package "certbot" {
  name    = "certbot"
  classic = true
  options = {
    "trust-plugin-with-root" = "ok"
    "tend-obj"               = "{\"a\": null, \"b\": 1}"
  }
}`)
		if got := summary(h.apply(g)); got != "snap_package.certbot:create" {
			t.Fatalf("got %s", got)
		}
		if s, ok := snapList(h, "certbot"); !ok || !s.classic || s.held {
			t.Fatalf("certbot: %+v %v", s, ok)
		}
		if v, _ := snapGet(h, "certbot", "trust-plugin-with-root"); v != "ok" {
			t.Fatalf("trust-plugin-with-root: %q", v)
		}
		if v, _ := snapGet(h, "certbot", "tend-obj.b"); v != "1" {
			t.Fatalf("tend-obj.b: %q", v)
		}
		if v, ok := snapGet(h, "certbot", "tend-obj.a"); ok {
			t.Fatalf("tend-obj.a: %q", v)
		}
		h.sh(snapRetry("snap unset certbot trust-plugin-with-root"))
		snapDrift(t, h, g, "options")
		h.apply(g)
		if v, _ := snapGet(h, "certbot", "trust-plugin-with-root"); v != "ok" {
			t.Fatalf("trust-plugin-with-root: %q", v)
		}

		h.apply(h.graph(""))
		if _, ok := snapList(h, "certbot"); ok {
			t.Fatal("certbot not removed")
		}
	})
}

func TestSnapPackageAdoptedIsRestored(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world", "certbot")
		// One snap per removal: snapd removing two in one change unmounts
		// one while it lists mount units for the other, and systemd 239
		// (EL8) refuses that listing with "Access denied".
		h.fixture(snapRetry("snap install --channel=latest/candidate hello-world")+" && "+snapRetry("snap refresh --hold hello-world"),
			"snap remove --purge hello-world >/dev/null")
		h.fixture(snapRetry("snap install --classic certbot"), "snap remove --purge certbot >/dev/null")
		cfg := func(options string) *graph.Graph {
			return h.graph(`
snap_package "hello" {
  name    = "hello-world"
  channel = "latest/edge"
}
snap_package "certbot" {
  name    = "certbot"
  classic = true
` + options + `
}`)
		}
		if got := summary(h.apply(cfg(""))); got != "snap_package.hello:create(adopt) snap_package.certbot:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if s, _ := snapList(h, "hello-world"); s.tracking != "latest/edge" || s.held {
			t.Fatalf("hello-world: %+v", s)
		}

		// An option the spec gains after adoption.
		if got := summary(h.apply(cfg(`options = { "trust-plugin-with-root" = "ok" }`))); got != "snap_package.certbot:update" {
			t.Fatalf("got %s", got)
		}
		if v, _ := snapGet(h, "certbot", "trust-plugin-with-root"); v != "ok" {
			t.Fatalf("trust-plugin-with-root: %q", v)
		}

		// Both stay, as they were: hello-world on its channel, held; the
		// option unset again.
		h.apply(h.graph(""))
		if s, ok := snapList(h, "hello-world"); !ok || s.tracking != "latest/candidate" || !s.held {
			t.Fatalf("hello-world: %+v %v", s, ok)
		}
		if _, ok := snapList(h, "certbot"); !ok {
			t.Fatal("certbot removed")
		}
		if v, ok := snapGet(h, "certbot", "trust-plugin-with-root"); ok {
			t.Fatalf("trust-plugin-with-root still set: %q", v)
		}
	})
}

// TestSnapPackageAdoptedHeldRevisionIsRestored: a snap held at a revision
// that is not its channel's (hello-world's channels are at 29), adopted by a
// spec that keeps that revision on another channel, comes back at its
// revision, on its channel, held.
func TestSnapPackageAdoptedHeldRevisionIsRestored(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture(snapRetry("snap install --channel=latest/candidate --revision=27 hello-world")+" && "+snapRetry("snap refresh --hold hello-world"),
			"snap remove --purge hello-world >/dev/null")
		before, _ := snapList(h, "hello-world")
		if before.rev != "27" || before.tracking != "latest/candidate" || !before.held {
			t.Fatalf("fixture: %+v", before)
		}
		g := h.graph(`
snap_package "hello" {
  name     = "hello-world"
  channel  = "latest/edge"
  revision = 27
  hold     = true
}`)
		if got := summary(h.apply(g)); got != "snap_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if s, _ := snapList(h, "hello-world"); s.rev != "27" || s.tracking != "latest/edge" || !s.held {
			t.Fatalf("hello-world: %+v", s)
		}
		h.apply(h.graph(""))
		if s, ok := snapList(h, "hello-world"); !ok || s != before {
			t.Fatalf("not restored: before %+v, after %+v", before, s)
		}
	})
}

// TestSnapPackageFailedAdoptionLeavesNothing (conventions 3.11): an
// adoption that fails at its last step (hello-world has no configure hook)
// puts back the channel, revision and hold the steps before changed, so
// the next adoption records the snap as it was, and its removal restores
// that.
func TestSnapPackageFailedAdoptionLeavesNothing(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture(snapRetry("snap install --channel=latest/candidate --revision=27 hello-world")+" && "+snapRetry("snap refresh --hold hello-world"),
			"snap remove --purge hello-world >/dev/null")
		before, _ := snapList(h, "hello-world")
		g := h.graph(`
snap_package "hello" {
  name    = "hello-world"
  channel = "latest/edge"
  options = { greeting = "hi" }
}`)
		if err := snapApplyErr(h, g); err == nil || !strings.Contains(err.Error(), `has no "configure" hook`) {
			t.Fatalf("err = %v", err)
		}
		if s, _ := snapList(h, "hello-world"); s != before {
			t.Fatalf("after the failed adoption: %+v, before %+v", s, before)
		}
		if got := summary(h.plan(g)); got != "snap_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}

		h.apply(h.graph(`
snap_package "hello" {
  name    = "hello-world"
  channel = "latest/edge"
}`))
		if s, _ := snapList(h, "hello-world"); s.tracking != "latest/edge" || s.held {
			t.Fatalf("hello-world: %+v", s)
		}
		h.apply(h.graph(""))
		if s, _ := snapList(h, "hello-world"); s != before {
			t.Fatalf("after adoption and removal: %+v, before %+v", s, before)
		}
	})
}

// TestSnapPackageFailedUpdateIsUndone (conventions 3.11): an update of an
// adopted snap that adds a channel and fails at its last step (hello-world
// has no configure hook) puts the channel back. The record keeps the spec
// applied before, which does not manage the channel: else its plan would be
// empty with the snap on the new channel, and removal would leave it there.
func TestSnapPackageFailedUpdateIsUndone(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture(snapRetry("snap install --channel=latest/candidate hello-world"), "snap remove --purge hello-world >/dev/null")
		before, _ := snapList(h, "hello-world")
		g := h.graph(`
snap_package "hello" {
  name = "hello-world"
  hold = true
}`)
		if got := summary(h.apply(g)); got != "snap_package.hello:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		held, _ := snapList(h, "hello-world")
		if err := snapApplyErr(h, h.graph(`
snap_package "hello" {
  name    = "hello-world"
  hold    = true
  channel = "latest/edge"
  options = { greeting = "hi" }
}`)); err == nil || !strings.Contains(err.Error(), `has no "configure" hook`) {
			t.Fatalf("err = %v", err)
		}
		if s, _ := snapList(h, "hello-world"); s != held {
			t.Fatalf("after the failed update: %+v, before it %+v", s, held)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan with the config applied before: %s %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(""))
		if s, _ := snapList(h, "hello-world"); s != before {
			t.Fatalf("after removal: %+v, before %+v", s, before)
		}
	})
}

// TestSnapPackageUnpinnedIsNotDrift: without channel or revision, snapd
// may move the snap as it likes.
func TestSnapPackageUnpinnedIsNotDrift(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture("true", "snap remove --purge hello-world >/dev/null")
		g := h.graph(`
snap_package "hello" {
  name = "hello-world"
}`)
		if got := summary(h.apply(g)); got != "snap_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		h.sh(snapRetry("snap refresh --revision=27 hello-world") + " && " + snapRetry("snap switch --channel=latest/edge hello-world"))
		if s, _ := snapList(h, "hello-world"); s.rev != "27" || s.tracking != "latest/edge" {
			t.Fatalf("hello-world: %+v", s)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		h.apply(h.graph(""))
		if _, ok := snapList(h, "hello-world"); ok {
			t.Fatal("hello-world not removed")
		}
	})
}

// TestSnapPackageErrors: snapd's errors, and a failed create leaves
// nothing, also once the snap was installed.
func TestSnapPackageErrors(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture("true", "snap remove --purge hello-world >/dev/null")
		for _, tc := range []struct{ name, src, want string }{
			{"this-snap-does-not-exist", `
snap_package "x" {
  name = "this-snap-does-not-exist"
}`, "not found"},
			{"hello-world", `
snap_package "x" {
  name     = "hello-world"
  revision = 99999
  hold     = true
}`, "available"},
			// Installed, then its configuration fails: removed again.
			{"hello-world", `
snap_package "x" {
  name    = "hello-world"
  options = { greeting = "hi" }
}`, `has no "configure" hook`},
		} {
			g := h.graph(tc.src)
			if err := snapApplyErr(h, g); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			if _, ok := snapList(h, tc.name); ok {
				t.Fatalf("%s installed", tc.name)
			}
			if got := summary(h.plan(g)); got != "snap_package.x:create" {
				t.Fatalf("got %s", got)
			}
		}
	})
}

// TestSnapPackageWithoutSnapd: with snapd stopped, a snap reads as absent,
// its create fails, and its removal fails while it is installed.
func TestSnapPackageWithoutSnapd(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.snapd()
		snapForget(h, "hello-world")
		h.fixture("true", "snap remove --purge hello-world >/dev/null")
		g := h.graph(`
snap_package "hello" {
  name = "hello-world"
}`)
		h.apply(g)

		h.fixture("systemctl stop snapd.socket snapd.service", "systemctl start snapd.socket")
		if got := summary(h.plan(g)); got != "snap_package.hello:create" {
			t.Fatalf("got %s", got)
		}
		if err := snapApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "snapd is not running: start snapd.socket first, with a systemd_service in depends_on") {
			t.Fatalf("err = %v", err)
		}
		if err := snapApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), `snapd is needed to remove snap_package "hello-world": remove it before snapd (depends_on), or set lifecycle { on_remove = "forget" }`) {
			t.Fatalf("err = %v", err)
		}

		h.sh("systemctl start snapd.socket")
		h.apply(h.graph(""))
		if _, ok := snapList(h, "hello-world"); ok {
			t.Fatal("hello-world not removed")
		}
	})
}
