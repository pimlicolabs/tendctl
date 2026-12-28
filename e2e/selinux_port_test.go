package e2e

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// spHosts are the hosts selinux_port runs on: RHEL-family droplets, since
// SELinux is the kernel's and containers have no selinuxfs.
var spHosts = hosts{family: "rhel", droplet: true}

// spHost readies a host for the type: SELinux enabled and semanage
// installed (it stays installed).
func spHost(h *host) {
	h.t.Helper()
	if !h.selinux() {
		h.t.Skip("SELinux is disabled on this host")
	}
	if h.root("command -v semanage").Run() != nil {
		h.install("policycoreutils-python-utils")
	}
}

// spModule loads the module the tests' port types come from, with two
// ports of its own in the policy: 18100/tcp and 18200-18210/udp of
// tend_test_port_t. Register it before fixtures that use its types.
func spModule(h *host) {
	h.t.Helper()
	h.policyModule("tendport", `(type tend_test_port_t)
(roletype object_r tend_test_port_t)
(typeattributeset port_type (tend_test_port_t))
(type tend_other_port_t)
(roletype object_r tend_other_port_t)
(typeattributeset port_type (tend_other_port_t))
(portcon tcp 18100 (system_u object_r tend_test_port_t ((s0) (s0))))
(portcon udp (18200 18210) (system_u object_r tend_test_port_t ((s0) (s0))))
`)
}

var spLine = regexp.MustCompile(`^(\S+)\s+(tcp|udp|sctp|dccp)\s+(.+)$`)

// spTypes are the types semanage lists for a port's key, sorted: its
// local records alone (semanage port -lCn), or every record (-ln).
func spTypes(h *host, local bool, proto, port string) []string {
	h.t.Helper()
	cmd := "semanage port -ln"
	if local {
		cmd = "semanage port -lCn"
	}
	var types []string
	for _, line := range strings.Split(h.sh(cmd), "\n") {
		m := spLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil || m[2] != proto {
			continue
		}
		for _, p := range strings.Split(m[3], ",") {
			if strings.TrimSpace(p) == port {
				types = append(types, m[1])
			}
		}
	}
	slices.Sort(types)
	return types
}

// spCheck fails the test unless the port's local records, and all its
// records, have these types; "" is none.
func spCheck(h *host, proto, port, local string, all ...string) {
	h.t.Helper()
	if got := strings.Join(spTypes(h, true, proto, port), " "); got != local {
		h.t.Fatalf("%s/%s: local records %q, want %q", port, proto, got, local)
	}
	if got := strings.Join(spTypes(h, false, proto, port), " "); got != strings.Join(all, " ") {
		h.t.Fatalf("%s/%s: records %q, want %q", port, proto, got, strings.Join(all, " "))
	}
}

// spKeep puts back a port's local record after the test, as it is now.
func spKeep(h *host, proto, port string) {
	h.t.Helper()
	undo := "semanage port -d -p " + proto + " " + port + " 2>/dev/null || true"
	if t := spTypes(h, true, proto, port); len(t) == 1 {
		undo = "semanage port -a -t " + t[0] + " -p " + proto + " " + port
	}
	h.fixture("true", undo)
}

// spDiff shows a plan's attribute diffs as "attr old -> new", joined.
func spDiff(d []engine.FieldDiff) string {
	var s []string
	for _, f := range d {
		s = append(s, fmt.Sprintf("%s %v -> %v", f.Attr, f.Old, f.New))
	}
	return strings.Join(s, ", ")
}

// spConfig is one selinux_port "p".
func spConfig(h *host, port, proto, typ string) *graph.Graph {
	h.t.Helper()
	return h.graph(fmt.Sprintf(`
selinux_port "p" {
  port     = %q
  protocol = %q
  type     = %q
}`, port, proto, typ))
}

