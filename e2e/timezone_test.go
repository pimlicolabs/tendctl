package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// tzSaved is where tzKeep keeps the host's zone files during a test.
const tzSaved = "/var/tmp/tend-e2e-tz"

// tzKeep installs tzdata where the image lacks it (outside tend: it stays
// on a shared host), then keeps /etc/localtime and /etc/timezone as they
// are, as a fixture: after the test they are put back as they were, or
// removed where they were absent, and a running timedated is stopped, so
// it reads them again.
func tzKeep(h *host) {
	h.t.Helper()
	if !h.exists("/usr/share/zoneinfo/Etc/UTC") {
		h.install("tzdata")
	}
	tzSave(h)
}

// tzSave is tzKeep without installing tzdata.
func tzSave(h *host) {
	h.t.Helper()
	h.fixture(
		"rm -rf "+tzSaved+" && mkdir "+tzSaved+" && for f in localtime timezone; do if [ -e /etc/$f ] || [ -L /etc/$f ]; then cp -a /etc/$f "+tzSaved+"/$f; fi; done",
		"for f in localtime timezone; do if [ -e "+tzSaved+"/$f ] || [ -L "+tzSaved+"/$f ]; then mv -fT "+tzSaved+"/$f /etc/$f; else rm -rf /etc/$f; fi; done; rmdir "+tzSaved+"; if [ -d /run/systemd/system ] && systemctl -q is-active systemd-timedated.service; then systemctl stop systemd-timedated.service; fi",
	)
}

// tzHand changes the zone files as a person would, with cmd, then gives
// /etc/localtime the label the policy names for it on SELinux hosts, so
// that what tend writes next can be checked to keep it.
func tzHand(h *host, cmd string) {
	h.t.Helper()
	h.sh(cmd + " && if [ -e /sys/fs/selinux/enforce ]; then restorecon /etc/localtime; fi")
}

// tzConfig manages the zone, or nothing for "".
func tzConfig(h *host, zone string) *graph.Graph {
	h.t.Helper()
	if zone == "" {
		return h.graph("")
	}
	return h.graph(`
timezone "tz" {
  zone = "` + zone + `"
}`)
}

// tzLink reads /etc/localtime's link text.
func tzLink(h *host) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("readlink /etc/localtime"))
}

// tzEtcTimezone reads /etc/timezone, "(absent)" when there is none.
func tzEtcTimezone(h *host) string {
	h.t.Helper()
	return h.sh("cat /etc/timezone 2>/dev/null || echo '(absent)'")
}

// tzLabel reads the SELinux label of /etc/localtime itself.
func tzLabel(h *host) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("stat -c %C /etc/localtime"))
}

// tzBooted reports whether systemd runs the host, so timedated can.
func tzBooted(h *host) bool {
	return h.root("test -d /run/systemd/system").Run() == nil
}

// tzTimedated is the zone timedated reports, which it caches while it
// runs: timedatectl's "Time zone:" line, as every systemd prints it.
func tzTimedated(h *host) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(`timedatectl | sed -n 's/^ *Time zone: \([^ ]*\).*/\1/p'`))
}

// tzDrift lists a plan's drift as "attr: old -> new".
func tzDrift(p *engine.Plan) []string {
	var out []string
	for _, d := range p.Drift {
		for _, f := range d.Diff {
			out = append(out, fmt.Sprintf("%s: %v -> %v", f.Attr, f.Old, f.New))
		}
	}
	slices.Sort(out)
	return out
}

