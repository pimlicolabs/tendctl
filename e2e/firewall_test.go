package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// The firewall's e2e tests. firewall_port runs on containers too: ufw
// inactive and firewalld stopped write only their saved rules. The
// firewall needs droplets: containers have no systemd, no NET_ADMIN and no
// sshd. Every h.sh is a new ssh connection, so on a droplet each one also
// proves that ssh still gets in.

// fwProgram is the program of the host's firewall tool.
func fwProgram(h *host) string {
	if h.family == "debian" {
		return "ufw"
	}
	return "firewall-offline-cmd"
}

// fwInstalled reports whether the host's firewall tool is installed.
func fwInstalled(h *host) bool {
	return h.root("command -v "+fwProgram(h)).Run() == nil
}

// fwInstall installs the host's firewall tool, as a fixture: removed,
// with its configuration, after the test when the test installed it.
func fwInstall(h *host) {
	h.t.Helper()
	h.freshSSH = true
	if fwInstalled(h) {
		return
	}
	switch h.family {
	case "debian":
		h.fixture(aptWait+"w apt-get update -q >/dev/null && w apt-get install -y -q ufw >/dev/null",
			aptWait+"w apt-get purge -y -q ufw >/dev/null; rm -rf /etc/ufw")
	default:
		kmModulesExtra(h)
		h.fixture("dnf install -y -q firewalld >/dev/null",
			"systemctl disable --now firewalld >/dev/null 2>&1; dnf remove -y -q firewalld >/dev/null; rm -rf /etc/firewalld")
	}
}

// fwdRunning reports whether firewalld runs.
func fwdRunning(h *host) bool {
	return h.root("systemctl is-active --quiet firewalld").Run() == nil
}

// fwdCmd is firewalld's command for its saved configuration: firewall-cmd
// --permanent while it runs, else firewall-offline-cmd.
func fwdCmd(h *host) string {
	if fwdRunning(h) {
		return "firewall-cmd --permanent"
	}
	return "firewall-offline-cmd"
}

// fwdChange runs a firewall-cmd option on the saved configuration, and on
// the running firewalld too.
func fwdChange(h *host, opt string) {
	h.t.Helper()
	if fwdRunning(h) {
		h.sh("firewall-cmd " + opt + " >/dev/null")
	}
	h.sh(fwdCmd(h) + " " + opt + " >/dev/null")
}

// fwRules lists the host's saved rules: ufw's tuples, of user.rules then
// user6.rules, or the rich rules of firewalld's default zone.
func fwRules(h *host) []string {
	h.t.Helper()
	var out string
	if h.family == "debian" {
		out = h.sh("cat /etc/ufw/user.rules /etc/ufw/user6.rules | grep '^### tuple ###' || true")
	} else {
		out = h.sh(fwdCmd(h) + " --list-rich-rules")
	}
	var rules []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			rules = append(rules, l)
		}
	}
	slices.Sort(rules)
	return rules
}

// wantRules fails the test unless the saved rules are before plus added.
func wantRules(h *host, before, added []string) {
	h.t.Helper()
	want := slices.Concat(before, added)
	slices.Sort(want)
	if got := fwRules(h); !slices.Equal(got, want) {
		h.t.Fatalf("saved rules:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// ufwIPv6 reports whether ufw writes IPv6 rules.
func ufwIPv6(h *host) bool {
	return h.root("grep -qx 'IPV6=yes' /etc/default/ufw && test -d /proc/sys/net/ipv6").Run() == nil
}

// tuple is a ufw tuple line, IPv4 or IPv6 by the source given.
func tuple(proto, port, src string) string {
	dst := "0.0.0.0/0"
	if strings.Contains(src, ":") {
		dst = "::/0"
	}
	return "### tuple ### allow " + proto + " " + port + " " + dst + " any " + src + " in"
}

// ufwBoth is a rule's tuples without a source: IPv4, and IPv6 when ufw
// writes it.
func ufwBoth(h *host, proto, port string) []string {
	out := []string{tuple(proto, port, "0.0.0.0/0")}
	if ufwIPv6(h) {
		out = append(out, tuple(proto, port, "::/0"))
	}
	return out
}

// rich is a firewalld rich rule as firewalld prints it.
func rich(port, proto, source string) string {
	r := `port port="` + port + `" protocol="` + proto + `" accept`
	switch {
	case source == "":
		return "rule " + r
	case strings.Contains(source, ":"):
		return `rule family="ipv6" source address="` + source + `" ` + r
	}
	return `rule family="ipv4" source address="` + source + `" ` + r
}

// sortedSummary is summary with the changes sorted, for plans whose order
// does not matter.
func sortedSummary(p *engine.Plan) string {
	s := strings.Fields(summary(p))
	slices.Sort(s)
	return strings.Join(s, " ")
}

// fwDrift lists a plan's drift: "<address> gone" or "<address> <attr>".
func fwDrift(p *engine.Plan) []string {
	var out []string
	for _, d := range p.Drift {
		if d.Gone {
			out = append(out, d.Address+" gone")
		}
		for _, f := range d.Diff {
			out = append(out, d.Address+" "+f.Attr)
		}
	}
	slices.Sort(out)
	return out
}

// fwApplyErr plans and applies g, and returns the error.
func fwApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// fwLoadErr loads a config and returns its error, "" when it loads.
func fwLoadErr(h *host, src string) string {
	h.t.Helper()
	dir := h.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(src), 0o644); err != nil {
		h.t.Fatal(err)
	}
	fs, err := h.target.Facts(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if _, diags := config.Load(config.Options{Dirs: []string{dir}, Facts: &fs, Registry: resources.Registry()}); diags.HasErrors() {
		return diags.Error()
	}
	return ""
}

// fwAbsent removes the host's firewall tool for a test that installs it.
// Ubuntu's droplet image has ufw, which other tests need: it skips there.
func fwAbsent(h *host) {
	h.t.Helper()
	h.freshSSH = true
	if h.shared && h.os.ID == "ubuntu" {
		h.t.Skip("Ubuntu's droplet image has ufw")
	}
	h.absent("ufw", "firewalld")
}

// TestFirewallInstallsToolFirst: the tool and a firewall_port in one
// apply, through a depends_on that names each family's tool.
func TestFirewallInstallsToolFirst(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		fwAbsent(h)
		kmModulesExtra(h)
		// dnf_package's removal takes along the dependencies nothing needs,
		// ipset among them, whose %preun refuses while the kernel has xt_set
		// loaded and rmmod fails: always in a container on a host that
		// loaded it. Installed first, outside tend, ipset stays.
		if h.family == "rhel" && h.root("rpm -q ipset").Run() != nil {
			h.install("ipset")
		}
		// What the removal leaves: apt-get remove keeps /etc/ufw, and dnf
		// remove keeps the zone firewall-offline-cmd wrote.
		h.fixture("true", "DEBIAN_FRONTEND=noninteractive apt-get purge -y -q ufw >/dev/null 2>&1; rm -rf /etc/ufw /etc/firewalld")
		g := h.graph(`
apt_package "ufw" {
  name = "ufw"
  when = host.os.family == "debian"
}
dnf_package "firewalld" {
  name = "firewalld"
  when = host.os.family == "rhel"
}
firewall_port "telnet" {
  port       = 23
  depends_on = [apt_package.ufw, dnf_package.firewalld]
}`)
		tool := map[string]string{"debian": "apt_package.ufw", "rhel": "dnf_package.firewalld"}[h.family]
		if got := summary(h.plan(g)); got != tool+":create firewall_port.telnet:create" {
			t.Fatalf("plan: %s", got)
		}
		h.apply(g)
		if h.family == "debian" {
			wantRules(h, nil, ufwBoth(h, "tcp", "23"))
		} else {
			wantRules(h, nil, []string{rich("23", "tcp", "")})
		}

		if got := summary(h.apply(h.graph(""))); got != "firewall_port.telnet:delete "+tool+":delete" {
			t.Fatalf("removal: %s", got)
		}
		if fwInstalled(h) {
			t.Fatal("the tool was not removed")
		}
		// firewalld keeps the zone as it was before its last change in
		// public.xml.old.
		if h.sh("grep -s ' 23 ' /etc/ufw/user.rules /etc/ufw/user6.rules; grep -s 'port=\"23\"' /etc/firewalld/zones/*.xml; true") != "" {
			t.Fatal("the rule was not deleted")
		}
	})
}

// The source and protocol must apply to every port. Dropping one leaves
// only the other rule, with the same restrictions.
func TestFirewallPortList(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		fwInstall(h)
		before := fwRules(h)
		const source = "192.0.2.0/24"
		rule := func(port string) string {
			if h.family == "debian" {
				return tuple("udp", port, source)
			}
			return rich(port, "udp", source)
		}
		const both = `
firewall_port "internal" {
  ports    = [18421, 18422]
  protocol = "udp"
  source   = "` + source + `"
}`
		h.apply(h.graph(both))
		wantRules(h, before, []string{rule("18421"), rule("18422")})
		if got := summary(h.apply(h.graph(strings.Replace(both, "18421, ", "", 1)))); got != `firewall_port.internal["18421"]:delete` {
			t.Fatalf("plan: %s", got)
		}
		wantRules(h, before, []string{rule("18422")})
		h.apply(h.graph(""))
		wantRules(h, before, nil)
	})
}

