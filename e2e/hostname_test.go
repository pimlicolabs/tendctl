package e2e

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// hostnameConfig manages the host's name, or nothing for "".
func hostnameConfig(h *host, name string) *graph.Graph {
	h.t.Helper()
	if name == "" {
		return h.graph("")
	}
	return h.graph(`
hostname "h" {
  name = "` + name + `"
}`)
}

// hostnameFQDN is Ansible's test name.
const hostnameFQDN = "crocodile.ansible.test.doesthiswork.net.example.com"

// hostsLineCmd maps the tests' names in /etc/hosts, so sudo does not warn
// that it cannot resolve them on Debian hosts that resolve their own name
// nowhere else.
const hostsLineCmd = "grep -q ' tend-e2e-one ' /etc/hosts || echo '127.0.1.1 tend-e2e-one tend-e2e-hand " + hostnameFQDN + "' >> /etc/hosts"

func hostsLine(h *host) {
	h.t.Helper()
	h.fixture(hostsLineCmd, "sed -i '/ tend-e2e-one /d' /etc/hosts")
}

// hostnameOut runs a shell command as root and returns its standard output,
// trimmed: sudo's "unable to resolve host" warnings go to standard error.
func hostnameOut(h *host, cmd string) string {
	h.t.Helper()
	out, err := h.root(cmd).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = ee.Stderr
		}
		h.t.Fatalf("%s: %v: %s", cmd, err, stderr)
	}
	return strings.TrimSpace(string(out))
}

// hostNames reads the running name and /etc/hostname, "" when it is
// missing, with the host's own tools.
func hostNames(h *host) (running, static string) {
	h.t.Helper()
	return hostnameOut(h, "uname -n"), hostnameOut(h, "cat /etc/hostname 2>/dev/null || true")
}

// wantHostname fails the test unless both names are name.
func wantHostname(h *host, name string) {
	h.t.Helper()
	if running, static := hostNames(h); running != name || static != name {
		h.t.Fatalf("running name %q, /etc/hostname %q; want %q", running, static, name)
	}
}

// hostnameDrift lists the attributes a plan reports changed outside tend.
func hostnameDrift(p *engine.Plan) []string {
	var attrs []string
	for _, d := range p.Drift {
		for _, f := range d.Diff {
			attrs = append(attrs, f.Attr)
		}
	}
	slices.Sort(attrs)
	return attrs
}

func TestHostnameLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		pretty := hostnameOut(h, "hostnamectl --pretty")
		h.fixture("hostnamectl set-hostname --pretty 'Tend E2E'", "hostnamectl set-hostname --pretty "+quote(pretty))
		orig, origStatic := hostNames(h)

		// The names it has: nothing changes.
		if got := summary(h.apply(hostnameConfig(h, orig))); got != "hostname.h:create" {
			t.Fatalf("got %s", got)
		}
		if running, static := hostNames(h); running != orig || static != origStatic {
			t.Fatalf("changed: %q, %q", running, static)
		}

		if got := summary(h.apply(hostnameConfig(h, hostnameFQDN))); got != "hostname.h:update" {
			t.Fatalf("got %s", got)
		}
		wantHostname(h, hostnameFQDN)
		if got := hostnameOut(h, "hostnamectl --static"); got != hostnameFQDN {
			t.Fatalf("hostnamed's static name: %q", got)
		}

		// Case is kept.
		for _, name := range []string{"TEND-E2E-ONE", "tend-e2e-one"} {
			if got := summary(h.apply(hostnameConfig(h, name))); got != "hostname.h:update" {
				t.Fatalf("%s: got %s", name, got)
			}
			wantHostname(h, name)
		}

		// Changes by hand, also while systemd 239's hostnamed still runs
		// from the apply before.
		g := hostnameConfig(h, "tend-e2e-one")
		for _, tc := range []struct {
			change string
			drift  []string
		}{
			{"echo tend-e2e-hand > /proc/sys/kernel/hostname", []string{"name"}},
			{"echo tend-e2e-hand > /etc/hostname", []string{"static"}},
			{"hostnamectl set-hostname --static tend-e2e-hand", []string{"name", "static"}},
		} {
			h.sh(tc.change)
			p := h.plan(g)
			if got := hostnameDrift(p); !slices.Equal(got, tc.drift) || summary(p) != "hostname.h:update" {
				t.Fatalf("%s: drift %q, plan %s", tc.change, got, summary(p))
			}
			h.apply(g)
			wantHostname(h, "tend-e2e-one")
		}

		// The file read as systemd reads it: comments, blank lines and a
		// trailing dot are no drift.
		h.sh(`printf '# named by hand\n\n  tend-e2e-one.\n' > /etc/hostname`)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("a comment and a trailing dot: %+v", p)
		}

		// Removed: the name stays, and nothing has to be decided. The pretty
		// name was never touched.
		_, static := hostNames(h)
		if got := summary(h.apply(h.graph(""))); got != "hostname.h:delete" {
			t.Fatalf("got %s", got)
		}
		if r, st := hostNames(h); r != "tend-e2e-one" || st != static {
			t.Fatalf("the removal changed the names: %q, %q", r, st)
		}
		if got := hostnameOut(h, "hostnamectl --pretty"); got != "Tend E2E" {
			t.Fatalf("pretty name %q", got)
		}
	})
}

