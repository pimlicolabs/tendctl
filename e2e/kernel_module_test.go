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
// test's to change. After the test it unloads them all, as removing a
// kernel_module leaves its module loaded.
func kmSkipLoaded(t *testing.T, h *host, mods ...string) {
	t.Helper()
	all := kmModules(h, mods...)
	for _, m := range all {
		if kmLive(h, m) {
			t.Skipf("%s is loaded already", m)
		}
	}
	kmUnloadAfter(h, all)
}

// kmModulesExtra installs the running kernel's kernel-modules-extra on a
// droplet of EL10, which it knows by br_netfilter: EL10 has it there, Fedora 45
// and EL9 in kernel-modules-core, EL8 in kernel-core. It stays installed.
//
// Call it before anything that installs EL10's ipset or iptables-nft, as
// firewalld does: they recommend kernel-modules-extra where a kernel is
// installed, and dnf takes the newest, with the kernel it belongs to. That
// kernel stays, and the next test that reboots comes up in it.
func kmModulesExtra(h *host) {
	h.t.Helper()
	if !h.shared || h.family != "rhel" || h.root("modprobe -n br_netfilter").Run() == nil {
		return
	}
	pkgs := []string{"kernel-modules-$(uname -r)", "kernel-modules-extra-$(uname -r)"}
	if h.os.ID == "rocky" {
		// Rocky's mirrors have the kernels of the newest minor release only,
		// and the image may be of the one before.
		pkgs = append([]string{"--repofrompath=tend-vault,https://dl.rockylinux.org/vault/rocky/" + h.os.VersionID + "/BaseOS/x86_64/os/",
			"--setopt=tend-vault.skip_if_unavailable=True", "--setopt=tend-vault.gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-Rocky-10"}, pkgs...)
	}
	h.install(pkgs...)
}

// kmModules is mods and the modules they need, recursively, each before the
// modules it needs: the order rmmod unloads them in.
func kmModules(h *host, mods ...string) []string {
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
	for _, m := range mods {
		visit(m)
	}
	slices.Reverse(order)
	return order
}

// kmUnloadAfter unloads the modules, those still loaded, after the test:
// modprobe -r would unload only the modules one needs directly (kmod 31:
// stp and llc stay after modprobe -r 8021q).
func kmUnloadAfter(h *host, mods []string) {
	h.t.Helper()
	h.fixture("true", "for m in "+strings.Join(mods, " ")+"; do if [ -e /sys/module/$m/initstate ]; then rmmod $m || exit 1; fi; done")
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

		// Removed: the files go, the module stays, and nothing has to be
		// decided.
		if got := summary(h.apply(h.graph(""))); got != "kernel_module.dummy:delete" {
			t.Fatalf("got %s", got)
		}
		kmIs(h, load, "")
		kmIs(h, options, "")
		if !kmLive(h, "dummy") {
			t.Error("the removal unloaded dummy")
		}
	})
}

// A module loaded before tend, with a file by hand at tend's path, beside
// one that is not: both are set, and removal treats them alike.
func TestKernelModuleLoadedBefore(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "8021q", "tcp_bbr")
		kmDir(h, kmLoadDir)
		h.sh("modprobe 8021q")
		h.fixture(`printf '# by hand\n8021q\n' > `+kmLoadPath("8021q"), "rm -f "+kmLoadPath("8021q"))

		g := h.graph(`
kernel_module "m" {
  for_each = toset(["8021q", "tcp_bbr"])
  name     = each.key
}`)
		if got := kmSummary(h.apply(g)); got != `kernel_module.m["8021q"]:create kernel_module.m["tcp_bbr"]:create` {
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
		for _, m := range []string{"tcp_bbr", "8021q"} {
			if !kmLive(h, m) {
				t.Errorf("the removal unloaded %s", m)
			}
			kmIs(h, kmLoadPath(m), "")
			kmIs(h, kmProbePath(m), "")
		}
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
}`))); got != "kernel_module.cubic:create" {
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
			{"", "dummy", `params = { numdummies = "abc" }`, "dummy",
				[]string{"could not insert 'dummy': Invalid argument"}},
		} {
			t.Logf("%s {%s}, modprobe.d has %q", tc.name, tc.attrs, tc.fixture)
			h.sh("printf '%s\\n' " + quote(tc.fixture) + " > " + conf)
			err := kmApplyErr(h, h.graph(`