// TestTimezoneLifecycle: on SELinux hosts every link tend writes keeps the
// label of the link or file it replaces; where systemd runs, timedatectl
// agrees with the files after every apply.
func TestTimezoneLifecycle(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		tzKeep(h)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime")
		etcTimezone := tzEtcTimezone(h)
		selinux, booted := h.selinux(), tzBooted(h)
		if booted {
			// It may run with the zone from before: snapd asks it for the
			// clock's state whenever snapd starts, as in an earlier test.
			h.sh("systemctl stop systemd-timedated.service")
		}
		// apply applies g and fails the test unless the plan is want and
		// /etc/localtime kept its label.
		apply := func(g *graph.Graph, want string) {
			t.Helper()
			var label string
			if selinux {
				label = tzLabel(h)
			}
			if got := summary(h.apply(g)); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if selinux {
				if got := tzLabel(h); got != label {
					t.Fatalf("label %s, was %s", got, label)
				}
			}
		}
		// timedated fails the test unless timedatectl reports the zone.
		timedated := func(zone string) {
			t.Helper()
			if booted {
				if got := tzTimedated(h); got != zone {
					t.Fatalf("timedatectl: %s, want %s", got, zone)
				}
			}
		}
		if selinux {
			if got := tzLabel(h); !strings.Contains(got, ":locale_t:") {
				t.Fatalf("fixture's label: %s", got)
			}
		}
		timedated("Etc/UTC") // it runs now, and caches the zone

		g := tzConfig(h, "Australia/Brisbane")
		apply(g, "timezone.tz:create")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("second plan: %+v", p)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Australia/Brisbane" {
			t.Fatalf("link %q", got)
		}
		if got := strings.TrimSpace(h.sh("date +%Z")); got != "AEST" {
			t.Fatalf("date +%%Z: %s", got)
		}
		want := "(absent)\n"
		if etcTimezone != want {
			want = "Australia/Brisbane\n"
		}
		if got := tzEtcTimezone(h); got != want {
			t.Fatalf("/etc/timezone: %q, want %q", got, want)
		}
		timedated("Australia/Brisbane")

		g = tzConfig(h, "Europe/Belgrade")
		apply(g, "timezone.tz:update")
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link %q", got)
		}
		timedated("Europe/Belgrade")

		// Changes by hand: another zone, a copied file, a broken link. The
		// copied file takes /etc's label, which the link put in its place
		// keeps.
		for _, tc := range []struct{ change, drift string }{
			{"ln -sfn /usr/share/zoneinfo/Asia/Tokyo /etc/localtime", "zone: Europe/Belgrade -> Asia/Tokyo"},
			{"cp --remove-destination /usr/share/zoneinfo/Etc/UTC /etc/localtime", "zone: Europe/Belgrade -> "},
			{"ln -sfn /tmp/tend-e2e-nowhere /etc/localtime", "zone: Europe/Belgrade -> "},
		} {
			tzHand(h, tc.change)
			p := h.plan(g)
			if got := tzDrift(p); !slices.Equal(got, []string{tc.drift}) || summary(p) != "timezone.tz:update" {
				t.Fatalf("%s: drift %q, plan %s", tc.change, got, summary(p))
			}
			apply(g, "timezone.tz:update")
			if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
				t.Fatalf("%s: link %q", tc.change, got)
			}
		}
		timedated("Europe/Belgrade")

		apply(h.graph(""), "timezone.tz:delete")
		// The zone stays, and nothing has to be decided.
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link after the removal: %q", got)
		}
		timedated("Europe/Belgrade")
	})
}

// TestTimezoneEtcTimezone: /etc/timezone, which Java reads on any Linux, is
// kept where it exists and never created.
func TestTimezoneEtcTimezone(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime && echo Etc/UTC > /etc/timezone && chmod 0644 /etc/timezone")
		g := tzConfig(h, "Europe/London")
		if got := summary(h.apply(g)); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		if got := tzEtcTimezone(h); got != "Europe/London\n" {
			t.Fatalf("/etc/timezone %q", got)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/London" {
			t.Fatalf("link %q", got)
		}

		// Only /etc/timezone differs: only it is written.
		inode := h.sh("stat -c %i /etc/localtime")
		for _, tc := range []struct{ change, drift string }{
			{"echo Etc/UTC > /etc/timezone", "etc_timezone: Europe/London -> Etc/UTC"},
			{": > /etc/timezone", "etc_timezone: Europe/London -> "},
			{"echo 'Europe/London extra' > /etc/timezone", "etc_timezone: Europe/London -> Europe/London extra"},
		} {
			h.sh(tc.change)
			p := h.plan(g)
			if got := tzDrift(p); !slices.Equal(got, []string{tc.drift}) || summary(p) != "timezone.tz:update" {
				t.Fatalf("%s: drift %q, plan %s", tc.change, got, summary(p))
			}
			h.apply(g)
			if got := tzEtcTimezone(h); got != "Europe/London\n" {
				t.Fatalf("%s: /etc/timezone %q", tc.change, got)
			}
		}
		if got := h.sh("stat -c %i /etc/localtime"); got != inode {
			t.Fatal("/etc/localtime was rewritten")
		}
		if got := h.sh("stat -c '%a %U %G' /etc/timezone"); got != "644 root root\n" {
			t.Fatalf("/etc/timezone's mode and owner: %s", got)
		}

		// Removed by hand: shown once, not created again.
		h.sh("rm /etc/timezone")
		p := h.plan(g)
		if got := tzDrift(p); !slices.Equal(got, []string{"etc_timezone: Europe/London -> <nil>"}) || !p.Empty() {
			t.Fatalf("drift %q, plan %s", got, summary(p))
		}
		h.apply(g)
		if h.exists("/etc/timezone") {
			t.Fatal("/etc/timezone created")
		}

		h.sh("echo Etc/UTC > /etc/timezone")
		h.apply(g)
		h.apply(h.graph(""))
		if got := tzEtcTimezone(h); got != "Europe/London\n" {
			t.Fatalf("/etc/timezone after the removal: %q", got)
		}
	})
}

