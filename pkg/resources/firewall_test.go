package resources

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFirewallPortNormalize(t *testing.T) {
	for _, tc := range []struct {
		in   FirewallPortSpec
		want FirewallPortSpec
		id   string
	}{
		{FirewallPortSpec{Port: "443"}, FirewallPortSpec{Port: "443", Protocol: "tcp"}, "443/tcp"},
		{FirewallPortSpec{Port: "60000:61000", Protocol: "udp"}, FirewallPortSpec{Port: "60000-61000", Protocol: "udp"}, "60000-61000/udp"},
		{FirewallPortSpec{Port: "08080"}, FirewallPortSpec{Port: "8080", Protocol: "tcp"}, "8080/tcp"},
		{FirewallPortSpec{Port: "8443", Source: "10.0.0.0/8"}, FirewallPortSpec{Port: "8443", Protocol: "tcp", Source: "10.0.0.0/8"}, "8443/tcp from 10.0.0.0/8"},
		{FirewallPortSpec{Port: "514", Protocol: "udp", Source: "1.2.3.4/32"}, FirewallPortSpec{Port: "514", Protocol: "udp", Source: "1.2.3.4"}, "514/udp from 1.2.3.4"},
		{FirewallPortSpec{Port: "514", Source: "1.2.3.4"}, FirewallPortSpec{Port: "514", Protocol: "tcp", Source: "1.2.3.4"}, "514/tcp from 1.2.3.4"},
		{FirewallPortSpec{Port: "25", Source: "2001:DB8::/32"}, FirewallPortSpec{Port: "25", Protocol: "tcp", Source: "2001:db8::/32"}, "25/tcp from 2001:db8::/32"},
		{FirewallPortSpec{Port: "25", Source: "2001:db8::1/128"}, FirewallPortSpec{Port: "25", Protocol: "tcp", Source: "2001:db8::1"}, "25/tcp from 2001:db8::1"},
		{FirewallPortSpec{Port: "25", Source: "fe80::1"}, FirewallPortSpec{Port: "25", Protocol: "tcp", Source: "fe80::1"}, "25/tcp from fe80::1"},
	} {
		s := tc.in
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", tc.in, err)
			continue
		}
		if s != tc.want {
			t.Errorf("%+v: got %+v, want %+v", tc.in, s, tc.want)
		}
		if id := (firewallPortImpl{}).ID(&s); id != tc.id {
			t.Errorf("%+v: ID %q, want %q", tc.in, id, tc.id)
		}
	}
	for _, tc := range []struct {
		in   FirewallPortSpec
		want string
	}{
		{FirewallPortSpec{Port: ""}, `port "" must be a port from 1 to 65535`},
		{FirewallPortSpec{Port: "0"}, `port "0" must be a port`},
		{FirewallPortSpec{Port: "65536"}, `port "65536" must be a port`},
		{FirewallPortSpec{Port: "ssh"}, `port "ssh" must be a port`},
		{FirewallPortSpec{Port: "80,443"}, `port "80,443" must be a port`},
		{FirewallPortSpec{Port: "22; reboot #"}, `port "22; reboot #" must be a port`},
		{FirewallPortSpec{Port: "20-10"}, `port range "20-10" must go from low to high`},
		{FirewallPortSpec{Port: "80-80"}, `port range "80-80" is one port: write "80"`},
		{FirewallPortSpec{Port: "80:80"}, `port range "80:80" is one port: write "80"`},
		{FirewallPortSpec{Port: "22", Protocol: "TCP"}, `protocol must be "tcp" or "udp"`},
		{FirewallPortSpec{Port: "22", Protocol: "any"}, `protocol must be "tcp" or "udp"`},
		{FirewallPortSpec{Port: "22", Protocol: "sctp"}, `protocol must be "tcp" or "udp"`},
		{FirewallPortSpec{Port: "22", Source: "example.com"}, `source "example.com" must be an IPv4 or IPv6 address or network, such as "10.0.0.0/8"`},
		{FirewallPortSpec{Port: "22", Source: "10.0.0.0/33"}, `source "10.0.0.0/33" must be an IPv4 or IPv6 address`},
		{FirewallPortSpec{Port: "22", Source: "010.0.0.1"}, `source "010.0.0.1" must be an IPv4 or IPv6 address`},
		{FirewallPortSpec{Port: "22", Source: " 10.0.0.1"}, `source " 10.0.0.1" must be an IPv4 or IPv6 address`},
		{FirewallPortSpec{Port: "22", Source: "fe80::1%eth0"}, `source "fe80::1%eth0" has a zone, which firewall rules cannot match: write "fe80::1"`},
		{FirewallPortSpec{Port: "22", Source: "fe80::1%eth0/64"}, `must be an IPv4 or IPv6 address`},
		{FirewallPortSpec{Port: "22", Source: "::ffff:10.0.0.1"}, `source "::ffff:10.0.0.1" is an IPv4-mapped IPv6 address: write "10.0.0.1"`},
		{FirewallPortSpec{Port: "22", Source: "::ffff:10.0.0.0/104"}, `write "10.0.0.0/8"`},
		{FirewallPortSpec{Port: "22", Source: "::ffff:0:0/80"}, `must be an IPv4 or IPv6 address`},
		{FirewallPortSpec{Port: "22", Source: "0.0.0.0/0"}, `source "0.0.0.0/0" is every address: omit source to allow every address`},
		{FirewallPortSpec{Port: "22", Source: "::/0"}, `omit source to allow every address`},
		{FirewallPortSpec{Port: "22", Source: "10.1.2.3/8"}, `source "10.1.2.3/8" has host bits set: write "10.0.0.0/8"`},
		{FirewallPortSpec{Port: "22", Source: "2001:db8::1/32"}, `has host bits set: write "2001:db8::/32"`},
	} {
		s := tc.in
		err := s.Normalize()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: got %v, want %q", tc.in, err, tc.want)
		}
	}
}

