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

// Containers share the developer's kernel, cannot load modules, and lack
// kmod: every kernel_module test needs a droplet.

const (
	kmLoadDir  = "/etc/modules-load.d"
	kmProbeDir = "/etc/modprobe.d"
)

func kmLoadPath(name string) string  { return kmLoadDir + "/tend-" + name + ".conf" }
func kmProbePath(name string) string { return kmProbeDir + "/tend-" + name + ".conf" }

// kmSkipLoaded skips the test when a module it loads or unloads, or one
// they need, is loaded already: the droplet's own modules are not the
// test's to change, and kmLoad's undo unloads them all.
func kmSkipLoaded(t *testing.T, h *host, mods ...string) {
	t.Helper()
	for _, mod := range mods {
		for _, m := range kmModules(h, mod) {
			if kmLive(h, m) {
				t.Skipf("%s is loaded already", m)
			}
		}
	}
}

// kmModules is mod and the modules it needs, recursively, each before the
// modules it needs: the order rmmod unloads them in.
func kmModules(h *host, mod string) []string {
	h.t.Helper()
	var order []string
	seen := map[string]bool{}
	var visit func(m string)
	visit = func(m string) {
		if seen[m] {
			return
		}
		seen[m] = true
		for d := range strings.SplitSeq(strings.TrimSpace(h.sh("modinfo -F depends "+m)), ",") {
			if d != "" {
				visit(strings.ReplaceAll(d, "-", "_"))
			}
		}
		order = append(order, m)
	}
	visit(mod)
	slices.Reverse(order)
	return order
}

// kmLoad loads a module, as a fixture. The undo unloads it and the modules
// it needs, those still loaded: modprobe -r unloads only the modules it
// needs directly (kmod 31: stp and llc stay after modprobe -r 8021q).
// Register kmSkipLoaded on it first.
func kmLoad(h *host, mod string) {
	h.t.Helper()
	h.fixture("modprobe "+mod, "for m in "+strings.Join(kmModules(h, mod), " ")+"; do if [ -e /sys/module/$m/initstate ]; then rmmod $m || exit 1; fi; done")
}

// kmLive reports whether the kernel lists the module as loaded.
func kmLive(h *host, mod string) bool {
	out, err := h.root("cat /sys/module/" + mod + "/initstate").Output()
	return err == nil && strings.TrimSpace(string(out)) == "live"
}

// kmDir makes a directory the test writes fixtures in, when the image
// lacks it (EL has no /etc/modules-load.d), and removes it afterwards.
// Register it before the fixtures in it.
func kmDir(h *host, dir string) {
	h.t.Helper()
	if !h.exists(dir) {
		h.fixture("mkdir "+dir, "rmdir "+dir)
	}
}

// kmIs fails the test unless the file on the host holds content, or, for
// "", does not exist.
func kmIs(h *host, path, content string) {
	h.t.Helper()
	if content == "" {
		if h.exists(path) {
			h.t.Fatalf("%s exists: %q", path, h.sh("cat "+path))
		}
		return
	}
	if got := h.sh("cat " + path); got != content {
		h.t.Fatalf("%s holds %q, want %q", path, got, content)
	}
}

