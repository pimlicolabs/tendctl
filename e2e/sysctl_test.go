package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// sysctlConfig manages vm.swappiness, or nothing for "".
func sysctlConfig(h *host, value string) *graph.Graph {
	h.t.Helper()
	if value == "" {
		return h.graph("")
	}
	return h.graph(`
sysctl "s" {
  key   = "vm.swappiness"
  value = "` + value + `"
}`)
}

const swappinessDropIn = "/etc/sysctl.d/tend-vm.swappiness.conf"

// sysctlOut runs a shell command as root and returns its standard output:
// sudo's warnings go to standard error.
func sysctlOut(h *host, cmd string) string {
	h.t.Helper()
	out, err := h.root(cmd).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = ee.Stderr
		}
		h.t.Fatalf("%s: %v: %s", cmd, err, stderr)
	}
	return string(out)
}

// live reads a key's file in /proc/sys, as the kernel prints it, without
// the final newline.
func live(h *host, path string) string {
	h.t.Helper()
	return strings.TrimSuffix(sysctlOut(h, "cat /proc/sys/"+path), "\n")
}

// wantLive fails the test unless the key's file prints want.
func wantLive(h *host, path, want string) {
	h.t.Helper()
	if got := live(h, path); got != want {
		h.t.Fatalf("/proc/sys/%s is %q, want %q", path, got, want)
	}
}

// sysctlApplyErr plans and applies g, and returns the apply's error.
func sysctlApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// sysctlDrift lists the attributes a plan reports changed outside tend.
func sysctlDrift(p *engine.Plan) []string {
	var attrs []string
	for _, d := range p.Drift {
		for _, f := range d.Diff {
			attrs = append(attrs, f.Attr)
		}
	}
	slices.Sort(attrs)
	return attrs
}

// sysctlNoChange fails the test unless the plan is empty, with no drift.
func sysctlNoChange(t *testing.T, p *engine.Plan) {
	t.Helper()
	if !p.Empty() || p.HasDrift() {
		t.Fatalf("plan: %+v", p)
	}
}

// sysctlDigest is how plans show a secret key's value.
func sysctlDigest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// otherSwappiness is a value of vm.swappiness other than the live one.
func otherSwappiness(h *host) string {
	h.t.Helper()
	if live(h, "vm/swappiness") == "17" {
		return "18"
	}
	return "17"
}

func TestSysctlLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		orig := live(h, "vm/swappiness")
		p := h.apply(sysctlConfig(h, "17"))
		if got := summary(p); got != "sysctl.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "vm/swappiness", "17")
		if got := sysctlOut(h, "stat -c '%a %U %G' "+swappinessDropIn+" && cat "+swappinessDropIn); got != "644 root root\nvm.swappiness = 17\n" {
			t.Fatalf("drop-in: %q", got)
		}
		if h.selinux() {
			if got := sysctlOut(h, "restorecon -nv "+swappinessDropIn); got != "" {
				t.Fatalf("the drop-in's label: %s", got)
			}
		}

		// What boot does: systemd-sysctl applies the drop-in.
		h.sh("echo 33 > /proc/sys/vm/swappiness && systemctl restart systemd-sysctl")
		wantLive(h, "vm/swappiness", "17")

		g := sysctlConfig(h, "17")
		for _, tc := range []struct {
			change string
			drift  []string
		}{
			{"echo 33 > /proc/sys/vm/swappiness", []string{"value"}},
			{"echo 'vm.swappiness = 40' > " + swappinessDropIn, []string{"drop_in"}},
			{"rm " + swappinessDropIn, []string{"drop_in"}},
		} {
			h.sh(tc.change)
			p := h.plan(g)
			if got := sysctlDrift(p); !slices.Equal(got, tc.drift) || summary(p) != "sysctl.s:update" {
				t.Fatalf("%s: drift %q, plan %s", tc.change, got, summary(p))
			}
			h.apply(g)
			wantLive(h, "vm/swappiness", "17")
			if got := sysctlOut(h, "cat "+swappinessDropIn); got != "vm.swappiness = 17\n" {
				t.Fatalf("%s: drop-in %q", tc.change, got)
			}
		}

		// The same key in the slash form, and whitespace: nothing to do.
		sysctlNoChange(t, h.plan(h.graph(`
sysctl "s" {
  key   = "vm/swappiness"
  value = " 17 "
}`)))

		if got := summary(h.apply(sysctlConfig(h, "18"))); got != "sysctl.s:update" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "vm/swappiness", "18")
		if got := sysctlOut(h, "cat "+swappinessDropIn); got != "vm.swappiness = 18\n" {
			t.Fatalf("drop-in %q", got)
		}

		// Removed: the drop-in goes, the value before tend comes back.
		h.apply(h.graph(""))
		if h.exists(swappinessDropIn) {
			t.Fatal("the drop-in is left")
		}
		wantLive(h, "vm/swappiness", orig)
	})
}

