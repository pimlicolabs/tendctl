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

// keepLive puts back the live values of the keys at paths, in this order,
// once the test's resources are removed, which leaves them. It returns them.
func keepLive(h *host, paths ...string) []string {
	h.t.Helper()
	var values, undo []string
	for _, p := range paths {
		v := live(h, p)
		values = append(values, v)
		undo = append(undo, "echo "+quote(v)+" > /proc/sys/"+p)
	}
	h.fixture("true", strings.Join(undo, " && "))
	return values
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
		keepLive(h, "vm/swappiness")
		p := h.apply(sysctlConfig(h, "17"))
		if got := summary(p); got != "sysctl.s:create" {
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

		// Removed: the drop-in goes, the live value stays, and nothing has to
		// be decided.
		if got := summary(h.apply(h.graph(""))); got != "sysctl.s:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(swappinessDropIn) {
			t.Fatal("the drop-in is left")
		}
		wantLive(h, "vm/swappiness", "18")
	})
}

// A value set by hand and a file at the drop-in's path are changes the plan
// shows; removal deletes the drop-in, and leaves the other files.
func TestSysctlSetBefore(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		keepLive(h, "vm/swappiness")
		h.sh("echo 33 > /proc/sys/vm/swappiness")
		const earlier = "/etc/sysctl.d/60-tend-fixture.conf"
		h.fixture("echo 'vm.swappiness = 33' > "+earlier, "rm -f "+earlier)
		// Left at the drop-in's path, such as by a forgotten resource.
		h.fixture("echo vm.swappiness=33 > "+swappinessDropIn, "rm -f "+swappinessDropIn)

		p := h.apply(sysctlConfig(h, "17"))
		if got := summary(p); got != "sysctl.s:create" {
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
		if h.exists(swappinessDropIn) {
			t.Fatal("the drop-in is left")
		}
		if got := sysctlOut(h, "cat "+earlier); got != "vm.swappiness = 33\n" {
			t.Fatalf("%s: %q", earlier, got)
		}
		wantLive(h, "vm/swappiness", "17")
	})
}

// net.ipv4.ip_forward and net.ipv4.conf.all.forwarding are one kernel
// variable. Moving a sysctl from one key to the other keeps its value, and
// deletes the old key's drop-in.
func TestSysctlAliasKeyChange(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		// Writing ip_forward sets conf.all.accept_redirects to its opposite.
		orig := keepLive(h, "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects")[0]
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
		if got := summary(h.apply(cfg("net.ipv4.conf.all.forwarding"))); got != "sysctl.f:replace" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "net/ipv4/conf/all/forwarding", want)
		if h.exists("/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf") {
			t.Fatal("the old key's drop-in is left")
		}
		h.apply(h.graph(""))
		wantLive(h, "net/ipv4/ip_forward", want)
		if h.exists("/etc/sysctl.d/tend-00-net.ipv4.conf.all.forwarding.conf") {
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
		if got := summary(p); got != "sysctl.x:create" {
			t.Fatalf("got %s", got)
		}
		// A secret: the plan shows its digest.
		if want := (engine.FieldDiff{Attr: "value", Old: "", New: sysctlDigest("2001:0db8:0000:0000:0000:0000:0000:0001")}); !slices.Contains(p.Changes[0].Diff, want) {
			t.Fatalf("diff %+v", p.Changes[0].Diff)
		}
	})
}

// A stable_secret in the usual short form applies, and the next plan is
// empty: the kernel prints every digit of it. The interface is the test's
// own, as a stable_secret cannot be unset.
func TestSysctlStableSecretShortForm(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if !h.exists("/proc/sys/net/ipv6/conf/default/stable_secret") {
			t.Skip("no IPv6")
		}
		if h.root("test -d /sys/module/dummy").Run() != nil {
			// Adding the interface loads the module, which stays.
			h.fixture("true", "modprobe -r dummy")
		}
		h.fixture("ip link add tend0 type dummy", "ip link del tend0")
		cfg := func(value string) *graph.Graph {
			return h.graph(`
sysctl "x" {
  key   = "net.ipv6.conf.tend0.stable_secret"
  value = "` + value + `"
}`)
		}
		if got := summary(h.apply(cfg("2001:db8:1234::5678"))); got != "sysctl.x:create" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "net/ipv6/conf/tend0/stable_secret", "2001:0db8:1234:0000:0000:0000:0000:5678")
		sysctlNoChange(t, h.plan(cfg("2001:0db8:1234:0000:0000:0000:0000:5678")))
		if got := summary(h.apply(cfg("2001:db8:1:2:3:4:5:6"))); got != "sysctl.x:update" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "net/ipv6/conf/tend0/stable_secret", "2001:0db8:0001:0002:0003:0004:0005:0006")
	})
}