// TestSELinuxPortInstallsSemanageFirst: semanage, installed in the same
// apply, comes first; the port is created, and removed before semanage
// goes.
func TestSELinuxPortInstallsSemanageFirst(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is disabled on this host")
		}
		h.absent("policycoreutils-python-utils")
		spModule(h)
		g := h.graph(`
dnf_package "semanage" {
  name = "policycoreutils-python-utils"
}
selinux_port "p" {
  port       = 18400
  type       = "tend_test_port_t"
  depends_on = [dnf_package.semanage]
}`)
		if got := summary(h.apply(g)); got != "dnf_package.semanage:create selinux_port.p:create" {
			t.Fatalf("got %s", got)
		}
		spCheck(h, "tcp", "18400", "tend_test_port_t", "tend_test_port_t")
		const local = "grep -s 'portcon tcp 18400 ' /var/lib/selinux/targeted/active/ports.local || true"
		if got := h.sh(local); got != "portcon tcp 18400 system_u:object_r:tend_test_port_t:s0\n" {
			t.Fatalf("ports.local: %q", got)
		}

		// Removed before semanage goes, which then cannot list it.
		h.apply(h.graph(""))
		if h.root("command -v semanage").Run() == nil {
			t.Fatal("semanage is still installed")
		}
		if got := h.sh(local); got != "" {
			t.Fatalf("ports.local: %q", got)
		}
	})
}

func TestSELinuxPortLifecycle(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		spModule(h)
		p := h.apply(spConfig(h, "18400", "tcp", "tend_test_port_t"))
		if summary(p) != "selinux_port.p:create" || p.Changes[0].ID != "18400/tcp" || spDiff(p.Changes[0].Diff) != "type <nil> -> tend_test_port_t" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		spCheck(h, "tcp", "18400", "tend_test_port_t", "tend_test_port_t")

		show := h.hide("semanage")
		h.unread(spConfig(h, "18400", "tcp", "tend_test_port_t"), "semanage is not installed", "selinux_port.p")
		show()

		// Modified by hand.
		h.sh("semanage port -m -t tend_other_port_t -p tcp 18400")
		p = h.plan(spConfig(h, "18400", "tcp", "tend_test_port_t"))
		if len(p.Drift) != 1 || spDiff(p.Drift[0].Diff) != "type tend_test_port_t -> tend_other_port_t" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if summary(p) != "selinux_port.p:update" || spDiff(p.Changes[0].Diff) != "type tend_other_port_t -> tend_test_port_t" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(spConfig(h, "18400", "tcp", "tend_test_port_t"))
		spCheck(h, "tcp", "18400", "tend_test_port_t", "tend_test_port_t")

		// Deleted by hand.
		h.sh("semanage port -d -p tcp 18400")
		p = h.plan(spConfig(h, "18400", "tcp", "tend_test_port_t"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "selinux_port.p:create" {
			t.Fatalf("plan: %+v", p)
		}
		h.apply(spConfig(h, "18400", "tcp", "tend_test_port_t"))
		spCheck(h, "tcp", "18400", "tend_test_port_t", "tend_test_port_t")

		if got := summary(h.apply(spConfig(h, "18400", "tcp", "tend_other_port_t"))); got != "selinux_port.p:update" {
			t.Fatalf("got %s", got)
		}
		spCheck(h, "tcp", "18400", "tend_other_port_t", "tend_other_port_t")

		h.apply(h.graph(""))
		spCheck(h, "tcp", "18400", "")
	})
}