// TestFirewallPortLifecycle: ports saved with the firewall off, as on
// containers, or through a running firewalld on a droplet.
func TestFirewallPortLifecycle(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		fwInstall(h)
		// A rule made by hand, with a comment on ufw.
		pre := rich("8081", "tcp", "")
		if h.family == "debian" {
			h.fixture("ufw allow 8081/tcp comment pre >/dev/null", "ufw delete allow 8081/tcp >/dev/null 2>&1; true")
		} else {
			fwdChange(h, "--add-rich-rule='"+pre+"'")
			h.fixture("true", "firewall-cmd --remove-rich-rule='"+pre+"' >/dev/null 2>&1; "+fwdCmd(h)+" --remove-rich-rule='"+pre+"' >/dev/null")
		}
		before := fwRules(h)
		if h.family == "debian" && !slices.Contains(before, tuple("tcp", "8081", "0.0.0.0/0")+" comment=707265") {
			t.Fatalf("fixture: %q", before)
		}

		ports := `
firewall_port "telnet" {
  port = 23
}
firewall_port "range" {
  port = "5500-6850"
}
firewall_port "udp" {
  port     = "60000:61000"
  protocol = "udp"
}
firewall_port "syslog" {
  port     = 514
  protocol = "udp"
  source   = "1.2.3.4/32"
}
firewall_port "smtp6" {
  port   = 25
  source = "2001:DB8::/32"
}
firewall_port "internal" {
  port   = 8443
  source = "10.0.0.0/8"
}`
		g := h.graph(ports + `
firewall_port "pre" {
  port = 8081
}`)
		if got := sortedSummary(h.apply(g)); got != "firewall_port.internal:create firewall_port.pre:create(adopt) firewall_port.range:create firewall_port.smtp6:create firewall_port.syslog:create firewall_port.telnet:create firewall_port.udp:create" {
			t.Fatalf("got %s", got)
		}
		var added []string
		if h.family == "debian" {
			added = slices.Concat(ufwBoth(h, "tcp", "23"), ufwBoth(h, "tcp", "5500:6850"), ufwBoth(h, "udp", "60000:61000"),
				[]string{tuple("udp", "514", "1.2.3.4"), tuple("tcp", "25", "2001:db8::/32"), tuple("tcp", "8443", "10.0.0.0/8")})
		} else {
			added = []string{rich("23", "tcp", ""), rich("5500-6850", "tcp", ""), rich("60000-61000", "udp", ""),
				rich("514", "udp", "1.2.3.4"), rich("25", "tcp", "2001:db8::/32"), rich("8443", "tcp", "10.0.0.0/8")}
		}
		wantRules(h, before, added)

		show := h.hide(fwProgram(h))
		h.unread(g, map[string]string{"debian": "ufw", "rhel": "firewalld"}[h.family]+" is not installed", "firewall_port.telnet", "firewall_port.pre")
		show()

		// Deleted by hand: gone, and added again.
		if h.family == "debian" {
			h.sh("ufw delete allow 23/tcp >/dev/null")
		} else {
			fwdChange(h, `--remove-rich-rule='`+rich("23", "tcp", "")+`'`)
		}
		p := h.plan(g)
		if got := fwDrift(p); !slices.Equal(got, []string{"firewall_port.telnet gone"}) || summary(p) != "firewall_port.telnet:create" {
			t.Fatalf("drift %q, plan %s", got, summary(p))
		}
		h.apply(g)
		wantRules(h, before, added)

		// One half of a ufw rule deleted, as ufw delete <number> does.
		if h.family == "debian" && ufwIPv6(h) {
			h.sh(`sed -i '/^### tuple ### allow udp 60000:61000 ::\/0 any ::\/0 in$/,+1d' /etc/ufw/user6.rules`)
			if p := h.plan(g); summary(p) != "firewall_port.udp:update" || !slices.Equal(fwDrift(p), []string{"firewall_port.udp live"}) {
				t.Fatalf("a half deleted: %s, drift %q", summary(p), fwDrift(p))
			}
			h.apply(g)
			wantRules(h, before, added)
		}

		// Removed: tend's rules go. The one made by hand needs a decision;
		// forgotten, it stays, comment and all.
		h.undecided(h.graph(""), "firewall_port.pre")
		h.apply(h.graph(removed("firewall_port.pre", "forget")))
		wantRules(h, before, nil)

		// Adopted again, and deleted.
		if got := summary(h.apply(h.graph(`
firewall_port "pre" {
  port = 8081
}`))); got != "firewall_port.pre:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(removed("firewall_port.pre", "delete")))); got != "firewall_port.pre:delete" {
			t.Fatalf("got %s", got)
		}
		if h.family == "debian" {
			wantRules(h, slices.DeleteFunc(slices.Clone(before), func(r string) bool { return strings.Contains(r, " tcp 8081 ") }), nil)
		} else {
			wantRules(h, slices.DeleteFunc(slices.Clone(before), func(r string) bool { return r == pre }), nil)
		}

		// The same port twice, and the firewall twice: the plan fails.
		for _, tc := range []struct{ src, want string }{
			{`
firewall_port "a" {
  port = 443
}
firewall_port "b" {
  port = "0443"
}`, `firewall_port.a and firewall_port.b both manage firewall_port "443/tcp": keep one`},
			{`
firewall "a" {}
firewall "b" {}`, `firewall.a and firewall.b both manage firewall "firewall": keep one`},
		} {
			if _, err := h.target.Plan(context.Background(), h.graph(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("plan: %v, want %q", err, tc.want)
			}
		}

		// Specs Normalize rejects.
		for _, tc := range []struct{ attrs, want string }{
			{`port = "22; reboot #"`, `port "22; reboot #" must be a port from 1 to 65535`},
			{`port = "20-10"`, `port range "20-10" must go from low to high`},
			{`port = "80-80"`, `port range "80-80" is one port: write "80"`},
			{"port = 22\n  protocol = \"any\"", `protocol must be "tcp" or "udp"`},
			{"port = 22\n  source = \"10.1.2.3/8\"", `source "10.1.2.3/8" has host bits set: write "10.0.0.0/8"`},
			{"port = 22\n  source = \"0.0.0.0/0\"", `omit source to allow every address`},
		} {
			if got := fwLoadErr(h, "firewall_port \"p\" {\n  "+tc.attrs+"\n}"); !strings.Contains(got, tc.want) {
				t.Fatalf("%s: got %q, want %q", tc.attrs, got, tc.want)
			}
		}
	})
}

// TestFirewallPortReplaced: another port replaces an adopted rule, which
// lifecycle's on_remove keeps or deletes.
func TestFirewallPortReplaced(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fwInstall(h)
		before := fwRules(h)
		rules := func(port string) []string {
			if h.family == "debian" {
				return ufwBoth(h, "tcp", port)
			}
			return []string{rich(port, "tcp", "")}
		}
		if h.family == "debian" {
			h.fixture("ufw allow 8081/tcp >/dev/null", "ufw delete allow 8081/tcp >/dev/null 2>&1; true")
		} else {
			fwdChange(h, "--add-rich-rule='"+rules("8081")[0]+"'")
			h.fixture("true", "firewall-cmd --remove-rich-rule='"+rules("8081")[0]+"' >/dev/null 2>&1; "+fwdCmd(h)+" --remove-rich-rule='"+rules("8081")[0]+"' >/dev/null 2>&1; true")
		}
		cfg := func(port, lifecycle string) *graph.Graph {
			return h.graph("firewall_port \"p\" {\n  port = " + port + "\n" + lifecycle + "}\n")
		}
		const forget, del = "  lifecycle {\n    on_remove = \"forget\"\n  }\n", "  lifecycle {\n    on_remove = \"delete\"\n  }\n"
		adopt := func() {
			t.Helper()
			if got := summary(h.apply(cfg("8081", ""))); got != "firewall_port.p:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			h.undecided(cfg("8082", ""), "firewall_port.p")
		}
		adopt()
		h.apply(cfg("8082", forget))
		wantRules(h, before, slices.Concat(rules("8081"), rules("8082")))
		h.apply(h.graph(removed("firewall_port.p", "delete")))
		wantRules(h, before, rules("8081"))

		adopt()
		h.apply(cfg("8082", del))
		wantRules(h, before, rules("8082"))
	})
}

// TestFirewallPortFailedCreateLeavesNothing: ufw refuses an IPv6 source
// while IPV6=no.
func TestFirewallPortFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		fwInstall(h)
		ipv6 := strings.TrimSpace(h.sh("grep '^IPV6=' /etc/default/ufw || true"))
		h.fixture("sed -i 's/^IPV6=.*/IPV6=no/' /etc/default/ufw", "sed -i 's/^IPV6=.*/"+ipv6+"/' /etc/default/ufw")
		before := fwRules(h)
		err := fwApplyErr(h, h.graph(`
firewall_port "smtp6" {
  port   = 25
  source = "2001:db8::/32"
}`))
		if err == nil || !strings.Contains(err.Error(), "IPv6 support not enabled") {
			t.Fatalf("got %v", err)
		}
		wantRules(h, before, nil)
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("a record was left: %s", summary(p))
		}
	})
}

// TestFirewallPortToolRemovedByHand: removing a port whose tool is gone
// fails while the tool's saved rules remain, and does nothing once they
// are purged.
func TestFirewallPortToolRemovedByHand(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fwAbsent(h)
		fwInstall(h)
		h.apply(h.graph(`
firewall_port "telnet" {
  port = 23
}`))
		tool, dir := "ufw", "/etc/ufw"
		if h.family == "debian" {
			h.sh(aptWait + "w apt-get remove -y -q ufw >/dev/null")
		} else {
			tool, dir = "firewalld", "/etc/firewalld"
			// Only firewalld: on Fedora's containers, removing ipset fails.
			h.sh("rpm -e firewalld")
		}
		// Its rules cannot be read while the tool is missing.
		h.unread(h.graph(`
firewall_port "telnet" {
  port = 23
}`), tool+" is not installed", "firewall_port.telnet")
		want := tool + ` is needed to remove firewall_port "23/tcp": remove it before ` + tool + ` (depends_on), or forget it with a removed block (on_remove = "forget")`
		if err := fwApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		h.sh("rm -rf " + dir)
		h.apply(h.graph(""))
	})
}