// Ansible's case of a missing /etc/hostname.
func TestHostnameWithoutStaticName(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		h.sh("hostnamectl set-hostname --static ''")
		if h.exists("/etc/hostname") {
			t.Fatal("hostnamed left /etc/hostname")
		}
		if got := summary(h.apply(hostnameConfig(h, "tend-e2e-one"))); got != "hostname.h:create" {
			t.Fatalf("got %s", got)
		}
		wantHostname(h, "tend-e2e-one")
	})
}

func TestHostnameSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		if got := summary(h.apply(hostnameConfig(h, "tend-e2e-one"))); got != "hostname.h:create" {
			t.Fatalf("got %s", got)
		}

		h.reboot()
		// cloud-init's manage_etc_hosts renders /etc/hosts at every boot,
		// which drops the line.
		h.sh(hostsLineCmd)
		wantHostname(h, "tend-e2e-one")
		if p := h.plan(hostnameConfig(h, "tend-e2e-one")); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the reboot: %+v", p)
		}
		// What the Doc's advice for Debian rests on.
		t.Logf("cloud-init: %s", hostnameOut(h, "grep -rhsE '^ *(preserve_hostname|manage_etc_hosts):' /etc/cloud/cloud.cfg /etc/cloud/cloud.cfg.d /var/lib/cloud/instance/vendor-data.txt | sort -u || true"))
		t.Logf("systemd-resolved: %s", hostnameOut(h, "systemctl is-active systemd-resolved || true"))
	})
}

// A failed create leaves the names as they were: in a container, which
// systemd does not run, and on a droplet whose hostnamed is masked.
func TestHostnameFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		want := regexp.MustCompile(`systemd does not run this host: hostname sets the names through systemd-hostnamed`)
		if h.shared {
			// systemctl mask --runtime, which systemd 239 cannot undo:
			// --runtime cannot be used with unmask. The D-Bus alias too:
			// systemd 239 starts hostnamed through it otherwise.
			units := "/run/systemd/system/systemd-hostnamed.service /run/systemd/system/dbus-org.freedesktop.hostname1.service"
			h.fixture("for u in "+units+"; do ln -s /dev/null $u; done && systemctl daemon-reload && systemctl stop systemd-hostnamed.service",
				"rm -f "+units+" && systemctl daemon-reload")
			want = regexp.MustCompile(`^hostname\.h: hostnamectl: exit status 1\n`)
		}
		running, static := hostNames(h)
		g := hostnameConfig(h, "tend-e2e-one")
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !want.MatchString(err.Error()) {
			t.Fatalf("err = %v, want %s", err, want)
		}
		t.Logf("failed as it should: %v", err)
		if r, s := hostNames(h); r != running || s != static {
			t.Fatalf("changed: %q, %q; was %q, %q", r, s, running, static)
		}
		if got := summary(h.plan(g)); got != "hostname.h:create" {
			t.Fatalf("after the failure: %s", got)
		}
	})
}