func TestSysctlAdoptedIsRestored(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		orig := live(h, "vm/swappiness")
		h.fixture("echo 33 > /proc/sys/vm/swappiness", "echo "+orig+" > /proc/sys/vm/swappiness")
		const earlier = "/etc/sysctl.d/60-tend-fixture.conf"
		h.fixture("echo 'vm.swappiness = 33' > "+earlier, "rm -f "+earlier)
		// Left at the drop-in's path, such as by a forgotten resource.
		h.fixture("echo vm.swappiness=33 > "+swappinessDropIn, "rm -f "+swappinessDropIn)

		p := h.apply(sysctlConfig(h, "17"))
		if got := summary(p); got != "sysctl.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if want := []engine.FieldDiff{
			{Attr: "drop_in", Old: "vm.swappiness=33\n", New: "vm.swappiness = 17\n"},
			{Attr: "value", Old: "33", New: "17"},
		}; !reflect.DeepEqual(p.Changes[0].Diff, want) {
			t.Fatalf("diff %+v", p.Changes[0].Diff)
		}
		wantLive(h, "vm/swappiness", "17")
		// tend's drop-in sorts after 60-.
		h.sh("systemctl restart systemd-sysctl")
		wantLive(h, "vm/swappiness", "17")

		h.apply(h.graph(""))
		wantLive(h, "vm/swappiness", "33")
		if got := sysctlOut(h, "cat "+swappinessDropIn+" "+earlier); got != "vm.swappiness=33\nvm.swappiness = 33\n" {
			t.Fatalf("files: %q", got)
		}
		if got := sysctlOut(h, "ls -A /var/lib/tend/backups 2>/dev/null | grep -- '-tend-vm.swappiness.conf$' || true"); got != "" {
			t.Fatalf("backups left: %s", got)
		}
	})
}

// A file at the drop-in's path fights the sysctl, but each keeps its own
// backup of what was there: removing both puts back the original.
func TestSysctlFileAtDropIn(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		orig := live(h, "vm/swappiness")
		h.fixture("echo vm.swappiness=33 > "+swappinessDropIn, "rm -f "+swappinessDropIn)
		file := `
file "f" {
  path    = "` + swappinessDropIn + `"
  content = "vm.swappiness = 40\n"
  %s
}`
		g := h.graph(strings.Replace(file, "%s", "", 1) + `
sysctl "s" {
  key   = "vm.swappiness"
  value = "17"
}`)
		if got := summary(h.plan(g)); got != "file.f:create(adopt) sysctl.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// They fight: the next plan is not empty.
		if err := sysctlApplyErr(h, g); err != nil {
			t.Fatal(err)
		}
		wantLive(h, "vm/swappiness", "17")
		if err := sysctlApplyErr(h, h.graph("")); err != nil {
			// Forget the file, so the droplet's next tests can apply.
			h.apply(h.graph(strings.Replace(file, "%s", `lifecycle {
    on_remove = "forget"
  }`, 1)))
			h.apply(h.graph(""))
			t.Fatalf("removal: %v", err)
		}
		if got := sysctlOut(h, "cat "+swappinessDropIn); got != "vm.swappiness=33\n" {
			t.Fatalf("the drop-in's path holds %q", got)
		}
		wantLive(h, "vm/swappiness", orig)
	})
}

// net.ipv4.ip_forward and net.ipv4.conf.all.forwarding are one kernel
// variable. Moving a sysctl from one key to the other puts the old key back
// first, so the new one keeps its value and records the one from before
// tend.
func TestSysctlAliasKeyChange(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		orig, redirects := live(h, "net/ipv4/ip_forward"), live(h, "net/ipv4/conf/all/accept_redirects")
		// Writing ip_forward sets conf.all.accept_redirects to its opposite;
		// removal puts it back, and so does this, should the test fail.
		h.fixture("true", "echo "+redirects+" > /proc/sys/net/ipv4/conf/all/accept_redirects")
		want := "1"
		if orig == "1" {
			want = "0"
		}
		cfg := func(key string) *graph.Graph {
			return h.graph(`
sysctl "f" {
  key   = "` + key + `"
  value = "` + want + `"
}`)
		}
		h.apply(cfg("net.ipv4.ip_forward"))
		if got := summary(h.apply(cfg("net.ipv4.conf.all.forwarding"))); got != "sysctl.f:replace(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "net/ipv4/conf/all/forwarding", want)
		if h.exists("/etc/sysctl.d/tend-net.ipv4.ip_forward.conf") {
			t.Fatal("the old key's drop-in is left")
		}
		h.apply(h.graph(""))
		wantLive(h, "net/ipv4/ip_forward", orig)
		wantLive(h, "net/ipv4/conf/all/accept_redirects", redirects)
		if h.exists("/etc/sysctl.d/tend-net.ipv4.conf.all.forwarding.conf") {
			t.Fatal("the drop-in is left")
		}
	})
}

