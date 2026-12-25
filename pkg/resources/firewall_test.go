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

	"github.com/pimlicolabs/tendctl/pkg/resource"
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
	if err == nil || err.Error() != `ufw is needed to remove firewall_port "443/tcp": remove it before ufw (depends_on), or forget it with a removed block (on_remove = "forget")` {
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

func TestInputPolicy(t *testing.T) {
	for out, want := range map[string]string{
		"-P INPUT ACCEPT\n-A INPUT -j ufw-before-input\n":                                      "ACCEPT",
		"# Warning: iptables-legacy tables present\n-P INPUT DROP\n-A INPUT -i lo -j ACCEPT\n": "DROP",
		"": "",
	} {
		if got := inputPolicy(out); got != want {
			t.Errorf("%q: got %q, want %q", out, got, want)
		}
	}
}

// fakeRunningFirewalld puts a systemctl and a busctl on PATH that answer as
// a running firewalld does; replies maps a method, with its arguments, to
// busctl's output. Any other call fails.
func fakeRunningFirewalld(t *testing.T, replies map[string]string) {
	t.Helper()
	dir := t.TempDir()
	busctl := "#!/bin/sh\nshift 6\ncase \"$*\" in\n"
	for call, reply := range replies {
		busctl += "'" + call + "') echo '" + reply + "';;\n"
	}
	busctl += "*) echo \"unexpected call: $*\" >&2; exit 1;;\nesac\n"
	for name, script := range map[string]string{"systemctl": "#!/bin/sh\necho enabled\n", "busctl": busctl} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := systemdRunDir
	systemdRunDir = dir
	t.Cleanup(func() { systemdRunDir = old })
}

// The firewall denies incoming connections only when the target of
// firewalld's default zone does both in force and as saved.
func TestFirewalldIncoming(t *testing.T) {
	for _, tc := range []struct{ saved, live, want string }{
		{"default", "default", "deny"},
		{"DROP", "default", "deny"},
		{"default", "ACCEPT", "allow"}, // set with --permanent, not reloaded
		{"ACCEPT", "default", "allow"},
		{"ACCEPT", "ACCEPT", "allow"},
	} {
		fakeRunningFirewalld(t, map[string]string{
			"getDefaultZone":         `s "public"`,
			"getZoneByName s public": `o "/zone"`,
			"getTarget":              `s "` + tc.saved + `"`,
			"getZoneSettings s public": `(sssbsasa(ss)asba(ssss)asasasasa(ss)b) "" "Public" "For use in public areas." false "` + tc.live +
				`" 1 "ssh" 0 0 false 0 0 0 0 0 0 false`,
		})
		st, err := firewalldTool{}.state(&resource.Ctx{Context: t.Context()})
		if want := (firewallObserved{Enabled: true, Running: true, Incoming: tc.want}); err != nil || st.observed() != want {
			t.Errorf("saved %s, live %s: %+v, %v; want %+v", tc.saved, tc.live, st.observed(), err, want)
		}
	}
}

// A saved target that refuses connections is loaded, not replaced: any call
// not listed fails.
func TestFirewalldDenyIncoming(t *testing.T) {
	for _, tc := range []struct {
		saved string
		calls []string
	}{
		{"DROP", []string{"reload"}},
		{"%%REJECT%%", []string{"reload"}},
		{"default", []string{"reload"}},
		{"ACCEPT", []string{"setTarget s default", "reload"}},
	} {
		replies := map[string]string{
			"getDefaultZone":         `s "public"`,
			"getZoneByName s public": `o "/zone"`,
			"getTarget":              `s "` + tc.saved + `"`,
		}
		for _, call := range tc.calls {
			replies[call] = ""
		}
		fakeRunningFirewalld(t, replies)
		if err := (firewalldTool{}).denyIncoming(&resource.Ctx{Context: t.Context()}); err != nil {
			t.Errorf("saved %s: %v", tc.saved, err)
		}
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
		{"", "yes", false, "4 kept needed, 6 dormant"},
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

// joinUfwCommands shows commands as text.
func joinUfwCommands(cmds [][]string) string {
	var out []string
	for _, c := range cmds {
		out = append(out, strings.Join(c, " "))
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
		{"IPv6 dormant", r23, []ufwHalf{h("", false, true), h("", true, false)},
			"allow proto tcp from any to any port 23", ""},
		{"both halves allow", r23, []ufwHalf{h(allow4, false, true), h(allow6, true, true)},
			"", "delete allow proto tcp from any to any port 23"},
		{"the IPv4 half only", r23, []ufwHalf{h(allow4, false, true), h("", true, true)},
			"allow proto tcp from ::/0 to any port 23", "delete allow proto tcp from 0.0.0.0/0 to any port 23"},
		{"an IPv4 allow, IPv6 dormant", r23, []ufwHalf{h(allow4, false, true), h("", true, false)},
			"", "delete allow proto tcp from any to any port 23"},
		// ufw leaves the dormant half, which ufwWithout6 deletes.
		{"both allow, IPv6 turned off since", r23, []ufwHalf{h(allow4, false, true), h(allow6, true, false)},
			"", "delete allow proto tcp from any to any port 23"},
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
			"allow proto tcp from 2001:db8::/32 to any port 25", ""},
		{"an IPv6 source that is allowed, IPv6 off", ufwRule(t, "25", "tcp", "2001:db8::/32"), []ufwHalf{h("allow tcp 25 ::/0 any 2001:db8::/32 in", true, false)},
			"", ""},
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

// A dormant half is deleted from user6.rules as ufw writes it: the tuple, its
// iptables rules, one or more, and the blank line after them.
func TestUfwWithout6(t *testing.T) {
	const head = "*filter\n:ufw6-user-input - [0:0]\n### RULES ###\n"
	const tail = "\n### END RULES ###\n\n### LOGGING ###\n-A ufw6-after-logging-input -j LOG\n### END LOGGING ###\nCOMMIT\n"
	const (
		web    = "\n### tuple ### allow tcp 8080 ::/0 any ::/0 in\n-A ufw6-user-input -p tcp --dport 8080 -j ACCEPT\n"
		logged = "\n### tuple ### allow_log tcp 8080 ::/0 any ::/0 in comment=6869\n-A ufw6-user-logging-input -p tcp --dport 8080 -j RETURN\n-A ufw6-user-input -p tcp --dport 8080 -j ACCEPT\n"
		deny   = "\n### tuple ### deny tcp 8080 ::/0 any ::/0 in\n-A ufw6-user-input -p tcp --dport 8080 -j DROP\n"
		lan    = "\n### tuple ### allow tcp 8080 ::/0 any 2001:db8::/32 in\n-A ufw6-user-input -p tcp --dport 8080 -s 2001:db8::/32 -j ACCEPT\n"
		ssh    = "\n### tuple ### allow tcp 22 ::/0 any ::/0 in\n-A ufw6-user-input -p tcp --dport 22 -j ACCEPT\n"
	)
	r, rLAN := ufwRule(t, "8080", "tcp", ""), ufwRule(t, "8080", "tcp", "2001:db8::/32")
	for _, tc := range []struct {
		name       string
		r          portRule
		rules, new string
	}{
		{"the only rule", r, web, ""},
		{"first", r, web + ssh, ssh},
		{"between", r, ssh + web + lan, ssh + lan},
		{"last", r, ssh + web, ssh},
		{"logged, with a comment", r, ssh + logged + lan, ssh + lan},
		{"from a network", rLAN, web + lan + ssh, web + ssh},
		{"a deny made by hand since", r, ssh + deny, ssh + deny},
		{"none", r, ssh, ssh},
	} {
		if got := ufwWithout6(head+tc.rules+tail, tc.r); got != head+tc.new+tail {
			t.Errorf("%s: got\n%s\nwant\n%s", tc.name, got, head+tc.new+tail)
		}
	}
}

// The saved rule: a half that allows is enough, and the rule is live in
// full with every half it needs.
func TestUfwSaved(t *testing.T) {
	const (
		allow4 = "allow tcp 23 0.0.0.0/0 any 0.0.0.0/0 in comment=707265"
		allow6 = "allow_log tcp 23 ::/0 any ::/0 in"
		deny4  = "deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 in"
	)
	r23, smtp6 := ufwRule(t, "23", "tcp", ""), ufwRule(t, "25", "tcp", "2001:db8::/32")
	h := func(line string, v6, kept bool) ufwHalf { return ufwHalfOf(t, line, v6, kept) }
	for _, tc := range []struct {
		name        string
		r           portRule
		halves      []ufwHalf
		saved, live bool
	}{
		{"none", r23, []ufwHalf{h("", false, true), h("", true, true)}, false, false},
		{"both", r23, []ufwHalf{h(allow4, false, true), h(allow6, true, true)}, true, true},
		{"the IPv4 half only", r23, []ufwHalf{h(allow4, false, true), h("", true, true)}, true, false},
		{"an IPv4 deny, an IPv6 allow", r23, []ufwHalf{h(deny4, false, true), h(allow6, true, true)}, true, false},
		{"a deny", r23, []ufwHalf{h(deny4, false, true), h("", true, true)}, false, false},
		{"the IPv4 half, ufw keeps no IPv6", r23, []ufwHalf{h(allow4, false, true), h("", true, false)}, true, true},
		{"only a dormant IPv6 half", r23, []ufwHalf{h("", false, true), h(allow6, true, false)}, false, false},
		{"an IPv6 source, dormant", smtp6, []ufwHalf{h("allow tcp 25 ::/0 any 2001:db8::/32 in", true, false)}, true, true},
	} {
		if saved, live := ufwSaved(tc.r, tc.halves); saved != tc.saved || live != tc.live {
			t.Errorf("%s: saved %v, live %v; want %v, %v", tc.name, saved, live, tc.saved, tc.live)
		}
	}
}

func TestUfwLets(t *testing.T) {
	const (
		allow  = "allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"
		allow6 = "allow tcp 22 ::/0 any ::/0 in"
	)
	ssh := []portRule{ufwRule(t, "22", "tcp", "")}
	for _, tc := range []struct {
		name    string
		lines   []string
		n       int
		without []portRule
		want    bool
	}{
		{"none", nil, 22, nil, false},
		{"exact", []string{allow}, 22, nil, true},
		{"another port", []string{allow}, 2222, nil, false},
		{"from a network", []string{"allow tcp 22 0.0.0.0/0 any 10.0.0.0/8 in"}, 22, nil, true},
		{"to an address", []string{"allow tcp 22 192.0.2.1 any 0.0.0.0/0 in"}, 22, nil, true},
		{"from a port", []string{"allow tcp any 0.0.0.0/0 22 0.0.0.0/0 in"}, 22, nil, false},
		{"on an interface", []string{"allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in_eth0"}, 22, nil, true},
		{"limit", []string{"limit tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, true},
		{"limit logged", []string{"limit_log tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, true},
		{"app", []string{"allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in"}, 22, nil, true},
		{"any protocol", []string{"allow any 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, true},
		{"any port", []string{"allow tcp any 0.0.0.0/0 any 0.0.0.0/0 in"}, 2222, nil, true},
		{"a list", []string{"allow tcp 80,2200:2300 0.0.0.0/0 any 0.0.0.0/0 in"}, 2222, nil, true},
		{"a range", []string{"allow tcp 20:30 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, true},
		{"udp", []string{"allow udp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, false},
		{"deny", []string{"deny tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, false},
		{"out", []string{"allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 out"}, 22, nil, false},
		{"route", []string{"route:allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, false},

		// ufw applies the first rule that matches.
		{"ufw deny 22 before", []string{"deny any 22 0.0.0.0/0 any 0.0.0.0/0 in", allow}, 22, nil, false},
		{"a logged reject before", []string{"reject_log tcp 1:1000 0.0.0.0/0 any 0.0.0.0/0 in", allow}, 22, nil, false},
		{"a deny after", []string{allow, "deny any 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, nil, true},
		{"a network denied before", []string{"deny tcp 22 0.0.0.0/0 any 203.0.113.0/24 in", allow}, 22, nil, true},
		{"an interface denied before", []string{"deny tcp 22 0.0.0.0/0 any 0.0.0.0/0 in_eth1", allow}, 22, nil, true},
		{"another port denied before", []string{"deny any 23 0.0.0.0/0 any 0.0.0.0/0 in", allow}, 22, nil, true},
		{"IPv6 denied before", []string{"deny any 22 ::/0 any ::/0 in", allow6}, 22, nil, false},

		// What a removal leaves.
		{"the only one", []string{allow}, 22, ssh, false},
		{"with a comment", []string{allow + " comment=707265"}, 22, ssh, false},
		{"logged by hand", []string{"allow_log tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, ssh, false},
		{"the IPv6 one", []string{allow6}, 22, ssh, false},
		{"another stays", []string{allow, "allow tcp 22 0.0.0.0/0 any 10.0.0.0/8 in"}, 22, ssh, true},
		{"another stays, behind a deny", []string{allow, "deny any 22 0.0.0.0/0 any 0.0.0.0/0 in", "allow tcp 22 0.0.0.0/0 any 10.0.0.0/8 in"}, 22, ssh, false},
		{"a limit made by hand since stays", []string{"limit tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"}, 22, ssh, true},
	} {
		tuples := parseUfwTuples("### tuple ### " + strings.Join(tc.lines, "\n### tuple ### "))
		if len(tuples) != len(tc.lines) {
			t.Fatalf("%s: %d tuples", tc.name, len(tuples))
		}
		v6 := len(tc.lines) > 0 && strings.Contains(tc.lines[0], "::/0")
		if got := ufwLets(tuples, tc.n, v6, tc.without); got != tc.want {
			t.Errorf("%s: lets %v, want %v", tc.name, got, tc.want)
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

func TestFwdLets(t *testing.T) {
	services := map[string][]string{"ssh": {"22/tcp"}, "mdns": {"5353/udp"}, "dhcpv6-client": {"546/udp"}, "alt": {"2222/udp", "2200-2300/tcp"}}
	lookup := func(name string) ([]string, error) {
		p, ok := services[name]
		if !ok {
			return nil, errors.New("INVALID_SERVICE: " + name)
		}
		return p, nil
	}
	ssh := []portRule{ufwRule(t, "22", "tcp", "")}
	tendRule := richRule(ssh[0])
	rich := func(rules ...string) fwdZoneRules { return fwdZoneRules{Rich: rules} }
	for _, tc := range []struct {
		name    string
		zone    fwdZoneRules
		n       int
		without []portRule
		v4, v6  bool
	}{
		{"shipped public zone", fwdZoneRules{Services: []string{"ssh", "mdns", "dhcpv6-client"}}, 22, nil, true, true},
		{"no ssh service", fwdZoneRules{Services: []string{"mdns", "dhcpv6-client"}}, 22, nil, false, false},
		{"a service's range", fwdZoneRules{Services: []string{"alt"}}, 2222, nil, true, true},
		{"another port", fwdZoneRules{Ports: []string{"2222/tcp"}}, 22, nil, false, false},
		{"a port range", fwdZoneRules{Ports: []string{"20-30/tcp"}}, 22, nil, true, true},
		{"udp port", fwdZoneRules{Ports: []string{"22/udp"}}, 22, nil, false, false},
		{"tend's rule", rich(tendRule), 22, nil, true, true},
		{"tend's rule, left out", rich(tendRule), 22, ssh, false, false},
		{"left out, the service stays", fwdZoneRules{Services: []string{"ssh"}, Rich: []string{tendRule}}, 22, ssh, true, true},
		{"from a network", rich(`rule family="ipv4" source address="10.0.0.0/8" port port="22" protocol="tcp" accept`), 22, nil, true, false},
		{"IPv6 only", rich(`rule family="ipv6" source address="2001:db8::/32" port port="22" protocol="tcp" accept`), 22, nil, false, true},
		{"everything from a network", rich(`rule family="ipv4" source address="10.0.0.0/8" accept`), 22, nil, true, false},
		{"a service rule", rich(`rule service name="ssh" accept`), 22, nil, true, true},
		{"limited and logged", rich(`rule service name="ssh" log prefix="ssh" level="info" accept limit value="10/m"`), 22, nil, true, true},
		{"only logged", rich(`rule service name="ssh" log prefix="ssh" level="info"`), 22, nil, false, false},
		{"a protocol rule", rich(`rule protocol value="tcp" accept`), 2222, nil, true, true},
		{"rejected", rich(`rule port port="22" protocol="tcp" reject`), 22, nil, false, false},
		{"a destination", rich(`rule family="ipv4" destination address="192.0.2.1" port port="22" protocol="tcp" accept`), 22, nil, false, false},
		{"inverted", rich(`rule family="ipv4" source NOT address="10.0.0.0/8" port port="22" protocol="tcp" accept`), 22, nil, false, false},
		{"a source port", rich(`rule source-port port="22" protocol="tcp" accept`), 22, nil, false, false},
		{"a forward port", rich(`rule family="ipv4" forward-port port="22" protocol="tcp" to-port="2222"`), 22, nil, false, false},

		// Rules that refuse come first, unless their priority is higher.
		{"tend's rule and a reject", rich(tendRule, `rule port port="22" protocol="tcp" reject`), 22, nil, false, false},
		{"the ssh service and a drop", fwdZoneRules{Services: []string{"ssh"}, Rich: []string{`rule family="ipv4" port port="20-30" protocol="tcp" drop`}}, 22, nil, false, true},
		{"another port rejected", rich(tendRule, `rule port port="23" protocol="tcp" reject`), 22, nil, true, true},
		{"a network rejected", rich(tendRule, `rule family="ipv4" source address="203.0.113.0/24" service name="ssh" reject`), 22, nil, true, true},
		{"the rest dropped", rich(tendRule, `rule priority="32767" drop`), 22, nil, true, true},
		{"the rest dropped, the service", fwdZoneRules{Services: []string{"ssh"}, Rich: []string{`rule priority="32767" drop`}}, 22, nil, true, true},
		{"everything dropped", fwdZoneRules{Services: []string{"ssh"}, Rich: []string{`rule priority="-1" drop`, tendRule}}, 22, nil, false, false},
		{"accepted before a reject", rich(`rule priority="-5" service name="ssh" accept`, `rule service name="ssh" reject`), 22, nil, true, true},
	} {
		for v6, want := range map[bool]bool{false: tc.v4, true: tc.v6} {
			got, err := tc.zone.lets(tc.n, v6, tc.without, lookup)
			if err != nil || got != want {
				t.Errorf("%s: IPv6 %v: lets %v, %v; want %v", tc.name, v6, got, err, want)
			}
		}
	}
	if _, err := (fwdZoneRules{Services: []string{"nosuch"}}).lets(22, false, nil, lookup); err == nil {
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
	list, err = busctlList([]string{"aas", "2", "2", "22", "tcp", "2", "2200-2300", "udp"})
	if err != nil || !slices.Equal(list, []string{"22/tcp", "2200-2300/udp"}) {
		t.Errorf("aas: %q, %v", list, err)
	}
	list, err = busctlList([]string{"as", "2", "ssh", "mdns"})
	if err != nil || !slices.Equal(list, []string{"ssh", "mdns"}) {
		t.Errorf("as: %q, %v", list, err)
	}
	for _, bad := range [][]string{{"as", "2", "ssh"}, {"s", "x"}, {"as"}, {"as", "x"}, {"aas", "1", "3", "a", "b"}} {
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

func TestSSHDPorts(t *testing.T) {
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

	if ports, err := sshdPorts(proc); err != nil || ports != nil {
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

	ports, err := sshdPorts(proc)
	if err != nil || !slices.Equal(ports, []int{22, 2222}) {
		t.Fatalf("ports %v, %v", ports, err)
	}

	// Only systemd holds the socket: not sshd's (socketPorts).
	os.RemoveAll(filepath.Join(proc, "100"))
	if ports, err := sshdPorts(proc); err != nil || len(ports) != 0 {
		t.Fatalf("ssh.socket only: %v, %v", ports, err)
	}
}

func TestSocketPorts(t *testing.T) {
	for _, tc := range []struct {
		show string
		want []int
	}{
		{"Listen=0.0.0.0:22 (Stream)\nListen=[::]:22 (Stream)\nActiveState=active\n\nActiveState=inactive\n", []int{22, 22}},
		{"ActiveState=inactive\n\nListen=[::]:22 (Stream)\nActiveState=inactive\n", nil},
		{"ActiveState=inactive\n\nListen=[::]:2222 (Stream)\nListen=127.0.0.1:23 (Stream)\nListen=/run/sshd (Stream)\nListen=[::]:24 (Datagram)\nActiveState=active\n", []int{2222}},
		{"", nil},
	} {
		if got := socketPorts(tc.show); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %v, want %v", tc.show, got, tc.want)
		}
	}
}

// fakeFirewall is a firewall that is on, with these sets of rules: each
// lists what lets ssh in, "4" or "6", by the rule it belongs to.
type fakeFirewall struct {
	firewallTool
	saved, live map[string]string
}

func (fakeFirewall) name() string { return "firewalld" }
func (fakeFirewall) state(*resource.Ctx) (fwState, error) {
	return fwState{Running: true}, nil
}
func (f fakeFirewall) ruleSets(*resource.Ctx) (ruleSet, *ruleSet, error) {
	set := func(rules map[string]string) ruleSet {
		_, accept := rules["accept"]
		return ruleSet{accept: accept, lets: func(_ int, v6 bool, without []portRule) (bool, error) {
			for name, families := range rules {
				if (len(without) == 0 || name != "tend") && strings.Contains(families, map[bool]string{false: "4", true: "6"}[v6]) {
					return true, nil
				}
			}
			return false, nil
		}}
	}
	if f.live == nil {
		return set(f.saved), nil, nil
	}
	live := set(f.live)
	return set(f.saved), &live, nil
}

// fakeSSHD makes sshd listen on port 22, as far as the guards can see.
func fakeSSHD(t *testing.T) {
	t.Helper()
	proc := t.TempDir()
	for name, content := range map[string]string{
		"net/tcp":  "   0: " + procHex(netip.MustParseAddr("0.0.0.0")) + ":0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 1001 1\n",
		"100/comm": "sshd\n",
	} {
		if err := os.MkdirAll(filepath.Join(proc, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(proc, "100/fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[1001]", filepath.Join(proc, "100/fd/3")); err != nil {
		t.Fatal(err)
	}
	oldProc, oldRun := procRoot, systemdRunDir
	procRoot, systemdRunDir = proc, filepath.Join(proc, "none")
	t.Cleanup(func() { procRoot, systemdRunDir = oldProc, oldRun })
}

// The interface with the default route may be in another firewalld zone than
// the default one, now or once firewalld reloads.
func TestSSHGuardsOtherZone(t *testing.T) {
	fakeSSHD(t)
	set := func(ssh bool, zone string, zoneSSH bool) ruleSet {
		lets := func(ssh bool) func(int, bool, []portRule) (bool, error) {
			return func(int, bool, []portRule) (bool, error) { return ssh, nil }
		}
		s := ruleSet{lets: lets(ssh)}
		if zone != "" {
			s.other = &otherZone{ruleSet: ruleSet{lets: lets(zoneSSH)}, iface: "eth0", zone: zone, dflt: "public"}
		}
		return s
	}
	accept := set(true, "trusted", false)
	accept.other.accept = true
	const (
		none = "Add a firewall_port for 22 to this firewall's depends_on"
		drop = "eth0 is in firewalld's zone drop, which does not allow port 22, where sshd listens"
		fix  = "A firewall_port goes to the default zone, public: move eth0 there, or allow port 22 in drop"
	)
	for _, tc := range []struct {
		name           string
		saved, live    ruleSet
		turnOn, reload []string // what the refusals say
	}{
		{"both let ssh in", set(true, "work", true), set(true, "work", true), nil, nil},
		{"the other zone accepts everything", accept, accept, nil, nil},
		{"the other zone refuses already", set(true, "drop", false), set(true, "drop", false), nil, nil},
		{"the other zone no longer lets ssh in", set(true, "drop", false), set(true, "drop", true), []string{drop, fix}, []string{drop, fix}},
		{"to the other zone, ssh gets in by neither", set(true, "drop", false), set(false, "", false), nil, nil},
		{"to the other zone on reload", set(true, "drop", false), set(true, "", false), []string{drop, fix}, []string{drop, fix}},
		{"to the default zone on reload", set(false, "", false), set(false, "work", true), []string{none}, []string{none}},
		{"the default zone's rule is not saved", set(false, "work", true), set(true, "work", true), []string{none}, []string{none}},
	} {
		c, tool := &resource.Ctx{Context: t.Context()}, setsFirewall{saved: tc.saved, live: &tc.live}
		for what, got := range map[string]struct {
			err  error
			want []string
		}{"turn on": {turnOnGuard(c, tool, true), tc.turnOn}, "reload": {reloadGuard(c, tool), tc.reload}} {
			if (got.err != nil) != (got.want != nil) {
				t.Errorf("%s: %s: %v, want %q", tc.name, what, got.err, got.want)
				continue
			}
			for _, w := range got.want {
				if !strings.Contains(got.err.Error(), w) {
					t.Errorf("%s: %s: %v, want %q", tc.name, what, got.err, w)
				}
			}
		}
	}
	// A stopped firewalld has nothing in force: its zone must let ssh in.
	// Incoming connections stay allowed in the default zone only.
	allow := set(false, "drop", false)
	allow.accept = true
	if err := turnOnGuard(&resource.Ctx{Context: t.Context()}, setsFirewall{saved: allow}, false); err == nil || !strings.Contains(err.Error(), drop) {
		t.Errorf("default zone allows, the other refuses: %v", err)
	}
}

// setsFirewall is a firewalld with these rules.
type setsFirewall struct {
	firewallTool
	saved ruleSet
	live  *ruleSet
}

func (setsFirewall) name() string { return "firewalld" }
func (f setsFirewall) ruleSets(*resource.Ctx) (ruleSet, *ruleSet, error) {
	return f.saved, f.live, nil
}

func TestDefaultRouteInterface(t *testing.T) {
	const head = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"
	const v6 = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 "
	const reject = v6 + "00000000000000000000000000000000 ffffffff 00000001 00000000 00200200       lo\n"
	const eth2 = v6 + "fe800000000000000000000000000001 00000400 00000001 00000000 00000003     eth2\n"
	for _, tc := range []struct{ name, v4, v6, want string }{
		{"no tables", "", "", ""},
		{"one", head + "eth0\t00000000\t01D0B744\t0003\t0\t0\t100\t00000000\t0\t0\t0\neth0\t0000130A\t00000000\t0001\t0\t0\t100\t0000FFFF\t0\t0\t0\n", eth2, "eth0"},
		{"the lowest metric", head + "eth0\t00000000\t01D0B744\t0003\t0\t0\t200\t00000000\t0\t0\t0\neth1\t00000000\t01D0B744\t0003\t0\t0\t100\t00000000\t0\t0\t0\n", "", "eth1"},
		{"half of all addresses, as a VPN adds", head + "tun0\t00000000\t00000000\t0001\t0\t0\t0\t00000080\t0\t0\t0\n", "", ""},
		{"IPv6 only", head, reject + eth2, "eth2"},
		{"unreachable", head, reject, ""},
	} {
		proc := t.TempDir()
		if err := os.Mkdir(filepath.Join(proc, "net"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"route": tc.v4, "ipv6_route": tc.v6} {
			if text == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(proc, "net", name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := defaultRouteInterface(proc); got != tc.want || err != nil {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

// Where NetworkManager has a connection of its own on the interface, its zone
// is the one that comes back; else firewalld's saved one is.
func TestFirewalldSavedZone(t *testing.T) {
	for _, tc := range []struct {
		name, device, connection, saved, want string
	}{
		{"NetworkManager's", "100 (connected)\nabc", "work", "drop", "work"},
		{"NetworkManager's, the default", "100 (connected)\nabc", "", "drop", ""},
		{"only shown by NetworkManager", "100 (connected (externally))\nabc", "", "drop", "drop"},
		{"not managed by NetworkManager", "10 (unmanaged)", "", "drop", "drop"},
	} {
		fakeRunningFirewalld(t, map[string]string{
			"getZoneOfInterface s eth0": `s "` + tc.saved + `"`,
		})
		dir := t.TempDir()
		nmcli := "#!/bin/sh\ncase \"$*\" in\n*device\\ show\\ eth0) printf '%s\\n' '" + tc.device + "';;\n*connection\\ show\\ uuid\\ abc) echo '" + tc.connection + "';;\n*) exit 1;;\nesac\n"
		if err := os.WriteFile(filepath.Join(dir, "nmcli"), []byte(nmcli), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		f := &fwd{c: &resource.Ctx{Context: t.Context()}, running: true, zone: "public"}
		if got, err := f.savedZone("eth0"); got != tc.want || err != nil {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestSSHGuards(t *testing.T) {
	fakeSSHD(t)
	type rules = map[string]string
	both := rules{"tend": "46"}
	for _, tc := range []struct {
		name                       string
		saved, live                rules
		noTurnOn, noReload, noDrop bool
	}{
		{"the only rule", both, nil, false, false, true},
		{"the only rule, live too", both, both, false, false, true},
		{"another rule", rules{"tend": "46", "lan": "4"}, nil, false, false, false},
		{"the other rule is not live", rules{"tend": "46", "ssh": "46"}, both, false, false, true},
		{"the other rule is not saved", both, rules{"tend": "46", "ssh": "46"}, false, false, true},
		{"only a live rule", rules{}, rules{"ssh": "46"}, true, true, false},
		{"only a live rule beside a saved IPv6 one", rules{"lan": "6"}, rules{"ssh": "4"}, true, true, false},
		{"deleted by hand already, ssh is shut", rules{}, rules{}, true, false, false},
		{"the last IPv6 rule, no IPv4", rules{"tend": "6"}, nil, true, false, true},
		{"an IPv6 rule beside an IPv4 one", rules{"tend": "6", "lan": "4"}, nil, false, false, false},
		{"everything is let in", rules{"accept": "", "tend": "46"}, rules{"accept": "", "tend": "46"}, false, false, false},
		{"let in until the next reload", both, rules{"accept": ""}, false, false, true},
		{"everything is let in until the next reload", rules{}, rules{"accept": ""}, true, true, false},
	} {
		tool, c := fakeFirewall{saved: tc.saved, live: tc.live}, &resource.Ctx{Context: t.Context()}
		if err := turnOnGuard(c, tool, true); (err != nil) != tc.noTurnOn {
			t.Errorf("%s: turn on: %v", tc.name, err)
		}
		if err := reloadGuard(c, tool); (err != nil) != tc.noReload {
			t.Errorf("%s: reload: %v", tc.name, err)
		}
		if err := deleteGuard(c, tool, ufwRule(t, "20-30", "tcp", ""), "20-30/tcp"); (err != nil) != tc.noDrop {
			t.Errorf("%s: delete: %v", tc.name, err)
		}
		if err := deleteGuard(c, tool, ufwRule(t, "443", "tcp", ""), "443/tcp"); err != nil {
			t.Errorf("%s: delete another port: %v", tc.name, err)
		}
	}
}

// recordingFirewall is a firewall that lets no one in but by accept, and
// records what is done to it.
type recordingFirewall struct {
	firewallTool
	accept, ssh bool
	did         *[]string
}

func (recordingFirewall) name() string { return "ufw" }
func (f recordingFirewall) ruleSets(*resource.Ctx) (ruleSet, *ruleSet, error) {
	return ruleSet{accept: f.accept, lets: func(int, bool, []portRule) (bool, error) { return f.ssh, nil }}, nil, nil
}
func (f recordingFirewall) denyIncoming(*resource.Ctx) error {
	*f.did = append(*f.did, "deny")
	return nil
}
func (f recordingFirewall) turnOn(_ *resource.Ctx, enable, start bool) error {
	*f.did = append(*f.did, map[[2]bool]string{{true, true}: "enable and start", {true, false}: "enable", {false, true}: "start", {}: "nothing"}[[2]bool{enable, start}])
	return nil
}

// An update changes only what differs in current, where an ignored attribute
// shows its desired value.
func TestConvergeFirewall(t *testing.T) {
	fakeSSHD(t)
	for _, tc := range []struct {
		name        string
		current     firewallObserved
		accept, ssh bool
		want        string // what is done, or "refused"
	}{
		{"as it should be", firewallObserved{Enabled: true, Running: true, Incoming: "deny"}, false, false, ""},
		{"off", firewallObserved{Incoming: "deny"}, false, true, "enable and start"},
		{"off, allowing", firewallObserved{Incoming: "allow"}, true, true, "deny, enable and start"},
		{"stopped", firewallObserved{Enabled: true, Incoming: "deny"}, false, true, "start"},
		{"off at boot", firewallObserved{Running: true, Incoming: "deny"}, false, true, "enable"},
		{"on, allowing", firewallObserved{Enabled: true, Running: true, Incoming: "allow"}, true, true, "deny, nothing"},
		{"off, no rule for ssh", firewallObserved{Incoming: "deny"}, false, false, "refused"},
		{"on, allowing, no rule for ssh", firewallObserved{Enabled: true, Running: true, Incoming: "allow"}, true, false, "refused"},
		{"off, allowing and ignored, no rule for ssh", firewallObserved{Incoming: "deny"}, true, false, "enable and start"},
	} {
		var did []string
		c := &resource.Ctx{Context: t.Context()}
		err := convergeFirewall(c, recordingFirewall{accept: tc.accept, ssh: tc.ssh, did: &did}, tc.current)
		got := strings.Join(did, ", ")
		if err != nil {
			got = "refused"
		}
		if got != tc.want || err != nil && len(did) > 0 {
			t.Errorf("%s: %q, did %q, %v; want %q", tc.name, got, did, err, tc.want)
		}
		// Only a start loads all that is saved.
		if c.Started != strings.Contains(got, "start") {
			t.Errorf("%s: started %v", tc.name, c.Started)
		}
	}
}

func TestUfwSetEnabled(t *testing.T) {
	for in, want := range map[string]string{
		"# conf\n\nENABLED=no\n\nLOGLEVEL=low\n":     "# conf\n\nENABLED=yes\n\nLOGLEVEL=low\n",
		"ENABLED=\"no\"\nLOGLEVEL=low\nenabled=no\n": "ENABLED=yes\nLOGLEVEL=low\nENABLED=yes\n",
		"#ENABLED=no\nLOGLEVEL=low":                  "#ENABLED=no\nLOGLEVEL=low\nENABLED=yes\n",
		"":                                           "ENABLED=yes\n",
	} {
		got := string(ufwSetEnabled([]byte(in)))
		if got != want || ufwSettings(got)["enabled"] != "yes" {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// tupleFirewall is a firewall with ufw's rules, on or off.
type tupleFirewall struct {
	firewallTool
	on     bool
	tuples []string
}

func (tupleFirewall) name() string { return "ufw" }
func (f tupleFirewall) state(*resource.Ctx) (fwState, error) {
	return fwState{Enabled: f.on}, nil
}
func (f tupleFirewall) ruleSets(*resource.Ctx) (ruleSet, *ruleSet, error) {
	tuples := parseUfwTuples("### tuple ### " + strings.Join(f.tuples, "\n### tuple ### "))
	return ruleSet{lets: func(n int, v6 bool, without []portRule) (bool, error) {
		return !v6 && ufwLets(tuples, n, false, without), nil
	}}, nil, nil
}

// The plan refuses the removal that Delete would, of those that run before
// the config is applied, and no other.
func TestFirewallPortCheckRemovals(t *testing.T) {
	fakeSSHD(t)
	const (
		ssh  = "allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in"
		lan  = "allow tcp 22 0.0.0.0/0 any 10.0.0.0/8 in"
		low  = "allow tcp 20:30 0.0.0.0/0 any 0.0.0.0/0 in"
		web  = "allow tcp 443 0.0.0.0/0 any 0.0.0.0/0 in"
		hand = "allow tcp 22 0.0.0.0/0 any 192.0.2.7 in"
	)
	for _, tc := range []struct {
		name   string
		off    bool
		tuples []string
		// removed are the ports removed, "port" or "port source"; one with
		// a "+" at the end is a replaced one's, removed last.
		removed []string
		refused string // the one refused, "" for none
	}{
		{name: "the last one", tuples: []string{ssh, web}, removed: []string{"443", "22"}, refused: "22"},
		{name: "another port", tuples: []string{ssh, web}, removed: []string{"443"}},
		{name: "one of two", tuples: []string{ssh, lan}, removed: []string{"22"}},
		{name: "both", tuples: []string{ssh, lan}, removed: []string{"22", "22 10.0.0.0/8"}, refused: "22 10.0.0.0/8"},
		{name: "both, in the other order", tuples: []string{ssh, lan}, removed: []string{"22 10.0.0.0/8", "22"}, refused: "22"},
		{name: "all three", tuples: []string{ssh, low, lan}, removed: []string{"22", "20-30", "22 10.0.0.0/8"}, refused: "22 10.0.0.0/8"},
		{name: "the refused one stays", tuples: []string{ssh, web}, removed: []string{"22", "20-30"}, refused: "22"},
		{name: "one made by hand is left", tuples: []string{ssh, lan, hand}, removed: []string{"22", "22 10.0.0.0/8"}},
		{name: "the firewall is off", off: true, tuples: []string{ssh}, removed: []string{"22"}},
		{name: "gone from the host already", tuples: []string{web}, removed: []string{"22"}},
		{name: "a replaced one", tuples: []string{ssh}, removed: []string{"22+"}},
		{name: "a replaced one does not count as gone", tuples: []string{ssh, lan}, removed: []string{"22 10.0.0.0/8", "22+"}},
	} {
		c := &resource.Ctx{Context: t.Context(), RemovedLast: map[string]bool{}}
		var specs []*FirewallPortSpec
		for _, r := range tc.removed {
			r, last := strings.CutSuffix(r, "+")
			port, source, _ := strings.Cut(r, " ")
			s := &FirewallPortSpec{Port: port, Source: source}
			if err := s.Normalize(); err != nil {
				t.Fatal(err)
			}
			specs = append(specs, s)
			c.RemovedLast["firewall_port "+firewallPortImpl{}.ID(s)] = last
		}
		checks, err := checkPortRemovals(c, tupleFirewall{on: !tc.off, tuples: tc.tuples}, specs)
		if err != nil || len(checks) != len(specs) {
			t.Fatalf("%s: %d checks, %v", tc.name, len(checks), err)
		}
		for i, r := range tc.removed {
			if got := checks[i].Problem; (got != "") != (r == tc.refused) || got != "" && !strings.Contains(got, "no other rule allows port 22, where sshd listens. Turn ufw off first") {
				t.Errorf("%s: %s: problem %q", tc.name, r, got)
			}
		}
	}
}