// ufwTupleLines lists ufw's tuples as user.rules then user6.rules hold
// them, in order.
func ufwTupleLines(h *host) []string {
	h.t.Helper()
	return strings.Split(strings.TrimSpace(h.sh("grep -h '^### tuple ###' /etc/ufw/user.rules /etc/ufw/user6.rules || true")), "\n")
}

// TestFirewallPortUfwReplacesARule: ufw rules for the ports before tend, of
// another action, which ufw allow replaces. The apply makes each port an
// allow, which is tend's: removal needs no decision, deletes both halves
// and does not bring the old rule back. Where one half allowed already, the
// rule is adopted and gets its other half, and removal needs a decision.
func TestFirewallPortUfwReplacesARule(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		fwInstall(h)
		before := fwRules(h)
		type fixture struct{ port, cmd, undo string }
		fixtures := []fixture{
			{"23", "ufw deny 23/tcp", "ufw delete deny 23/tcp"},
			{"24", "ufw reject proto tcp from any to any port 24 comment 'pre 24'", "ufw delete reject proto tcp from any to any port 24"},
			{"25", "ufw limit log-all 25/tcp", "ufw delete limit log-all 25/tcp"},
		}
		v6 := ufwIPv6(h)
		// The ports of which one half allows already.
		var halves []string
		if v6 {
			halves = []string{"26", "27"}
			fixtures = append(fixtures,
				fixture{"26", "ufw allow proto tcp from 0.0.0.0/0 to any port 26 comment pre", "true"},
				fixture{"27", "ufw deny proto tcp from 0.0.0.0/0 to any port 27 && ufw allow proto tcp from ::/0 to any port 27 comment v6",
					"ufw delete deny proto tcp from 0.0.0.0/0 to any port 27"})
		}
		var cfg string
		var want []string
		for _, f := range fixtures {
			h.fixture(f.cmd+" >/dev/null", f.undo+" >/dev/null 2>&1; ufw delete allow "+f.port+"/tcp >/dev/null 2>&1; true")
			cfg += "\nfirewall_port \"p" + f.port + "\" {\n  port = " + f.port + "\n}\n"
			action := "create"
			if slices.Contains(halves, f.port) {
				action = "create(adopt)"
			}
			want = append(want, "firewall_port.p"+f.port+":"+action)
		}
		if got := sortedSummary(h.apply(h.graph(cfg))); got != strings.Join(want, " ") {
			t.Fatalf("got %s, want %s", got, strings.Join(want, " "))
		}
		// Each port allows, in both halves; a half that allowed keeps its
		// comment.
		rules := fwRules(h)
		for _, f := range fixtures {
			for _, half := range []string{"0.0.0.0/0", "::/0"} {
				if half == "::/0" && !v6 {
					continue
				}
				tu := tuple("tcp", f.port, half)
				if !slices.Contains(rules, tu) && !slices.ContainsFunc(rules, func(r string) bool { return strings.HasPrefix(r, tu+" comment=") }) {
					t.Fatalf("%s: no allow %q in\n%s", f.cmd, tu, strings.Join(rules, "\n"))
				}
			}
		}
		if v6 && !slices.Contains(rules, tuple("tcp", "26", "0.0.0.0/0")+" comment=707265") {
			t.Errorf("the IPv4 half of 26 lost its comment:\n%s", strings.Join(rules, "\n"))
		}

		var decisions string
		if v6 {
			h.undecided(h.graph(""), "firewall_port.p27", "firewall_port.p26")
			decisions = removed("firewall_port.p26", "delete") + removed("firewall_port.p27", "delete")
		}
		h.apply(h.graph(decisions))
		wantRules(h, before, nil)
	})
}

// fwUfwState is how ufw is on and off, and its incoming policy, as its own
// files and systemd say.
const fwUfwState = "ufw status | head -n1; grep '^ENABLED=' /etc/ufw/ufw.conf; systemctl is-enabled ufw || true; grep '^DEFAULT_INPUT_POLICY=' /etc/default/ufw"

// ufwIncomingWord is ufw default's word for the incoming policy now.
func ufwIncomingWord(h *host) string {
	h.t.Helper()
	policy := strings.TrimSpace(h.sh(". /etc/default/ufw && echo $DEFAULT_INPUT_POLICY"))
	return map[string]string{"ACCEPT": "allow", "DROP": "deny", "REJECT": "reject"}[policy]
}

// TestFirewallStoppedButOnAtBoot: a firewall stopped now but on at boot, as
// systemctl stop leaves it, with incoming connections allowed. The ports
// are saved without starting it; the firewall then starts it and denies
// incoming connections.
func TestFirewallStoppedButOnAtBoot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		var state string
		if h.family == "debian" {
			h.fixture("ufw allow 22/tcp >/dev/null && ufw default allow incoming >/dev/null && ufw --force enable >/dev/null && systemctl enable ufw 2>/dev/null && systemctl restart ufw && systemctl stop ufw",
				"ufw disable >/dev/null; ufw delete allow 22/tcp >/dev/null; ufw default "+ufwIncomingWord(h)+" incoming >/dev/null; true")
			state = fwUfwState
		} else {
			target := strings.TrimSpace(h.sh("firewall-offline-cmd --get-target"))
			h.fixture("firewall-offline-cmd --set-target=ACCEPT >/dev/null && systemctl enable firewalld 2>/dev/null",
				"systemctl disable firewalld 2>/dev/null; firewall-offline-cmd --set-target="+target+" >/dev/null")
			state = "systemctl is-active firewalld || true; systemctl is-enabled firewalld || true; firewall-offline-cmd --get-target"
		}
		before := strings.TrimSpace(h.sh(state))
		want := map[string]string{"debian": "Status: inactive\nENABLED=yes\nenabled\nDEFAULT_INPUT_POLICY=\"ACCEPT\"", "rhel": "inactive\nenabled\nACCEPT"}[h.family]
		if before != want {
			t.Fatalf("fixture: %q, want %q", before, want)
		}
		ssh, sshAction := fwSSH(fwRules(h))
		ports := ssh + `
firewall_port "web" {
  port = 8443
}`
		if got := sortedSummary(h.apply(h.graph(ports))); got != "firewall_port.ssh:"+sshAction+" firewall_port.web:create" {
			t.Fatalf("ports: %s", got)
		}
		if got := strings.TrimSpace(h.sh(state)); got != before {
			t.Fatalf("the ports changed the firewall: %q, want %q", got, before)
		}
		if got := summary(h.apply(h.graph(ports + `
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`))); got != "firewall.fw:create" {
			t.Fatalf("firewall: %s", got)
		}
		fwWantOn(h)
		if !fwLive(h, "8443") {
			t.Fatal("8443 is not live")
		}
		if h.family != "debian" {
			return
		}

		// Stopped again, ufw is only started: the log does not say that it
		// is off at boot.
		h.sh("systemctl restart ufw && systemctl stop ufw")
		g := h.graph(ports + `
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		var logs []string
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
			if e.Kind == "log" {
				logs = append(logs, e.Message)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(logs, []string{"ufw --force enable"}) {
			t.Fatalf("logs: %q", logs)
		}
		fwWantOn(h)
	})
}

// TestFirewallPortUfwStoppedOnAtBoot: ufw on at boot but stopped, where
// ufw allow and ufw delete fail after saving the IPv4 half. tend saves the
// port, both halves, and deletes it again, ufw stopped throughout.
func TestFirewallPortUfwStoppedOnAtBoot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.family != "debian" {
			t.Skip("ufw: a stopped firewalld takes firewall-offline-cmd")
		}
		fwInstall(h)
		fwOff(h)
		h.fixture("ufw allow 22/tcp >/dev/null && ufw --force enable >/dev/null && systemctl enable ufw 2>/dev/null && systemctl restart ufw && systemctl stop ufw",
			"ufw disable >/dev/null; ufw delete allow 22/tcp >/dev/null; ufw delete allow 23/tcp >/dev/null; true")
		state := strings.TrimSpace(h.sh(fwUfwState))
		if !strings.HasPrefix(state, "Status: inactive\nENABLED=yes\nenabled") {
			t.Fatalf("fixture: %q", state)
		}
		before, rules := ufwTupleLines(h), fwRules(h)
		g := h.graph(`
firewall_port "telnet" {
  port = 23
}`)
		if got := summary(h.apply(g)); got != "firewall_port.telnet:create" {
			t.Fatalf("got %s", got)
		}
		wantRules(h, rules, ufwBoth(h, "tcp", "23"))
		if got := strings.TrimSpace(h.sh(fwUfwState)); got != state {
			t.Fatalf("the port changed ufw's state: %q, want %q", got, state)
		}
		h.apply(h.graph(""))
		if got := ufwTupleLines(h); !slices.Equal(got, before) {
			t.Fatalf("after removal:\n%s\nwant, as before tend:\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
		if got := strings.TrimSpace(h.sh(fwUfwState)); got != state {
			t.Fatalf("after removal: %q, want %q", got, state)
		}
	})
}

// TestFirewallFailedCreate: the firewall's unit masked, with incoming
// connections allowed: turning it on fails with systemctl's error, after
// the incoming policy, and on ufw the firewall, changed. ssh still gets in,
// and once the unit is unmasked the next apply finishes.
func TestFirewallFailedCreate(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		unit := "ufw"
		if h.family == "debian" {
			h.fixture("ufw allow 22/tcp >/dev/null && ufw default allow incoming >/dev/null && systemctl mask ufw 2>/dev/null",
				"systemctl unmask ufw 2>/dev/null; ufw disable >/dev/null; ufw delete allow 22/tcp >/dev/null; ufw default "+ufwIncomingWord(h)+" incoming >/dev/null; true")
		} else {
			unit = "firewalld"
			target := strings.TrimSpace(h.sh("firewall-offline-cmd --get-target"))
			h.fixture("firewall-offline-cmd --set-target=ACCEPT >/dev/null && systemctl mask firewalld 2>/dev/null",
				"systemctl unmask firewalld 2>/dev/null; systemctl disable --now firewalld 2>/dev/null; firewall-offline-cmd --set-target="+target+" >/dev/null; true")
		}
		ssh, _ := fwSSH(fwRules(h))
		g := h.graph(ssh + `
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		if err := fwApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "masked") {
			t.Fatalf("got %v, want systemctl's masked error", err)
		}
		h.sh("systemctl unmask " + unit + " 2>/dev/null")
		if got := summary(h.apply(g)); got != "firewall.fw:create" {
			t.Fatalf("unmasked: %s", got)
		}
		fwWantOn(h)
	})
}