// A host's own name: nothing runs, also where systemd does not.
func TestHostnameOwnName(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		running, static := hostNames(h)
		if strings.Trim(running, "0123456789") == "" {
			t.Skipf("the name %q reads as an address", running)
		}
		g := h.graph(`
hostname "h" {
  name = host.hostname
}`)
		if got := summary(h.apply(g)); got != "hostname.h:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if r, s := hostNames(h); r != running || s != static {
			t.Fatalf("changed: %q, %q; want %q, %q", r, s, running, static)
		}
	})
}

func TestHostnameTwoResourcesFail(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		g := h.graph(`
hostname "a" {
  name = "tend-e2e-one"
}

hostname "b" {
  name = "tend-e2e-hand"
}`)
		_, err := h.target.Plan(context.Background(), g)
		if err == nil || !strings.Contains(err.Error(), `hostname.a and hostname.b both manage hostname "hostname": keep one`) {
			t.Fatalf("err = %v", err)
		}
	})
}

// keepHostname is a fixture that puts back /etc/hostname's bytes and the
// running name after the test, writing them by hand, then stops hostnamed,
// so the next request reads them afresh (systemd 239's caches both).
func keepHostname(h *host) {
	h.t.Helper()
	running := hostnameOut(h, "uname -n")
	file := hostnameOut(h, "base64 -w0 /etc/hostname")
	h.fixture("true", "echo "+file+" | base64 -d > /etc/hostname && echo "+quote(running)+" > /proc/sys/kernel/hostname && systemctl stop systemd-hostnamed.service")
}

// handHostname writes content and a newline to /etc/hostname, byte for
// byte, and running to the kernel, by hand. systemd 239's hostnamed caches
// both: it is stopped, so the next request reads them afresh, after a pause
// that keeps the tests clear of its start limit, 5 starts in 10 seconds.
func handHostname(h *host, v int, content, running string) {
	h.t.Helper()
	file := base64.StdEncoding.EncodeToString([]byte(content + "\n"))
	h.sh("echo " + file + " | base64 -d > /etc/hostname && echo " + quote(running) + " > /proc/sys/kernel/hostname")
	if v < 240 {
		h.sh("sleep 2.5; systemctl stop systemd-hostnamed.service")
	}
}

// systemdVersion is the host's systemd version.
func systemdVersion(h *host) int {
	h.t.Helper()
	var v int
	if _, err := fmt.Sscanf(hostnameOut(h, "systemctl --version"), "systemd %d", &v); err != nil {
		h.t.Fatal(err)
	}
	return v
}

// staticDiff is the static name a plan read from /etc/hostname, when it
// plans to change it.
func staticDiff(p *engine.Plan) (string, bool) {
	for _, c := range p.Changes {
		for _, d := range c.Diff {
			if d.Attr == "static" {
				return fmt.Sprint(d.Old), true
			}
		}
	}
	return "", false
}