// A key without a value yet reads EIO, as an unset stable_secret does: it
// plans as empty.
func TestSysctlUnsetKey(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/proc/sys/net/ipv6/conf/default/stable_secret"
		if !h.exists(path) {
			t.Skip("no IPv6")
		}
		if out, err := h.root("cat " + path).Output(); err == nil {
			t.Skipf("stable_secret is set: %s", out)
		}
		// A plan alone: a stable_secret cannot be unset, and the default one
		// changes how every interface makes its addresses.
		p := h.plan(h.graph(`
sysctl "x" {
  key   = "net.ipv6.conf.default.stable_secret"
  value = "2001:db8::1"
}`))
		if got := summary(p); got != "sysctl.x:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// A secret: the plan shows its digest.
		if want := (engine.FieldDiff{Attr: "value", Old: "", New: sysctlDigest("2001:db8::1")}); !slices.Contains(p.Changes[0].Diff, want) {
			t.Fatalf("diff %+v", p.Changes[0].Diff)
		}
	})
}

func TestSysctlMultiValue(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "net/ipv4/ip_local_port_range"
		const dropIn = "/etc/sysctl.d/tend-net.ipv4.ip_local_port_range.conf"
		orig := live(h, path)
		cfg := func(key string) *graph.Graph {
			return h.graph(`
sysctl "r" {
  key   = "` + key + `"
  value = "20000   40000"
}`)
		}
		if got := summary(h.apply(cfg("net.ipv4.ip_local_port_range"))); got != "sysctl.r:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, path, "20000\t40000")
		if got := sysctlOut(h, "cat "+dropIn); got != "net.ipv4.ip_local_port_range = 20000 40000\n" {
			t.Fatalf("drop-in %q", got)
		}
		sysctlNoChange(t, h.plan(cfg("net/ipv4/ip_local_port_range")))

		h.apply(h.graph(""))
		wantLive(h, path, orig)
		if h.exists(dropIn) {
			t.Fatal("the drop-in is left")
		}
	})
}

// A key that exists once a resource the sysctl depends on has run: an
// interface whose name has a dot.
func TestSysctlKeyThatAppearsLater(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("test -d /sys/module/dummy").Run() != nil {
			// Adding the interface loads the module, which stays.
			h.fixture("true", "modprobe -r dummy")
		}
		const dropIn = "/etc/sysctl.d/tend-net.ipv4.conf.tend%1.forwarding.conf"
		g := h.graph(`
exec "iface" {
  command = "ip link add tend.1 type dummy"
  unless  = "ip link show tend.1"
  undo    = "ip link del tend.1"
}

sysctl "f" {
  key        = "net/ipv4/conf/tend.1/forwarding"
  value      = "1"
  depends_on = [exec.iface]
}`)
		p := h.plan(g)
		var diff []engine.FieldDiff
		for _, c := range p.Changes {
			if c.Address == "sysctl.f" {
				diff = c.Diff
			}
		}
		if want := (engine.FieldDiff{Attr: "value", Old: "", New: "1"}); !slices.Contains(diff, want) {
			t.Fatalf("diff %+v", diff)
		}
		if got := summary(h.apply(g)); got != "exec.iface:create sysctl.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "net/ipv4/conf/tend.1/forwarding", "1")
		if got := sysctlOut(h, "cat '"+dropIn+"'"); got != "net.ipv4.conf.tend/1.forwarding = 1\n" {
			t.Fatalf("drop-in %q", got)
		}

		// A new interface of that name gets the value from udev, which runs
		// systemd-sysctl for it.
		h.sh("ip link del tend.1 && ip link add tend.1 type dummy && udevadm settle")
		wantLive(h, "net/ipv4/conf/tend.1/forwarding", "1")
		sysctlNoChange(t, h.plan(g))

		h.apply(h.graph(""))
		if h.exists("'" + dropIn + "'") {
			t.Fatal("the drop-in is left")
		}
		if h.root("ip link show tend.1").Run() == nil {
			t.Fatal("the interface is left")
		}
	})
}

// A value the kernel refuses, or reads otherwise, fails the apply with
// nothing written and the live value as it was.
func TestSysctlRejectedValues(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		for _, tc := range []struct{ key, path, value, want string }{
			{"vm.mmap_rnd_bits", "vm/mmap_rnd_bits", "1024", `the kernel rejected "1024" for vm.mmap_rnd_bits`},
			{"vm.swappiness", "vm/swappiness", "010", `the kernel set vm.swappiness to "8", not "010": give the value as /proc/sys prints it, in decimal, with every field`},
			{"net.ipv4.ip_local_port_range", "net/ipv4/ip_local_port_range", "2000", `the kernel set net.ipv4.ip_local_port_range to "2000 `},
			{"test.invalid", "test/invalid", "1", "no key test.invalid (/proc/sys/test/invalid does not exist): check its name, or load the module that provides it first, with a kernel_module in depends_on"},
		} {
			before := ""
			if tc.key != "test.invalid" {
				before = live(h, tc.path)
			}
			dropIn := "/etc/sysctl.d/tend-" + tc.key + ".conf"
			g := h.graph(`
sysctl "x" {
  key   = "` + tc.key + `"
  value = "` + tc.value + `"
}`)
			if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s = %s: error %v, want %q", tc.key, tc.value, err, tc.want)
			}
			if h.exists(dropIn) {
				t.Fatalf("%s: a drop-in was written", tc.key)
			}
			if before != "" {
				wantLive(h, tc.path, before)
			}
			// Nothing recorded: the next plan creates it again.
			if got := summary(h.plan(g)); got != "sysctl.x:create(adopt)" {
				t.Fatalf("%s: then %s", tc.key, got)
			}
		}
	})
}

