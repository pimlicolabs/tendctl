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
		pretty := hostnameOut(h, "hostnamectl --pretty")
		h.fixture("hostnamectl set-hostname --pretty 'Tend E2E'", "hostnamectl set-hostname --pretty "+quote(pretty))
		orig, origStatic := hostNames(h)

		// The names it has: adopted, nothing changes.
		if got := summary(h.apply(hostnameConfig(h, orig))); got != "hostname.h:create(adopt)" {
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

		// Removed: the names it had come back; the pretty name was never
		// touched.
		h.apply(h.graph(""))
		if running, static := hostNames(h); running != orig || static != origStatic {
			t.Fatalf("not restored: %q, %q; want %q, %q", running, static, orig, origStatic)
		}
		if got := hostnameOut(h, "hostnamectl --pretty"); got != "Tend E2E" {
			t.Fatalf("pretty name %q", got)
		}
	})
}

// Ansible's case of a missing /etc/hostname: removal removes it again and
// puts back the running name.
func TestHostnameAdoptedWithoutStaticName(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		_, static := hostNames(h)
		h.fixture("hostnamectl set-hostname --static ''", "hostnamectl set-hostname --static "+quote(static))
		if h.exists("/etc/hostname") {
			t.Fatal("hostnamed left /etc/hostname")
		}
		before, _ := hostNames(h)

		if got := summary(h.apply(hostnameConfig(h, "tend-e2e-one"))); got != "hostname.h:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantHostname(h, "tend-e2e-one")

		h.apply(h.graph(""))
		if h.exists("/etc/hostname") {
			t.Fatalf("/etc/hostname is back: %q", hostnameOut(h, "cat /etc/hostname"))
		}
		if running, _ := hostNames(h); running != before {
			t.Fatalf("running name %q, want %q", running, before)
		}
	})
}

func TestHostnameSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		orig, origStatic := hostNames(h)
		if got := summary(h.apply(hostnameConfig(h, "tend-e2e-one"))); got != "hostname.h:create(adopt)" {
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

		// The undo data outlived the reboot.
		h.apply(h.graph(""))
		if running, static := hostNames(h); running != orig || static != origStatic {
			t.Fatalf("not restored: %q, %q; want %q, %q", running, static, orig, origStatic)
		}
	})
}

// A failed create leaves the names as they were: in a container, which
// systemd does not run, and on a droplet whose hostnamed is masked.
func TestHostnameFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		failedCreateLeavesNothing(h, want)
	})
}

// systemd 239's hostnamed sets the running name before it writes
// /etc/hostname: when the file cannot be written, the failed create puts
// the running name back.
func TestHostnameFailedCreateOnAnImmutableFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v chattr").Run() != nil {
			t.Skip("no chattr")
		}
		hostsLine(h)
		h.fixture("chattr +i /etc/hostname", "chattr -i /etc/hostname")
		failedCreateLeavesNothing(h, regexp.MustCompile(`^hostname\.h: hostnamectl: exit status 1\n`))
	})
}

// failedCreateLeavesNothing applies a hostname that fails with an error
// that want matches, and checks that both names and /etc/hostname stay as
// they were, and that the next plan still adopts them.
func failedCreateLeavesNothing(h *host, want *regexp.Regexp) {
	h.t.Helper()
	running, static := hostNames(h)
	sum := hostnameOut(h, "sha256sum /etc/hostname")

	g := hostnameConfig(h, "tend-e2e-one")
	p := h.plan(g)
	if got := summary(p); got != "hostname.h:create(adopt)" {
		h.t.Fatalf("got %s", got)
	}
	_, err := h.target.Apply(context.Background(), g, p, nil)
	if err == nil || !want.MatchString(err.Error()) {
		h.t.Fatalf("err = %v, want %s", err, want)
	}
	h.t.Logf("failed as it should: %v", err)
	if r, s := hostNames(h); r != running || s != static || hostnameOut(h, "sha256sum /etc/hostname") != sum {
		h.t.Fatalf("changed: %q, %q; was %q, %q", r, s, running, static)
	}
	if got := summary(h.plan(g)); got != "hostname.h:create(adopt)" {
		h.t.Fatalf("after the failure: %s", got)
	}
}

// A host's own name, adopted: nothing runs, also where systemd does not.
func TestHostnameAdoptedAsIs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		running, static := hostNames(h)
		if strings.Trim(running, "0123456789") == "" {
			t.Skipf("the name %q reads as an address", running)
		}
		g := h.graph(`
hostname "h" {
  name = host.hostname
}`)
		if got := summary(h.apply(g)); got != "hostname.h:create(adopt)" {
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
// and sets the running name. The apply converges, and removal leaves the
// name systemd read.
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
			if summary(p) != "hostname.h:create(adopt)" || changes != (booted != "tend-e2e-one") || changes && old != booted {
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
			if got := hostnameOut(h, "hostnamectl --static"); got != booted {
				t.Fatalf("%q, removed: hostnamed's static name %q, want %q", content, got, booted)
			}
		}
	})
}