// TestFirewallPortUfwLoggedByHandIsRemoved: tend's rules for 23 and 24
// changed by hand, logging turned on and a comment added, which ufw
// rewrites in place: they are still tend's rules, and removal deletes
// them.
func TestFirewallPortUfwLoggedByHandIsRemoved(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		fwInstall(h)
		h.fixture("true", "for p in 23 24; do ufw delete allow log $p/tcp; ufw delete allow log-all $p/tcp; ufw delete allow $p/tcp; done >/dev/null 2>&1; true")
		before := ufwTupleLines(h)
		g := h.graph(`
firewall_port "a" {
  port = 23
}
firewall_port "b" {
  port = 24
}`)
		h.apply(g)
		h.sh("ufw allow log 23/tcp >/dev/null && ufw allow log-all proto tcp from 0.0.0.0/0 to any port 24 comment hand >/dev/null")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after the change by hand: %s, drift %q", summary(p), fwDrift(p))
		}
		h.apply(h.graph(""))
		if got := ufwTupleLines(h); !slices.Equal(got, before) {
			t.Fatalf("after removal:\n%s\nwant, as before tend:\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
	})
}

// TestFirewallPortUfwIPv6OffIsRemoved: tend's rules, one without a source
// and one from an IPv6 network, saved while ufw keeps IPv6 rules; then
// IPV6=no. Removal deletes their IPv6 halves all the same, which ufw
// itself refuses then, so they do not come back with IPV6=yes.
func TestFirewallPortUfwIPv6OffIsRemoved(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		fwInstall(h)
		if !ufwIPv6(h) {
			t.Skip("ufw keeps no IPv6 rules here")
		}
		h.fixture("true", "ufw delete allow 23/tcp >/dev/null 2>&1; ufw delete allow proto tcp from 2001:db8::/32 to any port 25 >/dev/null 2>&1; true")
		before := ufwTupleLines(h)
		h.apply(h.graph(`
firewall_port "a" {
  port = 23
}
firewall_port "smtp6" {
  port   = 25
  source = "2001:db8::/32"
}`))
		ipv6 := strings.TrimSpace(h.sh("grep '^IPV6=' /etc/default/ufw"))
		h.fixture("sed -i 's/^IPV6=.*/IPV6=no/' /etc/default/ufw", "sed -i 's/^IPV6=.*/"+ipv6+"/' /etc/default/ufw")
		h.apply(h.graph(""))
		if got := h.sh("grep '^IPV6=' /etc/default/ufw"); strings.TrimSpace(got) != "IPV6=no" {
			t.Fatalf("removal changed IPV6: %s", got)
		}
		h.sh("sed -i 's/^IPV6=.*/" + ipv6 + "/' /etc/default/ufw")
		if got := ufwTupleLines(h); !slices.Equal(got, before) {
			t.Fatalf("after removal, IPv6 back on:\n%s\nwant, as before tend:\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
	})
}

// TestFirewallPortUfwKernelIPv6OffIsRemoved: tend's rules, one without a
// source and one from an IPv6 network, saved while the kernel has IPv6; then
// it boots without. Removal deletes their IPv6 halves from ufw's file, which
// ufw itself cannot change then, so the port is not open again once IPv6 is
// back.
func TestFirewallPortUfwKernelIPv6OffIsRemoved(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.family != "debian" {
			t.Skip("ufw: firewalld keeps one rule for both families")
		}
		fwInstall(h)
		if !ufwIPv6(h) {
			t.Skip("ufw keeps no IPv6 rules here")
		}
		fwOff(h)
		h.fixture("ufw allow 22/tcp >/dev/null && ufw --force enable >/dev/null && systemctl enable ufw 2>/dev/null",
			"ufw disable >/dev/null; for r in 'allow 22/tcp' 'allow 8080/tcp' 'allow proto tcp from 2001:db8::/32 to any port 8081'; do ufw delete $r >/dev/null 2>&1; done; true")
		const rules6 = "cat /etc/ufw/user6.rules && stat -c '%a %U:%G' /etc/ufw/user6.rules"
		before, tuples := h.sh(rules6), ufwTupleLines(h)
		h.apply(h.graph(`
firewall_port "web" {
  port = 8080
}
firewall_port "web6" {
  port   = 8081
  source = "2001:db8::/32"
}`))
		const grub = "/etc/default/grub.d/99-tend-e2e.cfg"
		h.fixture(`printf 'GRUB_CMDLINE_LINUX="$GRUB_CMDLINE_LINUX ipv6.disable=1"\n' > `+grub+` && update-grub 2>/dev/null`,
			"rm -f "+grub+" && update-grub 2>/dev/null")
		h.reboot()
		if h.exists("/proc/sys/net/ipv6") {
			t.Fatal("fixture: the kernel still has IPv6")
		}
		h.apply(h.graph(""))
		if got := h.sh(rules6); got != before {
			t.Fatalf("user6.rules after removal:\n%s\nwant, as before tend:\n%s", got, before)
		}
		if got := ufwTupleLines(h); !slices.Equal(got, tuples) {
			t.Fatalf("after removal:\n%s\nwant, as before tend:\n%s", strings.Join(got, "\n"), strings.Join(tuples, "\n"))
		}
		h.sh("rm -f " + grub + " && update-grub 2>/dev/null")
		h.reboot()
		if !h.exists("/proc/sys/net/ipv6") {
			t.Fatal("fixture: IPv6 is not back")
		}
		if got := h.sh("ufw status"); !strings.Contains(got, "Status: active") || !strings.Contains(got, "22/tcp (v6)") || strings.Contains(got, "808") {
			t.Fatalf("ufw status with IPv6 back: %s", got)
		}
		if h.root("ip6tables -C ufw6-user-input -p tcp --dport 8080 -j ACCEPT").Run() == nil {
			t.Fatal("8080 is open over IPv6")
		}
	})
}

// TestFirewallPortLiveRuleIsSaved: firewalld runs with the rule live but not
// saved, as firewall-cmd without --permanent leaves it. tend saves it, so
// the rule is tend's: removal deletes the saved one and the live one.
func TestFirewallPortLiveRuleIsSaved(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.family != "rhel" {
			t.Skip("firewalld: ufw's rules are live only as saved")
		}
		fwInstall(h)
		fwOff(h)
		h.fixture("systemctl start firewalld", "systemctl stop firewalld")
		r := "'" + rich("23", "tcp", "") + "'"
		h.fixture("firewall-cmd --add-rich-rule="+r+" >/dev/null", "firewall-cmd --remove-rich-rule="+r+" >/dev/null 2>&1; true")
		before := fwRules(h)
		if got := summary(h.apply(h.graph(`
firewall_port "p" {
  port = 23
}`))); got != "firewall_port.p:create" {
			t.Fatalf("got %s", got)
		}
		wantRules(h, before, []string{rich("23", "tcp", "")})
		h.apply(h.graph(""))
		wantRules(h, before, nil)
		if fwLive(h, "23") {
			t.Fatal("the rule is still live")
		}
	})
}

// fwOff turns the firewall off, as a fixture that turns it back on as it
// was. The incoming policy is left as it is. After the test it turns the
// firewall off again before the harness removes what the test applied:
// tend leaves it on, and then keeps the last rule for ssh.
func fwOff(h *host) {
	h.t.Helper()
	off, undo := "ufw disable >/dev/null", []string{}
	if h.family == "debian" {
		if strings.Contains(h.sh("ufw status"), "Status: active") {
			undo = append(undo, "ufw --force enable >/dev/null")
		}
	} else {
		off = "systemctl disable --now firewalld 2>/dev/null"
		if h.root("systemctl is-enabled --quiet firewalld").Run() == nil {
			undo = append(undo, "systemctl enable firewalld")
		}
		if fwdRunning(h) {
			undo = append(undo, "systemctl start firewalld")
		}
	}
	h.fixture(off, strings.Join(append(undo, "true"), " && "))
	h.t.Cleanup(func() {
		if out, err := h.try(off); err != nil {
			h.t.Errorf("turn the firewall off: %v: %s", err, out)
		}
	})
}