// A drop-in sorting after tend's that sets the key to another value would
// win at boot: the apply fails, naming it, whatever form of the key it has
// that systemd-sysctl reads as this one.
func TestSysctlLaterFileWins(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		orig := live(h, "vm/swappiness")
		const later = "/etc/sysctl.d/zz-tend-fixture.conf"
		h.fixture("true", "rm -f "+later+"; echo "+orig+" > /proc/sys/vm/swappiness")
		for _, line := range []string{"vm.swappiness = 33", "/vm/swappiness = 33", "vm//swappiness = 33", "vm..swappiness = 33"} {
			h.sh("echo '" + line + "' > " + later + " && echo " + orig + " > /proc/sys/vm/swappiness")
			// What boot does.
			h.sh("systemctl restart systemd-sysctl")
			wantLive(h, "vm/swappiness", "33")
			h.sh("echo " + orig + " > /proc/sys/vm/swappiness")
			err := sysctlApplyErr(h, sysctlConfig(h, "17"))
			if want := `/etc/sysctl.d/zz-tend-fixture.conf sets vm.swappiness = "33" and is applied after tend's drop-in at boot: remove that line, or mask the file with a symlink to /dev/null at /etc/sysctl.d/zz-tend-fixture.conf`; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error %v, want %q", line, err, want)
			}
			wantLive(h, "vm/swappiness", orig)
			if h.exists(swappinessDropIn) {
				t.Fatalf("%s: a drop-in was written", line)
			}
		}

		h.sh("echo 'vm.swappiness = 17' > " + later)
		if got := summary(h.apply(sysctlConfig(h, "17"))); got != "sysctl.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "vm/swappiness", "17")
		h.apply(h.graph(""))
		wantLive(h, "vm/swappiness", orig)
	})
}

// A drop-in that cannot be written fails the update, and the live value
// goes back with it: the next plan shows the same update, with no drift.
func TestSysctlFailedUpdate(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v chattr").Run() != nil {
			t.Skip("no chattr")
		}
		value := otherSwappiness(h)
		h.apply(sysctlConfig(h, value))
		h.sh("chattr +i " + swappinessDropIn)
		// Before the host's cleanup, which removes the drop-in.
		t.Cleanup(func() { h.root("chattr -i " + swappinessDropIn).Run() })
		g := sysctlConfig(h, "19")
		if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "is immutable (chattr +i)") {
			t.Fatalf("error %v", err)
		}
		wantLive(h, "vm/swappiness", value)
		if p := h.plan(g); p.HasDrift() || summary(p) != "sysctl.s:update" {
			t.Fatalf("plan %s, drift on %v", summary(p), sysctlDrift(p))
		}
		h.sh("chattr -i " + swappinessDropIn)
		h.apply(g)
		wantLive(h, "vm/swappiness", "19")
	})
}

// ufw applies its sysctl file at each start while it is enabled, after
// tend's drop-in at boot.
func TestSysctlUfw(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v ufw").Run() != nil {
			t.Skip("no ufw")
		}
		if status := sysctlOut(h, "ufw status"); !strings.Contains(status, "Status: inactive") {
			t.Skipf("ufw is not inactive; an active firewall is left alone: %s", status)
		}
		const key = "net.ipv4.icmp_ignore_bogus_error_responses"
		const path = "net/ipv4/icmp_ignore_bogus_error_responses"
		const dropIn = "/etc/sysctl.d/tend-" + key + ".conf"
		orig := live(h, path)
		// The values ufw's file sets come back afterwards.
		h.fixture(`sed -n 's/^\([a-z][^=#]*\)=.*/\1/p' /etc/ufw/sysctl.conf | xargs sysctl -e > /var/tmp/tend-ufw-saved.conf && ufw allow 22/tcp && ufw --force enable`,
			"ufw --force disable; ufw --force delete allow 22/tcp; sysctl -e -q -p /var/tmp/tend-ufw-saved.conf; rm -f /var/tmp/tend-ufw-saved.conf")
		cfg := func(value string) *graph.Graph {
			return h.graph(`
sysctl "u" {
  key   = "` + key + `"
  value = "` + value + `"
}`)
		}
		before := live(h, path)
		err := sysctlApplyErr(h, cfg("0"))
		if want := `/etc/ufw/sysctl.conf sets net.ipv4.icmp_ignore_bogus_error_responses = "1" and ufw applies it at each start, after tend's drop-in: remove that line there`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q", err, want)
		}
		wantLive(h, path, before)
		if h.exists(dropIn) {
			t.Fatal("a drop-in was written")
		}

		// ufw's own value passes, and stays when ufw starts again.
		if got := summary(h.apply(cfg("1"))); got != "sysctl.u:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("systemctl restart ufw")
		sysctlNoChange(t, h.plan(cfg("1")))

		h.sh("ufw --force disable")
		if got := summary(h.apply(cfg("0"))); got != "sysctl.u:update" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, path, "0")

		h.apply(h.graph(""))
		if h.exists(dropIn) {
			t.Fatal("the drop-in is left")
		}
		wantLive(h, path, orig)
	})
}