// TestTimezoneEtcTimezoneMadeSince: /etc/timezone, absent at the first
// apply, is made later, by a person or, on Ubuntu, by tzdata's maintainer
// scripts; tend writes its zone there.
func TestTimezoneEtcTimezoneMadeSince(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		makers := []struct{ name, cmd, drift string }{
			{"by hand", "echo Etc/UTC > /etc/timezone", "etc_timezone: <nil> -> Etc/UTC"},
		}
		if h.family == "debian" {
			makers = append(makers, struct{ name, cmd, drift string }{"by tzdata",
				"DEBIAN_FRONTEND=noninteractive dpkg-reconfigure -f noninteractive tzdata >/dev/null 2>&1",
				"etc_timezone: <nil> -> Europe/Belgrade"})
		}
		g := tzConfig(h, "Europe/Belgrade")
		for _, m := range makers {
			tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime && rm -f /etc/timezone")
			if got := summary(h.apply(g)); got != "timezone.tz:create" {
				t.Fatalf("%s: got %s", m.name, got)
			}
			h.sh(m.cmd)
			if !h.exists("/etc/timezone") {
				t.Logf("%s: no /etc/timezone made (Debian 13's tzdata updates only one that exists)", m.name)
				h.apply(h.graph(""))
				continue
			}
			p := h.plan(g)
			if got := tzDrift(p); !slices.Equal(got, []string{m.drift}) {
				t.Fatalf("%s: drift %q, plan %s", m.name, got, summary(p))
			}
			h.apply(g)
			if got := tzEtcTimezone(h); got != "Europe/Belgrade\n" {
				t.Fatalf("%s: /etc/timezone %q", m.name, got)
			}
			h.apply(h.graph(""))
		}
	})
}

// TestTimezoneIgnoredEtcTimezoneMadeSince: an /etc/timezone made where there was
// none, by an earlier resource of the apply or by hand, stays as it is when
// etc_timezone is ignored, until the config sets another zone.
func TestTimezoneIgnoredEtcTimezoneMadeSince(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime && rm -f /etc/timezone")
		cfg := func(zone, before, after string) *graph.Graph {
			return h.graph(before + `
timezone "tz" {
  zone       = "` + zone + `"
  depends_on = [` + after + `]
  lifecycle {
    ignore_changes = ["etc_timezone"]
  }
}`)
		}
		check := func(zone, etc string) {
			t.Helper()
			if link, got := tzLink(h), tzEtcTimezone(h); link != "/usr/share/zoneinfo/"+zone || got != etc+"\n" {
				t.Errorf("/etc/localtime leads to %q, /etc/timezone has %q", link, got)
			}
		}
		h.apply(cfg("Europe/Belgrade", "", ""))
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime")
		h.apply(cfg("Europe/Belgrade", lateExec("echo Asia/Tokyo > /etc/timezone", "/etc/timezone"), "exec.late"))
		check("Europe/Belgrade", "Asia/Tokyo")

		h.apply(cfg("Asia/Tokyo", "", ""))
		tzHand(h, "rm /etc/timezone")
		h.apply(cfg("Europe/Belgrade", "", ""))
		tzHand(h, "echo Etc/UTC > /etc/timezone")
		if got := summary(h.apply(cfg("Europe/Belgrade", "", ""))); got != "" {
			t.Errorf("made by hand: got %s", got)
		}
		check("Europe/Belgrade", "Etc/UTC")
		h.apply(cfg("Asia/Tokyo", "", ""))
		check("Asia/Tokyo", "Asia/Tokyo")
	})
}