func TestSysctlMultiValue(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "net/ipv4/ip_local_port_range"
		const dropIn = "/etc/sysctl.d/tend-net.ipv4.ip_local_port_range.conf"
		keepLive(h, path)
		cfg := func(key string) *graph.Graph {
			return h.graph(`
sysctl "r" {
  key   = "` + key + `"
  value = "20000   40000"
}`)
		}
		if got := summary(h.apply(cfg("net.ipv4.ip_local_port_range"))); got != "sysctl.r:create" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, path, "20000\t40000")
		if got := sysctlOut(h, "cat "+dropIn); got != "net.ipv4.ip_local_port_range = 20000 40000\n" {
			t.Fatalf("drop-in %q", got)
		}
		sysctlNoChange(t, h.plan(cfg("net/ipv4/ip_local_port_range")))

		h.apply(h.graph(""))
		wantLive(h, path, "20000\t40000")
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
		if got := summary(h.apply(g)); got != "exec.iface:create sysctl.f:create" {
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

// A value the kernel refuses, or reads otherwise, fails the apply, a create
// or an update, with the drop-in and the live value as they were.
func TestSysctlRejectedValues(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		for _, tc := range []struct {
			key, path string
			from      string // the value an earlier apply set, "" for a create
			value     string
			want      string
		}{
			{"vm.mmap_rnd_bits", "vm/mmap_rnd_bits", "", "1024", `the kernel rejected "1024" for vm.mmap_rnd_bits`},
			{"vm.swappiness", "vm/swappiness", "", "010", `the kernel reads "010" for vm.swappiness as octal or hexadecimal: give the value as /proc/sys prints it, in decimal`},
			{"net.ipv4.ip_local_port_range", "net/ipv4/ip_local_port_range", "", "2000", `the kernel set net.ipv4.ip_local_port_range to "2000 `},
			{"net.ipv4.tcp_congestion_control", "net/ipv4/tcp_congestion_control", "", "tend_none", `the kernel rejected "tend_none" for net.ipv4.tcp_congestion_control`},
			{"test.invalid", "test/invalid", "", "1", "no key test.invalid (/proc/sys/test/invalid does not exist): check its name, or load the module that provides it first, with a kernel_module in depends_on"},
			{"vm.swappiness", "vm/swappiness", "17", "010", `the kernel reads "010" for vm.swappiness as octal or hexadecimal: give the value as /proc/sys prints it, in decimal`},
			{"net.ipv4.ip_local_port_range", "net/ipv4/ip_local_port_range", "20000 50000", "2000", `the kernel set net.ipv4.ip_local_port_range to "2000 50000", not "2000"`},
		} {
			cfg := func(value string) *graph.Graph {
				return h.graph(`
sysctl "x" {
  key   = "` + tc.key + `"
  value = "` + value + `"
}`)
			}
			dropIn, action := "", "create"
			if tc.from != "" {
				keepLive(h, tc.path)
				h.apply(cfg(tc.from))
				dropIn, action = tc.key+" = "+tc.from+"\n", "update"
			}
			before := ""
			if tc.key != "test.invalid" {
				before = live(h, tc.path)
			}
			g := cfg(tc.value)
			if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s of %s = %s: error %v, want %q", action, tc.key, tc.value, err, tc.want)
			}
			path := "/etc/sysctl.d/tend-" + tc.key + ".conf"
			if got := sysctlOut(h, "if test -e "+path+"; then cat "+path+"; fi"); got != dropIn {
				t.Fatalf("%s of %s: the drop-in holds %q, want %q", action, tc.key, got, dropIn)
			}
			if before != "" {
				wantLive(h, tc.path, before)
			}
			// Nothing recorded, and nothing changed on the host: the next
			// plan makes the same change again.
			if p := h.plan(g); summary(p) != "sysctl.x:"+action || p.HasDrift() {
				t.Fatalf("%s of %s: then %s, drift on %v", action, tc.key, summary(p), sysctlDrift(p))
			}
			h.apply(h.graph(""))
		}
	})
}

// A value in hexadecimal is refused before it is written. Written, it could
// not be undone: the kernel takes no 0 for vm.dirty_bytes, and sets
// vm.dirty_ratio to 0.
func TestSysctlHexadecimal(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if got := live(h, "vm/dirty_bytes"); got != "0" {
			t.Skipf("vm.dirty_bytes is %s", got)
		}
		ratio := keepLive(h, "vm/dirty_ratio")[0]
		err := sysctlApplyErr(h, h.graph(`
sysctl "x" {
  key   = "vm.dirty_bytes"
  value = "0x10000000"
}`))
		if want := `the kernel reads "0x10000000" for vm.dirty_bytes as octal or hexadecimal: give the value as /proc/sys prints it, in decimal`; err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("error %v, want %q", err, want)
		}
		wantLive(h, "vm/dirty_bytes", "0")
		wantLive(h, "vm/dirty_ratio", ratio)
	})
}