// fwWantOn fails the test unless the firewall runs, starts at boot, and
// denies incoming connections, by its saved settings and by those in force,
// as the host's own tools say.
func fwWantOn(h *host) {
	h.t.Helper()
	if !fwDeniesNow(h) {
		h.t.Fatal("the running firewall lets incoming connections in")
	}
	if h.family == "debian" {
		if got := h.sh("ufw status verbose"); !strings.Contains(got, "Status: active") || !strings.Contains(got, "deny (incoming)") {
			h.t.Fatalf("ufw status: %s", got)
		}
		h.sh("grep -qx ENABLED=yes /etc/ufw/ufw.conf && systemctl is-enabled --quiet ufw")
		return
	}
	h.sh("systemctl is-active --quiet firewalld && systemctl is-enabled --quiet firewalld")
	if got := strings.TrimSpace(h.sh("firewall-cmd --permanent --get-target")); got != "default" {
		h.t.Fatalf("target %s", got)
	}
}

// fwDeniesNow reports whether the running firewall refuses incoming
// connections no rule allows, whatever its saved settings say.
func fwDeniesNow(h *host) bool {
	h.t.Helper()
	if h.family == "debian" {
		return strings.HasPrefix(h.sh("iptables -S INPUT"), "-P INPUT DROP\n")
	}
	return strings.Contains(h.sh("firewall-cmd --list-all"), "target: default")
}

// fwWantOff fails the test unless the firewall is off, now and at boot.
func fwWantOff(h *host) {
	h.t.Helper()
	if h.family == "debian" {
		if got := h.sh("ufw status"); !strings.Contains(got, "Status: inactive") {
			h.t.Fatalf("ufw status: %s", got)
		}
		h.sh("grep -qx ENABLED=no /etc/ufw/ufw.conf")
		return
	}
	if fwdRunning(h) || h.root("systemctl is-enabled --quiet firewalld").Run() == nil {
		h.t.Fatal("firewalld is on")
	}
}

// fwLive reports whether a running firewall holds the rule for a TCP port
// from anywhere: in ufw's IPv4 chain, or among firewalld's runtime rules.
func fwLive(h *host, port string) bool { return fwLiveFrom(h, port, "tcp", "") }

// fwLiveFrom is fwLive for a port or a range of any protocol, from source
// unless that is empty.
func fwLiveFrom(h *host, port, proto, source string) bool {
	if h.family != "debian" {
		// A failed SSH connection must fail the check even when we expect
		// the rule to be absent.
		live := h.sh("firewall-cmd --list-rich-rules")
		return slices.Contains(strings.Split(live, "\n"), rich(port, proto, source))
	}
	rule := "iptables -C ufw-user-input"
	if strings.Contains(source, ":") {
		rule = "ip6tables -C ufw6-user-input"
	}
	if source != "" {
		rule += " -s " + source
	}
	rule += " -p " + proto
	if from, to, ok := strings.Cut(port, "-"); ok {
		rule += " -m multiport --dports " + from + ":" + to
	} else {
		rule += " --dport " + port
	}
	return h.root(rule+" -j ACCEPT").Run() == nil
}

// fwSSH is the firewall_port for ssh, which the firewall depends on: a
// rule for 22 made before is adopted.
func fwSSH(before []string) (block, action string) {
	action = "create"
	if slices.Contains(before, tuple("tcp", "22", "0.0.0.0/0")) || slices.Contains(before, rich("22", "tcp", "")) {
		action = "create(adopt)"
	}
	return `
firewall_port "ssh" {
  port = 22
}`, action
}

func TestFirewallLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		before := fwRules(h)
		ssh, sshAction := fwSSH(before)
		v1 := h.graph(ssh + `
firewall_port "http" {
  port = 80
}
firewall_port "https" {
  port = 443
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		if got := sortedSummary(h.apply(v1)); got != "firewall.fw:create firewall_port.http:create firewall_port.https:create firewall_port.ssh:"+sshAction {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)
		show := h.hide(fwProgram(h))
		h.unread(v1, map[string]string{"debian": "ufw", "rhel": "firewalld"}[h.family]+" is not installed", "firewall.fw", "firewall_port.http")
		show()
		for _, port := range []string{"22", "80", "443"} {
			if !fwLive(h, port) {
				t.Fatalf("%s is not live", port)
			}
		}
		if h.family == "debian" {
			status := h.sh("ufw status verbose")
			for _, rule := range []string{"22/tcp ", "80/tcp ", "443/tcp ", "22/tcp (v6) ", "80/tcp (v6) ", "443/tcp (v6) "} {
				if !strings.Contains(status, "\n"+rule) {
					t.Fatalf("no %q in ufw status: %s", rule, status)
				}
			}
			h.sh("ip6tables -C ufw6-user-input -p tcp --dport 443 -j ACCEPT")
		} else {
			h.sh("firewall-cmd --permanent --query-rich-rule='" + rich("443", "tcp", "") + "'")
			if h.selinux() {
				if got := h.sh("restorecon -nv -R /etc/firewalld"); got != "" {
					t.Fatalf("labels: %s", got)
				}
			}
		}

		// Changes by hand: each is drift, and the apply fixes it.
		type change struct {
			cmd   string
			drift []string
		}
		var changes []change
		if h.family == "debian" {
			changes = []change{
				{"ufw delete allow 443/tcp", []string{"firewall_port.https gone"}},
				{"ufw --force delete $(ufw status numbered | sed -n 's/^\\[ *\\([0-9]*\\)\\] 443\\/tcp (v6) .*/\\1/p')", []string{"firewall_port.https live"}},
				{"ufw disable", []string{"firewall.fw enabled", "firewall.fw running"}},
				{"ufw default allow incoming", []string{"firewall.fw incoming"}},
				// Denied in the saved settings only.
				{"ufw default allow incoming && sed -i 's/^DEFAULT_INPUT_POLICY=.*/DEFAULT_INPUT_POLICY=\"DROP\"/' /etc/default/ufw", []string{"firewall.fw incoming"}},
			}
		} else {
			r := "'" + rich("443", "tcp", "") + "'"
			changes = []change{
				{"firewall-cmd --permanent --remove-rich-rule=" + r + " && firewall-cmd --remove-rich-rule=" + r, []string{"firewall_port.https gone"}},
				{"firewall-cmd --remove-rich-rule=" + r, []string{"firewall_port.https live"}},
				{"systemctl stop firewalld", []string{"firewall.fw running"}},
				{"firewall-cmd --permanent --set-target=ACCEPT", []string{"firewall.fw incoming"}},
				// Denied in the saved settings only.
				{"firewall-cmd --permanent --set-target=ACCEPT && firewall-cmd --reload && firewall-cmd --permanent --set-target=default", []string{"firewall.fw incoming"}},
			}
		}
		for _, ch := range changes {
			h.sh(ch.cmd + " >/dev/null")
			if got := fwDrift(h.plan(v1)); !slices.Equal(got, ch.drift) {
				t.Fatalf("%s: drift %q, want %q", ch.cmd, got, ch.drift)
			}
			h.apply(v1)
			fwWantOn(h)
			if !fwLive(h, "443") {
				t.Fatalf("%s: 443 is not live", ch.cmd)
			}
		}

		// 80 out, 8443 from a network in: only the ports change.
		v2 := h.graph(ssh + `
firewall_port "https" {
  port = 443
}
firewall_port "internal" {
  port   = 8443
  source = "10.0.0.0/8"
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		if got := sortedSummary(h.apply(v2)); got != "firewall_port.http:delete firewall_port.internal:create" {
			t.Fatalf("got %s", got)
		}
		if fwLive(h, "80") {
			t.Fatal("80 is still live")
		}
		fwWantOn(h)

		// Removed: the firewall stays on, and a rule removed later is no
		// longer live.
		p := h.apply(h.graph(ssh + `
firewall_port "https" {
  port = 443
}`))
		if got := sortedSummary(p); got != "firewall.fw:delete firewall_port.internal:delete" {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)
		h.apply(h.graph(ssh))
		fwWantOn(h)
		if fwLive(h, "443") || !fwLive(h, "22") {
			t.Fatal("443 is still live, or 22 is not")
		}
	})
}

// TestFirewallPortReplacedWhileOn: each attribute of a port changed while the
// firewall runs: the new rule is saved and live, the old one neither. The ssh
// port widened to a range and back never leaves ssh without a rule, so it is
// let through.
func TestFirewallPortReplacedWhileOn(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		ssh, _ := fwSSH(fwRules(h))
		on := ssh + `
firewall "fw" {
  depends_on = [firewall_port.ssh]
}
`
		h.apply(h.graph(on))
		before := fwRules(h)
		cfg := func(port, proto, source string) string {
			return fmt.Sprintf("firewall_port \"p\" {\n  port     = %q\n  protocol = %q\n  source   = %q\n}\n", port, proto, source)
		}
		type rule struct{ port, proto, source string }
		rules := []rule{
			{"8443", "tcp", "10.0.0.0/8"},
			{"8444", "tcp", "10.0.0.0/8"},
			{"8444", "udp", "10.0.0.0/8"},
			{"8444-8450", "udp", "10.0.0.0/8"},
			{"8444-8450", "udp", "192.0.2.0/24"},
		}
		if h.family != "debian" || ufwIPv6(h) {
			rules = append(rules, rule{"8444-8450", "udp", "2001:db8::/32"})
		}
		for i, r := range rules {
			want := "firewall_port.p:replace"
			if i == 0 {
				want = "firewall_port.p:create"
			}
			if got := summary(h.apply(h.graph(on + cfg(r.port, r.proto, r.source)))); got != want {
				t.Fatalf("%v: got %s", r, got)
			}
			saved := rich(r.port, r.proto, r.source)
			if h.family == "debian" {
				saved = tuple(r.proto, strings.ReplaceAll(r.port, "-", ":"), r.source)
			}
			wantRules(h, before, []string{saved})
			if !fwLiveFrom(h, r.port, r.proto, r.source) {
				t.Fatalf("%v is not live", r)
			}
			if i > 0 && fwLiveFrom(h, rules[i-1].port, rules[i-1].proto, rules[i-1].source) {
				t.Fatalf("%v is still live after %v", rules[i-1], r)
			}
		}
		h.apply(h.graph(on))

		for _, c := range []struct{ port, old string }{{"21-23", "22"}, {"22", "21-23"}} {
			if got := summary(h.apply(h.graph(strings.Replace(on, "port = 22", `port = "`+c.port+`"`, 1)))); got != "firewall_port.ssh:replace" {
				t.Fatalf("ssh on %s: got %s", c.port, got)
			}
			fwWantOn(h)
			if !fwLive(h, c.port) || fwLive(h, c.old) {
				t.Fatalf("ssh on %s: live %v, %s live %v", c.port, fwLive(h, c.port), c.old, fwLive(h, c.old))
			}
		}
	})
}