// ufw removed but not purged keeps /etc/ufw/ufw.conf, ENABLED=yes
// included, and its sysctl file, but nothing applies that file any more.
func TestSysctlUfwRemoved(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.family != "debian" || h.root("command -v ufw").Run() != nil {
			t.Skip("no ufw")
		}
		if status := sysctlOut(h, "ufw status"); !strings.Contains(status, "Status: inactive") {
			t.Skipf("ufw is not inactive; an active firewall is left alone: %s", status)
		}
		const path = "net/ipv4/conf/all/log_martians"
		orig := live(h, path)
		h.fixture(`sed -n 's/^\([a-z][^=#]*\)=.*/\1/p' /etc/ufw/sysctl.conf | xargs sysctl -e > /var/tmp/tend-ufw-saved.conf && ufw allow 22/tcp && ufw --force enable && DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 remove -y -q ufw >/dev/null`,
			"DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 install -y -q ufw >/dev/null; ufw --force disable; ufw --force delete allow 22/tcp; sysctl -e -q -p /var/tmp/tend-ufw-saved.conf; rm -f /var/tmp/tend-ufw-saved.conf")
		// The file sets the key to 0: an enabled ufw would refuse 1.
		if got := sysctlOut(h, "grep ^ENABLED= /etc/ufw/ufw.conf; grep -c '^net/ipv4/conf/all/log_martians=0$' /etc/ufw/sysctl.conf"); got != "ENABLED=yes\n1\n" {
			t.Fatalf("after apt-get remove ufw: %q", got)
		}
		h.apply(h.graph(`
sysctl "m" {
  key   = "net.ipv4.conf.all.log_martians"
  value = "1"
}`))
		wantLive(h, path, "1")
		h.apply(h.graph(""))
		wantLive(h, path, orig)
	})
}

// A FIFO is never opened, which would block until a writer came: one at
// the drop-in's path fails the plan, naming it; one among the drop-ins holds
// nothing systemd-sysctl applies.
func TestSysctlFifo(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		within := func(what string, f func() error) error {
			t.Helper()
			done := make(chan error, 1)
			go func() { done <- f() }()
			select {
			case err := <-done:
				return err
			case <-time.After(45 * time.Second):
				t.Fatalf("%s: no answer in 45 s", what)
				return nil
			}
		}
		h.fixture("mkdir -p /etc/sysctl.d && mkfifo "+swappinessDropIn, "rm -f "+swappinessDropIn)
		g := sysctlConfig(h, otherSwappiness(h))
		err := within("the plan", func() error {
			_, err := h.target.Plan(context.Background(), g)
			return err
		})
		if want := swappinessDropIn + " is a FIFO; tend replaces only a file or a link"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q", err, want)
		}
		h.sh("rm " + swappinessDropIn)

		const fifo = "/etc/sysctl.d/zz-tend-fifo.conf"
		h.fixture("mkfifo "+fifo, "rm -f "+fifo)
		value := otherSwappiness(h)
		g = sysctlConfig(h, value)
		p := h.plan(g)
		err = within("the apply", func() error {
			_, err := h.target.Apply(context.Background(), g, p, nil)
			return err
		})
		if !h.shared {
			if want := "/proc/sys is read-only here"; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v, want %q", err, want)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		wantLive(h, "vm/swappiness", value)
	})
}

// Keys that hold no value fail the plan; a container cannot set any.
func TestSysctlPlanChecks(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		checks := map[string]string{
			"kernel.random.boot_id": "kernel.random.boot_id is read-only",
			"net.ipv4.route.flush":  "net.ipv4.route.flush is write-only: writing it triggers an action rather than setting a value; use an exec resource",
			"net.ipv4.conf":         "net.ipv4.conf is a directory of keys",
		}
		// Write-only where the kernel gives it mode 0200; EL8's kernel gives
		// it 0644, and it then reads as the value last written.
		if mode := sysctlOut(h, "stat -c %a /proc/sys/vm/drop_caches"); mode == "200\n" {
			checks["vm.drop_caches"] = "vm.drop_caches is write-only: writing it triggers an action rather than setting a value; use an exec resource"
		} else {
			t.Logf("vm.drop_caches has mode %s", mode)
		}
		for key, want := range checks {
			g := h.graph(`
sysctl "x" {
  key   = "` + key + `"
  value = "1"
}`)
			if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error %v, want %q", key, err, want)
			}
		}

		// One key in both forms.
		g := h.graph(`
sysctl "a" {
  key   = "net.ipv4.conf.tend/1.forwarding"
  value = "1"
}

sysctl "b" {
  key   = "net/ipv4/conf/tend.1/forwarding"
  value = "1"
}`)
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), `sysctl.a and sysctl.b both manage sysctl "net.ipv4.conf.tend/1.forwarding": keep one`) {
			t.Fatalf("two sysctls on one key: %v", err)
		}

		if h.shared {
			return
		}
		before := live(h, "vm/swappiness")
		err := sysctlApplyErr(h, sysctlConfig(h, otherSwappiness(h)))
		if want := "/proc/sys is read-only here: a container cannot set kernel parameters"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q", err, want)
		}
		wantLive(h, "vm/swappiness", before)
		if h.exists(swappinessDropIn) {
			t.Fatal("a drop-in was written")
		}
	})
}

