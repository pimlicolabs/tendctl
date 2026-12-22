package e2e

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// selinuxHosts are the hosts SELinux runs on: RHEL-family droplets, since
// SELinux is the kernel's and containers have no selinuxfs.
var selinuxHosts = hosts{family: "rhel", droplet: true}

// sbHost readies a host for the type: SELinux enabled and semanage
// installed (it stays installed).
func sbHost(h *host) {
	h.t.Helper()
	if !h.selinux() {
		h.t.Skip("SELinux is disabled on this host")
	}
	if h.root("command -v semanage").Run() != nil {
		h.install("policycoreutils-python-utils")
	}
}

// sbTestBoolean loads the module that defines tend_test, off, for the test.
func sbTestBoolean(h *host) {
	h.t.Helper()
	h.policyModule("tendbool", "(boolean tend_test false)")
}

// sbValues is a boolean's live and boot values as semanage lists them,
// such as "on/off"; "" when it is not listed.
func sbValues(h *host, name string) string {
	h.t.Helper()
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\s+\((on|off)\s*,\s*(on|off)\)`).FindStringSubmatch(h.sh("semanage boolean --list --noheading"))
	if m == nil {
		return ""
	}
	return m[1] + "/" + m[2]
}

// sbLive is a boolean's live value as getsebool prints it.
func sbLive(h *host, name string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("getsebool " + name))
}

// sbKeep records a boolean's values and sets them back after the test.
func sbKeep(h *host, name string) {
	h.t.Helper()
	live, boot, ok := strings.Cut(sbValues(h, name), "/")
	if !ok {
		h.t.Fatalf("%s is not listed", name)
	}
	h.fixture("true", "setsebool -P "+name+" "+boot+" && setsebool "+name+" "+live)
}

// sbLocal is the boolean's line in the store's local customizations, ""
// when it has none.
func sbLocal(h *host, name string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("grep '^" + name + "=' /var/lib/selinux/targeted/active/booleans.local || true"))
}

// sbDiff shows a plan's attribute diffs as "attr old -> new", joined.
func sbDiff(d []engine.FieldDiff) string {
	var s []string
	for _, f := range d {
		s = append(s, fmt.Sprintf("%s %v -> %v", f.Attr, f.Old, f.New))
	}
	return strings.Join(s, ", ")
}

// sbConfig is one selinux_boolean "b".
func sbConfig(h *host, name string, value bool) *graph.Graph {
	h.t.Helper()
	return h.graph(fmt.Sprintf(`
selinux_boolean "b" {
  name  = %q
  value = %t
}`, name, value))
}

// TestSELinuxBooleanInstallsSemanageFirst: semanage, installed in the same
// apply, comes first; the boolean is created, not adopted.
func TestSELinuxBooleanInstallsSemanageFirst(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is disabled on this host")
		}
		if h.root("command -v semanage").Run() == nil {
			t.Skip("semanage is installed")
		}
		sbTestBoolean(h)
		g := h.graph(`
dnf_package "semanage" {
  name = "policycoreutils-python-utils"
}
selinux_boolean "b" {
  name       = "tend_test"
  value      = true
  depends_on = [dnf_package.semanage]
}`)
		if got := summary(h.apply(g)); got != "dnf_package.semanage:create selinux_boolean.b:create" {
			t.Fatalf("got %s", got)
		}
		if got := sbLive(h, "tend_test"); got != "tend_test --> on" {
			t.Fatalf("getsebool: %q", got)
		}
		if got := sbValues(h, "tend_test"); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}

		// The boolean is restored before semanage goes.
		h.apply(h.graph(""))
		if h.root("command -v semanage").Run() == nil {
			t.Fatal("semanage is still installed")
		}
		if got := sbLive(h, "tend_test"); got != "tend_test --> off" {
			t.Fatalf("getsebool: %q", got)
		}
		if got := sbLocal(h, "tend_test"); got != "tend_test=0" {
			t.Fatalf("booleans.local: %q", got)
		}
	})
}

func TestSELinuxBooleanLifecycle(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		sbTestBoolean(h)
		if got := summary(h.apply(sbConfig(h, "tend_test", true))); got != "selinux_boolean.b:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := sbValues(h, "tend_test"); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}
		if got := sbLive(h, "tend_test"); got != "tend_test --> on" {
			t.Fatalf("getsebool: %q", got)
		}

		// The live value changed by hand.
		h.sh("setsebool tend_test off")
		p := h.plan(sbConfig(h, "tend_test", true))
		if len(p.Drift) != 1 || sbDiff(p.Drift[0].Diff) != "value true -> false" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if summary(p) != "selinux_boolean.b:update" || sbDiff(p.Changes[0].Diff) != "value false -> true" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(sbConfig(h, "tend_test", true))
		if got := sbValues(h, "tend_test"); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}

		// The stored value changed by hand, the live one put back.
		h.sh("setsebool -P tend_test off && setsebool tend_test on")
		p = h.plan(sbConfig(h, "tend_test", true))
		if len(p.Drift) != 1 || sbDiff(p.Drift[0].Diff) != "persistent true -> false" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if summary(p) != "selinux_boolean.b:update" || sbDiff(p.Changes[0].Diff) != "persistent false -> true" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(sbConfig(h, "tend_test", true))
		if got := sbValues(h, "tend_test"); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}

		if got := summary(h.apply(sbConfig(h, "tend_test", false))); got != "selinux_boolean.b:update" {
			t.Fatalf("got %s", got)
		}
		if got := sbValues(h, "tend_test"); got != "off/off" {
			t.Fatalf("semanage: %q", got)
		}
		if got := summary(h.apply(sbConfig(h, "tend_test", true))); got != "selinux_boolean.b:update" {
			t.Fatalf("got %s", got)
		}
		if got := sbValues(h, "tend_test"); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}

		h.apply(h.graph(""))
		if got := sbValues(h, "tend_test"); got != "off/off" {
			t.Fatalf("semanage after removal: %q", got)
		}
	})
}

// TestSELinuxBooleanAdoptedIsRestored: Ansible's boolean, adopted with the
// live value already right and the stored one not (pyinfra's no-op case).
func TestSELinuxBooleanAdoptedIsRestored(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		const name = "httpd_can_network_connect"
		sbKeep(h, name)
		h.sh("setsebool -P " + name + " off && setsebool " + name + " on")

		p := h.apply(sbConfig(h, name, true))
		if summary(p) != "selinux_boolean.b:create(adopt)" || sbDiff(p.Changes[0].Diff) != "persistent false -> true" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		if got := sbValues(h, name); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}
		h.apply(h.graph(""))
		if got := sbValues(h, name); got != "on/off" {
			t.Fatalf("semanage after removal: %q", got)
		}

		// From (on, on), off is restored to (on, on).
		h.sh("setsebool -P " + name + " on")
		if got := summary(h.apply(sbConfig(h, name, false))); got != "selinux_boolean.b:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := sbValues(h, name); got != "off/off" {
			t.Fatalf("semanage: %q", got)
		}
		if got := sbLive(h, name); got != name+" --> off" {
			t.Fatalf("getsebool: %q", got)
		}
		h.apply(h.graph(""))
		if got := sbValues(h, name); got != "on/on" {
			t.Fatalf("semanage after removal: %q", got)
		}
	})
}

// TestSELinuxBooleanDefinedInTheSameApply: a module installed earlier in
// the apply defines the boolean, which is created, not adopted. Removal
// restores it before the module goes, and leaves no customization.
func TestSELinuxBooleanDefinedInTheSameApply(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		h.fixture("true", "if semodule -l | grep -qx tend-later; then semodule -r tend-later; fi; rm -f /etc/tend-later.cil")
		g := h.graph(`
file "cil" {
  path    = "/etc/tend-later.cil"
  content = "(boolean tend_later false)\n"
}
exec "module" {
  command    = "semodule -i /etc/tend-later.cil"
  unless     = "semodule -l | grep -qx tend-later"
  undo       = "semodule -r tend-later"
  depends_on = [file.cil]
}
selinux_boolean "b" {
  name       = "tend_later"
  value      = true
  depends_on = [exec.module]
}`)
		if got := summary(h.apply(g)); got != "file.cil:create exec.module:create selinux_boolean.b:create" {
			t.Fatalf("got %s", got)
		}
		if got := sbValues(h, "tend_later"); got != "on/on" {
			t.Fatalf("semanage: %q", got)
		}

		h.apply(h.graph(""))
		if got := h.sh("semodule -l | grep -x tend-later || true"); got != "" {
			t.Fatalf("the module is left: %q", got)
		}
		if got := sbLocal(h, "tend_later"); got != "" {
			t.Fatalf("booleans.local: %q", got)
		}
	})
}

// TestSELinuxBooleanModuleRemoved: a module removed by hand takes its
// boolean along: the plan shows it gone, and removal has nothing to restore.
func TestSELinuxBooleanModuleRemoved(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		h.fixture("printf '(boolean tend_gone false)' > /var/tmp/tendgone.cil && semodule -i /var/tmp/tendgone.cil && rm -f /var/tmp/tendgone.cil",
			"if semodule -l | grep -qx tendgone; then semodule -r tendgone; fi")
		if got := summary(h.apply(sbConfig(h, "tend_gone", true))); got != "selinux_boolean.b:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("semodule -r tendgone")
		p := h.plan(sbConfig(h, "tend_gone", true))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "selinux_boolean.b:create" {
			t.Fatalf("plan: %+v", p)
		}
		h.apply(h.graph(""))
		if got := sbLocal(h, "tend_gone"); got != "" {
			t.Fatalf("booleans.local: %q", got)
		}
	})
}

func TestSELinuxBooleanPlanErrors(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		_, err := h.target.Plan(context.Background(), sbConfig(h, "allow_httpd_anon_write", true))
		if err == nil || !strings.Contains(err.Error(), `allow_httpd_anon_write is the old name of httpd_anon_write: use "httpd_anon_write"`) {
			t.Fatalf("an old name: %v", err)
		}

		g := h.graph(`
selinux_boolean "a" {
  name  = "httpd_can_network_connect"
  value = true
}
selinux_boolean "b" {
  name  = "httpd_can_network_connect"
  value = false
}`)
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), `selinux_boolean.a and selinux_boolean.b both manage selinux_boolean "httpd_can_network_connect": keep one`) {
			t.Fatalf("two for one boolean: %v", err)
		}

		g = sbConfig(h, "tend_never_defined", true)
		p := h.plan(g)
		if summary(p) != "selinux_boolean.b:create" {
			t.Fatalf("plan: %s", summary(p))
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), `SELinux boolean "tend_never_defined" is not defined: install the package or policy module that defines it first, and list it in depends_on`) {
			t.Fatalf("apply: %v", err)
		}
		if summary(h.plan(g)) != "selinux_boolean.b:create" {
			t.Fatal("a failed create left a record")
		}
	})
}

func TestSELinuxBooleanSurvivesReboot(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		sbTestBoolean(h)
		sbKeep(h, "httpd_can_network_connect")
		g := func() *graph.Graph {
			return h.graph(`
selinux_boolean "test" {
  name  = "tend_test"
  value = true
}
selinux_boolean "httpd" {
  name  = "httpd_can_network_connect"
  value = true
}`)
		}
		h.apply(g())
		h.reboot()
		for _, name := range []string{"tend_test", "httpd_can_network_connect"} {
			if got := sbLive(h, name); got != name+" --> on" {
				t.Fatalf("after the reboot, getsebool: %q", got)
			}
		}
		if p := h.plan(g()); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the reboot: %+v", p)
		}
	})
}

// TestSELinuxBooleanNeedsSELinux: where SELinux is disabled the plan fails,
// and the when guard leaves the resource out.
func TestSELinuxBooleanNeedsSELinux(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.selinux() {
			t.Skip("SELinux is enabled on this host")
		}
		_, err := h.target.Plan(context.Background(), sbConfig(h, "httpd_can_network_connect", true))
		if err == nil || !strings.Contains(err.Error(), `SELinux is disabled on this host: selinux_boolean needs it enabled; guard it with when = host.selinux != "disabled"`) {
			t.Fatalf("err = %v", err)
		}
		if p := h.plan(h.graph(`
selinux_boolean "b" {
  when  = host.selinux != "disabled"
  name  = "httpd_can_network_connect"
  value = true
}`)); !p.Empty() {
			t.Fatalf("guarded: %s", summary(p))
		}
	})
}

// TestSELinuxBooleanIgnoreValue: with ignore_changes = ["value"], a live
// value set by hand stays, also when the apply puts the stored value back
// with setsebool -P, which sets the live value too.
func TestSELinuxBooleanIgnoreValue(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		sbTestBoolean(h)
		g := func() *graph.Graph {
			return h.graph(`
selinux_boolean "b" {
  name  = "tend_test"
  value = true
  lifecycle {
    ignore_changes = ["value"]
  }
}`)
		}
		h.apply(g())
		h.sh("setsebool tend_test off")
		if p := h.plan(g()); !p.Empty() || p.HasDrift() {
			t.Fatalf("an ignored live value: %s, drift %+v", summary(p), p.Drift)
		}

		// The stored value changed by hand too: the apply puts it back, and
		// the live value stays off.
		h.sh("setsebool -P tend_test off")
		p := h.plan(g())
		if summary(p) != "selinux_boolean.b:update" || sbDiff(p.Changes[0].Diff) != "persistent false -> true" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(g())
		if got := sbValues(h, "tend_test"); got != "off/on" {
			t.Fatalf("live/boot = %q, want off/on", got)
		}
	})
}

// TestSELinuxBooleanOldNameWithoutSemanage: an old name fails the plan also
// while semanage is missing, since booleans.subs_dist needs no semanage.
// Otherwise an apply that installs semanage first would fail halfway, on
// the boolean.
func TestSELinuxBooleanOldNameWithoutSemanage(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		h.fixture("dnf -y -q remove policycoreutils-python-utils", "dnf -y -q install policycoreutils-python-utils")
		_, err := h.target.Plan(context.Background(), sbConfig(h, "allow_httpd_anon_write", true))
		if err == nil || !strings.Contains(err.Error(), `allow_httpd_anon_write is the old name of httpd_anon_write: use "httpd_anon_write"`) {
			t.Fatalf("plan: %v", err)
		}
	})
}

// TestSELinuxBooleanSemanageRemoved: semanage removed by hand after the
// apply. The boolean reads as gone, and creating it again fails naming the
// package; its removal needs no semanage, as setsebool restores it.
func TestSELinuxBooleanSemanageRemoved(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		sbTestBoolean(h)
		h.apply(sbConfig(h, "tend_test", true))
		h.fixture("dnf -y -q remove policycoreutils-python-utils", "dnf -y -q install policycoreutils-python-utils")

		g := sbConfig(h, "tend_test", true)
		p := h.plan(g)
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "selinux_boolean.b:create" {
			t.Fatalf("plan: %s, drift %+v", summary(p), p.Drift)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "policycoreutils-python-utils is not installed: install it first") {
			t.Fatalf("apply: %v", err)
		}

		if got := summary(h.apply(h.graph(""))); got != "selinux_boolean.b:delete" {
			t.Fatalf("removal: %s", got)
		}
		if got := sbLive(h, "tend_test"); got != "tend_test --> off" {
			t.Fatalf("getsebool: %q", got)
		}
		if got := sbLocal(h, "tend_test"); got != "tend_test=0" {
			t.Fatalf("booleans.local: %q", got)
		}
	})
}

// sbSELinuxOff turns SELinux off from the next boot on: selinux=0 for
// EL9 and later, whose kernels no longer turn it off at boot from
// /etc/selinux/config, and SELINUX=disabled there for EL8, whose
// DigitalOcean image boots from /boot/grub2/grub.cfg while grubby writes
// kernelopts into a grubenv on the EFI partition, which GRUB does not read
// there. sbSELinuxOn undoes both, relabeling at the next boot.
const (
	sbSELinuxOff = "cp -a /etc/selinux/config /var/tmp/tend-selinux-config && sed -i 's/^SELINUX=.*/SELINUX=disabled/' /etc/selinux/config && grubby --update-kernel ALL --args selinux=0"
	sbSELinuxOn  = "grubby --update-kernel ALL --remove-args selinux && if [ -f /var/tmp/tend-selinux-config ]; then mv /var/tmp/tend-selinux-config /etc/selinux/config && touch /.autorelabel; fi"
)

// TestSELinuxBooleanDisabledLater: SELinux turned off after the apply. The
// plan fails, asking for the when guard; with the guard, the removal puts
// back the stored value, which the boolean gets once SELinux runs again.
// It boots without SELinux, then with it again, relabeling: last in the
// file, as it takes minutes.
func TestSELinuxBooleanDisabledLater(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		sbHost(h)
		h.policyModule("tendoff", "(boolean tend_off false)")
		h.apply(sbConfig(h, "tend_off", true))
		if h.root("command -v grubby").Run() != nil {
			h.install("grubby")
		}
		// If the test stops while SELinux is off, it is back from the next
		// boot on.
		h.fixture(sbSELinuxOff, sbSELinuxOn)
		h.reboot()
		if h.selinux() {
			t.Fatal("SELinux is still enabled")
		}

		_, err := h.target.Plan(context.Background(), sbConfig(h, "tend_off", true))
		if err == nil || !strings.Contains(err.Error(), `SELinux is disabled on this host: selinux_boolean needs it enabled; guard it with when = host.selinux != "disabled"`) {
			t.Fatalf("plan: %v", err)
		}
		guarded := h.graph(`
selinux_boolean "b" {
  when  = host.selinux != "disabled"
  name  = "tend_off"
  value = true
}`)
		if got := summary(h.apply(guarded)); got != "selinux_boolean.b:delete" {
			t.Fatalf("guarded: %s", got)
		}
		// Without SELinux, semanage lists the stored value twice.
		if got := sbValues(h, "tend_off"); got != "off/off" {
			t.Fatalf("semanage, SELinux off: %q", got)
		}

		h.sh(sbSELinuxOn)
		h.reboot()
		if !h.selinux() {
			t.Fatal("SELinux is still disabled")
		}
		if got := sbValues(h, "tend_off"); got != "off/off" {
			t.Fatalf("semanage, SELinux on again: %q", got)
		}
	})
}
