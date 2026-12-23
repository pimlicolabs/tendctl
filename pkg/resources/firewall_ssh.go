package resources

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// procRoot is where the guard reads sockets and processes. Unit tests
// point it at a fake.
var procRoot = "/proc"

// ruleSet is what one set of the firewall's rules, the saved ones or those
// in force, lets in.
type ruleSet struct {
	// accept: connections no rule names are let in.
	accept bool
	// lets reports whether a rule lets new TCP connections from somewhere
	// reach port n, over IPv4 or IPv6, once the rest is denied; the rules in
	// without do not count.
	lets func(n int, v6 bool, without []portRule) (bool, error)
	// other is set when connections on the interface with the default route,
	// where ssh is taken to come in, are judged by other rules than these.
	other *otherZone
}

// otherZone is the firewalld zone of an interface that is not in the
// default one, dflt, where tend's rules and incoming policy go.
type otherZone struct {
	ruleSet
	iface, zone, dflt string
}

// judge is the set that judges connections on the interface with the
// default route.
func (s ruleSet) judge() ruleSet {
	if s.other != nil {
		return s.other.ruleSet
	}
	return s
}

// refuses says that the zone shuts ssh out on port n.
func (z *otherZone) refuses(n int) string {
	return fmt.Sprintf("%s is in firewalld's zone %s, which does not allow port %d, where sshd listens", z.iface, z.zone, n)
}

// loadRefusal is why the saved settings, which have this zone, are not
// loaded into a running firewalld.
func (z *otherZone) loadRefusal(n int) error {
	return fmt.Errorf("by firewalld's saved settings, %s: loading them would refuse new ssh connections. %s", z.refuses(n), z.remedy(n))
}

// remedy says how to let ssh in there.
func (z *otherZone) remedy(n int) string {
	return fmt.Sprintf("A firewall_port goes to the default zone, %s: move %s there, or allow port %d in %s", z.dflt, z.iface, n, z.zone)
}

// reach is whether new ssh connections get in, by address family.
type reach struct{ v4, v6 bool }

// reach reports how port n is reached while the set is in force.
func (s ruleSet) reach(n int, without []portRule) (r reach, err error) {
	if s.accept {
		return reach{true, true}, nil
	}
	if r.v4, err = s.lets(n, false, without); err != nil {
		return r, err
	}
	r.v6, err = s.lets(n, true, without)
	return r, err
}

// shutBy reports whether a change to after shuts ssh out: IPv4 no longer
// gets in, or IPv6, when IPv4 does not either.
func (r reach) shutBy(after reach) bool {
	return !after.v4 && (r.v4 || r.v6 && !after.v6)
}

// turnOnGuard fails when turning the firewall on would refuse new ssh
// connections: sshd listens on a port no saved rule allows over IPv4, and
// incoming connections are denied, or will be (deny); or the zone of the
// interface with the default route, which tend does not change, refuses it.
// While firewalld runs, that zone counts only where its saved settings, which
// the change or the next start loads, take from ssh what those in force give:
// a zone that refuses ssh already is not where it comes in.
func turnOnGuard(c *resource.Ctx, tool firewallTool, deny bool) error {
	ports, err := sshPorts(c)
	if err != nil || len(ports) == 0 {
		return err
	}
	saved, live, err := tool.ruleSets(c)
	if err != nil {
		return err
	}
	for _, n := range ports {
		if z := saved.other; z != nil && live != nil {
			shut, err := shutByReload(live.judge(), z.ruleSet, n)
			if err != nil {
				return err
			}
			if shut {
				return z.loadRefusal(n)
			}
		} else if z != nil {
			r, err := z.reach(n, nil)
			if err != nil {
				return err
			}
			if !r.v4 {
				return fmt.Errorf("%s: turning on %s would refuse new ssh connections. %s", z.refuses(n), tool.name(), z.remedy(n))
			}
		}
		if saved.accept && !deny {
			continue
		}
		ok, err := saved.lets(n, false, nil)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("sshd listens on port %d, which no firewall rule allows, or one refuses first: turning on %s would refuse new ssh connections. Add a firewall_port for %d to this firewall's depends_on, or delete the rule that refuses it", n, tool.name(), n)
		}
	}
	return nil
}

