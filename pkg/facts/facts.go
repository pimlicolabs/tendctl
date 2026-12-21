// Package facts gathers what configs may know about a host.
package facts

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/user"
	"runtime"
	"strings"
)

// OS identifies the distribution, from /etc/os-release.
type OS struct {
	ID        string `json:"id"`         // "ubuntu"
	VersionID string `json:"version_id"` // "24.04"
	Codename  string `json:"codename"`   // "noble"; empty on the RHEL family
	// Family is "debian" for Debian and its derivatives, such as Ubuntu,
	// "rhel" for Fedora, RHEL and its rebuilds, and empty for others.
	Family string `json:"family"`
}

// Facts describes a host. In configs it is the read-only `host` object.
type Facts struct {
	OS       OS     `json:"os"`
	Arch     string `json:"arch"` // Go's name: "amd64", "arm64"
	Hostname string `json:"hostname"`
	// User and Home are the login user: the user tend connects as, or the
	// user who ran sudo for a local run.
	User string `json:"user"`
	Home string `json:"home"`
	// Interfaces holds the addresses of each network interface that has
	// any, by name: host.interfaces["tailscale0"].ipv4[0].
	Interfaces map[string]Interface `json:"interfaces"`
	// SELinux is the running kernel's SELinux state: "enforcing",
	// "permissive" or "disabled", from /sys/fs/selinux/enforce (1, 0, missing).
	SELinux string `json:"selinux"`
}

// Interface is a network interface's addresses, without prefix lengths.
type Interface struct {
	IPv4 []string `json:"ipv4"`
	IPv6 []string `json:"ipv6"`
}

// Gather reads the facts of the host it runs on.
func Gather() (Facts, error) {
	var f Facts
	var err error
	f.Arch = runtime.GOARCH
	if f.Hostname, err = os.Hostname(); err != nil {
		return f, fmt.Errorf("hostname: %w", err)
	}
	if f.OS, err = ReadOS(); err != nil {
		return f, err
	}
	u, err := loginUser()
	if err != nil {
		return f, err
	}
	f.User, f.Home = u.Username, u.HomeDir
	if f.Interfaces, err = interfaces(); err != nil {
		return f, err
	}
	if f.SELinux, err = readSELinux("/sys/fs/selinux/enforce"); err != nil {
		return f, err
	}
	return f, nil
}

// readSELinux reads SELinux's state from its enforce file: "1" is
// enforcing, "0" permissive, and no file (no selinuxfs, as with SELinux
// disabled or another LSM) disabled.
func readSELinux(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "disabled", nil
	}
	if err != nil {
		return "", fmt.Errorf("selinux: %w", err)
	}
	switch strings.TrimSpace(string(b)) {
	case "1":
		return "enforcing", nil
	case "0":
		return "permissive", nil
	}
	return "", fmt.Errorf("selinux: unexpected %q in %s", b, path)
}

func interfaces() (map[string]Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("network interfaces: %w", err)
	}
	out := map[string]Interface{}
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			return nil, fmt.Errorf("addresses of %s: %w", ifc.Name, err)
		}
		i := Interface{IPv4: []string{}, IPv6: []string{}}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if v4 := ipnet.IP.To4(); v4 != nil {
				i.IPv4 = append(i.IPv4, v4.String())
			} else {
				i.IPv6 = append(i.IPv6, ipnet.IP.String())
			}
		}
		if len(i.IPv4)+len(i.IPv6) > 0 {
			out[ifc.Name] = i
		}
	}
	return out, nil
}

func loginUser() (*user.User, error) {
	if name := os.Getenv("SUDO_USER"); name != "" {
		return user.Lookup(name)
	}
	return user.Current()
}

// ReadOS identifies the distribution of the host it runs on.
func ReadOS() (OS, error) { return readOSRelease("/etc/os-release") }

func readOSRelease(path string) (OS, error) {
	fh, err := os.Open(path)
	if err != nil {
		return OS{}, fmt.Errorf("read os-release: %w", err)
	}
	defer fh.Close()
	var o OS
	var like string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			o.ID = v
		case "VERSION_ID":
			o.VersionID = v
		case "VERSION_CODENAME":
			o.Codename = v
		case "ID_LIKE":
			like = v
		}
	}
	o.Family = family(o.ID, like)
	return o, sc.Err()
}

// family derives the distribution family from os-release's ID and ID_LIKE.
// Fedora has no ID_LIKE; its derivatives name it, or rhel, in theirs.
func family(id, like string) string {
	for _, name := range append([]string{id}, strings.Fields(like)...) {
		switch name {
		case "debian", "ubuntu":
			return "debian"
		case "rhel", "fedora", "centos":
			return "rhel"
		}
	}
	return ""
}