// Writing ip_forward sets conf.all.accept_redirects to its opposite: a
// sysctl the config has for it keeps its value, whichever comes first, also
// when it has nothing to change.
func TestSysctlKeepsOtherKeys(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const forward, redirects = "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects"
		keepLive(h, forward, redirects)
		sysctl := func(name, key, value string) string {
			return fmt.Sprintf("\nsysctl %q {\n  key   = %q\n  value = %q\n}\n", name, key, value)
		}
		forwarding := func(value string) string { return sysctl("forwarding", "net.ipv4.ip_forward", value) }
		noRedirects := sysctl("no_redirects", "net.ipv4.conf.all.accept_redirects", "0")
		for _, tc := range []struct {
			name string
			cfg  func(value string) string
		}{
			{"no_redirects first", func(v string) string { return noRedirects + forwarding(v) }},
			{"forwarding first", func(v string) string { return forwarding(v) + noRedirects }},
		} {
			// A host that forwards.
			h.sh("echo 0 > /proc/sys/" + forward + " && echo 1 > /proc/sys/" + forward)
			wantLive(h, redirects, "0")
			for _, value := range []string{"0", "1", "0"} {
				g := h.graph(tc.cfg(value))
				if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				if f, r := live(h, forward), live(h, redirects); f != value || r != "0" {
					t.Errorf("%s: with forwarding %s, ip_forward is %s and accept_redirects %s", tc.name, value, f, r)
				}
				if p := h.plan(g); !p.Empty() || p.HasDrift() {
					t.Errorf("%s: with forwarding %s, then %s, drift %+v", tc.name, value, summary(p), p.Drift)
				}
			}
			h.apply(h.graph(""))
		}
	})
}

// Two keys that are one variable, and two of which the kernel keeps one:
// the write of one is not undone for the other.
func TestSysctlTiedKeys(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if got := live(h, "vm/dirty_bytes"); got != "0" {
			t.Skipf("vm.dirty_bytes is %s", got)
		}
		keepLive(h, "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects", "vm/dirty_ratio")
		h.sh("echo 0 > /proc/sys/net/ipv4/ip_forward")
		h.apply(h.graph(`
sysctl "forward" {
  key   = "net.ipv4.ip_forward"
  value = "1"
}

sysctl "all" {
  key   = "net.ipv4.conf.all.forwarding"
  value = "1"
}

sysctl "bytes" {
  key   = "vm.dirty_bytes"
  value = "268435456"
}

sysctl "ratio" {
  key   = "vm.dirty_ratio"
  value = "0"
}`))
		wantLive(h, "net/ipv4/ip_forward", "1")
		wantLive(h, "vm/dirty_bytes", "268435456")
		wantLive(h, "vm/dirty_ratio", "0")
	})
}

// A drop-in sorting after tend's that sets the key to another value would
// win at boot: the apply fails, naming it, whatever form of the key it has
// that systemd-sysctl reads as this one.
func TestSysctlLaterFileWins(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		orig := keepLive(h, "vm/swappiness")[0]
		const later = "/etc/sysctl.d/zz-tend-fixture.conf"
		h.fixture("true", "rm -f "+later)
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
		if got := summary(h.apply(sysctlConfig(h, "17"))); got != "sysctl.s:create" {
			t.Fatalf("got %s", got)
		}
		wantLive(h, "vm/swappiness", "17")
	})
}

// sysctlConfigOf is a config with a sysctl for each "key = value".
func sysctlConfigOf(h *host, lines ...string) *graph.Graph {
	h.t.Helper()
	var src strings.Builder
	for i, line := range lines {
		key, value, _ := strings.Cut(line, " = ")
		fmt.Fprintf(&src, "sysctl \"k%d\" {\n  key   = %q\n  value = %q\n}\n", i, key, value)
	}
	return h.graph(src.String())
}

// bootSysctls gives the keys of the start, each "path = value", what the kernel
// starts with, and does what boot does.
func bootSysctls(h *host, start ...string) {
	h.t.Helper()
	for _, line := range start {
		path, value, _ := strings.Cut(line, " = ")
		h.sh("echo " + quote(value) + " > /proc/sys/" + path)
	}
	// Without the reset systemd refuses the sixth start in ten seconds.
	h.sh("systemctl reset-failed systemd-sysctl; systemctl restart systemd-sysctl")
}