// TestSELinuxPortListAndProtocols: Ansible's list of ports is for_each;
// every protocol semanage takes.
func TestSELinuxPortListAndProtocols(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		spModule(h)
		g := h.graph(`
selinux_port "range" {
  for_each = toset(["18500-18510", "18512"])
  port     = each.key
  type     = "tend_test_port_t"
}
selinux_port "udp" {
  port     = 18520
  protocol = "udp"
  type     = "tend_test_port_t"
}
selinux_port "sctp" {
  port     = 18521
  protocol = "sctp"
  type     = "tend_test_port_t"
}
selinux_port "dccp" {
  port     = 18522
  protocol = "dccp"
  type     = "tend_test_port_t"
}`)
		p := h.apply(g)
		if got := summary(p); got != `selinux_port.range["18500-18510"]:create selinux_port.range["18512"]:create selinux_port.udp:create selinux_port.sctp:create selinux_port.dccp:create` {
			t.Fatalf("got %s", got)
		}
		keys := [][2]string{{"tcp", "18500-18510"}, {"tcp", "18512"}, {"udp", "18520"}, {"sctp", "18521"}, {"dccp", "18522"}}
		for _, k := range keys {
			spCheck(h, k[0], k[1], "tend_test_port_t", "tend_test_port_t")
		}
		h.apply(h.graph(""))
		for _, k := range keys {
			spCheck(h, k[0], k[1], "")
		}
	})
}

// TestSELinuxPortOfThePolicy: a port only the policy defines is not the
// resource: tend makes a local record over it, and removing that needs no
// decision and brings the policy's type back.
func TestSELinuxPortOfThePolicy(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		spModule(h)
		for _, k := range [][2]string{{"tcp", "18100"}, {"udp", "18200-18210"}} {
			proto, port := k[0], k[1]
			p := h.apply(spConfig(h, port, proto, "tend_other_port_t"))
			if summary(p) != "selinux_port.p:create" || spDiff(p.Changes[0].Diff) != "type <nil> -> tend_other_port_t" {
				t.Fatalf("%s/%s: plan: %+v", port, proto, p.Changes)
			}
			spCheck(h, proto, port, "tend_other_port_t", "tend_other_port_t", "tend_test_port_t")

			// tend's record deleted by hand.
			h.sh("semanage port -d -p " + proto + " " + port)
			p = h.plan(spConfig(h, port, proto, "tend_other_port_t"))
			if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "selinux_port.p:create" {
				t.Fatalf("%s/%s: plan: %+v", port, proto, p)
			}
			h.apply(spConfig(h, port, proto, "tend_other_port_t"))
			spCheck(h, proto, port, "tend_other_port_t", "tend_other_port_t", "tend_test_port_t")

			h.apply(h.graph(""))
			spCheck(h, proto, port, "", "tend_test_port_t")
		}

		// A port inside a range the policy defines is a record of its own.
		// Over the range, a local record would overlap it.
		h.apply(spConfig(h, "18205", "udp", "tend_other_port_t"))
		inside := func() {
			t.Helper()
			spCheck(h, "udp", "18205", "tend_other_port_t", "tend_other_port_t")
			spCheck(h, "udp", "18200-18210", "", "tend_test_port_t")
		}
		inside()
		g := h.graph(`
selinux_port "p" {
  port     = 18205
  protocol = "udp"
  type     = "tend_other_port_t"
}
selinux_port "range" {
  port     = "18200-18210"
  protocol = "udp"
  type     = "tend_other_port_t"
}`)
		p := h.plan(g)
		if got := summary(p); got != "selinux_port.range:create" {
			t.Fatalf("the range around it: got %s", got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.HasSuffix(err.Error(), "\nlocal port records cannot overlap: remove the other one first") {
			t.Fatalf("the range around it: %v", err)
		}
		inside()
		h.apply(h.graph(""))
		spCheck(h, "udp", "18205", "")

		// The distribution's policy: 8080/tcp is http_cache_port_t's.
		spKeep(h, "tcp", "8080")
		spCheck(h, "tcp", "8080", "", "http_cache_port_t")
		if got := summary(h.apply(spConfig(h, "8080", "tcp", "http_port_t"))); got != "selinux_port.p:create" {
			t.Fatalf("8080: got %s", got)
		}
		spCheck(h, "tcp", "8080", "http_port_t", "http_cache_port_t", "http_port_t")
		h.apply(h.graph(""))
		spCheck(h, "tcp", "8080", "", "http_cache_port_t")

		// 22/tcp has the wanted type already: a local record of the same
		// type, which goes again.
		spKeep(h, "tcp", "22")
		if got := summary(h.apply(spConfig(h, "22", "tcp", "ssh_port_t"))); got != "selinux_port.p:create" {
			t.Fatalf("22: got %s", got)
		}
		spCheck(h, "tcp", "22", "ssh_port_t", "ssh_port_t", "ssh_port_t")
		h.apply(h.graph(""))
		spCheck(h, "tcp", "22", "", "ssh_port_t")
	})
}