kernel_module "m" {
  name = "`+tc.name+`"
  `+tc.attrs+`
}`))
			if err == nil {
				t.Fatal("the apply succeeded")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("%v, want %q in it", err, w)
				}
			}
			kmIs(h, kmLoadPath(tc.name), "")
			kmIs(h, kmProbePath(tc.name), "")
			if kmLive(h, tc.module) {
				t.Fatalf("%s was loaded", tc.module)
			}
		}
	})
}

func TestKernelModuleAbsent(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		h.sh("modprobe dummy")
		g := h.graph(`
kernel_module "dummy" {
  name   = "dummy"
  absent = true
}`)
		options := kmProbePath("dummy")
		block := "blacklist dummy\ninstall dummy /bin/false\n"
		if got := summary(h.apply(g)); got != "kernel_module.dummy:create" {
			t.Fatalf("create: %s", got)
		}
		if h.exists("/sys/module/dummy") {
			t.Fatal("dummy is still loaded")
		}
		kmIs(h, options, block)
		kmIs(h, kmLoadPath("dummy"), "")
		if out, err := h.try("modprobe dummy"); err == nil {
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

		// Removed: the block goes, and the module stays unloaded.
		h.apply(h.graph(""))
		kmIs(h, options, "")
		if kmLive(h, "dummy") {
			t.Fatal("the removal loaded dummy")
		}
		h.sh("modprobe dummy")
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
		if got := summary(h.apply(g)); got != "kernel_module.missing:create" {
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
		h.sh("modprobe stp")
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
		if got := summary(h.plan(g)); got != "kernel_module.llc:create" {
			t.Errorf("the next plan: %s", got)
		}
	})
}

// TestKernelModuleAbsentKeepsBridges: absent unloads br_netfilter alone.
// bridge, which no module uses once br_netfilter goes, stays loaded with
// its bridges: the kernel does not count interfaces as users.
func TestKernelModuleAbsentKeepsBridges(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmModulesExtra(h)
		kmSkipLoaded(t, h, "br_netfilter")
		h.sh("modprobe br_netfilter")
		h.fixture("ip link add tendbr0 type bridge", "! ip link show tendbr0 >/dev/null 2>&1 || ip link del tendbr0")
		g := h.graph(`
kernel_module "brnf" {
  name   = "br_netfilter"
  absent = true
}`)
		if got := summary(h.apply(g)); got != "kernel_module.brnf:create" {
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
		h.sh("modprobe stp")
		g := h.graph(`
kernel_module "llc" {
  name = "llc"
}

kernel_module "stp" {
  name       = "stp"
  absent     = true
  depends_on = [kernel_module.llc]
}`)
		if got := kmSummary(h.apply(g)); got != "kernel_module.llc:create kernel_module.stp:create" {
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
		for _, line := range []string{"install dummy /sbin/modprobe --ignore-install dummy", "install dumm? /sbin/modprobe --ignore-install dummy", "install dumm[!x] /sbin/modprobe --ignore-install dummy"} {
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

		// The shell that runs the command ignores the comment.
		for _, line := range []string{"install dummy /bin/true", "install dummy /bin/true # CIS", "install dummy /bin/true\t# CIS 1.1.1 (off)"} {
			h.sh("echo " + quote(line) + " > " + conf)
			if got := summary(h.apply(g)); got != "kernel_module.dummy:create" {
				t.Fatalf("%s: create: %s", line, got)
			}
			kmIs(h, options, block)
			h.sh("modprobe dummy")
			if kmLive(h, "dummy") {
				t.Fatalf("%s: modprobe dummy loaded dummy", line)
			}
			h.apply(h.graph(""))
		}
		h.apply(g)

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
		kmIs(h, load, "")
		kmIs(h, options, "")
	})
}

// TestKernelModuleInstallLoadsNothing: another file's install command that
// loads nothing, as CIS writes them, keeps the module from loading at boot,
// as a blacklist does: a create fails for the loaded module, naming it, and
// leaves the module loaded and no file of tend's. Added later, it is a
// change on blocked.
func TestKernelModuleInstallLoadsNothing(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		h.sh("modprobe dummy")
		conf := kmProbeDir + "/zz-tend-e2e.conf"
		h.fixture(": > "+conf, "rm -f "+conf)
		g := h.graph(`
