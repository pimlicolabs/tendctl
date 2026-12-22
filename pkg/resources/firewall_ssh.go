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

// turnOnGuard fails when turning the firewall on, with incoming
// connections denied, would refuse new ssh connections: sshd listens on a
// port no saved rule allows.
func turnOnGuard(c *resource.Ctx, tool firewallTool) error {
	ports, err := sshPorts(procRoot)
	if err != nil || len(ports) == 0 {
		return err
	}
	n, err := tool.sshBlocked(c, ports, nil)
	if err != nil || n == 0 {
		return err
	}
	return fmt.Errorf("sshd listens on port %d, which no firewall rule allows: turning on %s would refuse new ssh connections. Add a firewall_port for %d to this firewall's depends_on", n, tool.name(), n)
}

// deleteGuard fails when a firewall_port's removal would refuse new ssh
// connections: its rule covers a port sshd listens on, the firewall is on
// (now or at boot) with incoming connections denied, and no saved rule
// allows the port once the removal has deleted what tend added and put
// back what it replaced.
func deleteGuard(c *resource.Ctx, tool firewallTool, del portRemoval, id string) error {
	r := del.rule
	if r.Proto != "tcp" || !r.v4() {
		return nil
	}
	ports, err := sshPorts(procRoot)
	if err != nil {
		return err
	}
	ports = slices.DeleteFunc(ports, func(n int) bool { return !portCovers(r.Port, n) })
	if len(ports) == 0 {
		return nil
	}
	st, err := tool.state(c)
	if err != nil {
		return err
	}
	if !st.Running && !st.Enabled || incomingOf(st.Incoming) == "allow" {
		return nil
	}
	n, err := tool.sshBlocked(c, ports, &del)
	if err != nil || n == 0 {
		return err
	}
	return fmt.Errorf("deleting %s would make %s refuse new ssh connections: no other rule allows port %d, where sshd listens", id, tool.name(), n)
}

// sshPorts lists the TCP ports sshd listens on, other than on loopback
// addresses, from proc's sockets: listening sockets in net/tcp and
// net/tcp6 that a process named sshd holds. A socket systemd holds for
// ssh.socket, before sshd runs, is not sshd's.
func sshPorts(proc string) ([]int, error) {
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