// TestTimezoneDanglingEtcTimezone: a dangling /etc/timezone link is no
// /etc/timezone, as for every program that reads it: the zone is managed
// without it, the link stays as it is, and once its target appears, the
// target is neither observed nor written.
func TestTimezoneDanglingEtcTimezone(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		const real = "/var/tmp/tend-e2e-tzreal"
		h.fixture("rm -f "+real, "rm -f "+real)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime && rm -f /etc/timezone && ln -s "+real+" /etc/timezone")
		linked := func(target string) {
			t.Helper()
			if got := h.sh("readlink /etc/timezone; cat " + real + " 2>/dev/null || echo dangling"); got != real+"\n"+target {
				t.Fatalf("/etc/timezone: %q, want the link to %q", got, target)
			}
		}
		g := tzConfig(h, "Europe/Belgrade")
		if got := summary(h.apply(g)); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link %q", got)
		}
		linked("dangling\n")

		h.sh("echo Etc/UTC > " + real)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("target made: plan %s, drift %q", summary(p), tzDrift(p))
		}
		h.apply(tzConfig(h, "Asia/Tokyo"))
		linked("Etc/UTC\n")
	})
}

// TestTimezoneEtcTimezoneLinkedToZoneFile: an /etc/timezone linked to a
// zone file, /etc/localtime's form by mistake. The zone file is tzdata's:
// tend neither shows its bytes in the plan nor writes it.
func TestTimezoneEtcTimezoneLinkedToZoneFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		const zone, saved = "/usr/share/zoneinfo/Asia/Tokyo", "/var/tmp/tend-e2e-tokyo"
		// Should tend write it, the zone file comes back, in place: RHEL's
		// tzdata hard-links it to Japan.
		h.fixture("cp -a "+zone+" "+saved, `if [ "$(sha256sum < `+saved+`)" != "$(sha256sum < `+zone+`)" ]; then cp `+saved+` `+zone+`; fi; rm -f `+saved)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime && rm -f /etc/timezone && ln -s "+zone+" /etc/timezone")
		sum := h.sh("sha256sum < " + zone)
		untouched := func(what string) {
			t.Helper()
			if got := h.sh("sha256sum < " + zone); got != sum {
				t.Fatalf("%s: tzdata's %s changed: %s, was %s", what, zone, got, sum)
			}
			if got := h.sh("readlink /etc/timezone; TZ=Asia/Tokyo date +%Z"); got != zone+"\nJST\n" {
				t.Fatalf("%s: %q", what, got)
			}
		}
		g := tzConfig(h, "Europe/Belgrade")
		p := h.plan(g)
		if got := summary(p); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		for _, f := range p.Changes[0].Diff {
			if f.Attr != "zone" {
				t.Fatalf("the plan shows %s: %q -> %q", f.Attr, f.Old, f.New)
			}
		}
		h.apply(g)
		untouched("apply")
	})
}

// TestTimezoneTimedatedRefusesToStop: a timedated that cannot be stopped
// fails no apply, as the files are the zone: the change is recorded, and a
// log says why timedatectl lags.
func TestTimezoneTimedatedRefusesToStop(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if !tzBooted(h) || h.root("systemctl cat systemd-timedated.service >/dev/null 2>&1 && ! systemctl is-enabled systemd-timedated.service 2>/dev/null | grep -q masked").Run() != nil {
			t.Skip("no systemd-timedated to stop (EL8 masks it for timedatex)")
		}
		tzKeep(h)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime")
		dropIn := "/etc/systemd/system/systemd-timedated.service.d/tend-e2e.conf"
		h.fixture("mkdir -p /etc/systemd/system/systemd-timedated.service.d && printf '[Unit]\\nRefuseManualStop=yes\\n' > "+dropIn+" && systemctl daemon-reload",
			"rm -f "+dropIn+" && rmdir --ignore-fail-on-non-empty /etc/systemd/system/systemd-timedated.service.d && systemctl daemon-reload")
		// apply applies g while timedated runs, and fails the test unless
		// the apply succeeds, converges, and logs the refused stop.
		apply := func(g *graph.Graph, want string) {
			t.Helper()
			h.sh("timedatectl >/dev/null")
			var logs []string
			p := h.plan(g)
			if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
				if e.Kind == "log" {
					logs = append(logs, e.Message)
				}
			}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if got := summary(p); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if again := h.plan(g); !again.Empty() || again.HasDrift() {
				t.Fatalf("not converged: %s, drift %q", summary(again), tzDrift(again))
			}
			if len(logs) != 1 || !strings.HasPrefix(logs[0], "timedatectl shows the old zone until systemd-timedated exits, 30 s after its last request: ") {
				t.Fatalf("logs %q", logs)
			}
		}
		apply(tzConfig(h, "Europe/Belgrade"), "timezone.tz:create")
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link %q", got)
		}
		apply(tzConfig(h, "Asia/Tokyo"), "timezone.tz:update")
	})
}