// Adopted from such a file: removal puts back the name systemd read, which
// hostnamectl takes.
func TestHostnameRestoresTheNameSystemdRead(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		handHostname(h, systemdVersion(h), "tend-e2e-one..", "tend-e2e-one")
		if got := summary(h.apply(hostnameConfig(h, "tend-e2e-hand"))); got != "hostname.h:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantHostname(h, "tend-e2e-hand")
		h.apply(h.graph(""))
		wantHostname(h, "tend-e2e-one")
		if got := hostnameOut(h, "hostnamectl --static"); got != "tend-e2e-one" {
			t.Fatalf("hostnamed's static name %q", got)
		}
	})
}

// Renames in a row, as a script or a retry loop makes them, never restart
// hostnamed: restarts count against its start limit, 5 starts in 10
// seconds, past which nothing can start it.
func TestHostnameRenamesInARow(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		orig, origStatic := hostNames(h)
		for i := range 8 {
			name := []string{"tend-e2e-one", "tend-e2e-hand"}[i%2]
			g := hostnameConfig(h, name)
			p := h.plan(g)
			if _, err := h.target.Apply(context.Background(), g, p, nil); err != nil {
				t.Fatalf("rename %d, to %s: %v\n%s", i+1, name, err, h.sh("systemctl status --no-pager systemd-hostnamed.service || true"))
			}
		}
		wantHostname(h, "tend-e2e-hand")
		h.apply(h.graph(""))
		if running, static := hostNames(h); running != orig || static != origStatic {
			t.Fatalf("not restored: %q, %q; want %q, %q", running, static, orig, origStatic)
		}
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

// A failed update leaves the names as they were: systemd 239's hostnamed
// sets the running name before it writes /etc/hostname, so tend puts it
// back. The next plan then shows no drift: tend's own change did not stay.
func TestHostnameFailedUpdateOnAnImmutableFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v chattr").Run() != nil {
			t.Skip("no chattr")
		}
		hostsLine(h)
		h.apply(hostnameConfig(h, "tend-e2e-one"))
		h.fixture("chattr +i /etc/hostname", "chattr -i /etc/hostname")
		// Writable again before the test's resources are removed.
		defer h.root("chattr -i /etc/hostname").Run()

		g := hostnameConfig(h, "tend-e2e-hand")
		p := h.plan(g)
		if got := summary(p); got != "hostname.h:update" {
			t.Fatalf("got %s", got)
		}
		_, err := h.target.Apply(context.Background(), g, p, nil)
		if err == nil || !regexp.MustCompile(`^hostname\.h: hostnamectl: exit status 1\n`).MatchString(err.Error()) {
			t.Fatalf("err = %v", err)
		}
		t.Logf("failed as it should: %v", err)
		wantHostname(h, "tend-e2e-one")
		again := h.plan(g)
		if got := summary(again); got != "hostname.h:update" || again.HasDrift() {
			t.Fatalf("after the failure: %s, drift on %q", got, hostnameDrift(again))
		}
	})
}

// Removal asks hostnamed for the running name it gives the host, not the
// one tend adopted: with a static name, hostnamed runs that one (239: unless
// it is a name for localhost), and 249 and later refuse a request for a
// running name such as "tend_e2e_hand", set by hand before tend adopted the
// host, even though they would not use it.
func TestHostnameRestoresTheNameHostnamedRuns(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		hostsLine(h)
		keepHostname(h)
		v := systemdVersion(h)
		_, static := hostNames(h)
		// 239 runs the transient name over a static name for localhost;
		// 248 and later run the static name whatever it is.
		overLocalhost := "localhost.localdomain"
		if v < 248 {
			overLocalhost = "tend-e2e-hand"
		}
		for _, tc := range []struct{ static, running, want string }{
			{static, "tend_e2e_hand", static},
			{"localhost.localdomain", "tend-e2e-hand", overLocalhost},
		} {
			handHostname(h, v, tc.static, tc.running)
			if got := summary(h.apply(hostnameConfig(h, "tend-e2e-one"))); got != "hostname.h:create(adopt)" {
				t.Fatalf("%q, %q: got %s", tc.static, tc.running, got)
			}
			h.apply(h.graph(""))
			if running, s := hostNames(h); running != tc.want || s != tc.static {
				t.Errorf("adopted %q, %q: removal left %q, %q; want %q, %q", tc.static, tc.running, running, s, tc.want, tc.static)
			}
		}
	})
}