// kmApplyErr plans and applies g, and returns the apply's error.
func kmApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// kmDrift is the plan's drift on addr: "gone", or "attr: old -> new" lines.
func kmDrift(p *engine.Plan, addr string) string {
	for _, d := range p.Drift {
		if d.Address != addr {
			continue
		}
		if d.Gone {
			return "gone"
		}
		var out []string
		for _, f := range d.Diff {
			out = append(out, fmt.Sprintf("%s: %v -> %v", f.Attr, f.Old, f.New))
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// kmSummary is summary(p) with its changes sorted, for plans of for_each
// instances.
func kmSummary(p *engine.Plan) string {
	parts := strings.Fields(summary(p))
	slices.Sort(parts)
	return strings.Join(parts, " ")
}

func TestKernelModuleLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
kernel_module "dummy" {
  name = "dummy"
  ` + attrs + `
}`)
		}
		load, options := kmLoadPath("dummy"), kmProbePath("dummy")

		g := cfg(`params = { numdummies = 2 }`)
		if got := summary(h.apply(g)); got != "kernel_module.dummy:create" {
			t.Fatalf("create: %s", got)
		}
		if !kmLive(h, "dummy") {
			t.Fatal("dummy is not loaded")
		}
		// systemd's numdummies=0, where it ships, lost to tend's file.
		if !h.exists("/sys/class/net/dummy1") {
			t.Fatalf("no dummy1: %s", h.sh("ls /sys/class/net"))
		}
		kmIs(h, load, "dummy\n")
		kmIs(h, options, "options dummy numdummies=2\n")

		h.sh("rm " + load)
		if got := kmDrift(h.plan(g), "kernel_module.dummy"); got != "boot: true -> false" {
			t.Fatalf("drift after rm: %q", got)
		}
		h.apply(g)
		kmIs(h, load, "dummy\n")

		h.sh("echo 'options dummy numdummies=5' > " + options)
		if got := kmDrift(h.plan(g), "kernel_module.dummy"); got != "params: map[numdummies:2] -> map[numdummies:5]" {
			t.Fatalf("drift after an edit: %q", got)
		}
		h.apply(g)
		kmIs(h, options, "options dummy numdummies=2\n")

		// A parameter change applies at the next load: no reload.
		g = cfg(`params = { numdummies = 3 }`)
		if got := summary(h.apply(g)); got != "kernel_module.dummy:update" {
			t.Fatalf("new params: %s", got)
		}
		kmIs(h, options, "options dummy numdummies=3\n")
		if h.exists("/sys/class/net/dummy2") {
			t.Fatal("dummy was reloaded")
		}
		h.sh("rmmod dummy")
		p := h.plan(g)
		if got := kmDrift(p, "kernel_module.dummy"); got != "gone" || summary(p) != "kernel_module.dummy:create" {
			t.Fatalf("after rmmod: drift %q, plan %s", got, summary(p))
		}
		h.apply(g)
		if !h.exists("/sys/class/net/dummy2") {
			t.Fatalf("no dummy2 after loading again: %s", h.sh("ls /sys/class/net"))
		}

		if got := summary(h.apply(cfg(""))); got != "kernel_module.dummy:update" {
			t.Fatalf("without params: %s", got)
		}
		kmIs(h, options, "")
		kmIs(h, load, "dummy\n")

		h.apply(h.graph(""))
		for _, p := range []string{"/sys/module/dummy", "/sys/class/net/dummy0", load, options} {
			if h.exists(p) {
				t.Errorf("%s exists after removal", p)
			}
		}
		// The engine's second Create moved tend's own files to backups the
		// record does not name: removal deleted them too.
		if got := h.sh("ls /var/lib/tend/backups 2>/dev/null | grep -c -- '-tend-dummy.conf$' || true"); strings.TrimSpace(got) != "0" {
			t.Errorf("backups left: %s", h.sh("ls -l /var/lib/tend/backups"))
		}
	})
}

func TestKernelModuleAdopted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "8021q", "tcp_bbr")
		kmDir(h, kmLoadDir)
		kmLoad(h, "8021q")
		h.fixture(`printf '# by hand\n8021q\n' > `+kmLoadPath("8021q"), "rm -f "+kmLoadPath("8021q"))
		sum := h.sh("sha256sum < " + kmLoadPath("8021q"))

		g := h.graph(`
kernel_module "m" {
  for_each = toset(["8021q", "tcp_bbr"])
  name     = each.key
}`)
		if got := kmSummary(h.apply(g)); got != `kernel_module.m["8021q"]:create(adopt) kernel_module.m["tcp_bbr"]:create` {
			t.Fatalf("apply: %s", got)
		}
		kmIs(h, kmLoadPath("8021q"), "8021q\n")
		kmIs(h, kmLoadPath("tcp_bbr"), "tcp_bbr\n")
		if !kmLive(h, "tcp_bbr") {
			t.Fatal("tcp_bbr is not loaded")
		}

		h.sh("rmmod 8021q")
		if got := kmDrift(h.plan(g), `kernel_module.m["8021q"]`); got != "gone" {
			t.Fatalf("after rmmod: %q", got)
		}
		h.apply(g)
		if !kmLive(h, "8021q") {
			t.Fatal("8021q was not loaded again")
		}

		h.apply(h.graph(""))
		if kmLive(h, "tcp_bbr") {
			t.Error("tcp_bbr is still loaded")
		}
		if !kmLive(h, "8021q") {
			t.Error("8021q, loaded before tend, was unloaded")
		}
		if got := h.sh("sha256sum < " + kmLoadPath("8021q")); got != sum {
			t.Errorf("tend-8021q.conf is not the original: %q", h.sh("cat "+kmLoadPath("8021q")))
		}
		kmIs(h, kmLoadPath("tcp_bbr"), "")
		kmIs(h, kmProbePath("tcp_bbr"), "")
		kmIs(h, kmProbePath("8021q"), "")
	})
}

func TestKernelModuleInUse(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "llc", "stp")
		if got := summary(h.apply(h.graph(`
kernel_module "llc" {
  name = "llc"
}`))); got != "kernel_module.llc:create" {
			t.Fatalf("create: %s", got)
		}
		kmLoad(h, "stp")
		h.apply(h.graph(""))
		if !kmLive(h, "llc") {
			t.Error("llc, which stp uses, was unloaded")
		}
		kmIs(h, kmLoadPath("llc"), "")
		kmIs(h, kmProbePath("llc"), "")
	})
}

func TestKernelModuleBuiltin(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if !strings.Contains(h.sh("cat /lib/modules/$(uname -r)/modules.builtin"), "/tcp_cubic.ko") {
			t.Skip("tcp_cubic is not built into this kernel")
		}
		if got := summary(h.apply(h.graph(`
kernel_module "cubic" {
  name = "tcp_cubic"
}`))); got != "kernel_module.cubic:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		kmIs(h, kmLoadPath("tcp_cubic"), "tcp_cubic\n")
		planFails(t, h, `
kernel_module "cubic" {
  name   = "tcp_cubic"
  params = { beta = 717 }
}`, []string{"module tcp_cubic is built into the kernel: set its parameters on the kernel command line (tcp_cubic.<param>=<value>) or under /sys/module/tcp_cubic/parameters"})
		planFails(t, h, `
kernel_module "cubic" {
  name   = "tcp_cubic"
  absent = true
}`, []string{"module tcp_cubic is built into the kernel: it cannot be unloaded or blocked"})
		h.apply(h.graph(""))
		kmIs(h, kmLoadPath("tcp_cubic"), "")
	})
}

// TestKernelModuleRefused: each failed create leaves no file of tend's and
// nothing loaded.
func TestKernelModuleRefused(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "tcp_bbr", "dummy")
		conf := kmProbeDir + "/zz-tend-e2e.conf"
		h.fixture(": > "+conf, "rm -f "+conf)
		for _, tc := range []struct {
			fixture, name, attrs, module string
			want                         []string
		}{
			{"blacklist tcp_bbr", "tcp_bbr", "", "tcp_bbr",
				[]string{`module tcp_bbr is blacklisted (modprobe --showconfig lists "blacklist tcp_bbr"), so systemd-modules-load skips it at boot`}},
			{"alias tend_e2e_alias tcp_bbr", "tend_e2e_alias", "", "tcp_bbr",
				[]string{`"tend_e2e_alias" is an alias of tcp_bbr: name the module`}},
			{"alias tend_e2e_alias tcp_bbr", "tend_e2e_alias", "absent = true", "tcp_bbr",
				[]string{`"tend_e2e_alias" is an alias of tcp_bbr: name the module`}},
			{"", "tend_e2e_missing", "", "tend_e2e_missing",
				[]string{"Module tend_e2e_missing not found", ": install its package (linux-modules-extra-", ", kernel-modules-extra, DKMS), or reboot into the kernel it was built for"}},
			{"options dummy numdummies=4", "dummy", "params = { numdummies = 2 }", "dummy",
				[]string{`parameter numdummies of dummy: a file sorting after tend-dummy.conf, or the kernel command line, sets it to "4" (modprobe --showconfig | grep "^options dummy ")`}},
		} {
			h.sh("printf '%s\\n' " + quote(tc.fixture) + " > " + conf)
			err := kmApplyErr(h, h.graph(`
kernel_module "m" {
  name = "`+tc.name+`"
  `+tc.attrs+`
}`))
			if err == nil {
				t.Fatalf("%s: the apply succeeded", tc.fixture)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("%s: %v, want %q in it", tc.fixture, err, w)
				}
			}
			kmIs(h, kmLoadPath(tc.name), "")
			kmIs(h, kmProbePath(tc.name), "")
			if kmLive(h, tc.module) {
				t.Fatalf("%s: %s was loaded", tc.fixture, tc.module)
			}
		}
	})
}

func TestKernelModuleAbsent(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		kmLoad(h, "dummy")
		g := h.graph(`
kernel_module "dummy" {
  name   = "dummy"
  absent = true
}`)
		options := kmProbePath("dummy")
		block := "blacklist dummy\ninstall dummy /bin/false\n"
		if got := summary(h.apply(g)); got != "kernel_module.dummy:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		if h.exists("/sys/module/dummy") {
			t.Fatal("dummy is still loaded")
		}
		kmIs(h, options, block)
		kmIs(h, kmLoadPath("dummy"), "")
		if out, err := h.root("modprobe dummy").CombinedOutput(); err == nil {
			t.Fatalf("modprobe dummy succeeded: %s", out)
		}
		if h.exists("/sys/module/dummy") {
			t.Fatal("modprobe loaded dummy")
		}

		// insmod reads no configuration: it comes back, and the apply
		// unloads it again.
		h.sh(`insmod "$(modinfo -n dummy)"`)
		if got := kmDrift(h.plan(g), "kernel_module.dummy"); got != "loaded: <nil> -> true" {
			t.Fatalf("drift after insmod: %q", got)
		}
		h.apply(g)
		if h.exists("/sys/module/dummy") {
			t.Fatal("dummy is loaded after the apply")
		}

		h.sh("rm " + options)
		if got := kmDrift(h.plan(g), "kernel_module.dummy"); got != "blocked: true -> <nil>" {
			t.Fatalf("drift after rm: %q", got)
		}
		h.apply(g)
		kmIs(h, options, block)

		h.apply(h.graph(""))
		kmIs(h, options, "")
		if !kmLive(h, "dummy") {
			t.Fatal("dummy, loaded before tend, was not loaded again")
		}
	})
}

// TestKernelModuleAbsentMissing: a module the kernel lacks can be blocked,
// so a package installed later cannot load it.
func TestKernelModuleAbsentMissing(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		g := h.graph(`
kernel_module "missing" {
  name   = "tend_e2e_missing"
  absent = true
}`)
		if got := summary(h.apply(g)); got != "kernel_module.missing:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		kmIs(h, kmProbePath("tend_e2e_missing"), "blacklist tend_e2e_missing\ninstall tend_e2e_missing /bin/false\n")
		h.apply(h.graph(""))
		kmIs(h, kmProbePath("tend_e2e_missing"), "")
	})
}

func TestKernelModuleAbsentInUse(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "llc", "stp")
		kmLoad(h, "stp")
		g := h.graph(`
kernel_module "llc" {
  name   = "llc"
  absent = true
}`)
		err := kmApplyErr(h, g)
		if want := "llc is in use (holders: stp): stop what uses it first"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("apply: %v, want %q", err, want)
		}
		if !kmLive(h, "llc") {
			t.Error("llc was unloaded")
		}
		kmIs(h, kmProbePath("llc"), "")
		kmIs(h, kmLoadPath("llc"), "")
		if got := summary(h.plan(g)); got != "kernel_module.llc:create(adopt)" {
			t.Errorf("the next plan: %s", got)
		}
	})
}

// TestKernelModuleAbsentKeepsBridges: absent unloads br_netfilter alone.
// bridge, which no module uses once br_netfilter goes, stays loaded with
// its bridges: the kernel does not count interfaces as users.
func TestKernelModuleAbsentKeepsBridges(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		// The AlmaLinux 10 droplet's kernel packages lack it.
		if h.root("modinfo -n br_netfilter").Run() != nil {
			t.Skip("br_netfilter is not installed here")
		}
		kmSkipLoaded(t, h, "br_netfilter")
		kmLoad(h, "br_netfilter")
		h.fixture("ip link add tendbr0 type bridge", "! ip link show tendbr0 >/dev/null 2>&1 || ip link del tendbr0")
		g := h.graph(`
kernel_module "brnf" {
  name   = "br_netfilter"
  absent = true
}`)
		if got := summary(h.apply(g)); got != "kernel_module.brnf:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		if kmLive(h, "br_netfilter") {
			t.Error("br_netfilter is still loaded")
		}
		if !kmLive(h, "bridge") || !h.exists("/sys/class/net/tendbr0") {
			t.Errorf("bridge loaded %v, tendbr0 there %v: absent took more than br_netfilter", kmLive(h, "bridge"), h.exists("/sys/class/net/tendbr0"))
		}
	})
}

// TestKernelModuleAbsentKeepsManaged: absent on stp leaves llc, which stp
// pulled in and another kernel_module keeps loaded, and one apply
// converges.
func TestKernelModuleAbsentKeepsManaged(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "stp")
		kmLoad(h, "stp")
		g := h.graph(`
kernel_module "llc" {
  name = "llc"
}

kernel_module "stp" {
  name       = "stp"
  absent     = true
  depends_on = [kernel_module.llc]
}`)
		if got := kmSummary(h.apply(g)); got != "kernel_module.llc:create(adopt) kernel_module.stp:create(adopt)" {
			t.Fatalf("apply: %s", got)
		}
		if kmLive(h, "stp") {
			t.Error("stp is still loaded")
		}
		if !kmLive(h, "llc") {
			t.Error("llc, which kernel_module.llc keeps loaded, was unloaded")
		}
	})
}

func TestKernelModuleAbsentSwitched(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		cfg := func(absent bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
kernel_module "dummy" {
  name   = "dummy"
  absent = %v
}`, absent))
		}
		load, options := kmLoadPath("dummy"), kmProbePath("dummy")
		if got := summary(h.apply(cfg(false))); got != "kernel_module.dummy:create" {
			t.Fatalf("create: %s", got)
		}

		p := h.apply(cfg(true))
		if got := summary(p); got != "kernel_module.dummy:update" || p.HasDrift() {
			t.Fatalf("absent on: %s, drift %+v", got, p.Drift)
		}
		if h.exists("/sys/module/dummy") {
			t.Fatal("dummy is still loaded")
		}
		kmIs(h, options, "blacklist dummy\ninstall dummy /bin/false\n")
		kmIs(h, load, "")

		p = h.apply(cfg(false))
		if got := summary(p); got != "kernel_module.dummy:update" || p.HasDrift() {
			t.Fatalf("absent off: %s, drift %+v", got, p.Drift)
		}
		if !kmLive(h, "dummy") {
			t.Fatal("dummy is not loaded")
		}
		kmIs(h, load, "dummy\n")
		kmIs(h, options, "")

		h.apply(h.graph(""))
		if h.exists("/sys/module/dummy") {
			t.Error("dummy, which tend loaded first, is still loaded")
		}
		kmIs(h, load, "")
		kmIs(h, options, "")
	})
}