// tend reads /etc/hostname as the host's systemd does: hostnamed compares a
// requested name with its reading and writes nothing when they match.
func TestHostnameReadsTheFileAsSystemd(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		v := systemdVersion(h)
		t.Logf("systemd %d", v)
		running := hostnameOut(h, "uname -n")
		contents := []string{
			"tend-e2e-one..",
			".tend-e2e-one",
			"tend..e2e-one",
			"# named by hand\n\n\ttend-e2e-one.  ",
			"-tend-e2e-one",
			"tend-e2e-one-",
			"tend-e2e-one--",
			"tend_e2e_one",
			"tend-.e2e.-one",
			"Tend E2E One!",
			"tend_e2e_one." + strings.Repeat("x", 60),
			// Line ends: "\n" and "\0", and from 240 on "\r".
			"# set by hand\rtend-e2e-one",
			"tend-e2e-one\rjunk",
			"tend-e2e-one\x00junk",
			"# set by hand\x00tend-e2e-one",
		}
		// Templates: hostnamectl --static shows them expanded from 258 on.
		if v < 258 {
			contents = append(contents, "tend-e2e-??", "tend$e2e")
		}
		g := hostnameConfig(h, "tend-e2e-hand")
		for _, content := range contents {
			handHostname(h, v, content, running)
			want := hostnameOut(h, "hostnamectl --static")
			if got, ok := staticDiff(h.plan(g)); !ok || got != want {
				t.Errorf("%q: tend reads %q, hostnamed %q", content, got, want)
			}
		}
	})
}

// /etc/hostname holds the name in a form systemd cleans up, and the host
// runs another name: hostnamed keeps the file, which it reads as the name,
// and sets the running name. The apply converges.
func TestHostnameFileSystemdCleansUp(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		v := systemdVersion(h)
		running := hostnameOut(h, "uname -n")
		g := hostnameConfig(h, "tend-e2e-one")
		for _, content := range []string{"tend-e2e-one..", ".tend-e2e-one", "tend-e2e-one-"} {
			handHostname(h, v, content, running)
			booted := hostnameOut(h, "hostnamectl --static")
			// The static name changes only where systemd reads another
			// one: "tend-e2e-one-" on 239.
			p := h.plan(g)
			old, changes := staticDiff(p)
			if summary(p) != "hostname.h:create" || changes != (booted != "tend-e2e-one") || changes && old != booted {
				t.Fatalf("%q, which hostnamed reads as %q: plan %s %+v", content, booted, summary(p), p.Changes)
			}
			h.apply(g)
			if got := hostnameOut(h, "uname -n"); got != "tend-e2e-one" {
				t.Fatalf("%q: running name %q", content, got)
			}
			if got := hostnameOut(h, "hostnamectl --static"); got != "tend-e2e-one" {
				t.Fatalf("%q: hostnamed's static name %q", content, got)
			}
			h.apply(h.graph(""))
		}
	})
}

// Renames in a row, as a script or a retry loop makes them, never restart
// hostnamed: restarts count against its start limit, 5 starts in 10
// seconds, past which nothing can start it.
func TestHostnameRenamesInARow(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		for i := range 8 {
			name := []string{"tend-e2e-one", "tend-e2e-hand"}[i%2]
			g := hostnameConfig(h, name)
			p := h.plan(g)
			if _, err := h.target.Apply(context.Background(), g, p, nil); err != nil {
				t.Fatalf("rename %d, to %s: %v\n%s", i+1, name, err, h.sh("systemctl status --no-pager systemd-hostnamed.service || true"))
			}
		}
		wantHostname(h, "tend-e2e-hand")
	})
}