// TestFirewallSavedPolicyIsLoaded: a policy that refuses connections in
// another way than tend's own, saved but not in force: the apply loads it and
// keeps it.
func TestFirewallSavedPolicyIsLoaded(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		saved, policy := ". /etc/default/ufw && echo $DEFAULT_INPUT_POLICY", "REJECT"
		open := "ufw default allow incoming >/dev/null"
		refuse := "sed -i 's/^DEFAULT_INPUT_POLICY=.*/DEFAULT_INPUT_POLICY=\"REJECT\"/' /etc/default/ufw"
		if h.family == "debian" {
			h.fixture("true", "ufw default "+ufwIncomingWord(h)+" incoming >/dev/null")
		} else {
			target := strings.TrimSpace(h.sh("firewall-offline-cmd --get-target"))
			h.fixture("true", "firewall-offline-cmd --set-target="+target+" >/dev/null")
			saved, policy = "firewall-cmd --permanent --get-target", "DROP"
			open = "firewall-cmd --permanent --set-target=ACCEPT >/dev/null && firewall-cmd --reload >/dev/null"
			refuse = "firewall-cmd --permanent --set-target=DROP >/dev/null"
		}
		ssh, _ := fwSSH(fwRules(h))
		g := h.graph(ssh + `
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		h.apply(g)
		h.sh(open)
		h.sh(refuse)
		if got := fwDrift(h.plan(g)); !slices.Equal(got, []string{"firewall.fw incoming"}) {
			t.Fatalf("drift %q", got)
		}
		h.apply(g)
		if got := strings.TrimSpace(h.sh(saved)); got != policy {
			t.Fatalf("saved policy %s, want %s", got, policy)
		}
		if h.family == "debian" {
			if !fwDeniesNow(h) {
				t.Fatal("the running firewall lets incoming connections in")
			}
		} else if got := h.sh("firewall-cmd --list-all"); !strings.Contains(got, "target: DROP") {
			t.Fatalf("in force: %s", got)
		}
	})
}

// fwSettings is the firewall's state as the host's own tools say: whether it
// is on at boot, whether it runs, and what it does with incoming connections
// by its saved settings and, while it runs, by those in force.
func fwSettings(h *host) string {
	h.t.Helper()
	saved := "firewall-offline-cmd --get-target"
	enabled, running := h.root("systemctl is-enabled --quiet firewalld").Run() == nil, fwdRunning(h)
	if h.family == "debian" {
		enabled = h.root("grep -qx ENABLED=yes /etc/ufw/ufw.conf && systemctl is-enabled --quiet ufw").Run() == nil
		running = strings.Contains(h.sh("ufw status"), "Status: active")
		saved = ". /etc/default/ufw && echo $DEFAULT_INPUT_POLICY"
	} else if running {
		saved = "firewall-cmd --permanent --get-target"
	}
	out := map[bool]string{true: "enabled", false: "disabled"}[enabled] + map[bool]string{true: ", running", false: ", stopped"}[running]
	out += map[bool]string{true: ", allow", false: ", deny"}[strings.TrimSpace(h.sh(saved)) == "ACCEPT"]
	if running {
		out += map[bool]string{true: ", deny now", false: ", allow now"}[fwDeniesNow(h)]
	}
	return out
}

// TestFirewallIgnoredAttributeStays: with an attribute ignored and changed by
// hand, an apply that fixes another leaves it as it is, for each pair that
// the firewall's tools change together.
func TestFirewallIgnoredAttributeStays(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		if h.family == "debian" {
			h.fixture("true", "ufw default "+ufwIncomingWord(h)+" incoming >/dev/null")
		} else {
			target := strings.TrimSpace(h.sh("firewall-offline-cmd --get-target"))
			h.fixture("true", "firewall-offline-cmd --set-target="+target+" >/dev/null")
		}
		cfg := func(ignored, more string) *graph.Graph {
			return h.graph(`
firewall_port "ssh" {
  port = 22
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
  lifecycle {
    ignore_changes = [` + ignored + `]
  }
}` + more)
		}
		const on = "enabled, running, deny, deny now"
		// By hand: off at boot only, stopped now only, off both, and
		// incoming connections allowed, in force while it runs.
		hand := map[string]string{
			"disable": "systemctl disable firewalld 2>/dev/null",
			"stop":    "systemctl stop firewalld",
			"off":     "systemctl disable --now firewalld 2>/dev/null",
			"allow":   "firewall-cmd --permanent --set-target=ACCEPT >/dev/null && firewall-cmd --reload >/dev/null",
		}
		if h.family == "debian" {
			hand = map[string]string{
				"disable": "sed -i 's/^ENABLED=.*/ENABLED=no/' /etc/ufw/ufw.conf",
				"stop":    "/lib/ufw/ufw-init force-stop",
				"off":     "ufw disable >/dev/null",
				"allow":   "ufw default allow incoming >/dev/null",
			}
		}
		for _, tc := range []struct {
			ignored string
			hand    []string
			want    string
		}{
			{`"enabled"`, []string{"off"}, "disabled, running, deny, deny now"},
			{`"enabled"`, []string{"allow", "disable"}, "disabled, running, deny, deny now"},
			{`"enabled"`, []string{"allow", "off"}, "disabled, running, deny, deny now"},
			{`"running"`, []string{"off"}, "enabled, stopped, deny"},
			{`"running"`, []string{"allow", "stop"}, "enabled, stopped, deny"},
			{`"running"`, []string{"allow", "off"}, "enabled, stopped, deny"},
			{`"incoming"`, []string{"allow", "off"}, "enabled, running, allow, allow now"},
			{`"incoming"`, []string{"allow", "stop"}, "enabled, running, allow, allow now"},
			{`"enabled", "running"`, []string{"allow", "off"}, "disabled, stopped, deny"},
		} {
			h.apply(cfg("", ""))
			if got := fwSettings(h); got != on {
				t.Fatalf("before %s ignored: %s", tc.ignored, got)
			}
			for _, k := range tc.hand {
				h.sh(hand[k])
			}
			if got := summary(h.apply(cfg(tc.ignored, ""))); got != "firewall.fw:update" {
				t.Fatalf("%s ignored, %q by hand: %s", tc.ignored, tc.hand, got)
			}
			if got := fwSettings(h); got != tc.want {
				t.Fatalf("%s ignored, %q by hand: %s, want %s", tc.ignored, tc.hand, got, tc.want)
			}
		}

		// Loaded but off at boot, ufw takes a port, and gives it back, live.
		h.apply(cfg("", ""))
		h.sh(hand["disable"])
		h.apply(cfg(`"enabled"`, `
firewall_port "web" {
  port = 8443
}`))
		if !fwLive(h, "8443") {
			t.Fatal("8443 is not live")
		}
		h.apply(cfg(`"enabled"`, ""))
		if fwLive(h, "8443") {
			t.Fatal("8443 is still live")
		}
		if got := fwSettings(h); got != "disabled, running, deny, deny now" {
			t.Fatalf("the port changed the firewall: %s", got)
		}
	})
}

// TestFirewallFoundOn: a firewall on, with incoming connections allowed and
// an ssh rule made by hand. tend denies incoming connections. Removed, the
// firewall needs no decision and stays as it is; the adopted rule needs
// one.
func TestFirewallFoundOn(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		if h.family == "debian" {
			h.fixture("ufw allow 22/tcp comment pre >/dev/null && ufw default allow incoming >/dev/null && ufw --force enable >/dev/null",
				"ufw disable >/dev/null; ufw delete allow 22/tcp >/dev/null; ufw default "+ufwIncomingWord(h)+" incoming >/dev/null")
		} else {
			target := strings.TrimSpace(h.sh("firewall-offline-cmd --get-target"))
			r := "'" + rich("22", "tcp", "") + "'"
			h.fixture("firewall-offline-cmd --add-rich-rule="+r+" >/dev/null && firewall-offline-cmd --set-target=ACCEPT >/dev/null && systemctl enable --now firewalld",
				"systemctl disable --now firewalld; firewall-offline-cmd --remove-rich-rule="+r+" >/dev/null; firewall-offline-cmd --set-target="+target+" >/dev/null")
			// firewalld can still be claiming its D-Bus name. Let --state
			// wait for it before a diagnostic can enter the saved rules.
			h.sh("firewall-cmd --state")
		}
		rules := fwRules(h)
		g := h.graph(`
firewall_port "ssh" {
  port = 22
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		if got := sortedSummary(h.apply(g)); got != "firewall.fw:create firewall_port.ssh:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)

		h.undecided(h.graph(""), "firewall_port.ssh")
		if got := sortedSummary(h.apply(h.graph(removed("firewall_port.ssh", "forget")))); got != "firewall.fw:delete firewall_port.ssh:forget" {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)
		wantRules(h, rules, nil)
		if !fwLive(h, "22") {
			t.Fatal("the rule made by hand is not live")
		}
	})
}