// systemd-sysctl writes a key that two files give one value in the place of
// the first. One of someone else then comes before tend's drop-in for a key
// that changes this one, or before another file that does, and tend's drop-in
// does not count: the apply fails, naming the line, until it is gone.
func TestSysctlEarlierLineAtBoot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const early, between = "/etc/sysctl.d/60-tend-fixture.conf", "/etc/sysctl.d/70-tend-fixture.conf"
		h.fixture("true", "rm -f "+early+" "+between)
		keepLive(h, "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects", "net/ipv4/conf/lo/forwarding", "net/ipv6/conf/all/disable_ipv6", "net/ipv6/conf/lo/disable_ipv6")
		start := []string{"net/ipv4/ip_forward = 1", "net/ipv4/ip_forward = 0", "net/ipv6/conf/all/disable_ipv6 = 0"}
		for _, tc := range []struct {
			name            string
			config          []string
			early, between  string
			key, want, boot string // the path that a boot gives another value than the config
			by              string // what does so
		}{
			{"IPv6 off but on the loopback interface",
				[]string{"net.ipv6.conf.all.disable_ipv6 = 1", "net.ipv6.conf.lo.disable_ipv6 = 0"},
				"net.ipv6.conf.lo.disable_ipv6 = 0", "",
				"net/ipv6/conf/lo/disable_ipv6", "0", "1",
				`/etc/sysctl.d/tend-00-net.ipv6.conf.all.disable_ipv6.conf sets net.ipv6.conf.all.disable_ipv6 = "1"`},
			{"forwarding but on the loopback interface",
				[]string{"net.ipv4.conf.lo.forwarding = 0", "net.ipv4.ip_forward = 1"},
				"-net/ipv4/conf/lo/forwarding=0", "",
				"net/ipv4/conf/lo/forwarding", "0", "1",
				`/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf sets net.ipv4.ip_forward = "1"`},
			{"a file between that turns forwarding off",
				[]string{"net.ipv4.ip_forward = 1"},
				"net.ipv4.ip_forward = 1", "net.ipv4.conf.all.forwarding = 0",
				"net/ipv4/ip_forward", "1", "0",
				between + ` sets net.ipv4.conf.all.forwarding = "0"`},
		} {
			g := sysctlConfigOf(h, tc.config...)
			files := func() {
				h.sh("echo '" + tc.early + "' > " + early)
				if tc.between != "" {
					h.sh("echo '" + tc.between + "' > " + between)
				}
			}
			// That a boot does it.
			h.apply(g)
			files()
			bootSysctls(h, start...)
			if got := live(h, tc.key); got != tc.boot {
				t.Fatalf("%s: a boot makes %s %q, want %q", tc.name, tc.key, got, tc.boot)
			}
			h.sh("rm -f " + early + " " + between)
			h.apply(h.graph(""))

			files()
			key := strings.ReplaceAll(tc.key, "/", ".")
			want := fmt.Sprintf(`%s sets %s = %q as tend's drop-in does, so at boot the key is set there alone, before %s (which makes %s %q): remove that line from %s, or mask the file with a symlink to /dev/null at %s`,
				early, key, tc.want, tc.by, key, tc.boot, early, early)
			if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error %v, want %q", tc.name, err, want)
			}
			if got := sysctlOut(h, "ls /etc/sysctl.d | grep '^tend-' || true"); got != "" {
				t.Fatalf("%s: drop-ins were written: %s", tc.name, got)
			}
			if len(tc.config) == 2 {
				// Alone the key keeps its value. The sysctl that undoes it at
				// boot then fails, though this one has nothing to change.
				h.apply(sysctlConfigOf(h, key+" = "+tc.want))
				if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s, the second sysctl added: error %v, want %q", tc.name, err, want)
				}
			}

			h.sh("rm " + early)
			h.apply(g)
			bootSysctls(h, start...)
			if got := live(h, tc.key); got != tc.want {
				t.Fatalf("%s: without the line a boot makes %s %q, want %q", tc.name, tc.key, got, tc.want)
			}
			sysctlNoChange(t, h.plan(g))
			h.sh("rm -f " + between)
			h.apply(h.graph(""))
		}
	})
}