// reloadGuard fails when reloading the saved rules would refuse new ssh
// connections that only the rules in force let in: in the rules tend
// manages, and in those of the interface with the default route, which can
// be another zone's, and another one's once reloaded.
func reloadGuard(c *resource.Ctx, tool firewallTool) error {
	ports, err := sshPorts(c)
	if err != nil || len(ports) == 0 {
		return err
	}
	saved, live, err := tool.ruleSets(c)
	if err != nil || live == nil {
		return err
	}
	for _, n := range ports {
		shut, err := shutByReload(*live, saved, n)
		if err != nil {
			return err
		}
		if !shut && (live.other != nil || saved.other != nil) {
			if shut, err = shutByReload(live.judge(), saved.judge(), n); err != nil {
				return err
			}
			if z := saved.other; shut && z != nil {
				return z.loadRefusal(n)
			}
		}
		if shut {
			return fmt.Errorf("reloading %s would refuse new ssh connections: no saved rule allows port %d, where sshd listens. Add a firewall_port for %d to this firewall's depends_on", tool.name(), n, n)
		}
	}
	return nil
}

// shutByReload reports whether new ssh connections reach port n by live, and
// no longer by saved.
func shutByReload(live, saved ruleSet, n int) (bool, error) {
	now, err := live.reach(n, nil)
	if err != nil {
		return false, err
	}
	after, err := saved.reach(n, nil)
	return now.shutBy(after), err
}

// deleteGuard fails when a firewall_port's removal would refuse new ssh
// connections. The plan checked that too (CheckRemovals); the host can have
// changed since.
func deleteGuard(c *resource.Ctx, tool firewallTool, r portRule, id string) error {
	sets, ports, err := sshRules(c, tool, r)
	if err != nil {
		return err
	}
	n, err := lastForSSH(sets, ports, nil, r)
	if err != nil || n == 0 {
		return err
	}
	return errors.New(lastRuleRefusal(tool, id, n) + ". " + keepLastRule(tool))
}

// lastRuleRefusal says that the firewall_port id is the last rule for ssh.
func lastRuleRefusal(tool firewallTool, id string, n int) string {
	return fmt.Sprintf("deleting %s would make %s refuse new ssh connections: no other rule allows port %d, where sshd listens", id, tool.name(), n)
}

// keepLastRule says how a config can leave the last rule for ssh.
func keepLastRule(tool firewallTool) string {
	return fmt.Sprintf("Turn %s off first, or keep the rule with on_remove = \"forget\"", tool.name())
}

// sshRules reads what the removal of rules must not take from ssh: the sets
// of rules to look at, the saved ones and those in force, and the ports sshd
// listens on that rules cover. There are none while the firewall is off, now
// and at boot.
func sshRules(c *resource.Ctx, tool firewallTool, rules ...portRule) ([]ruleSet, []int, error) {
	ports, err := sshPorts(c)
	if err != nil {
		return nil, nil, err
	}
	ports = slices.DeleteFunc(ports, func(n int) bool {
		return !slices.ContainsFunc(rules, func(r portRule) bool { return r.Proto == "tcp" && portCovers(r.Port, n) })
	})
	if len(ports) == 0 {
		return nil, nil, nil
	}
	st, err := tool.state(c)
	if err != nil || !st.Running && !st.Enabled {
		return nil, nil, err
	}
	saved, live, err := tool.ruleSets(c)
	if err != nil {
		return nil, nil, err
	}
	sets := []ruleSet{saved}
	if live != nil {
		sets = append(sets, *live)
	}
	return sets, ports, nil
}

// lastForSSH returns the port of ports that new ssh connections no longer
// reach, in one of sets, once r is deleted after those in gone, or 0.
func lastForSSH(sets []ruleSet, ports []int, gone []portRule, r portRule) (int, error) {
	for _, set := range sets {
		for _, n := range ports {
			now, err := set.reach(n, gone)
			if err != nil {
				return 0, err
			}
			after, err := set.reach(n, append(slices.Clone(gone), r))
			if err != nil {
				return 0, err
			}
			if now.shutBy(after) {
				return n, nil
			}
		}
	}
	return 0, nil
}

