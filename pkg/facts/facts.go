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

	"github.com/pimlicolabs/tendctl/pkg/nss"
)

// OS identifies the distribution, from /etc/os-release.
type OS struct {
	ID        string `json:"id" doc:"Distribution, such as \"ubuntu\" or \"fedora\"."`
	VersionID string `json:"version_id" doc:"Release, such as \"24.04\"."`
	Codename  string `json:"codename" doc:"Release codename, such as \"noble\". Empty on the RHEL family."`
	Family    string `json:"family" doc:"\"debian\" for Debian and its derivatives, such as Ubuntu; \"rhel\" for Fedora, RHEL and its rebuilds; empty for others."`
}

// Facts describes a host. In configs it is the read-only `host` object. The
// doc tags are its documentation.
type Facts struct {
	OS       OS     `json:"os"`
	Arch     string `json:"arch" doc:"CPU architecture, by Go's name: \"amd64\" or \"arm64\"."`
	Hostname string `json:"hostname" doc:"The host's name."`
	User     string `json:"user" doc:"The login user: the user tend connects as, or the user who ran sudo for a local run."`
	Home     string `json:"home" doc:"The login user's home directory."`
	// Interfaces holds each network interface that has an address, by name:
	// host.interfaces["tailscale0"].ipv4[0].
	Interfaces map[string]Interface `json:"interfaces"`
	SELinux    string               `json:"selinux" doc:"The running kernel's SELinux state: \"enforcing\", \"permissive\" or \"disabled\"."`
}

// Interface is a network interface's addresses, without prefix lengths.
type Interface struct {
	IPv4 []string `json:"ipv4" doc:"The interface's IPv4 addresses, without prefix lengths. Interfaces without any address are not listed."`
	IPv6 []string `json:"ipv6" doc:"The interface's IPv6 addresses, without prefix lengths."`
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
		return nss.Lookup(name)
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