// TestKernelModuleAbsentEarlierInstall: kmod runs only the first install
// command it reads for a module, its module a pattern. One in a file read
// before tend's that loads the module fails the block, naming it, and
// leaves nothing; one that loads nothing (CIS's /bin/true) lets the block
// hold. A loading one added later shows as the block no longer holding.
func TestKernelModuleAbsentEarlierInstall(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		h.fixture("true", "if [ -e /sys/module/dummy/initstate ]; then rmmod dummy; fi")
		conf := kmProbeDir + "/aa-tend-e2e.conf"
		h.fixture(": > "+conf, "rm -f "+conf)
		options, block := kmProbePath("dummy"), "blacklist dummy\ninstall dummy /bin/false\n"
		g := h.graph(`
kernel_module "dummy" {
  name   = "dummy"
  absent = true
}`)
		refused := func(line string) {
			t.Helper()
			err := kmApplyErr(h, g)
			want := fmt.Sprintf(`module dummy cannot be blocked: kmod runs only the first install command it reads for a module, and a file read before tend-dummy.conf gives it %q (modprobe --showconfig | grep "^install ")`, line)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("apply: %v, want %q", err, want)
			}
		}
		for _, line := range []string{"install dummy /sbin/modprobe --ignore-install dummy", "install dumm? /sbin/modprobe --ignore-install dummy"} {
			h.sh("echo " + quote(line) + " > " + conf)
			// kmod would run it for modprobe dummy.
			if out := h.sh("modprobe -n -v dummy"); !strings.Contains(out, "install /sbin/modprobe --ignore-install dummy") {
				t.Fatalf("%s: modprobe -n -v dummy: %q", line, out)
			}
			refused(line)
			kmIs(h, options, "")
			if kmLive(h, "dummy") {
				t.Fatalf("%s: dummy was loaded", line)
			}
		}

		h.sh("echo 'install dummy /bin/true' > " + conf)
		if got := summary(h.apply(g)); got != "kernel_module.dummy:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		kmIs(h, options, block)
		h.sh("modprobe dummy")
		if kmLive(h, "dummy") {
			t.Fatal("modprobe dummy loaded dummy")
		}

		line := "install dummy /sbin/modprobe --ignore-install dummy"
		h.sh("echo " + quote(line) + " > " + conf)
		p := h.plan(g)
		if got := kmDrift(p, "kernel_module.dummy"); got != "blocked: true -> <nil>" || summary(p) != "kernel_module.dummy:update" {
			t.Fatalf("after the line: %s, drift %q", summary(p), got)
		}
		refused(line)
		kmIs(h, options, block)

		h.sh(": > " + conf)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("without the line: %s, drift %q", summary(p), kmDrift(p, "kernel_module.dummy"))
		}
		h.apply(h.graph(""))
		kmIs(h, options, "")
	})
}