// TestSELinuxPortAdopted: a local record made outside tend is adopted, and
// removing it needs a decision.
func TestSELinuxPortAdopted(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		spModule(h)
		h.fixture("semanage port -a -t tend_test_port_t -p tcp 18450", "semanage port -d -p tcp 18450 2>/dev/null || true")
		p := h.apply(spConfig(h, "18450", "tcp", "tend_other_port_t"))
		if summary(p) != "selinux_port.p:create(adopt)" || spDiff(p.Changes[0].Diff) != "type tend_test_port_t -> tend_other_port_t" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		spCheck(h, "tcp", "18450", "tend_other_port_t", "tend_other_port_t")

		h.undecided(h.graph(""), "selinux_port.p")
		h.apply(h.graph(removed("selinux_port.p", "forget")))
		spCheck(h, "tcp", "18450", "tend_other_port_t", "tend_other_port_t")

		if got := summary(h.apply(spConfig(h, "18450", "tcp", "tend_other_port_t"))); got != "selinux_port.p:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("selinux_port.p", "delete")))
		spCheck(h, "tcp", "18450", "")

		// Replaced by a range around it: forgotten, it is in the way, and
		// stays; deleted, it goes first.
		h.sh("semanage port -a -t tend_test_port_t -p tcp 18450")
		h.fixture("true", "semanage port -d -p tcp 18450-18455 2>/dev/null || true")
		h.apply(spConfig(h, "18450", "tcp", "tend_test_port_t"))
		h.undecided(spConfig(h, "18450-18455", "tcp", "tend_test_port_t"), "selinux_port.p")
		wider := func(onRemove string) *graph.Graph {
			return h.graph(`
selinux_port "p" {
  port = "18450-18455"
  type = "tend_test_port_t"
  lifecycle {
    on_remove = "` + onRemove + `"
  }
}`)
		}
		g := wider("forget")
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "local port records cannot overlap: remove the other one first") {
			t.Fatalf("forgotten: %v", err)
		}
		spCheck(h, "tcp", "18450", "tend_test_port_t", "tend_test_port_t")
		h.apply(spConfig(h, "18450", "tcp", "tend_test_port_t"))
		if got := summary(h.apply(wider("delete"))); got != "selinux_port.p:replace" {
			t.Fatalf("got %s", got)
		}
		spCheck(h, "tcp", "18450", "")
		spCheck(h, "tcp", "18450-18455", "tend_test_port_t", "tend_test_port_t")
	})
}

// TestSELinuxPortAlias: semanage stores an alias as the type it names, which
// tend asks the kernel, on a permissive host as on an enforcing one.
func TestSELinuxPortAlias(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		if got := h.sh("getenforce"); got != "Enforcing\n" {
			t.Fatalf("SELinux is %s", got)
		}
		for _, permissive := range []bool{false, true} {
			if permissive {
				h.fixture("setenforce 0", "setenforce 1")
			}
			p := h.apply(spConfig(h, "18460", "tcp", "quantum_port_t"))
			if summary(p) != "selinux_port.p:create" || spDiff(p.Changes[0].Diff) != "type <nil> -> neutron_port_t" {
				t.Fatalf("permissive %v: plan: %+v", permissive, p.Changes)
			}
			spCheck(h, "tcp", "18460", "neutron_port_t", "neutron_port_t")
			h.apply(h.graph(""))
			spCheck(h, "tcp", "18460", "")
		}
	})
}