// systemd ends a line of /etc/hostname at "\n" and "\0", and from 240 on at
// "\r" too. A host that boots with the name from such a file converges:
// hostnamed reads the name there already and writes nothing, so tend must
// read it there too.
func TestHostnameLineEnds(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		v := systemdVersion(h)
		g := hostnameConfig(h, "tend-e2e-one")
		for _, content := range []string{
			"# set by hand\rtend-e2e-one",
			"tend-e2e-one\rjunk",
			"tend-e2e-one\x00junk",
			"# set by hand\x00tend-e2e-one",
		} {
			handHostname(h, v, content, "tend-e2e-one")
			booted := hostnameOut(h, "hostnamectl --static")
			sum := hostnameOut(h, "sha256sum /etc/hostname")
			// The static name changes only where systemd reads another
			// one: the "\r" cases on 239.
			p := h.apply(g)
			if _, changes := staticDiff(p); changes != (booted != "tend-e2e-one") {
				t.Errorf("%q, which hostnamed reads as %q: plan %s %+v", content, booted, summary(p), p.Changes)
			}
			if booted == "tend-e2e-one" && hostnameOut(h, "sha256sum /etc/hostname") != sum {
				t.Errorf("%q: /etc/hostname was written", content)
			}
			if running, static := hostnameOut(h, "uname -n"), hostnameOut(h, "hostnamectl --static"); running != "tend-e2e-one" || static != "tend-e2e-one" {
				t.Errorf("%q: running name %q, hostnamed's static name %q", content, running, static)
			}
			h.apply(h.graph(""))
		}
	})
}

// An /etc/hostname that cannot be written fails the apply, and the next one,
// once it can, converges: systemd 239's hostnamed has set the running name
// by then, and remembers both.
func TestHostnameImmutableFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v chattr").Run() != nil {
			t.Skip("no chattr")
		}
		hostsLine(h)
		keepHostname(h)
		h.apply(hostnameConfig(h, "tend-e2e-one"))
		h.fixture("chattr +i /etc/hostname", "chattr -i /etc/hostname")

		g := hostnameConfig(h, "tend-e2e-hand")
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !regexp.MustCompile(`^hostname\.h: hostnamectl: exit status 1\n`).MatchString(err.Error()) {
			t.Fatalf("err = %v", err)
		}
		t.Logf("failed as it should: %v", err)
		if _, static := hostNames(h); static != "tend-e2e-one" {
			t.Fatalf("/etc/hostname %q", static)
		}
		h.sh("chattr -i /etc/hostname")
		if got := summary(h.apply(g)); got != "hostname.h:update" {
			t.Fatalf("got %s", got)
		}
		wantHostname(h, "tend-e2e-hand")
	})
}

// An update sets only the name that differs: the one ignore_changes keeps
// stays as it was made by hand.
func TestHostnameIgnoreChanges(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		for _, tc := range []struct{ ignore, hand, change, running, static string }{
			{"static", "echo tend-e2e-hand > /etc/hostname", "echo tend-e2e-other > /proc/sys/kernel/hostname", "tend-e2e-one", "tend-e2e-hand"},
			{"static", "rm /etc/hostname", "echo tend-e2e-other > /proc/sys/kernel/hostname", "tend-e2e-one", ""},
			{"name", "echo tend-e2e-hand > /proc/sys/kernel/hostname", "echo tend-e2e-other > /etc/hostname", "tend-e2e-hand", "tend-e2e-one"},
			{"name", "echo tend-e2e-hand > /proc/sys/kernel/hostname", "rm /etc/hostname", "tend-e2e-hand", "tend-e2e-one"},
		} {
			g := h.graph(`
hostname "h" {
  name = "tend-e2e-one"
  lifecycle {
    ignore_changes = ["` + tc.ignore + `"]
  }
}`)
			// Without the lifecycle, so both names are set again.
			h.apply(hostnameConfig(h, "tend-e2e-one"))
			h.apply(g)
			h.sh(tc.hand)
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s: %+v", tc.hand, p)
			}
			h.sh(tc.change)
			if got := summary(h.apply(g)); got != "hostname.h:update" {
				t.Fatalf("%s: got %s", tc.change, got)
			}
			if running, static := hostNames(h); running != tc.running || static != tc.static {
				t.Errorf("%s, then %s: running name %q, /etc/hostname %q; want %q, %q", tc.hand, tc.change, running, static, tc.running, tc.static)
			}
			// hostnamed still sets both, under SELinux too.
			h.sh("hostnamectl set-hostname --static --transient tend-e2e-other")
		}
	})
}