// TestKernelModuleBlockedShows: what keeps the module from loading at boot
// is a change on blocked. tend's own block, written by hand or left by an
// apply that switched absent off and stopped halfway, makes the module
// exist although it is unloaded: the apply removes the block and loads the
// module. Another file's blacklist fails the apply, naming it.
func TestKernelModuleBlockedShows(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		conf := kmProbeDir + "/zz-tend-e2e.conf"
		h.fixture(": > "+conf, "rm -f "+conf)
		cfg := func(absent bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
kernel_module "dummy" {
  name   = "dummy"
  absent = %v
}`, absent))
		}
		load, options := kmLoadPath("dummy"), kmProbePath("dummy")
		loaded := func(step string) {
			t.Helper()
			if !kmLive(h, "dummy") {
				t.Fatalf("%s: dummy is not loaded", step)
			}
			kmIs(h, load, "dummy\n")
			kmIs(h, options, "")
		}
		if got := summary(h.apply(cfg(false))); got != "kernel_module.dummy:create" {
			t.Fatalf("create: %s", got)
		}

		// By hand, unloaded as the next boot would leave it.
		h.sh("printf 'blacklist dummy\\ninstall dummy /bin/false\\n' > " + options + " && rmmod dummy")
		p := h.plan(cfg(false))
		if got := kmDrift(p, "kernel_module.dummy"); got != "blocked: <nil> -> true" || summary(p) != "kernel_module.dummy:update" {
			t.Fatalf("tend's block by hand: %s, drift %q", summary(p), got)
		}
		h.apply(cfg(false))
		loaded("tend's block by hand")

		// absent switched off, the apply stopped after it wrote the load
		// file.
		h.apply(cfg(true))
		h.sh("echo dummy > " + load)
		p = h.plan(cfg(false))
		if summary(p) != "kernel_module.dummy:update" || p.HasDrift() {
			t.Fatalf("an interrupted switch: %s, drift %q", summary(p), kmDrift(p, "kernel_module.dummy"))
		}
		h.apply(cfg(false))
		loaded("an interrupted switch")

		h.sh("echo 'blacklist dummy' > " + conf)
		p = h.plan(cfg(false))
		if got := kmDrift(p, "kernel_module.dummy"); got != "blocked: <nil> -> true" || summary(p) != "kernel_module.dummy:update" {
			t.Fatalf("another file's blacklist: %s, drift %q", summary(p), got)
		}
		err := kmApplyErr(h, cfg(false))
		if want := `module dummy is blacklisted (modprobe --showconfig lists "blacklist dummy"), so systemd-modules-load skips it at boot`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("another file's blacklist: %v, want %q", err, want)
		}
		loaded("another file's blacklist")
		h.sh(": > " + conf)
		if p := h.plan(cfg(false)); !p.Empty() || p.HasDrift() {
			t.Fatalf("without the blacklist: %s, drift %q", summary(p), kmDrift(p, "kernel_module.dummy"))
		}

		h.apply(h.graph(""))
		if kmLive(h, "dummy") {
			t.Error("dummy, which tend loaded, is still loaded")
		}
		kmIs(h, load, "")
		kmIs(h, options, "")
	})
}

// TestKernelModuleInstallLoadsNothing: another file's install command that
// loads nothing, as CIS writes them, keeps the module from loading at boot,
// as a blacklist does: adopting the loaded module fails, naming it, and
// leaves the module loaded and no file of tend's. Added later, it is a
// change on blocked.
func TestKernelModuleInstallLoadsNothing(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		kmLoad(h, "dummy")
		conf := kmProbeDir + "/zz-tend-e2e.conf"
		h.fixture(": > "+conf, "rm -f "+conf)
		g := h.graph(`
kernel_module "dummy" {
  name = "dummy"
}`)
		for _, line := range []string{"install dummy /bin/false", "install dummy /bin/true"} {
			h.sh("echo " + quote(line) + " > " + conf)
			err := kmApplyErr(h, g)
			want := fmt.Sprintf(`module dummy has an install command that loads nothing (modprobe --showconfig lists %q), so systemd-modules-load cannot load it at boot`, line)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("apply: %v, want %q", err, want)
			}
			kmIs(h, kmLoadPath("dummy"), "")
			kmIs(h, kmProbePath("dummy"), "")
			if !kmLive(h, "dummy") {
				t.Fatalf("%s: dummy was unloaded", line)
			}
		}

		h.sh(": > " + conf)
		if got := summary(h.apply(g)); got != "kernel_module.dummy:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		h.sh("echo 'install dummy /bin/false' > " + conf)
		p := h.plan(g)
		if got := kmDrift(p, "kernel_module.dummy"); got != "blocked: <nil> -> true" || summary(p) != "kernel_module.dummy:update" {
			t.Fatalf("after the line: %s, drift %q", summary(p), got)
		}
		h.sh(": > " + conf)
		h.apply(h.graph(""))
		if !kmLive(h, "dummy") {
			t.Error("dummy, loaded before tend, was unloaded")
		}
	})
}

func TestKernelModuleSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy", "tcp_bbr", "8021q")
		// Another file lists 8021q: systemd-modules-load skips it as
		// blacklisted.
		kmDir(h, kmLoadDir)
		h.fixture("echo 8021q > "+kmLoadDir+"/zz-tend-e2e.conf", "rm -f "+kmLoadDir+"/zz-tend-e2e.conf")
		src := `
kernel_module "dummy" {
  name   = "dummy"
  params = { numdummies = 2 }
}

kernel_module "bbr" {
  name = "tcp_bbr"
}

kernel_module "vlan" {
  name   = "8021q"
  absent = true
}`
		h.apply(h.graph(src))

		h.reboot()
		if p := h.plan(h.graph(src)); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the reboot: %s, drift %+v", summary(p), p.Drift)
		}
		if !h.exists("/sys/class/net/dummy1") {
			t.Errorf("no dummy1 after the reboot: %s", h.sh("ls /sys/class/net"))
		}
		if !kmLive(h, "tcp_bbr") {
			t.Error("tcp_bbr is not loaded after the reboot")
		}
		if h.exists("/sys/module/8021q") {
			t.Error("8021q was loaded at boot")
		}
		h.apply(h.graph(""))
	})
}

// kmInitramfs lists the files in the running kernel's initramfs, when it
// holds a copy of /etc/modprobe.d, as tend tells: initramfs-tools' always
// does, dracut's in hostonly mode. ok is false otherwise.
func kmInitramfs(h *host) (listing string, ok bool) {
	h.t.Helper()
	out, err := h.root(`r=$(uname -r)
if command -v dracut >/dev/null; then
  img=/boot/initramfs-$r.img
  [ -e "$img" ] || img=/boot/initrd.img-$r
  l=$(lsinitrd "$img") || exit 1
  echo "$l" | grep -q 'lib/dracut/hostonly-files' || exit 1
  echo "$l"
else
  lsinitramfs /boot/initrd.img-$r
fi`).Output()
	return string(out), err == nil
}

// TestKernelModuleInitramfs: a module the initramfs loads at boot, before
// the root filesystem (raid0 on Ubuntu, from mdadm's hook), gets its
// parameters, then its block, from the start of the boot: the image's
// copy of /etc/modprobe.d is older than tend's file, and tend rebuilds it.
func TestKernelModuleInitramfs(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v dracut").Run() == nil {
			// The droplets' dracut builds generic images, which hold no
			// copy of /etc/modprobe.d: build a hostonly one that loads
			// raid0 early, as for a root on an md RAID 0, and boot it.
			kmSkipLoaded(t, h, "raid0")
			conf := "/etc/dracut.conf.d/zz-tend-e2e.conf"
			h.fixture(`printf '%s\n' 'hostonly="yes"' 'force_drivers+=" raid0 "' > `+conf+` && dracut --force`,
				"rm -f "+conf+" && dracut --force && for m in "+strings.Join(kmModules(h, "raid0"), " ")+"; do if [ -e /sys/module/$m/initstate ]; then rmmod $m || exit 1; fi; done")
			h.reboot()
		}
		listing, ok := kmInitramfs(h)
		if !ok || !kmLive(h, "raid0") || !strings.Contains(listing, "/raid0.ko") {
			t.Skip("raid0 is not loaded from an initramfs that copies /etc/modprobe.d here")
		}
		tendFile := "etc/modprobe.d/tend-raid0.conf"
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
kernel_module "raid0" {
  name = "raid0"
  ` + attrs + `
}`)
		}
		layout := "/sys/module/raid0/parameters/default_layout"

		g := cfg(`params = { default_layout = 2 }`)
		if got := summary(h.apply(g)); got != "kernel_module.raid0:create(adopt)" {
			t.Fatalf("create: %s", got)
		}
		if l, _ := kmInitramfs(h); !strings.Contains(l, tendFile) {
			t.Fatalf("the initramfs holds no %s", tendFile)
		}
		h.reboot()
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the reboot: %s, drift %q", summary(p), kmDrift(p, "kernel_module.raid0"))
		}
		if got := strings.TrimSpace(h.sh("cat " + layout)); got != "2" {
			t.Errorf("raid0 booted with default_layout %s, want 2", got)
		}

		g = cfg(`absent = true`)
		if got := summary(h.apply(g)); got != "kernel_module.raid0:update" {
			t.Fatalf("absent: %s", got)
		}
		if kmLive(h, "raid0") {
			t.Fatal("raid0 is still loaded")
		}
		h.reboot()
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Errorf("after the second reboot: %s, drift %q", summary(p), kmDrift(p, "kernel_module.raid0"))
		}
		if kmLive(h, "raid0") {
			t.Error("raid0 was loaded at boot")
		}

		h.apply(h.graph(""))
		if !kmLive(h, "raid0") {
			t.Error("raid0, loaded before tend, was not loaded again")
		}
		if l, _ := kmInitramfs(h); strings.Contains(l, tendFile) {
			t.Errorf("the initramfs still holds %s", tendFile)
		}
	})
}