// TestTimezoneAliases: an alias tzdata installs as a symlink (Debian,
// Ubuntu) is the zone it links to, and tend writes that zone, which tzdata's
// maintainer scripts leave alone; a hard-linked alias (RHEL) keeps its
// name.
func TestTimezoneAliases(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime")
		symlinked := strings.HasSuffix(h.sh("readlink -f /usr/share/zoneinfo/UTC"), "/Etc/UTC\n")
		if got := summary(h.apply(tzConfig(h, "UTC"))); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		if symlinked {
			if got := tzLink(h); got != "/usr/share/zoneinfo/Etc/UTC" {
				t.Fatalf("link %q", got)
			}
			if p := h.plan(tzConfig(h, "Etc/UTC")); !p.Empty() || p.HasDrift() {
				t.Fatalf("UTC, then Etc/UTC: %+v", p)
			}
		} else {
			if got := tzLink(h); got != "/usr/share/zoneinfo/UTC" {
				t.Fatalf("link %q", got)
			}
			if got := summary(h.apply(tzConfig(h, "Etc/UTC"))); got != "timezone.tz:update" {
				t.Fatalf("UTC, then Etc/UTC: %s", got)
			}
		}
		h.apply(h.graph(""))
		if h.family != "debian" {
			// Every name is a file: it is written as it is.
			h.apply(tzConfig(h, "US/Eastern"))
			if got := tzLink(h); got != "/usr/share/zoneinfo/US/Eastern" {
				t.Fatalf("link %q", got)
			}
			return
		}

		// An old name without tzdata-legacy: the plan shows it, the apply
		// fails naming tzdata-legacy and changes nothing.
		if !h.exists("/usr/share/zoneinfo/US/Eastern") {
			etcTimezone := tzEtcTimezone(h)
			g := tzConfig(h, "US/Eastern")
			if got := summary(h.plan(g)); got != "timezone.tz:create" {
				t.Fatalf("got %s", got)
			}
			_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
			if err == nil || !strings.Contains(err.Error(), `zone "US/Eastern" is not installed: no zone file /usr/share/zoneinfo/US/Eastern. Install tzdata; on Debian 13 and Ubuntu 24.04 and later, old names such as "US/Eastern" are in tzdata-legacy`) {
				t.Fatalf("apply: %v", err)
			}
			if got := tzLink(h); got != "/usr/share/zoneinfo/Etc/UTC" {
				t.Fatalf("link changed: %q", got)
			}
			if got := tzEtcTimezone(h); got != etcTimezone {
				t.Fatalf("/etc/timezone changed: %q", got)
			}
			if got := summary(h.plan(g)); got != "timezone.tz:create" {
				t.Fatalf("after the failure: %s", got)
			}
			h.install("tzdata-legacy")
		}

		// tzdata's maintainer scripts leave what tend writes as it is.
		for _, tc := range []struct{ zone, file string }{
			{"UTC", "Etc/UTC"},
			{"US/Eastern", "America/New_York"},
			{"Asia/Calcutta", "Asia/Kolkata"},
		} {
			g := tzConfig(h, tc.zone)
			h.apply(g)
			if got := tzLink(h); got != "/usr/share/zoneinfo/"+tc.file {
				t.Fatalf("%s: link %q", tc.zone, got)
			}
			h.sh("DEBIAN_FRONTEND=noninteractive dpkg-reconfigure -f noninteractive tzdata >/dev/null 2>&1")
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s, after dpkg-reconfigure tzdata: %+v", tc.zone, p)
			}
			if got := tzLink(h); got != "/usr/share/zoneinfo/"+tc.file {
				t.Fatalf("%s: dpkg-reconfigure changed the link to %q", tc.zone, got)
			}
		}
	})
}