// A drop-in sorting after tend's that sets a key which changes the resource's,
// by its name or a glob, or that takes tend's line back, wins at boot too: the
// apply fails. So it does for the key itself where another sysctl of the config
// changes it.
func TestSysctlLaterRelatedKey(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const later = "/etc/sysctl.d/zz-tend-fixture.conf"
		h.fixture("true", "rm -f "+later)
		h.sh("modprobe nf_conntrack")
		keepLive(h, "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects", "net/ipv6/conf/all/disable_ipv6", "net/ipv6/conf/lo/disable_ipv6", "net/netfilter/nf_conntrack_max")
		if got := live(h, "vm/dirty_bytes"); got != "0" {
			t.Skipf("vm.dirty_bytes is %s", got)
		}
		keepLive(h, "vm/dirty_ratio")
		var version int
		if out := sysctlOut(h, "systemctl --version"); !strings.HasPrefix(out, "systemd ") {
			t.Fatalf("systemctl --version: %q", out)
		} else if _, err := fmt.Sscanf(out, "systemd %d", &version); err != nil {
			t.Fatal(err)
		}
		start := []string{"net/ipv4/ip_forward = 0", "vm/dirty_ratio = 20", "net/ipv6/conf/all/disable_ipv6 = 0", "net/netfilter/nf_conntrack_max = 65536"}
		const after = " and is applied after tend's drop-in at boot"
		for _, tc := range []struct {
			config         []string
			line           string
			key, want, got string // the path that a boot gives another value; "" when it does not
			err            string // what the line does, as the error says it
		}{
			{[]string{"net.ipv4.ip_forward = 1"}, "net.ipv4.conf.all.forwarding = 0", "net/ipv4/ip_forward", "1", "0",
				`sets net.ipv4.conf.all.forwarding = "0" (which makes net.ipv4.ip_forward "0")` + after},
			{[]string{"net.ipv4.ip_forward = 1"}, "net.ipv4.conf.*.forwarding = 0", "net/ipv4/ip_forward", "1", "0",
				`sets net.ipv4.conf.*.forwarding = "0" (which makes net.ipv4.ip_forward "0")` + after},
			{[]string{"net.ipv4.ip_forward = 1"}, "net.ipv4.conf.all.forwarding = 1", "net/ipv4/ip_forward", "1", "", ""},
			{[]string{"net.ipv4.ip_forward = 1"}, "-net.ipv4.ip_forward", "net/ipv4/ip_forward", "1", "0",
				"has the line -net.ipv4.ip_forward, which takes tend's drop-in out of what is applied at boot"},
			{[]string{"vm.dirty_bytes = 268435456"}, "vm.dirty_ratio = 15", "vm/dirty_bytes", "268435456", "0",
				`sets vm.dirty_ratio = "15" (which makes vm.dirty_bytes "0")` + after},
			{[]string{"vm.dirty_bytes = 268435456"}, "vm.dirty_ratio = 0", "vm/dirty_bytes", "268435456", "", ""},
			{[]string{"net.netfilter.nf_conntrack_max = 100000"}, "net.nf_conntrack_max = 70000", "net/netfilter/nf_conntrack_max", "100000", "70000",
				`sets net.nf_conntrack_max = "70000" (which makes net.netfilter.nf_conntrack_max "70000")` + after},
			{[]string{"net.ipv6.conf.lo.disable_ipv6 = 0", "net.ipv6.conf.all.disable_ipv6 = 1"}, "net.ipv6.conf.lo.disable_ipv6 = 1", "net/ipv6/conf/lo/disable_ipv6", "0", "1",
				`sets net.ipv6.conf.lo.disable_ipv6 = "1"` + after},
		} {
			if version < 245 {
				if strings.HasPrefix(tc.line, "-") {
					continue // it leaves the line out, and then fails
				}
				if strings.Contains(tc.line, "*") {
					tc.got = "" // it reads no globs
				}
			}
			g := sysctlConfigOf(h, tc.config...)
			h.apply(g)
			h.sh("echo '" + tc.line + "' > " + later)
			bootSysctls(h, start...)
			atBoot := tc.want
			if tc.got != "" {
				atBoot = tc.got
			}
			if got := live(h, tc.key); got != atBoot {
				t.Fatalf("%s with %s: a boot makes it %q, want %q", tc.config, tc.line, got, atBoot)
			}
			h.apply(h.graph(""))

			if tc.got == "" {
				h.apply(g)
				wantLive(h, tc.key, tc.want)
			} else {
				bootSysctls(h, start...) // as the file alone leaves it
				before := live(h, tc.key)
				want := later + " " + tc.err + ": remove that line, or mask the file with a symlink to /dev/null at " + later
				if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s with %s: error %v, want %q", tc.config, tc.line, err, want)
				}
				wantLive(h, tc.key, before)
				if got := sysctlOut(h, "ls /etc/sysctl.d | grep '^tend-' || true"); got != "" {
					t.Fatalf("%s with %s: a drop-in was written: %s", tc.config, tc.line, got)
				}
			}
			h.sh("rm " + later)
			h.apply(g)
			h.apply(h.graph(""))
		}
	})
}