func TestFirewallSchema(t *testing.T) {
	s := Firewall.Schema()
	if raw, _ := json.Marshal(s); !strings.Contains(string(raw), `"attributes":[]`) || !s.Triggerable {
		t.Fatalf("firewall schema: %s", raw)
	}
	spec, err := Firewall.Decode(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if id := Firewall.ID(spec); id != "firewall" {
		t.Fatalf("ID %q", id)
	}
	if FirewallPort.Triggerable() {
		t.Fatal("firewall_port is triggerable")
	}
}

func TestFirewallObserved(t *testing.T) {
	for raw, want := range map[string]string{"DROP": "deny", "REJECT": "deny", "default": "deny", "%%REJECT%%": "deny", "ACCEPT": "allow", "accept": "allow"} {
		if got := (fwState{Enabled: true, Incoming: raw}).observed(); got != (firewallObserved{Enabled: true, Incoming: want}) {
			t.Errorf("%s: observed %+v", raw, got)
		}
	}
}

// Removing the firewall leaves it as it is: nothing on the host is read or
// run, as this host may have none.
func TestFirewallIsASetting(t *testing.T) {
	if !(firewallImpl{}).Setting(nil, &FirewallSpec{}) {
		t.Error("firewall is no setting")
	}
	if err := (firewallImpl{}).Delete(nil, &FirewallSpec{}, struct{}{}); err != nil {
		t.Fatal(err)
	}
}

// namedFirewall is a firewall tool with only its names, for the removal rule.
type namedFirewall struct {
	firewallTool
	dir string
}

func (namedFirewall) name() string        { return "ufw" }
func (f namedFirewall) configDir() string { return f.dir }

func TestToolNeededToRemove(t *testing.T) {
	dir := t.TempDir()
	err := toolNeededToRemove(namedFirewall{dir: dir}, "443/tcp")
	if err == nil || err.Error() != `ufw is needed to remove firewall_port "443/tcp": remove it before ufw (depends_on), or set lifecycle { on_remove = "forget" }` {
		t.Fatalf("got %v", err)
	}
	if err := toolNeededToRemove(namedFirewall{dir: filepath.Join(dir, "purged")}, "443/tcp"); err != nil {
		t.Fatalf("purged: %v", err)
	}
}

func TestUfwSettings(t *testing.T) {
	got := ufwSettings(`# comment
IPV6=yes
DEFAULT_INPUT_POLICY="DROP"
 DEFAULT_OUTPUT_POLICY="DROP"
IPT_SYSCTL=/etc/ufw/sysctl.conf
ENABLED=no
ENABLED="yes"
IPV6='no'
`)
	// ufw skips single quotes and leading blanks, as tend does.
	want := map[string]string{"ipv6": "yes", "default_input_policy": "DROP", "enabled": "yes"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if !ufwStatusActive("Status: active\n\nTo Action From\n") || ufwStatusActive("Status: inactive\n") {
		t.Error("ufwStatusActive")
	}
}

// The tuples ufw 0.36 wrote in the experiments.
const ufwRules4Sample = `*filter
:ufw-user-input - [0:0]
### RULES ###

### tuple ### allow tcp 23 0.0.0.0/0 any 0.0.0.0/0 in
-A ufw-user-input -p tcp --dport 23 -j ACCEPT

### tuple ### allow udp 60000:61000 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### allow udp 514 0.0.0.0/0 any 1.2.3.4 in
### tuple ### allow tcp 8443 0.0.0.0/0 any 10.0.0.0/8 in
### tuple ### allow tcp 8081 0.0.0.0/0 any 0.0.0.0/0 in comment=707265
### tuple ### allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in_eth0
### tuple ### limit tcp 22 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### allow tcp 80,443 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### route:allow tcp 99 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### allow tcp 98 0.0.0.0/0 any 0.0.0.0/0 out
### tuple ### allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in
### tuple ### allow_log tcp 35 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### deny tcp 36 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### broken
### END RULES ###
`

const ufwRules6Sample = `### tuple ### allow tcp 23 ::/0 any ::/0 in
### tuple ### allow udp 60000:61000 ::/0 any ::/0 in
### tuple ### allow tcp 25 ::/0 any 2001:db8::/32 in
`

func ufwRule(t *testing.T, port, proto, source string) portRule {
	t.Helper()
	s := FirewallPortSpec{Port: port, Protocol: proto, Source: source}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s.rule()
}

func TestUfwTuples(t *testing.T) {
	v4, v6 := parseUfwTuples(ufwRules4Sample), parseUfwTuples(ufwRules6Sample)
	if len(v4) != 13 || len(v6) != 3 {
		t.Fatalf("parsed %d and %d tuples", len(v4), len(v6))
	}
	if want := (ufwTuple{Action: "allow", Proto: "tcp", DPort: "22", Dst: "0.0.0.0/0", SPort: "any", Src: "0.0.0.0/0", App: true, Dir: "in",
		Text: "allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in"}); v4[10] != want {
		t.Fatalf("app tuple: %+v", v4[10])
	}
	if v4[4].Dir != "in" || v4[4].Text != "allow tcp 8081 0.0.0.0/0 any 0.0.0.0/0 in comment=707265" {
		t.Fatalf("comment tuple: %+v", v4[4])
	}
	has := func(tuples []ufwTuple, r portRule, v6 bool) bool {
		return slices.ContainsFunc(tuples, func(tu ufwTuple) bool { return tu.inSlot(r, v6) && tu.allows() })
	}
	for _, tc := range []struct {
		port, proto, source string
		v4, v6              bool
	}{
		{"23", "tcp", "", true, true},
		{"23", "udp", "", false, false},
		{"60000:61000", "udp", "", true, true},
		{"514", "udp", "1.2.3.4", true, false},
		{"514", "udp", "1.2.3.4/32", true, false},
		{"514", "udp", "", false, false},
		{"8443", "tcp", "10.0.0.0/8", true, false},
		{"8443", "tcp", "10.0.0.0/16", false, false},
		{"8081", "tcp", "", true, false}, // with a comment
		{"25", "tcp", "2001:db8::/32", false, true},
		{"22", "tcp", "", false, false}, // in_eth0, limit and app only
		{"80", "tcp", "", false, false}, // a list
		{"99", "tcp", "", false, false}, // route
		{"98", "tcp", "", false, false}, // out
		{"35", "tcp", "", true, false},  // logged
		{"36", "tcp", "", false, false}, // deny: in the slot, but no allow
	} {
		r := ufwRule(t, tc.port, tc.proto, tc.source)
		if got := has(v4, r, false); got != tc.v4 {
			t.Errorf("%s/%s from %q in user.rules: %v", tc.port, tc.proto, tc.source, got)
		}
		if got := has(v6, r, true); got != tc.v6 {
			t.Errorf("%s/%s from %q in user6.rules: %v", tc.port, tc.proto, tc.source, got)
		}
	}

	// The rule's slot: whatever the action, logging and comment, but not
	// a route, another direction or interface, or an application.
	inSlot := func(line string, r portRule) bool {
		tu, ok := parseUfwTuple(line)
		return ok && tu.inSlot(r, strings.Contains(line, "::/0"))
	}
	r23 := ufwRule(t, "23", "tcp", "")
	for line, want := range map[string]bool{
		"allow tcp 23 0.0.0.0/0 any 0.0.0.0/0 in":                        true,
		"deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 in":                         true,
		"reject tcp 23 ::/0 any ::/0 in":                                 true,
		"limit_log-all tcp 23 0.0.0.0/0 any 0.0.0.0/0 in comment=6c696d": true,
		"deny_log tcp 23 ::/0 any ::/0 in":                               true,
		"route:deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 in":                   false,
		"deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 out":                        false,
		"deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 in_eth0":                    false,
		"deny tcp 23 0.0.0.0/0 any 10.0.0.0/8 in":                        false,
		"deny udp 23 0.0.0.0/0 any 0.0.0.0/0 in":                         false,
		"deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 Telnet - in":                false,
	} {
		if got := inSlot(line, r23); got != want {
			t.Errorf("%s in the slot of 23/tcp: %v", line, got)
		}
	}

	for _, tc := range []struct {
		source string
		ipv6   string
		kernel bool
		want   string // each half: 4 or 6, then "kept" or "dormant", and "needed"
	}{
		{"", "yes", true, "4 kept needed, 6 kept needed"},
		{"", "no", true, "4 kept needed, 6 dormant"},
		{"", "yes", false, "4 kept needed"},
		{"", "", true, "4 kept needed, 6 dormant"},
		{"10.0.0.0/8", "yes", true, "4 kept needed"},
		{"2001:db8::/32", "yes", true, "6 kept needed"},
		{"2001:db8::/32", "no", true, "6 dormant needed"}, // ufw add fails: IPv6 support not enabled
		{"2001:db8::/32", "yes", false, "6 dormant needed"},
	} {
		r := ufwRule(t, "22", "tcp", tc.source)
		var got []string
		for _, h := range ufwHalves(r, tc.ipv6, tc.kernel) {
			s := map[bool]string{false: "4", true: "6"}[h.v6] + map[bool]string{false: " dormant", true: " kept"}[h.kept]
			if h.needed(r) {
				s += " needed"
			}
			got = append(got, s)
		}
		if strings.Join(got, ", ") != tc.want {
			t.Errorf("halves of %q with IPV6=%q, kernel %v: %q, want %q", tc.source, tc.ipv6, tc.kernel, strings.Join(got, ", "), tc.want)
		}
	}

}

// ufwHalfOf is a half with the tuple in its slot, "" for none.
func ufwHalfOf(t *testing.T, line string, v6, kept bool) ufwHalf {
	t.Helper()
	h := ufwHalf{v6: v6, kept: kept}
	if line != "" {
		tu, ok := parseUfwTuple(line)
		if !ok {
			t.Fatalf("tuple %q", line)
		}
		h.tuple = &tu
	}
	return h
}

// joinUfwCommands shows commands as text, a dormant half's marked.
func joinUfwCommands(cmds []ufwCommand) string {
	var out []string
	for _, c := range cmds {
		s := strings.Join(c.args, " ")
		if c.dormant {
			s += " [dormant]"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func TestUfwCommands(t *testing.T) {
	const (
		deny4  = "deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 in"
		deny6  = "deny tcp 23 ::/0 any ::/0 in"
		allow4 = "allow tcp 23 0.0.0.0/0 any 0.0.0.0/0 in comment=707265"
		allow6 = "allow tcp 23 ::/0 any ::/0 in"
		limit4 = "limit_log-all tcp 23 0.0.0.0/0 any 0.0.0.0/0 in comment=78207920c3a9"
	)
	r23 := ufwRule(t, "23", "tcp", "")
	h := func(line string, v6, kept bool) ufwHalf { return ufwHalfOf(t, line, v6, kept) }
	for _, tc := range []struct {
		name     string
		r        portRule
		halves   []ufwHalf
		add, del string
	}{
		{"nothing there", r23, []ufwHalf{h("", false, true), h("", true, true)},
			"allow proto tcp from any to any port 23", ""},
		{"no IPv6 in the kernel", r23, []ufwHalf{h("", false, true)},
			"allow proto tcp from any to any port 23", ""},
		{"IPv6 dormant", r23, []ufwHalf{h("", false, true), h("", true, false)},
			"allow proto tcp from any to any port 23", ""},
		{"both halves allow", r23, []ufwHalf{h(allow4, false, true), h(allow6, true, true)},
			"", "delete allow proto tcp from any to any port 23"},
		{"the IPv4 half only", r23, []ufwHalf{h(allow4, false, true), h("", true, true)},
			"allow proto tcp from ::/0 to any port 23", "delete allow proto tcp from 0.0.0.0/0 to any port 23"},
		{"an IPv4 allow, no IPv6 in the kernel", r23, []ufwHalf{h(allow4, false, true)},
			"", "delete allow proto tcp from any to any port 23"},
		{"both allow, IPv6 turned off since", r23, []ufwHalf{h(allow4, false, true), h(allow6, true, false)},
			"", "delete allow proto tcp from 0.0.0.0/0 to any port 23; delete allow proto tcp from ::/0 to any port 23 [dormant]"},
		{"logged", r23, []ufwHalf{h("allow_log tcp 23 0.0.0.0/0 any 0.0.0.0/0 in", false, true), h("allow_log tcp 23 ::/0 any ::/0 in", true, true)},
			"", "delete allow log proto tcp from any to any port 23"},
		{"one half logged", r23, []ufwHalf{h("allow_log-all tcp 23 0.0.0.0/0 any 0.0.0.0/0 in comment=78", false, true), h(allow6, true, true)},
			"", "delete allow log-all proto tcp from 0.0.0.0/0 to any port 23; delete allow proto tcp from ::/0 to any port 23"},
		// A rule of another action: replaced, but not deleted, as it was
		// made after tend's.
		{"a deny rule", r23, []ufwHalf{h(deny4, false, true), h(deny6, true, true)},
			"allow proto tcp from any to any port 23", ""},
		{"an IPv4 deny, an IPv6 allow", r23, []ufwHalf{h(deny4, false, true), h(allow6, true, true)},
			"allow proto tcp from 0.0.0.0/0 to any port 23", "delete allow proto tcp from ::/0 to any port 23"},
		{"a logged limit with a comment, IPv6 none", r23, []ufwHalf{h(limit4, false, true), h("", true, true)},
			"allow proto tcp from any to any port 23", ""},
		{"a dormant deny", r23, []ufwHalf{h("", false, true), h(deny6, true, false)},
			"allow proto tcp from any to any port 23", ""},
		{"a source", ufwRule(t, "514", "udp", "1.2.3.4/32"), []ufwHalf{h("reject udp 514 0.0.0.0/0 any 1.2.3.4 in", false, true)},
			"allow proto udp from 1.2.3.4 to any port 514", ""},
		{"a source that is allowed", ufwRule(t, "514", "udp", "1.2.3.4/32"), []ufwHalf{h("allow udp 514 0.0.0.0/0 any 1.2.3.4 in", false, true)},
			"", "delete allow proto udp from 1.2.3.4 to any port 514"},
		{"an IPv6 source, IPv6 off", ufwRule(t, "25", "tcp", "2001:db8::/32"), []ufwHalf{h("", true, false)},
			"allow proto tcp from 2001:db8::/32 to any port 25 [dormant]", ""},
		{"an IPv6 source that is allowed, IPv6 off", ufwRule(t, "25", "tcp", "2001:db8::/32"), []ufwHalf{h("allow tcp 25 ::/0 any 2001:db8::/32 in", true, false)},
			"", "delete allow proto tcp from 2001:db8::/32 to any port 25 [dormant]"},
		{"a range", ufwRule(t, "60000-61000", "udp", ""), []ufwHalf{h("", false, true), h("", true, true)},
			"allow proto udp from any to any port 60000:61000", ""},
	} {
		if got := joinUfwCommands(ufwCommands(tc.r, tc.halves, ufwAddVerbs(tc.r, tc.halves))); got != tc.add {
			t.Errorf("%s: add %q, want %q", tc.name, got, tc.add)
		}
		if got := joinUfwCommands(ufwCommands(tc.r, tc.halves, ufwDeleteVerbs(tc.halves))); got != tc.del {
			t.Errorf("%s: delete %q, want %q", tc.name, got, tc.del)
		}
	}
}

func TestUfwSSHBlocked(t *testing.T) {
	tuples := func(lines ...string) []ufwTuple {
		return parseUfwTuples("### tuple ### " + strings.Join(lines, "\n### tuple ### "))
	}
	for _, tc := range []struct {
		name   string
		tuples []ufwTuple
		ports  []int
		want   int
	}{
		{"none", nil, []int{22}, 22},
		{"exact", tuples("allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 0},
		{"the second port", tuples("allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22, 2222}, 2222},
		{"from a network", tuples("allow tcp 22 0.0.0.0/0 any 10.0.0.0/8 in"), []int{22}, 0},
		{"to an address", tuples("allow tcp 22 192.0.2.1 any 0.0.0.0/0 in"), []int{22}, 0},
		{"on an interface", tuples("allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in_eth0"), []int{22}, 0},
		{"limit", tuples("limit tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 0},
		{"limit logged", tuples("limit_log tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 0},
		{"app", tuples("allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in"), []int{22}, 0},
		{"any protocol", tuples("allow any 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 0},
		{"any port", tuples("allow tcp any 0.0.0.0/0 any 0.0.0.0/0 in"), []int{2222}, 0},
		{"a list", tuples("allow tcp 80,2200:2300 0.0.0.0/0 any 0.0.0.0/0 in"), []int{2222}, 0},
		{"a range", tuples("allow tcp 20:30 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 0},
		{"udp", tuples("allow udp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 22},
		{"deny", tuples("deny tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 22},
		{"out", tuples("allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 out"), []int{22}, 22},
		{"route", tuples("route:allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), []int{22}, 22},
	} {
		if got := ufwSSHBlocked(tc.tuples, tc.ports); got != tc.want {
			t.Errorf("%s: blocked %d, want %d", tc.name, got, tc.want)
		}
	}

	// The tuples a removal leaves, for the delete guard.
	ssh := ufwRule(t, "22", "tcp", "")
	const allow = "allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"
	for _, tc := range []struct {
		name   string
		tuples []ufwTuple
		want   int
	}{
		{"the only one", tuples(allow), 22},
		{"with a comment", tuples(allow + " comment=707265"), 22},
		{"logged by hand", tuples("allow_log tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), 22},
		{"another stays", tuples(allow, "allow tcp 22 0.0.0.0/0 any 10.0.0.0/8 in"), 0},
		{"a limit made by hand since stays", tuples("limit tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"), 0},
		{"gone already", tuples("allow tcp 80 0.0.0.0/0 any 0.0.0.0/0 in"), 22},
	} {
		if got := ufwSSHBlocked(ufwWithout(tc.tuples, ssh), []int{22}); got != tc.want {
			t.Errorf("%s: blocked %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRichRule(t *testing.T) {
	for _, tc := range []struct {
		r    portRule
		want string
	}{
		{ufwRule(t, "23", "", ""), `rule port port="23" protocol="tcp" accept`},
		{ufwRule(t, "5500-6850", "", ""), `rule port port="5500-6850" protocol="tcp" accept`},
		{ufwRule(t, "60000:61000", "udp", ""), `rule port port="60000-61000" protocol="udp" accept`},
		{ufwRule(t, "514", "udp", "1.2.3.4/32"), `rule family="ipv4" source address="1.2.3.4" port port="514" protocol="udp" accept`},
		{ufwRule(t, "8443", "tcp", "10.0.0.0/8"), `rule family="ipv4" source address="10.0.0.0/8" port port="8443" protocol="tcp" accept`},
		{ufwRule(t, "25", "tcp", "2001:DB8::/32"), `rule family="ipv6" source address="2001:db8::/32" port port="25" protocol="tcp" accept`},
	} {
		if got := richRule(tc.r); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
	got := richTokens(`rule family="ipv4" source address="10.0.0.0/8" log prefix="ssh in" level=info port port="22" protocol="tcp" accept limit value="1/m"`)
	want := []string{"rule", "family=ipv4", "source", "address=10.0.0.0/8", "log", "prefix=ssh in", "level=info", "port", "port=22", "protocol=tcp", "accept", "limit", "value=1/m"}
	if !slices.Equal(got, want) {
		t.Fatalf("tokens %q", got)
	}
}

func TestFwdSSHBlocked(t *testing.T) {
	services := map[string][]string{"ssh": {"22/tcp"}, "mdns": {"5353/udp"}, "dhcpv6-client": {"546/udp"}, "alt": {"2222/udp", "2200-2300/tcp"}}
	lookup := func(name string) ([]string, error) {
		p, ok := services[name]
		if !ok {
			return nil, errors.New("INVALID_SERVICE: " + name)
		}
		return p, nil
	}
	ssh := ufwRule(t, "22", "tcp", "")
	tendRule := richRule(ssh)
	for _, tc := range []struct {
		name  string
		zone  fwdZoneRules
		ports []int
		skip  *portRule
		want  int
	}{
		{"shipped public zone", fwdZoneRules{Services: []string{"ssh", "mdns", "dhcpv6-client"}}, []int{22}, nil, 0},
		{"no ssh service", fwdZoneRules{Services: []string{"mdns", "dhcpv6-client"}}, []int{22}, nil, 22},
		{"a service's range", fwdZoneRules{Services: []string{"alt"}}, []int{2222}, nil, 0},
		{"a port element", fwdZoneRules{Ports: []string{"2222/tcp"}}, []int{22, 2222}, nil, 22},
		{"a port range", fwdZoneRules{Ports: []string{"20-30/tcp"}}, []int{22}, nil, 0},
		{"udp port", fwdZoneRules{Ports: []string{"22/udp"}}, []int{22}, nil, 22},
		{"tend's rule", fwdZoneRules{Rich: []string{tendRule}}, []int{22}, nil, 0},
		{"tend's rule, skipped", fwdZoneRules{Rich: []string{tendRule}}, []int{22}, &ssh, 22},
		{"skipped, the service stays", fwdZoneRules{Services: []string{"ssh"}, Rich: []string{tendRule}}, []int{22}, &ssh, 0},
		{"from a network", fwdZoneRules{Rich: []string{`rule family="ipv4" source address="10.0.0.0/8" port port="22" protocol="tcp" accept`}}, []int{22}, nil, 0},
		{"IPv6 only", fwdZoneRules{Rich: []string{`rule family="ipv6" source address="2001:db8::/32" port port="22" protocol="tcp" accept`}}, []int{22}, nil, 22},
		{"a service rule", fwdZoneRules{Rich: []string{`rule service name="ssh" accept`}}, []int{22}, nil, 0},
		{"limited and logged", fwdZoneRules{Rich: []string{`rule service name="ssh" log prefix="ssh" level="info" accept limit value="10/m"`}}, []int{22}, nil, 0},
		{"a protocol rule", fwdZoneRules{Rich: []string{`rule protocol value="tcp" accept`}}, []int{2222}, nil, 0},
		{"rejected", fwdZoneRules{Rich: []string{`rule port port="22" protocol="tcp" reject`}}, []int{22}, nil, 22},
		{"a destination", fwdZoneRules{Rich: []string{`rule family="ipv4" destination address="192.0.2.1" port port="22" protocol="tcp" accept`}}, []int{22}, nil, 22},
		{"inverted", fwdZoneRules{Rich: []string{`rule family="ipv4" source NOT address="10.0.0.0/8" port port="22" protocol="tcp" accept`}}, []int{22}, nil, 22},
		{"a source port", fwdZoneRules{Rich: []string{`rule source-port port="22" protocol="tcp" accept`}}, []int{22}, nil, 22},
		{"a forward port", fwdZoneRules{Rich: []string{`rule family="ipv4" forward-port port="22" protocol="tcp" to-port="2222"`}}, []int{22}, nil, 22},
	} {
		var skip []string
		if tc.skip != nil {
			skip = richTokens(richRule(*tc.skip))
		}
		got, err := fwdSSHBlocked(tc.zone, tc.ports, skip, lookup)
		if err != nil || got != tc.want {
			t.Errorf("%s: blocked %d, %v; want %d", tc.name, got, err, tc.want)
		}
	}
	if _, err := fwdSSHBlocked(fwdZoneRules{Services: []string{"nosuch"}}, []int{22}, nil, lookup); err == nil {
		t.Error("an unknown service: no error")
	}
}

func TestBusctlOutput(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want []string
	}{
		{`s "public"` + "\n", []string{"s", "public"}},
		{`o "/org/fedoraproject/FirewallD1/config/zone/8"`, []string{"o", "/org/fedoraproject/FirewallD1/config/zone/8"}},
		{"b true\n", []string{"b", "true"}},
		{`as 3 "ssh" "mdns" "dhcpv6-client"`, []string{"as", "3", "ssh", "mdns", "dhcpv6-client"}},
		{`as 0`, []string{"as", "0"}},
		{`a(ss) 1 "22" "tcp"`, []string{"a(ss)", "1", "22", "tcp"}},
		{`as 1 "rule family=\"ipv4\" source address=\"10.0.0.0/8\" port port=\"8443\" protocol=\"tcp\" accept"`,
			[]string{"as", "1", `rule family="ipv4" source address="10.0.0.0/8" port port="8443" protocol="tcp" accept`}},
		{`s "tab\there\\ 'q\' \303\251 \x41"`, []string{"s", "tab\there\\ 'q' é A"}},
		{``, nil},
	} {
		got, err := parseBusctl(tc.out)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, %v", tc.out, got, err)
		}
	}
	for _, bad := range []string{`s "open`, `s "bad \q"`, `s "short \30"`, `s "end \`} {
		if _, err := parseBusctl(bad); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}

	list, err := busctlList([]string{"a(ss)", "2", "22", "tcp", "2200-2300", "udp"})
	if err != nil || !slices.Equal(list, []string{"22/tcp", "2200-2300/udp"}) {
		t.Errorf("a(ss): %q, %v", list, err)
	}
	list, err = busctlList([]string{"as", "2", "ssh", "mdns"})
	if err != nil || !slices.Equal(list, []string{"ssh", "mdns"}) {
		t.Errorf("as: %q, %v", list, err)
	}
	for _, bad := range [][]string{{"as", "2", "ssh"}, {"s", "x"}, {"as"}, {"as", "x"}} {
		if _, err := busctlList(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}

	for _, tc := range []struct{ out, want string }{
		{`Call failed: ALREADY_ENABLED: 'rule port port="29" protocol="tcp" accept' already in 'public'`, "ALREADY_ENABLED"},
		{`NOT_ENABLED: 'rule port port="28" protocol="tcp" accept' not in 'public'`, "NOT_ENABLED"},
		{"Call failed: INVALID_ZONE: nosuch\n", "INVALID_ZONE"},
		{"Failed to connect to system scope bus via local transport: No such file or directory", ""},
		{"Call failed: The name org.fedoraproject.FirewallD1 was not provided by any .service files", ""},
		{"", ""},
	} {
		if got := fwdCode(tc.out); got != tc.want {
			t.Errorf("%s: code %q, want %q", tc.out, got, tc.want)
		}
	}
	if got := offlineLines("Warning: ALREADY_ENABLED: x\nsuccess\n\n"); !slices.Equal(got, []string{"success"}) {
		t.Errorf("offlineLines: %q", got)
	}
}

// procHex is an address as /proc/net/tcp prints it on this host.
func procHex(a netip.Addr) string {
	b := a.AsSlice()
	var out string
	for i := 0; i < len(b); i += 4 {
		out += strings.ToUpper(hex.EncodeToString(binary.BigEndian.AppendUint32(nil, binary.NativeEndian.Uint32(b[i:i+4]))))
	}
	return out
}

func TestSSHPorts(t *testing.T) {
	proc := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(proc, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	socket := func(pid, fd, inode string) {
		t.Helper()
		dir := filepath.Join(proc, pid, "fd")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("socket:["+inode+"]", filepath.Join(dir, fd)); err != nil {
			t.Fatal(err)
		}
	}
	line := func(addr string, port int, state, inode string) string {
		return "   0: " + procHex(netip.MustParseAddr(addr)) + ":" + strings.ToUpper(hex.EncodeToString([]byte{byte(port >> 8), byte(port)})) +
			" 00000000:0000 " + state + " 00000000:00000000 00:00000000 00000000     0        0 " + inode + " 1 0000000000000000 100 0 0 10 0\n"
	}
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

	if ports, err := sshPorts(proc); err != nil || ports != nil {
		t.Fatalf("an empty /proc: %v, %v", ports, err)
	}
	write("net/tcp", header+
		line("0.0.0.0", 2222, "0A", "1001")+
		line("127.0.0.1", 2223, "0A", "1002")+
		line("0.0.0.0", 80, "0A", "1003")+
		line("10.0.0.5", 22, "01", "1004")+ // an ssh connection
		line("192.0.2.7", 2022, "0A", "1005")) // nobody's
	write("net/tcp6", header+
		line("::", 22, "0A", "2001")+
		line("::1", 2224, "0A", "2002")+
		line("::ffff:127.0.0.1", 2225, "0A", "2003"))
	write("100/comm", "sshd\n")
	socket("100", "3", "1001")
	socket("100", "4", "1002")
	socket("100", "5", "2001")
	socket("100", "6", "2002")
	socket("100", "7", "2003")
	write("101/comm", "sshd-session\n")
	socket("101", "3", "1004")
	write("200/comm", "nginx\n")
	socket("200", "3", "1003")
	write("300/comm", "systemd\n")
	socket("300", "3", "2001")
	write("self/comm", "sshd\n")
	write("400/comm", "sshd\n") // no fd directory: gone

	ports, err := sshPorts(proc)
	if err != nil || !slices.Equal(ports, []int{22, 2222}) {
		t.Fatalf("ports %v, %v", ports, err)
	}

	// Only systemd holds the socket (ssh.socket, sshd not started): none.
	os.RemoveAll(filepath.Join(proc, "100"))
	if ports, err := sshPorts(proc); err != nil || len(ports) != 0 {
		t.Fatalf("ssh.socket only: %v, %v", ports, err)
	}
}