// The drop-ins set the keys at boot, a module's key included once
// systemd-modules-load has loaded it.
func TestSysctlSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		// Fedora 45 and EL9 have it in kernel-modules-core, EL8 in
		// kernel-core; AlmaLinux 10 in kernel-modules-extra.
		if h.family == "rhel" && h.root("modprobe -n br_netfilter").Run() != nil {
			h.install("kernel-modules-$(uname -r)", "kernel-modules-extra-$(uname -r)")
		}
		if h.root("test -d /sys/module/br_netfilter").Run() == nil {
			t.Skip("br_netfilter is loaded already")
		}
		// EL has no /etc/modules-load.d, and kernel_module leaves the one
		// it makes.
		kmDir(h, kmLoadDir)
		// Removal unloads br_netfilter alone; the modules modprobe loaded
		// for it go afterwards.
		var deps []string
		for _, m := range kmModules(h, "br_netfilter")[1:] {
			if !kmLive(h, m) {
				deps = append(deps, m)
			}
		}
		if len(deps) > 0 {
			h.fixture("true", "for m in "+strings.Join(deps, " ")+"; do if [ -e /sys/module/$m/initstate ]; then rmmod $m || exit 1; fi; done")
		}
		swappiness, ports := live(h, "vm/swappiness"), live(h, "net/ipv4/ip_local_port_range")
		g := h.graph(`
kernel_module "br_netfilter" {
  name = "br_netfilter"
}

sysctl "swappiness" {
  key   = "vm.swappiness"
  value = "17"
}

sysctl "ports" {
  key   = "net.ipv4.ip_local_port_range"
  value = "20000 40000"
}

sysctl "bridge" {
  key        = "net.bridge.bridge-nf-call-iptables"
  value      = "0"
  depends_on = [kernel_module.br_netfilter]
}`)
		h.apply(g)

		h.reboot()
		wantLive(h, "vm/swappiness", "17")
		wantLive(h, "net/ipv4/ip_local_port_range", "20000\t40000")
		wantLive(h, "net/bridge/bridge-nf-call-iptables", "0")
		sysctlNoChange(t, h.plan(g))

		h.apply(h.graph(""))
		wantLive(h, "vm/swappiness", swappiness)
		wantLive(h, "net/ipv4/ip_local_port_range", ports)
		if got := sysctlOut(h, "ls /etc/sysctl.d | grep '^tend-' || true"); got != "" {
			t.Fatalf("drop-ins left: %s", got)
		}
		if h.exists("/sys/module/br_netfilter") {
			t.Fatal("br_netfilter is still loaded")
		}
	})
}

// /etc/sysctl.conf, read at boot through 99-sysctl.conf, sorts before
// tend's drop-in: tend's value wins at boot. Where tuned is installed, it
// applies the file again after the drop-in: TestSysctlTuned.
func TestSysctlSysctlConfAtBoot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("test -f /etc/sysctl.conf").Run() != nil {
			t.Skip("no /etc/sysctl.conf")
		}
		if h.exists("/usr/sbin/tuned") {
			t.Skip("tuned is installed")
		}
		orig := live(h, "vm/swappiness")
		h.fixture("cp -a /etc/sysctl.conf /var/tmp/tend-sysctl.conf.saved && echo 'vm.swappiness = 33' >> /etc/sysctl.conf",
			"mv /var/tmp/tend-sysctl.conf.saved /etc/sysctl.conf; echo "+orig+" > /proc/sys/vm/swappiness")
		g := sysctlConfig(h, "17")
		h.apply(g)
		h.reboot()
		wantLive(h, "vm/swappiness", "17")
		sysctlNoChange(t, h.plan(g))
		h.apply(h.graph(""))
		wantLive(h, "vm/swappiness", orig)
	})
}