// The drop-in of a sysctl that is replaced is still there when the new one is
// applied, and does not count. That of one that was forgotten stays on the host:
// it undoes another at boot as any file does.
func TestSysctlDropInOfAnother(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const forgotten = "/etc/sysctl.d/tend-vm.dirty_ratio.conf"
		h.fixture("true", "rm -f "+forgotten)
		keepLive(h, "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects")
		if got := live(h, "vm/dirty_bytes"); got != "0" {
			t.Skipf("vm.dirty_bytes is %s", got)
		}
		keepLive(h, "vm/dirty_ratio")

		h.apply(sysctlConfigOf(h, "net.ipv4.ip_forward = 0"))
		g := sysctlConfigOf(h, "net.ipv4.conf.all.forwarding = 1")
		if got := summary(h.apply(g)); got != "sysctl.k0:replace" {
			t.Fatalf("plan: %s", got)
		}
		bootSysctls(h, "net/ipv4/ip_forward = 0")
		wantLive(h, "net/ipv4/ip_forward", "1")
		h.apply(h.graph(""))

		h.apply(sysctlConfigOf(h, "vm.dirty_ratio = 15"))
		h.apply(h.graph(`
removed {
  from      = sysctl.k0
  on_remove = "forget"
}`))
		g = sysctlConfigOf(h, "vm.dirty_bytes = 268435456")
		const want = forgotten + ` sets vm.dirty_ratio = "15" (which makes vm.dirty_bytes "0") and is applied after tend's drop-in at boot: remove that line, or mask the file with a symlink to /dev/null at ` + forgotten
		if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q", err, want)
		}
		wantLive(h, "vm/dirty_bytes", "0")
		h.sh("rm " + forgotten)
		h.apply(g)
		bootSysctls(h, "vm/dirty_ratio = 20")
		wantLive(h, "vm/dirty_bytes", "268435456")
	})
}

// A drop-in that cannot be written fails the update, with the live value
// set: the next plan shows both, and the next apply converges.
func TestSysctlFailedUpdate(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v chattr").Run() != nil {
			t.Skip("no chattr")
		}
		keepLive(h, "vm/swappiness")
		h.apply(sysctlConfig(h, "17"))
		h.sh("chattr +i " + swappinessDropIn)
		// Before the host's cleanup, which removes the drop-in.
		t.Cleanup(func() { h.root("chattr -i " + swappinessDropIn).Run() })
		g := sysctlConfig(h, "19")
		if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "is immutable (chattr +i)") {
			t.Fatalf("error %v", err)
		}
		wantLive(h, "vm/swappiness", "19")
		if p := h.plan(g); !slices.Equal(sysctlDrift(p), []string{"value"}) || summary(p) != "sysctl.s:update" {
			t.Fatalf("plan %s, drift on %v", summary(p), sysctlDrift(p))
		}
		h.sh("chattr -i " + swappinessDropIn)
		h.apply(g)
		sysctlNoChange(t, h.plan(g))
	})
}

// enableUfw enables ufw, which it installs for the test where it is missing, or
// skips the test where ufw is in use. The values that its sysctl file sets come
// back after the test.
func enableUfw(h *host) {
	h.t.Helper()
	h.freshSSH = true
	if h.root("command -v ufw").Run() != nil {
		if h.family == "rhel" {
			if h.os.ID != "fedora" {
				h.install("epel-release")
			}
			kmModulesExtra(h)
			// Its ufw.conf says that it is enabled from the start.
			h.fixture("dnf install -y -q ufw >/dev/null && ufw --force disable", "dnf remove -y -q ufw >/dev/null; rm -rf /etc/ufw")
		} else {
			fwInstall(h)
		}
	}
	if status := sysctlOut(h, "ufw status"); !strings.Contains(status, "Status: inactive") {
		h.t.Skipf("ufw is not inactive; an active firewall is left alone: %s", status)
	}
	// The unit of a new ufw does not run. Started once ufw is enabled, it would find
	// the firewall on and apply nothing.
	h.fixture(`sed -n 's/^\([a-z][^=#]*\)=.*/\1/p' /etc/ufw/sysctl.conf | xargs sysctl -e > /var/tmp/tend-ufw-saved.conf && systemctl start ufw && ufw allow 22/tcp && ufw --force enable`,
		"ufw --force disable; ufw --force delete allow 22/tcp; sysctl -e -q -p /var/tmp/tend-ufw-saved.conf; rm -f /var/tmp/tend-ufw-saved.conf")
}

// ufw applies its sysctl file at each start while it is enabled, after
// tend's drop-in at boot.
func TestSysctlUfw(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const key = "net.ipv4.icmp_ignore_bogus_error_responses"
		const path = "net/ipv4/icmp_ignore_bogus_error_responses"
		const dropIn = "/etc/sysctl.d/tend-" + key + ".conf"
		enableUfw(h)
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
		if got := summary(h.apply(cfg("1"))); got != "sysctl.u:create" {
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
	})
}