kernel_module "dummy" {
  name = "dummy"
}`)
		for _, line := range []string{"install dummy /bin/false", "install dummy /bin/true", "install dummy /bin/true # CIS", "install dummy /bin/true\t# CIS 1.1.1 (off)"} {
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
		if got := summary(h.apply(g)); got != "kernel_module.dummy:create" {
			t.Fatalf("create: %s", got)
		}
		h.sh("echo 'install dummy /bin/false' > " + conf)
		p := h.plan(g)
		if got := kmDrift(p, "kernel_module.dummy"); got != "blocked: <nil> -> true" || summary(p) != "kernel_module.dummy:update" {
			t.Fatalf("after the line: %s, drift %q", summary(p), got)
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

// kmImage sets img to the running kernel's initramfs: Fedora's and EL's name,
// or the Debian family's.
const kmImage = `r=$(uname -r); img=/boot/initramfs-$r.img; [ -e "$img" ] || img=/boot/initrd.img-$r
`

// kmInitramfs lists the files in the running kernel's initramfs, when it
// holds a copy of /etc/modprobe.d, as tend tells: initramfs-tools' always
// does, dracut's in hostonly mode. ok is false otherwise.
func kmInitramfs(h *host) (listing string, ok bool) {
	h.t.Helper()
	out, err := h.root(kmImage + `if command -v dracut >/dev/null; then
  l=$(lsinitrd "$img") || exit 1
  echo "$l" | grep -q 'lib/dracut/hostonly-files' || exit 1
  echo "$l"
else
  lsinitramfs "$img"