// tuned, at each start, boot included, applies its profile, then the
// drop-ins of /run/sysctl.d and /etc/sysctl.d, then /etc/sysctl.conf: the
// drop-in beats the profile, and /etc/sysctl.conf beats the drop-in, so
// the apply fails when it sets the key to another value.
func TestSysctlTuned(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("systemctl is-active -q tuned").Run() != nil {
			t.Skip("tuned is not running")
		}
		t.Logf("tuned: %s", sysctlOut(h, "tuned-adm active; grep -H '^reapply_sysctl' /etc/tuned/tuned-main.conf; true"))
		orig := live(h, "vm/swappiness")
		g := sysctlConfig(h, "17")
		h.apply(g)
		h.sh("systemctl restart tuned")
		wantLive(h, "vm/swappiness", "17")
		sysctlNoChange(t, h.plan(g))
		h.apply(h.graph(""))
		wantLive(h, "vm/swappiness", orig)

		h.fixture("cp -a /etc/sysctl.conf /var/tmp/tend-sysctl.conf.saved && echo 'vm.swappiness = 33' >> /etc/sysctl.conf",
			"mv /var/tmp/tend-sysctl.conf.saved /etc/sysctl.conf; systemctl restart tuned; echo "+orig+" > /proc/sys/vm/swappiness")
		err := sysctlApplyErr(h, g)
		if want := `/etc/sysctl.conf sets vm.swappiness = "33" and tuned applies it at each start, after tend's drop-in: remove that line there`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q", err, want)
		}
		wantLive(h, "vm/swappiness", orig)
		if h.exists(swappinessDropIn) {
			t.Fatal("a drop-in was written")
		}

		// The same value passes, and holds when tuned starts again.
		h.sh("sed -i 's/^vm.swappiness = 33$/vm.swappiness = 17/' /etc/sysctl.conf")
		h.apply(g)
		h.sh("systemctl restart tuned")
		wantLive(h, "vm/swappiness", "17")
		sysctlNoChange(t, h.plan(g))
		h.apply(h.graph(""))
		wantLive(h, "vm/swappiness", orig)
	})
}

// vm.dirty_bytes and vm.dirty_ratio, and the background pair: the kernel
// keeps one of each pair in force, writing one zeroes the other, and
// refuses 0 for the bytes. Removal gives back the ratio in force before
// tend, and a key change moves between the two.
func TestSysctlDirtyBytes(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if live(h, "vm/dirty_bytes") != "0" || live(h, "vm/dirty_background_bytes") != "0" {
			t.Skip("dirty bytes in force")
		}
		ratio, bg := live(h, "vm/dirty_ratio"), live(h, "vm/dirty_background_ratio")
		h.fixture("true", "echo "+ratio+" > /proc/sys/vm/dirty_ratio; echo "+bg+" > /proc/sys/vm/dirty_background_ratio")
		cfg := func(key, value string) *graph.Graph {
			return h.graph(`
sysctl "d" {
  key   = "` + key + `"
  value = "` + value + `"
}`)
		}
		for _, tc := range []struct{ bytes, ratio, value, before string }{
			{"vm/dirty_bytes", "vm/dirty_ratio", "67108864", ratio},
			{"vm/dirty_background_bytes", "vm/dirty_background_ratio", "33554432", bg},
		} {
			key := strings.ReplaceAll(tc.bytes, "/", ".")
			h.apply(cfg(key, tc.value))
			wantLive(h, tc.bytes, tc.value)
			wantLive(h, tc.ratio, "0")
			h.apply(h.graph(""))
			wantLive(h, tc.bytes, "0")
			wantLive(h, tc.ratio, tc.before)
		}

		h.apply(cfg("vm.dirty_bytes", "67108864"))
		if got := summary(h.apply(cfg("vm.dirty_ratio", "10"))); got != "sysctl.d:replace(adopt)" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "vm/dirty_ratio", "10")
		wantLive(h, "vm/dirty_bytes", "0")
		h.apply(h.graph(""))
		wantLive(h, "vm/dirty_ratio", ratio)
		wantLive(h, "vm/dirty_bytes", "0")
	})
}

// vm.overcommit_kbytes and vm.overcommit_ratio: writing one zeroes the
// other. Removal gives back the ratio.
func TestSysctlOvercommitKbytes(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if live(h, "vm/overcommit_kbytes") != "0" {
			t.Skip("overcommit_kbytes in force")
		}
		ratio := live(h, "vm/overcommit_ratio")
		h.fixture("true", "echo "+ratio+" > /proc/sys/vm/overcommit_ratio")
		h.apply(h.graph(`
sysctl "o" {
  key   = "vm.overcommit_kbytes"
  value = "1048576"
}`))
		wantLive(h, "vm/overcommit_kbytes", "1048576")
		wantLive(h, "vm/overcommit_ratio", "0")
		h.apply(h.graph(""))
		wantLive(h, "vm/overcommit_kbytes", "0")
		wantLive(h, "vm/overcommit_ratio", ratio)
	})
}