// TestSELinuxPortOverlap: libsemanage refuses overlapping local records,
// and a failed create leaves nothing; a range resized in place is
// replaced, the old record deleted first.
func TestSELinuxPortOverlap(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		spModule(h)
		h.apply(spConfig(h, "18470-18480", "tcp", "tend_test_port_t"))

		g := h.graph(`
selinux_port "p" {
  port = "18470-18480"
  type = "tend_test_port_t"
}
selinux_port "inside" {
  port = 18475
  type = "tend_other_port_t"
}`)
		p := h.plan(g)
		if summary(p) != "selinux_port.inside:create" {
			t.Fatalf("plan: %s", summary(p))
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "port overlap between ranges") || !strings.HasSuffix(err.Error(), "\nlocal port records cannot overlap: remove the other one first") {
			t.Fatalf("apply: %v", err)
		}
		spCheck(h, "tcp", "18475", "")
		spCheck(h, "tcp", "18470-18480", "tend_test_port_t", "tend_test_port_t")
		if summary(h.plan(g)) != "selinux_port.inside:create" {
			t.Fatal("a failed create left a record")
		}

		p = h.apply(spConfig(h, "18470-18490", "tcp", "tend_test_port_t"))
		if summary(p) != "selinux_port.p:replace" || p.Changes[0].OldID != "18470-18480/tcp" || p.Changes[0].ID != "18470-18490/tcp" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		spCheck(h, "tcp", "18470-18480", "")
		spCheck(h, "tcp", "18470-18490", "tend_test_port_t", "tend_test_port_t")
	})
}

// TestSELinuxPortTypeFromModuleInSameApply: a module installed earlier in
// the apply defines the type; removal deletes the port before the module
// goes, which libsemanage would refuse otherwise.
func TestSELinuxPortTypeFromModuleInSameApply(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		h.fixture("true", "if semodule -l | grep -qx tend-port-later; then semodule -r tend-port-later; fi; rm -f /etc/tend-port-later.cil")
		g := h.graph(`
file "cil" {
  path    = "/etc/tend-port-later.cil"
  content = "(type tend_later_port_t)\n(roletype object_r tend_later_port_t)\n(typeattributeset port_type (tend_later_port_t))\n"
}
exec "module" {
  command    = "semodule -i /etc/tend-port-later.cil"
  unless     = "semodule -l | grep -qx tend-port-later"
  undo       = "semodule -r tend-port-later"
  depends_on = [file.cil]
}
selinux_port "p" {
  port       = 18490
  type       = "tend_later_port_t"
  depends_on = [exec.module]
}`)
		if got := summary(h.apply(g)); got != "file.cil:create exec.module:create selinux_port.p:create" {
			t.Fatalf("got %s", got)
		}
		spCheck(h, "tcp", "18490", "tend_later_port_t", "tend_later_port_t")

		h.apply(h.graph(""))
		if got := h.sh("semodule -l | grep -x tend-port-later || true"); got != "" {
			t.Fatalf("the module is left: %q", got)
		}
		spCheck(h, "tcp", "18490", "")
	})
}

func TestSELinuxPortPlanErrors(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		g := h.graph(`
selinux_port "a" {
  port = 18480
  type = "tend_test_port_t"
}
selinux_port "b" {
  port     = "18480"
  protocol = "tcp"
  type     = "tend_other_port_t"
}`)
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), `selinux_port.a and selinux_port.b both manage selinux_port "18480/tcp": keep one`) {
			t.Fatalf("two for one port: %v", err)
		}

		// Not a port type: the apply fails, and leaves nothing.
		for _, typ := range []string{"tend_no_such_port_t", "etc_t"} {
			g := spConfig(h, "18480", "tcp", typ)
			p := h.plan(g)
			if summary(p) != "selinux_port.p:create" {
				t.Fatalf("%s: plan: %s", typ, summary(p))
			}
			if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "Type "+typ+" is invalid, must be a port type") {
				t.Fatalf("%s: apply: %v", typ, err)
			}
			spCheck(h, "tcp", "18480", "")
			if summary(h.plan(g)) != "selinux_port.p:create" {
				t.Fatalf("%s: a failed create left a record", typ)
			}
		}
	})
}