// TestFirewallKeepsSSHOpen: tend turns the firewall on only with a rule
// for ssh, and never deletes the last one while the firewall is on: not
// alone, not together with the firewall, which stays on, and not one it
// adopted. The plan says so, and nothing else in it is applied.
func TestFirewallKeepsSSHOpen(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		if h.family == "rhel" && h.root("firewall-offline-cmd --query-service=ssh").Run() == nil {
			h.fixture("firewall-offline-cmd --remove-service=ssh >/dev/null", "firewall-offline-cmd --add-service=ssh >/dev/null")
		}
		h.fixture("true", map[string]string{
			"debian": "ufw delete allow 22/tcp >/dev/null 2>&1; true",
			"rhel":   "firewall-offline-cmd --remove-rich-rule='" + rich("22", "tcp", "") + "' >/dev/null 2>&1; true",
		}[h.family])
		tool := map[string]string{"debian": "ufw", "rhel": "firewalld"}[h.family]
		err := fwApplyErr(h, h.graph(`firewall "fw" {}`))
		want := "sshd listens on port 22, which no firewall rule allows, or one refuses first: turning on " + tool + " would refuse new ssh connections. Add a firewall_port for 22 to this firewall's depends_on"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		fwWantOff(h)

		g := h.graph(`
firewall_port "ssh" {
  port = 22
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		if got := summary(h.apply(g)); got != "firewall_port.ssh:create firewall.fw:create" {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)
		const note = `
file "note" {
  path    = "/etc/tend-fw-note"
  content = "x"
}`
		want = "deleting 22/tcp would make " + tool + " refuse new ssh connections: no other rule allows port 22, where sshd listens. Turn " + tool + " off first, or keep the rule with on_remove = \"forget\""
		keeps := func(src string) {
			t.Helper()
			p := h.undecided(h.graph(src+note), "firewall_port.ssh")
			if !strings.Contains(p.Problems[0].Message, want) {
				t.Fatalf("got %q, want %q", p.Problems[0].Message, want)
			}
			if h.exists("/etc/tend-fw-note") {
				t.Fatal("the refused plan was applied")
			}
			fwWantOn(h)
			if !fwLive(h, "22") {
				t.Fatal("the ssh rule is gone")
			}
		}
		keeps(`firewall "fw" {}`)
		keeps("")

		// Forgotten, then adopted.
		h.apply(h.graph(removed("firewall_port.ssh", "forget")))
		if got := sortedSummary(h.apply(g)); got != "firewall.fw:create firewall_port.ssh:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		keeps(removed("firewall_port.ssh", "delete"))

		// With the firewall off, the rule goes.
		h.sh(map[string]string{"debian": "ufw disable", "rhel": "systemctl disable --now firewalld 2>/dev/null"}[h.family])
		h.apply(h.graph(removed("firewall_port.ssh", "delete")))
		if rules := fwRules(h); slices.Contains(rules, tuple("tcp", "22", "0.0.0.0/0")) || slices.Contains(rules, rich("22", "tcp", "")) {
			t.Fatalf("the ssh rule is still there: %q", rules)
		}
	})
}

// TestFirewallPortRemovalsKeepSSHOpen: the plan refuses to take the last rule
// for ssh out of a firewall that is on at boot, before anything is applied:
// alone, with the others, and swapped for another resource's, which takes two
// applies. A replaced rule goes in one, after the new one is there, also
// when sshd moves to its port in the same apply.
func TestFirewallPortRemovalsKeepSSHOpen(t *testing.T) {
	onHosts(t, rhelDropletToo, func(t *testing.T, h *host) {
		fwInstall(h)
		if h.shared {
			fwOff(h)
		} else {
			h.install("openssh-server")
			h.sh("ssh-keygen -A >/dev/null && mkdir -p /run/sshd && /usr/sbin/sshd")
		}
		if h.root("firewall-offline-cmd --query-service=ssh").Run() == nil {
			h.fixture("firewall-offline-cmd --remove-service=ssh >/dev/null", "firewall-offline-cmd --add-service=ssh >/dev/null")
		}
		before := fwRules(h)
		if slices.ContainsFunc(before, func(r string) bool { return strings.Contains(r, `"22"`) }) {
			t.Skip("the host has a rule for 22")
		}
		// Stopped, so ssh stays open here whatever the rules say.
		h.fixture("systemctl enable firewalld 2>/dev/null", "for p in 22 443; do firewall-offline-cmd --remove-rich-rule='rule port port=\"'$p'\" protocol=\"tcp\" accept' >/dev/null 2>&1; done; true")
		port := func(name, port, more string) string {
			return "\nfirewall_port \"" + name + "\" {\n  port = \"" + port + "\"\n" + more + "}\n"
		}
		note := func(content string) string {
			return "\nfile \"note\" {\n  path    = \"/etc/tend-fw-note\"\n  content = \"" + content + "\"\n}\n"
		}
		ssh, lan := port("ssh", "22", ""), port("lan", "22", "  source = \"10.0.0.0/8\"\n")
		both := []string{rich("22", "tcp", ""), rich("22", "tcp", "10.0.0.0/8")}
		h.apply(h.graph(ssh + lan + note("one")))

		refused := func(src string) {
			t.Helper()
			g := h.graph(src)
			p := h.plan(g)
			if len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "would make firewalld refuse new ssh connections: no other rule allows port 22, where sshd listens") ||
				!strings.Contains(p.Problems[0].Message, "take two applies") {
				t.Fatalf("got %s, problems %+v", summary(p), p.Problems)
			}
			if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil {
				t.Fatal("the refused plan was applied")
			}
			wantRules(h, before, both)
			if got := h.sh("cat /etc/tend-fw-note"); got != "one" {
				t.Fatalf("the refused plan was applied: note %q", got)
			}
		}
		refused("")
		refused(port("low", "20-30", "") + note("two"))

		// One rule stays: the other can go.
		h.apply(h.graph(ssh + note("one")))
		h.apply(h.graph(ssh + port("low", "20-30", "")))
		if got := summary(h.apply(h.graph(port("low", "20-30", "")))); got != "firewall_port.ssh:delete" {
			t.Fatalf("got %s", got)
		}
		wantRules(h, before, []string{rich("20-30", "tcp", "")})

		// Replaced, in one apply.
		if got := summary(h.apply(h.graph(port("low", "22", "")))); got != "firewall_port.low:replace" {
			t.Fatalf("got %s", got)
		}
		wantRules(h, before, []string{rich("22", "tcp", "")})
		now := "22"
		if !h.shared {
			now = "2222"
			h.apply(h.graph(port("low", "2222", "") + `
exec "sshd" {
  command = "kill $(cat /run/sshd.pid) && /usr/sbin/sshd -p 2222 && touch /run/tend-sshd-moved"
  creates = "/run/tend-sshd-moved"
  undo    = "rm /run/tend-sshd-moved"
}`))
			wantRules(h, before, []string{rich("2222", "tcp", "")})
		}
		// Replaced by a port sshd does not listen on: the new rule is there,
		// and the old one stays.
		if err := fwApplyErr(h, h.graph(port("low", "443", ""))); err == nil || !strings.Contains(err.Error(), "no other rule allows port "+now+", where sshd listens") {
			t.Fatalf("got %v", err)
		}
		wantRules(h, before, []string{rich(now, "tcp", ""), rich("443", "tcp", "")})
		h.apply(h.graph(port("low", "443", "  lifecycle {\n    on_remove = \"forget\"\n  }\n")))
		wantRules(h, before, []string{rich(now, "tcp", ""), rich("443", "tcp", "")})
	})
}

// TestFirewallRefusedSSHFirst: a rule made by hand refuses ssh and comes
// before tend's, which then lets nobody in: the firewall is not turned on.
func TestFirewallRefusedSSHFirst(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		if slices.ContainsFunc(fwRules(h), func(r string) bool { return strings.Contains(r, "22") }) {
			t.Skip("the host has a rule for 22")
		}
		if h.family == "debian" {
			h.fixture("ufw deny 22 >/dev/null", "ufw delete deny 22 >/dev/null")
		} else {
			r := `'rule service name="ssh" reject'`
			h.fixture("firewall-offline-cmd --add-rich-rule="+r+" >/dev/null", "firewall-offline-cmd --remove-rich-rule="+r+" >/dev/null")
		}
		err := fwApplyErr(h, h.graph(`
firewall_port "ssh" {
  port = 22
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`))
		if err == nil || !strings.Contains(err.Error(), "or one refuses first") {
			t.Fatalf("got %v", err)
		}
		fwWantOff(h)
	})
}

// TestFirewalldSSHOnlySavedOrLive: firewalld runs with ssh let in by tend's
// rule and by the ssh service, which is only saved, then only live. Neither
// lets tend delete its rule: ssh would be shut out now, or by the next
// reload. With the service live and nothing saved, a trigger does not
// reload.
func TestFirewalldSSHOnlySavedOrLive(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.family != "rhel" {
			t.Skip("firewalld: ufw's saved rules are those in force")
		}
		fwInstall(h)
		fwOff(h)
		if h.root("firewall-offline-cmd --query-service=ssh").Run() == nil {
			h.fixture("firewall-offline-cmd --remove-service=ssh >/dev/null", "firewall-offline-cmd --add-service=ssh >/dev/null")
		}
		r := "'" + rich("22", "tcp", "") + "'"
		h.fixture("true", "rm -f /etc/tend-fw-trigger; firewall-offline-cmd --remove-rich-rule="+r+" >/dev/null 2>&1; true")
		cfg := func(content, ssh string) *graph.Graph {
			return h.graph(ssh + `
file "rules" {
  path    = "/etc/tend-fw-trigger"
  content = "` + content + `"
}
firewall "fw" {
  triggered_by = [file.rules]
}`)
		}
		// Applied first, so the firewall finds it.
		ssh, _ := fwSSH(nil)
		h.apply(h.graph(ssh))
		h.apply(cfg("one", ssh))
		fwWantOn(h)

		keeps := func(when string) {
			t.Helper()
			p := h.undecided(cfg("one", ""), "firewall_port.ssh")
			if !strings.Contains(p.Problems[0].Message, "deleting 22/tcp would make firewalld refuse new ssh connections") {
				t.Fatalf("%s: got %q", when, p.Problems[0].Message)
			}
			h.sh("firewall-cmd --query-rich-rule=" + r + " && firewall-cmd --permanent --query-rich-rule=" + r)
		}
		h.fixture("firewall-cmd --permanent --add-service=ssh >/dev/null", "firewall-offline-cmd --remove-service=ssh >/dev/null 2>&1; true")
		keeps("the service only saved")
		h.sh("firewall-cmd --permanent --remove-service=ssh >/dev/null && firewall-cmd --add-service=ssh >/dev/null")
		keeps("the service only live")

		h.apply(cfg("one", removed("firewall_port.ssh", "forget")))
		h.sh("firewall-cmd --permanent --remove-rich-rule=" + r + " >/dev/null")
		if err := fwApplyErr(h, cfg("two", "")); err == nil || !strings.Contains(err.Error(), "reloading firewalld would refuse new ssh connections: no saved rule allows port 22") {
			t.Fatalf("trigger: got %v", err)
		}
		h.sh("firewall-cmd --query-service=ssh")

		// Saved too, the rule in force can go: the reload keeps ssh open.
		h.sh("firewall-cmd --permanent --add-service=ssh >/dev/null")
		h.apply(cfg("three", ""))
		h.sh("firewall-cmd --query-service=ssh && ! firewall-cmd --query-rich-rule=" + r)
	})
}

// TestFirewalldOtherZoneKeepsSSHOpen: where the interface with the default
// route is in a zone other than the default one, that zone's rules decide
// whether firewalld is turned on, or reloaded.
func TestFirewalldOtherZoneKeepsSSHOpen(t *testing.T) {
	onHosts(t, rhelDropletToo, func(t *testing.T, h *host) {
		fwInstall(h)
		if h.shared {
			fwOff(h)
		} else {
			h.install("openssh-server")
			h.sh("ssh-keygen -A >/dev/null && mkdir -p /run/sshd && /usr/sbin/sshd")
		}
		iface := strings.TrimSpace(h.sh(`awk '$2 == "00000000" && $8 == "00000000" { print $1; exit }' /proc/net/route`))
		if iface == "" {
			t.Fatal("no default route")
		}
		cfg := func(note string) *graph.Graph {
			return h.graph(`
file "note" {
  path    = "/etc/tend-fw-note"
  content = "` + note + `"
}
firewall_port "ssh" {
  port = 22
}
firewall "fw" {
  depends_on   = [firewall_port.ssh]
  triggered_by = [file.note]
}`)
		}
		refused := func(note string, want ...string) {
			t.Helper()
			err := fwApplyErr(h, cfg(note))
			for _, w := range want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Fatalf("got %v, want %q", err, w)
				}
			}
		}
		in := func(zone string) string {
			return iface + " is in firewalld's zone " + zone + ", which does not allow port 22, where sshd listens"
		}
		h.fixture("firewall-offline-cmd --zone=drop --add-interface="+iface+" >/dev/null", "firewall-offline-cmd --zone=drop --remove-interface="+iface+" >/dev/null 2>&1; true")
		if !h.shared {
			refused("one", in("drop"), "turning on firewalld would refuse new ssh connections. A firewall_port goes to the default zone, public: move "+iface+" there, or allow port 22 in drop")
			return
		}

		// Should firewalld start and shut ssh out, it stops again.
		h.fixture("systemd-run --quiet --unit=tend-fw-rescue --on-active=600 systemctl stop firewalld", "systemctl stop tend-fw-rescue.timer 2>/dev/null; true")
		uuid := strings.TrimSpace(h.sh("nmcli -g GENERAL.CON-UUID device show " + iface))
		zone := func(zone string) string {
			return "nmcli connection modify uuid " + uuid + " connection.zone '" + zone + "'"
		}
		h.fixture(zone("drop"), "systemctl stop firewalld; "+zone(""))
		refused("one", in("drop"), "turning on firewalld would refuse new ssh connections")
		if fwdRunning(h) {
			t.Fatal("firewalld runs")
		}

		// NetworkManager's zone, the default one, wins over firewalld's.
		h.sh(zone(""))
		h.apply(cfg("one"))
		fwWantOn(h)
		live := func() string { return strings.TrimSpace(h.sh("firewall-cmd --get-zone-of-interface=" + iface)) }
		if got := live(); got != "public" {
			t.Fatalf("%s is in zone %s", iface, got)
		}

		// In a zone that lets ssh in, now but not by its saved rules.
		h.sh(zone("work"))
		if got := live(); got != "work" {
			t.Fatalf("%s is in zone %s", iface, got)
		}
		h.fixture("firewall-cmd --permanent --zone=work --remove-service=ssh >/dev/null", "firewall-offline-cmd --zone=work --add-service=ssh >/dev/null 2>&1; true")
		refused("two", in("work"), "by firewalld's saved settings", "loading them would refuse new ssh connections")
		h.sh("firewall-cmd --permanent --zone=work --add-service=ssh >/dev/null")
		h.apply(cfg("three"))
		fwWantOn(h)

		// firewalld runs with the interface in a zone that refuses ssh, which
		// comes in by a source in another one: tend's changes take nothing
		// from it.
		client := strings.TrimSpace(h.sh(`p=$$; while [ $p -gt 1 ]; do tr '\0' '\n' </proc/$p/environ | sed -n 's/^SSH_CONNECTION=\([^ ]*\) .*/\1/p' | grep . && break; p=$(sed -n 's/^PPid:[[:space:]]*//p' /proc/$p/status); done`))
		h.fixture("firewall-cmd --permanent --zone=trusted --add-source="+client+" >/dev/null && firewall-cmd --reload >/dev/null",
			"firewall-offline-cmd --zone=trusted --remove-source="+client+" >/dev/null 2>&1; true")
		h.sh(zone("drop"))
		if got := live(); got != "drop" {
			t.Fatalf("%s is in zone %s", iface, got)
		}
		for _, hand := range []string{
			"systemctl disable firewalld 2>/dev/null",
			"firewall-cmd --permanent --set-target=ACCEPT >/dev/null && firewall-cmd --reload >/dev/null",
		} {
			h.sh(hand)
			if got := summary(h.apply(cfg("three"))); got != "firewall.fw:update" {
				t.Fatalf("%s: %s", hand, got)
			}
			fwWantOn(h)
			if got := live(); got != "drop" {
				t.Fatalf("%s: %s is in zone %s", hand, iface, got)
			}
		}
	})
}

// TestFirewallTrigger: a change in triggered_by reloads the saved rules,
// dropping one made live by hand.
func TestFirewallTrigger(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		h.fixture("true", "rm -f /etc/tend-fw-trigger")
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file "rules" {
  path    = "/etc/tend-fw-trigger"
  content = "` + content + `"
}
firewall_port "ssh" {
  port = 22
}
firewall_port "https" {
  port = 443
}
firewall "fw" {
  depends_on   = [firewall_port.ssh]
  triggered_by = [file.rules]
}`)
		}
		h.apply(cfg("one"))
		if h.family == "debian" {
			h.fixture("iptables -I ufw-user-input -p tcp --dport 9999 -j ACCEPT", "iptables -D ufw-user-input -p tcp --dport 9999 -j ACCEPT 2>/dev/null; true")
		} else {
			h.fixture("firewall-cmd --add-port=9999/tcp >/dev/null", "firewall-cmd --remove-port=9999/tcp >/dev/null 2>&1; true")
		}
		live9999 := func() bool {
			if h.family == "debian" {
				return h.root("iptables -C ufw-user-input -p tcp --dport 9999 -j ACCEPT").Run() == nil
			}
			return h.root("firewall-cmd --query-port=9999/tcp").Run() == nil
		}
		if !live9999() {
			t.Fatal("fixture: 9999 is not live")
		}
		if got := summary(h.apply(cfg("two"))); got != "file.rules:update firewall.fw:trigger" {
			t.Fatalf("got %s", got)
		}
		if live9999() {
			t.Fatal("9999 is still live after the reload")
		}
		for _, port := range []string{"22", "443"} {
			if !fwLive(h, port) {
				t.Fatalf("%s is not live after the reload", port)
			}
		}
	})
}

func TestFirewallSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		g := h.graph(`
firewall_port "ssh" {
  port = 22
}
firewall_port "https" {
  port = 443
}
firewall "fw" {
  depends_on = [firewall_port.ssh]
}`)
		h.apply(g)
		h.reboot()
		fwWantOn(h)
		for _, port := range []string{"22", "443"} {
			if !fwLive(h, port) {
				t.Fatalf("%s is not live after the reboot", port)
			}
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the reboot: %s, drift %q", summary(p), fwDrift(p))
		}
	})
}