// Writing net.ipv4.ip_forward sets conf.all.accept_redirects to its
// opposite and every interface's forwarding to it. Removal gives back what
// they were: redirects kept off on a hardened host, and an interface that
// forwarded alone forwarding again.
func TestSysctlForwardingCoupled(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if live(h, "net/ipv4/ip_forward") != "0" {
			t.Skip("forwarding is on")
		}
		if h.root("test -d /sys/module/dummy").Run() != nil {
			// Adding the interface loads the module, which stays.
			h.fixture("true", "modprobe -r dummy")
		}
		redirects, dflt := live(h, "net/ipv4/conf/all/accept_redirects"), live(h, "net/ipv4/conf/default/forwarding")
		h.fixture("echo 0 > /proc/sys/net/ipv4/conf/all/accept_redirects && ip link add tend.2 type dummy && udevadm settle && echo 1 > /proc/sys/net/ipv4/conf/tend.2/forwarding",
			"ip link del tend.2; echo "+redirects+" > /proc/sys/net/ipv4/conf/all/accept_redirects; echo "+dflt+" > /proc/sys/net/ipv4/conf/default/forwarding")
		lo := live(h, "net/ipv4/conf/lo/forwarding")
		h.apply(h.graph(`
sysctl "f" {
  key   = "net.ipv4.ip_forward"
  value = "1"
}`))
		wantLive(h, "net/ipv4/conf/lo/forwarding", "1")
		wantLive(h, "net/ipv4/conf/all/accept_redirects", "0")
		h.apply(h.graph(""))
		wantLive(h, "net/ipv4/ip_forward", "0")
		wantLive(h, "net/ipv4/conf/all/accept_redirects", "0")
		wantLive(h, "net/ipv4/conf/default/forwarding", dflt)
		wantLive(h, "net/ipv4/conf/lo/forwarding", lo)
		wantLive(h, "net/ipv4/conf/tend.2/forwarding", "1")
	})
}

// net.ipv4.tcp_fastopen_key is a secret, which the kernel lets root alone
// read: plans and state hold digests of it, the drop-in is root's alone,
// and the host's own key goes to a backup, not to state.
func TestSysctlSecretKey(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "net/ipv4/tcp_fastopen_key"
		const dropIn = "/etc/sysctl.d/tend-net.ipv4.tcp_fastopen_key.conf"
		if !h.exists("/proc/sys/" + path) {
			t.Skip("no tcp_fastopen_key")
		}
		const noKey = "00000000-00000000-00000000-00000000"
		const hostKey, configKey = "0badc0de-11111111-22222222-33333333", "44444444-55555555-66666666-77777777"
		orig := live(h, path)
		// No key cannot be written back: a random one stands in, as the kernel
		// would make.
		undo := "echo " + orig + " > /proc/sys/" + path
		if orig == noKey {
			undo = `printf '%08x-%08x-%08x-%08x\n' $(od -An -N16 -tu4 /dev/urandom) > /proc/sys/` + path
		}
		cfg := h.graph(`
sysctl "k" {
  key   = "net.ipv4.tcp_fastopen_key"
  value = "` + configKey + `"
}`)
		if orig == noKey {
			h.apply(cfg)
			h.apply(h.graph(""))
			if got := live(h, path); got == noKey || got == configKey {
				t.Fatalf("after removal the key is %s", got)
			}
		}

		h.fixture("echo "+hostKey+" > /proc/sys/"+path, undo)
		p := h.plan(cfg)
		if shown := fmt.Sprintf("%+v", p.Changes); strings.Contains(shown, hostKey) || strings.Contains(shown, configKey) {
			t.Fatalf("the plan shows a key: %s", shown)
		}
		if want := (engine.FieldDiff{Attr: "value", Old: sysctlDigest(hostKey), New: sysctlDigest(configKey)}); !slices.Contains(p.Changes[0].Diff, want) {
			t.Fatalf("diff %+v", p.Changes[0].Diff)
		}
		h.apply(cfg)
		wantLive(h, path, configKey)
		if got := sysctlOut(h, "stat -c '%a %U %G' "+dropIn); got != "600 root root\n" {
			t.Fatalf("drop-in: %q", got)
		}
		// The host's key is in its backup alone.
		if got := sysctlOut(h, "grep -rlF -- "+hostKey+" /var/lib/tend || true"); strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "/var/lib/tend/backups/") {
			t.Fatalf("files holding the host's key: %q", got)
		}

		h.sh("echo " + hostKey + " > /proc/sys/" + path)
		p = h.plan(cfg)
		if shown := fmt.Sprintf("%+v %+v", p.Changes, p.Drift); strings.Contains(shown, hostKey) || strings.Contains(shown, configKey) || !slices.Equal(sysctlDrift(p), []string{"value"}) {
			t.Fatalf("drift: %s", shown)
		}
		h.apply(cfg)

		h.apply(h.graph(""))
		wantLive(h, path, hostKey)
		if h.exists(dropIn) {
			t.Fatal("the drop-in is left")
		}
		if got := sysctlOut(h, "grep -rlF -- "+hostKey+" /var/lib/tend || true"); got != "" {
			t.Fatalf("files holding the host's key: %q", got)
		}
	})
}