// A glob in ufw's sysctl file sets each key it matches that the file does not
// name, where the sysctl that ufw runs applies globs: the apply fails, as it does
// for a line with the key. That of Ubuntu 22.04 and of EL8 ignores it, and so does
// the apply.
func TestSysctlUfwGlob(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file, saved = "/etc/ufw/sysctl.conf", "/var/tmp/tend-ufw-sysctl.conf"
		keepLive(h, "net/ipv4/ip_forward", "net/ipv4/conf/all/accept_redirects", "net/ipv4/conf/all/send_redirects")
		enableUfw(h)
		h.fixture("cp -p "+file+" "+saved, "mv "+saved+" "+file)
		globs := h.os.VersionID != "22.04" && !strings.HasPrefix(h.os.VersionID, "8.")
		// Without the reset systemd refuses the sixth start in ten seconds.
		const restart = "systemctl reset-failed ufw; systemctl restart ufw"
		for _, tc := range []struct {
			key, path string
			lines     []string
			err       string // what the glob does, as the error says it; "" for nothing
		}{
			{"net.ipv4.ip_forward", "net/ipv4/ip_forward", []string{"net/ipv4/conf/*/forwarding=0"},
				`net.ipv4.conf.*.forwarding = "0" (which makes net.ipv4.ip_forward "0")`},
			{"net.ipv4.conf.all.send_redirects", "net/ipv4/conf/all/send_redirects", []string{"net/ipv4/conf/al*/send_redirects=0"},
				`net.ipv4.conf.al*.send_redirects = "0"`},
			{"net.ipv4.ip_forward", "net/ipv4/ip_forward", []string{"net/ipv4/conf/*/forwarding=0", "net/ipv4/conf/all/forwarding=1"}, ""},
		} {
			if !globs {
				tc.err = ""
			}
			for _, line := range tc.lines {
				h.sh("echo '" + line + "' >> " + file)
			}
			h.sh("echo 1 > /proc/sys/" + tc.path + "; " + restart)
			undone := "1"
			if tc.err != "" {
				undone = "0"
			}
			if got := live(h, tc.path); got != undone {
				t.Fatalf("%s with %s: a start of ufw makes it %s, want %s", tc.key, tc.lines, got, undone)
			}

			g := sysctlConfigOf(h, tc.key+" = 1")
			if tc.err != "" {
				want := file + " sets " + tc.err + " and ufw applies it at each start, after tend's drop-in: remove that line there"
				if err := sysctlApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s with %s: error %v, want %q", tc.key, tc.lines, err, want)
				}
				wantLive(h, tc.path, "0")
				h.sh("cp -p " + saved + " " + file)
			}
			h.apply(g)
			h.sh(restart)
			sysctlNoChange(t, h.plan(g))
			h.apply(h.graph(""))
			h.sh("cp -p " + saved + " " + file)
		}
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
		keepLive(h, path)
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
	})
}

// A FIFO is never opened, which would block until a writer came: one at
// the drop-in's path fails the plan, naming it; one among the drop-ins holds
// nothing systemd-sysctl applies.
func TestSysctlFifo(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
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
		keepLive(h, "vm/swappiness")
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
			// EL8's kernel lets it be read, as the value last written.
			"vm.drop_caches": "vm.drop_caches is write-only: writing it triggers an action rather than setting a value; use an exec resource",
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
		kmModulesExtra(h)
		if h.root("test -d /sys/module/br_netfilter").Run() == nil {
			t.Skip("br_netfilter is loaded already")
		}
		// EL has no /etc/modules-load.d, and kernel_module leaves the one
		// it makes.
		kmDir(h, kmLoadDir)
		// The removal leaves it loaded.
		kmUnloadAfter(h, slices.DeleteFunc(kmModules(h, "br_netfilter"), func(m string) bool { return kmLive(h, m) }))
		keepLive(h, "vm/swappiness", "net/ipv4/ip_local_port_range")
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
		if got := sysctlOut(h, "ls /etc/sysctl.d | grep '^tend-' || true"); got != "" {
			t.Fatalf("drop-ins left: %s", got)
		}
	})
}