// defaultRouteInterface is the interface of the IPv4 default route with the
// lowest metric, else of the IPv6 one, from proc's main routing tables; ""
// without a default route.
func defaultRouteInterface(proc string) (string, error) {
	const up, reject = 0x1, 0x200 // RTF_UP, RTF_REJECT
	for _, t := range []struct {
		name string
		// route returns the interface, flags and metric of a default route.
		route func(f []string) (iface, flags, metric string, base int, ok bool)
	}{
		// Iface Destination Gateway Flags RefCnt Use Metric Mask MTU ...
		{"net/route", func(f []string) (string, string, string, int, bool) {
			if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
				return "", "", "", 0, false
			}
			return f[0], f[3], f[6], 10, true
		}},
		// destination prefix source prefix next-hop metric refs uses flags iface
		{"net/ipv6_route", func(f []string) (string, string, string, int, bool) {
			if len(f) < 10 || strings.Trim(f[0], "0") != "" || f[1] != "00" {
				return "", "", "", 0, false
			}
			return f[9], f[8], f[5], 16, true
		}},
	} {
		b, err := os.ReadFile(filepath.Join(proc, t.name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		found, lowest := "", uint64(0)
		for _, line := range strings.Split(string(b), "\n") {
			iface, flags, metric, base, ok := t.route(strings.Fields(line))
			if !ok {
				continue
			}
			fl, err := strconv.ParseUint(flags, 16, 32)
			if err != nil {
				return "", fmt.Errorf("%s: %w", t.name, err)
			}
			m, err := strconv.ParseUint(metric, base, 32)
			if err != nil {
				return "", fmt.Errorf("%s: %w", t.name, err)
			}
			if fl&up == 0 || fl&reject != 0 {
				continue
			}
			if found == "" || m < lowest {
				found, lowest = iface, m
			}
		}
		if found != "" {
			return found, nil
		}
	}
	return "", nil
}

// sshPorts lists the TCP ports ssh is served on, other than on loopback
// addresses: those sshd listens on, and those systemd does for it.
func sshPorts(c *resource.Ctx) ([]int, error) {
	ports, err := sshdPorts(procRoot)
	if err != nil || !systemdBooted() {
		return ports, err
	}
	out, err := c.Exec("systemctl", "show", "--property=ActiveState,Listen", "ssh.socket", "sshd.socket")
	if err != nil {
		return nil, err
	}
	ports = append(ports, socketPorts(out)...)
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

// socketPorts reads the ports the active units listen on from systemctl
// show of socket units: one block of properties for each, with a line
// "Listen=[::]:22 (Stream)" for each address. Loopback ones are left out.
func socketPorts(show string) []int {
	var ports []int
	for _, unit := range strings.Split(show, "\n\n") {
		lines := strings.Split(unit, "\n")
		if !slices.Contains(lines, "ActiveState=active") {
			continue
		}
		for _, l := range lines {
			addr, ok := strings.CutPrefix(l, "Listen=")
			if !ok {
				continue
			}
			addr, ok = strings.CutSuffix(addr, " (Stream)")
			a, err := netip.ParseAddrPort(addr)
			if ok && err == nil && !a.Addr().Unmap().IsLoopback() {
				ports = append(ports, int(a.Port()))
			}
		}
	}
	return ports
}

// sshdPorts lists the TCP ports sshd listens on, other than on loopback
// addresses, from proc's sockets: listening sockets in net/tcp and
// net/tcp6 that a process named sshd holds.
func sshdPorts(proc string) ([]int, error) {
	listening := map[string]int{}
	for _, name := range []string{"net/tcp", "net/tcp6"} {
		b, err := os.ReadFile(filepath.Join(proc, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for inode, port := range procListeners(string(b)) {
			listening[inode] = port
		}
	}
	if len(listening) == 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, err
	}
	var ports []int
	for _, e := range entries {
		if !digits(e.Name()) {
			continue
		}
		dir := filepath.Join(proc, e.Name())
		// A process may end while it is read: skip it.
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "sshd" {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(dir, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
			inode, ok := strings.CutPrefix(link, "socket:[")
			if err != nil || !ok {
				continue
			}
			if port, ok := listening[strings.TrimSuffix(inode, "]")]; ok && !slices.Contains(ports, port) {
				ports = append(ports, port)
			}
		}
	}
	slices.Sort(ports)
	return ports, nil
}

// procListeners maps the inodes of the listening sockets in a net/tcp or
// net/tcp6 table to their ports, leaving out loopback addresses.
func procListeners(table string) map[string]int {
	out := map[string]int{}
	for _, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 || f[3] != "0A" {
			continue
		}
		addrHex, portHex, ok := strings.Cut(f[1], ":")
		if !ok {
			continue
		}
		addr, ok := procAddr(addrHex)
		port, err := strconv.ParseUint(portHex, 16, 16)
		if !ok || err != nil || addr.Unmap().IsLoopback() {
			continue
		}
		out[f[9]] = int(port)
	}
	return out
}

// procAddr decodes an address of /proc/net/tcp or tcp6: 32-bit words in
// hex, each printed from its bytes in the host's byte order.
func procAddr(h string) (netip.Addr, bool) {
	if len(h) != 8 && len(h) != 32 {
		return netip.Addr{}, false
	}
	b := make([]byte, len(h)/2)
	for i := 0; i < len(h); i += 8 {
		w, err := strconv.ParseUint(h[i:i+8], 16, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		binary.NativeEndian.PutUint32(b[i/2:], uint32(w))
	}
	return netip.AddrFromSlice(b)
}