// TestTimezoneReplacesACopiedFile: a link takes the place of a copied zone
// file, and keeps its label.
func TestTimezoneReplacesACopiedFile(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		tzKeep(h)
		h.sh("cp --remove-destination /usr/share/zoneinfo/America/Sao_Paulo /etc/localtime")
		selinux := h.selinux()
		var label string
		if selinux {
			label = tzLabel(h)
		}
		if got := summary(h.apply(tzConfig(h, "Europe/Belgrade"))); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link %q", got)
		}
		if selinux {
			if got := tzLabel(h); got != label {
				t.Fatalf("link's label %s, the file's %s", got, label)
			}
		}
	})
}

// TestTimezoneLockedLocaltime: an /etc/localtime that chattr +i locks fails
// the apply, which says so and changes neither it nor /etc/timezone.
func TestTimezoneLockedLocaltime(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		tzKeep(h)
		h.fixture("cp --remove-destination /usr/share/zoneinfo/America/Sao_Paulo /etc/localtime && chattr +i /etc/localtime", "chattr -i /etc/localtime")
		state := func() string {
			return h.sh("stat -c '%F %i' /etc/localtime; sha256sum < /etc/localtime; lsattr /etc/localtime") + tzEtcTimezone(h)
		}
		before := state()
		g := tzConfig(h, "Europe/Belgrade")
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "/etc/localtime is immutable (chattr +i)") {
			t.Fatalf("err = %v", err)
		}
		if got := state(); got != before {
			t.Fatalf("changed:\n%s\nwas:\n%s", got, before)
		}
	})
}

// TestTimezoneWithoutLocaltime: without /etc/localtime, which means UTC, the
// link is made, and stays after the removal.
func TestTimezoneWithoutLocaltime(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		h.sh("rm -f /etc/localtime")
		if got := summary(h.apply(tzConfig(h, "Europe/Belgrade"))); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link %q", got)
		}
		h.apply(h.graph(""))
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Belgrade" {
			t.Fatalf("link after the removal: %q", got)
		}
	})
}

// TestTimezoneNotInstalled: a zone tzdata lacks fails the apply, and
// changes nothing.
func TestTimezoneNotInstalled(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		tzHand(h, "ln -sfn /usr/share/zoneinfo/Etc/UTC /etc/localtime")
		etcTimezone := tzEtcTimezone(h)
		g := tzConfig(h, "Tend/Nowhere")
		if got := summary(h.plan(g)); got != "timezone.tz:create" {
			t.Fatalf("got %s", got)
		}
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), `zone "Tend/Nowhere" is not installed: no zone file /usr/share/zoneinfo/Tend/Nowhere.`) {
			t.Fatalf("apply: %v", err)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Etc/UTC" {
			t.Fatalf("link changed: %q", got)
		}
		if got := tzEtcTimezone(h); got != etcTimezone {
			t.Fatalf("/etc/timezone changed: %q", got)
		}
		if got := summary(h.plan(g)); got != "timezone.tz:create" {
			t.Fatalf("after the failure: %s", got)
		}
	})
}

// TestTimezoneOnePerHost: a second timezone fails the plan, naming both.
func TestTimezoneOnePerHost(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		planFails(t, h, `
timezone "a" {
  zone = "Europe/Amsterdam"
}
timezone "b" {
  zone = "Asia/Tokyo"
}`, []string{`timezone.a and timezone.b both manage timezone "timezone": keep one`})
	})
}

// TestTimezoneWithTzdataInOneApply: tzdata installed by the same apply,
// as Ubuntu's images lack it.
func TestTimezoneWithTzdataInOneApply(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		tzSave(h)
		missing := !h.exists("/usr/share/zoneinfo/Etc/UTC")
		g := h.graph(`
apt_package "tzdata" {
  name = "tzdata"
}
timezone "tz" {
  zone       = "Europe/Amsterdam"
  depends_on = [apt_package.tzdata]
}`)
		got := summary(h.apply(g))
		want := "apt_package.tzdata:create(adopt) timezone.tz:create"
		if missing {
			want = "apt_package.tzdata:create timezone.tz:create"
		}
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
		if got := tzLink(h); got != "/usr/share/zoneinfo/Europe/Amsterdam" {
			t.Fatalf("link %q", got)
		}
	})
}

// A file resource can make /etc/timezone, which timezone writes only where
// it is there: Red Hat's distributions have none.
func TestTimezoneBesideItsFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		tzKeep(h)
		h.sh("rm -f /etc/timezone")
		h.apply(h.graph(`
file "tz" {
  path    = "/etc/timezone"
  content = "Europe/Amsterdam\n"
}

timezone "tz" {
  zone       = "Europe/Amsterdam"
  depends_on = [file.tz]
}`))
	})
}