// TestKernelModuleInitramfsUpdateFails: a failed initramfs build in an
// update (initramfs-tools hosts whose image holds 8021q) puts back the
// files and the module as the update found them, so the next plan shows the
// update again and no change outside tend.
func TestKernelModuleInitramfsUpdateFails(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v update-initramfs && ! command -v dracut").Run() != nil {
			t.Skip("not an initramfs-tools host")
		}
		if listing, ok := kmInitramfs(h); !ok || !strings.Contains(listing, "/8021q.ko") {
			t.Skip("the initramfs does not hold 8021q")
		}
		kmSkipLoaded(t, h, "8021q")
		kmLoad(h, "8021q")
		hook := "/etc/initramfs-tools/hooks/zz-tend-e2e"
		h.fixture("true", "rm -f "+hook+" && update-initramfs -u >/dev/null 2>&1")
		cfg := func(absent bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
kernel_module "vlan" {
  name   = "8021q"
  absent = %v
}`, absent))
		}
		load, options := kmLoadPath("8021q"), kmProbePath("8021q")
		if got := summary(h.apply(cfg(false))); got != "kernel_module.vlan:create(adopt)" {
			t.Fatalf("create: %s", got)
		}

		h.sh("printf '#!/bin/sh\\nexit 1\\n' > " + hook + " && chmod +x " + hook)
		if err := kmApplyErr(h, cfg(true)); err == nil || !strings.Contains(err.Error(), "update-initramfs") {
			t.Fatalf("absent on, the build failing: %v", err)
		}
		if !kmLive(h, "8021q") {
			t.Error("the failed update left 8021q unloaded")
		}
		kmIs(h, load, "8021q\n")
		kmIs(h, options, "")
		if p := h.plan(cfg(true)); summary(p) != "kernel_module.vlan:update" || p.HasDrift() {
			t.Fatalf("after the failed update: %s, drift %q", summary(p), kmDrift(p, "kernel_module.vlan"))
		}

		h.sh("rm -f " + hook)
		if got := summary(h.apply(cfg(true))); got != "kernel_module.vlan:update" {
			t.Fatalf("absent on: %s", got)
		}
		if kmLive(h, "8021q") {
			t.Error("8021q is still loaded")
		}
		h.apply(h.graph(""))
		if !kmLive(h, "8021q") {
			t.Error("8021q, loaded before tend, was not loaded again")
		}
	})
}