fi`).Output()
	return string(out), err == nil
}

// TestKernelModuleInitramfs: a module the initramfs loads at boot, before
// the root filesystem (raid0 on Ubuntu, from mdadm's hook), gets its
// parameters, then its block, from the start of the boot: the image's
// copy of /etc/modprobe.d is older than tend's file, and tend rebuilds it,
// also when the parameters are dropped.
func TestKernelModuleInitramfs(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		dracut := h.root("command -v dracut").Run() == nil
		if dracut {
			// The droplets' images are generic, and hold no copy of
			// /etc/modprobe.d: build a hostonly one that loads raid0
			// early, as for a root on an md RAID 0, and boot it. The
			// undo puts the image back: Ubuntu's dracut would build a
			// hostonly one again, in which tend writes for later tests.
			kmSkipLoaded(t, h, "raid0")
			const conf, saved = "/etc/dracut.conf.d/zz-tend-e2e.conf", "/var/tmp/tend-initramfs"
			// It names the image now: the droplet may come up in another kernel.
			img := strings.TrimSpace(h.sh(kmImage + `echo "$img"`))
			h.fixture("cp -a "+img+" "+saved+` && printf '%s\n' 'hostonly="yes"' 'force_drivers+=" raid0 "' > `+conf+` && dracut --force`,
				"rm -f "+conf+" && mv -f "+saved+" "+img)
			h.reboot()
		}
		listing, ok := kmInitramfs(h)
		if !ok || !kmLive(h, "raid0") || !strings.Contains(listing, "/raid0.ko") {
			if dracut {
				t.Fatalf("kernel %s did not load raid0 from the initramfs built for it", strings.TrimSpace(h.sh("uname -r")))
			}
			t.Skip("raid0 is not loaded from an initramfs that copies /etc/modprobe.d here")
		}
		if !dracut {
			h.fixture("true", "modprobe raid0")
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
		if got := summary(h.apply(g)); got != "kernel_module.raid0:create" {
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

		if got := summary(h.apply(cfg(""))); got != "kernel_module.raid0:update" {
			t.Fatalf("without parameters: %s", got)
		}
		if l, ok := kmInitramfs(h); !ok || strings.Contains(l, tendFile) {
			t.Fatalf("the initramfs still holds %s, or cannot be read", tendFile)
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
		if l, _ := kmInitramfs(h); strings.Contains(l, tendFile) {
			t.Errorf("the initramfs still holds %s", tendFile)
		}
	})
}

// TestKernelModuleInitramfsUpdateFails: a failed initramfs build in an
// update (initramfs-tools hosts whose image holds 8021q) puts back the
// files as the update found them, so the next plan shows the update again.
func TestKernelModuleInitramfsUpdateFails(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v update-initramfs && ! command -v dracut").Run() != nil {
			t.Skip("not an initramfs-tools host")
		}
		if listing, ok := kmInitramfs(h); !ok || !strings.Contains(listing, "/8021q.ko") {
			t.Skip("the initramfs does not hold 8021q")
		}
		kmSkipLoaded(t, h, "8021q")
		h.sh("modprobe 8021q")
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
		if got := summary(h.apply(cfg(false))); got != "kernel_module.vlan:create" {
			t.Fatalf("create: %s", got)
		}

		h.sh("printf '#!/bin/sh\\nexit 1\\n' > " + hook + " && chmod +x " + hook)
		if err := kmApplyErr(h, cfg(true)); err == nil || !strings.Contains(err.Error(), "update-initramfs") {
			t.Fatalf("absent on, the build failing: %v", err)
		}
		kmIs(h, load, "8021q\n")
		kmIs(h, options, "")
		if p := h.plan(cfg(true)); summary(p) != "kernel_module.vlan:update" {
			t.Fatalf("after the failed update: %s, drift %q", summary(p), kmDrift(p, "kernel_module.vlan"))
		}

		h.sh("rm -f " + hook)
		if got := summary(h.apply(cfg(true))); got != "kernel_module.vlan:update" {
			t.Fatalf("absent on: %s", got)
		}
		if kmLive(h, "8021q") {
			t.Error("8021q is still loaded")
		}
	})
}

// An update changes only the attributes that differ: one that
// ignore_changes keeps stays as it was made by hand, also where both are in
// one file.
func TestKernelModuleIgnoreChanges(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		kmSkipLoaded(t, h, "dummy")
		load, options, conf := kmLoadPath("dummy"), kmProbePath("dummy"), kmProbeDir+"/zz-tend-e2e.conf"
		h.fixture("true", "rm -f "+conf)
		block := "blacklist dummy\ninstall dummy /bin/false\n"
		for _, tc := range []struct {
			name, ignore, before, after string // before and after are the config's attributes
			hand, change                string // the ignored change by hand, and another one
			load, options               string // the files afterwards
			live                        bool
		}{
			{"boot", "boot", `params = { numdummies = 2 }`, `params = { numdummies = 3 }`, "rm " + load, "true",
				"", "options dummy numdummies=3\n", true},
			{"params", "params", `params = { numdummies = 2 }`, `params = { numdummies = 2 }`, "echo 'options dummy numdummies=5' > " + options, "rm " + load,
				"dummy\n", "options dummy numdummies=5\n", true},
			{"params, beside a block", "params", `params = { numdummies = 2 }`, `params = { numdummies = 2 }`, "echo 'options dummy numdummies=5' > " + options, "echo 'blacklist dummy' >> " + options,
				"dummy\n", "options dummy numdummies=5\n", true},
			{"blocked", "blocked", `params = { numdummies = 2 }`, `params = { numdummies = 3 }`, "echo 'blacklist dummy' > " + conf, "true",
				"dummy\n", "options dummy numdummies=3\n", true},
			{"blocked, in tend's file", "blocked", `params = { numdummies = 2 }`, `params = { numdummies = 3 }`, "echo 'blacklist dummy' >> " + options, "true",
				"dummy\n", "options dummy numdummies=3\nblacklist dummy\n", true},
			{"loaded", "loaded", `absent = true`, `absent = true`, "modprobe --ignore-install dummy", "rm " + options,
				"", block, true},
			{"blocked, absent", "blocked", `absent = true`, `absent = true`, "rm " + options, "modprobe dummy",
				"", "", false},
		} {
			cfg := func(attrs string) *graph.Graph {
				return h.graph(`
kernel_module "dummy" {
  name = "dummy"
  ` + attrs + `
  lifecycle {
    ignore_changes = ["` + tc.ignore + `"]
  }
}`)
			}
			h.apply(cfg(tc.before))
			h.sh(tc.hand)
			if p := h.plan(cfg(tc.before)); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s: the ignored change: %s, drift %q", tc.name, summary(p), kmDrift(p, "kernel_module.dummy"))
			}
			h.sh(tc.change)
			if got := summary(h.apply(cfg(tc.after))); got != "kernel_module.dummy:update" {
				t.Fatalf("%s: got %s", tc.name, got)
			}
			for path, want := range map[string]string{load: tc.load, options: tc.options} {
				if got := h.sh("cat " + path + " 2>/dev/null || true"); got != want {
					t.Errorf("%s: %s holds %q, want %q", tc.name, path, got, want)
				}
			}
			if kmLive(h, "dummy") != tc.live {
				t.Errorf("%s: loaded: %v", tc.name, !tc.live)
			}
			h.apply(h.graph(""))
			h.sh("rm -f " + conf + "; if [ -e /sys/module/dummy ]; then rmmod dummy; fi")
		}
	})
}