// TestSELinuxPortNeedsSELinux: where SELinux is disabled the plan fails,
// and the when guard leaves the resource out.
func TestSELinuxPortNeedsSELinux(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.selinux() {
			t.Skip("SELinux is enabled on this host")
		}
		_, err := h.target.Plan(context.Background(), spConfig(h, "8080", "tcp", "http_port_t"))
		if err == nil || !strings.Contains(err.Error(), `SELinux is disabled on this host: selinux_port needs it enabled; guard it with when = host.selinux != "disabled"`) {
			t.Fatalf("err = %v", err)
		}
		if p := h.plan(h.graph(`
selinux_port "p" {
  when = host.selinux != "disabled"
  port = 8080
  type = "http_port_t"
}`)); !p.Empty() {
			t.Fatalf("guarded: %s", summary(p))
		}
	})
}

// spSELinuxOff turns SELinux off from the next boot on: selinux=0 for
// EL9 and later, whose kernels no longer turn it off at boot from
// /etc/selinux/config, and SELINUX=disabled there for EL8, whose
// DigitalOcean image boots from /boot/grub2/grub.cfg while grubby writes
// kernelopts into a grubenv on the EFI partition, which GRUB does not read
// there. spSELinuxOn undoes both, relabeling at the next boot.
const (
	spSELinuxOff = "cp -a /etc/selinux/config /var/tmp/tend-selinux-config && sed -i 's/^SELINUX=.*/SELINUX=disabled/' /etc/selinux/config && grubby --update-kernel ALL --args selinux=0"
	spSELinuxOn  = "grubby --update-kernel ALL --remove-args selinux && if [ -f /var/tmp/tend-selinux-config ]; then mv /var/tmp/tend-selinux-config /etc/selinux/config && touch /.autorelabel; fi"
)

// TestSELinuxPortDisabledLater: SELinux turned off after the apply. The
// plan fails, asking for the when guard; with the guard, the removal
// deletes the record from the policy store. It boots without SELinux, then
// with it again, relabeling: last in the file, as it takes minutes.
func TestSELinuxPortDisabledLater(t *testing.T) {
	onHosts(t, spHosts, func(t *testing.T, h *host) {
		spHost(h)
		spKeep(h, "tcp", "18480")
		h.apply(spConfig(h, "18480", "tcp", "http_port_t"))
		if h.root("command -v grubby").Run() != nil {
			h.install("grubby")
		}
		// If the test stops while SELinux is off, it is back from the next
		// boot on.
		h.fixture(spSELinuxOff, spSELinuxOn)
		h.reboot()
		if h.selinux() {
			t.Fatal("SELinux is still enabled")
		}

		_, err := h.target.Plan(context.Background(), spConfig(h, "18480", "tcp", "http_port_t"))
		if err == nil || !strings.Contains(err.Error(), `SELinux is disabled on this host: selinux_port needs it enabled; guard it with when = host.selinux != "disabled"`) {
			t.Fatalf("plan: %v", err)
		}
		if got := summary(h.apply(h.graph(`
selinux_port "p" {
  when = host.selinux != "disabled"
  port = 18480
  type = "http_port_t"
}`))); got != "selinux_port.p:delete" {
			t.Fatalf("guarded: %s", got)
		}
		spCheck(h, "tcp", "18480", "")

		h.sh(spSELinuxOn)
		h.reboot()
		if !h.selinux() {
			t.Fatal("SELinux is still disabled")
		}
		spCheck(h, "tcp", "18480", "")
	})
}