// At boot a key that makes the kernel set others is applied before a sysctl
// of the config for one of those, which keeps its value.
func TestSysctlOrderAtBoot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		keys := [][2]string{
			{"net/ipv4/ip_forward", "1"},
			{"net/ipv4/conf/all/accept_redirects", "1"},
			{"net/ipv4/conf/default/forwarding", "0"},
			{"net/ipv4/conf/lo/forwarding", "0"},
			{"net/ipv4/tcp_congestion_control", "cubic"},
			{"net/ipv4/tcp_allowed_congestion_control", "reno"},
			{"net/ipv6/conf/all/forwarding", "1"},
			{"net/ipv6/conf/default/forwarding", "0"},
			{"net/ipv6/conf/lo/forwarding", "0"},
		}
		// The allowed algorithms can name one whose module the reboot unloads.
		const cc = "/proc/sys/net/ipv4/tcp_"
		h.fixture("true", "cat "+cc+"available_congestion_control > "+cc+"allowed_congestion_control")
		var paths []string
		for _, k := range keys {
			if k[0] != "net/ipv4/tcp_allowed_congestion_control" {
				paths = append(paths, k[0])
			}
		}
		keepLive(h, paths...)
		if h.root("test -d /sys/module/dummy").Run() != nil {
			// Adding the interface loads the module, which stays.
			h.fixture("true", "modprobe -r dummy")
		}
		// Its name sorts before all and default.
		h.fixture("ip link add aatend type dummy", "ip link del aatend 2>/dev/null || true")
		cfg := func(keys [][2]string) *graph.Graph {
			var src strings.Builder
			for i, k := range keys {
				fmt.Fprintf(&src, "sysctl \"k%d\" {\n  key   = %q\n  value = %q\n}\n", i, k[0], k[1])
			}
			return h.graph(src.String())
		}
		check := func(when string, keys [][2]string) {
			t.Helper()
			for _, k := range keys {
				if got := live(h, k[0]); got != k[1] {
					t.Errorf("%s: %s is %q, want %q", when, k[0], got, k[1])
				}
			}
		}

		withInterface := append(slices.Clone(keys), [][2]string{
			{"net/ipv4/conf/aatend/forwarding", "0"},
			{"net/ipv6/conf/aatend/forwarding", "0"},
			{"net/ipv6/conf/aatend/addr_gen_mode", "0"},
			{"net/ipv6/conf/aatend/stable_secret", "2001:0db8:0000:0000:0000:0000:0000:0001"},
		}...)
		h.apply(cfg(withInterface))
		check("applied", withInterface)
		// What boot does, from what the kernel starts with.
		h.sh("echo 0 > /proc/sys/net/ipv4/ip_forward && echo 0 > /proc/sys/net/ipv6/conf/all/forwarding && systemctl restart systemd-sysctl")
		check("systemd-sysctl", withInterface)
		// A new interface of that name gets its keys from udev.
		h.sh("ip link del aatend && ip link add aatend type dummy && udevadm settle")
		check("udev", withInterface)

		g := cfg(keys)
		h.apply(g)
		h.reboot()
		check("rebooted", keys)
		sysctlNoChange(t, h.plan(g))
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
		keepLive(h, "vm/swappiness")
		h.fixture("cp -a /etc/sysctl.conf /var/tmp/tend-sysctl.conf.saved && echo 'vm.swappiness = 33' >> /etc/sysctl.conf",
			"mv /var/tmp/tend-sysctl.conf.saved /etc/sysctl.conf")
		g := sysctlConfig(h, "17")
		h.apply(g)
		h.reboot()
		wantLive(h, "vm/swappiness", "17")
		sysctlNoChange(t, h.plan(g))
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
		orig := keepLive(h, "vm/swappiness")[0]
		g := sysctlConfig(h, "17")
		h.apply(g)
		h.sh("systemctl restart tuned")
		wantLive(h, "vm/swappiness", "17")
		sysctlNoChange(t, h.plan(g))
		h.apply(h.graph(""))
		h.sh("echo " + orig + " > /proc/sys/vm/swappiness")

		h.fixture("cp -a /etc/sysctl.conf /var/tmp/tend-sysctl.conf.saved && echo 'vm.swappiness = 33' >> /etc/sysctl.conf",
			"mv /var/tmp/tend-sysctl.conf.saved /etc/sysctl.conf; systemctl restart tuned")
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
	})
}

// net.ipv4.tcp_fastopen_key is a secret, which the kernel lets root alone
// read: plans and state hold digests of it, and the drop-in is root's alone.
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
		if got := sysctlOut(h, "grep -rlF -- "+hostKey+" /var/lib/tend || true"); got != "" {
			t.Fatalf("files holding the host's key: %q", got)
		}

		h.sh("echo " + hostKey + " > /proc/sys/" + path)
		p = h.plan(cfg)
		if shown := fmt.Sprintf("%+v %+v", p.Changes, p.Drift); strings.Contains(shown, hostKey) || strings.Contains(shown, configKey) || !slices.Equal(sysctlDrift(p), []string{"value"}) {
			t.Fatalf("drift: %s", shown)
		}
		h.apply(cfg)

		h.apply(h.graph(""))
		wantLive(h, path, configKey)
		if h.exists(dropIn) {
			t.Fatal("the drop-in is left")
		}
	})
}
