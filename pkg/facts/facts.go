// Package facts gathers what configs may know about a host.
package facts

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/user"
	"runtime"
	"strings"
)

// OS identifies the distribution, from /etc/os-release.
type OS struct {
	ID        string `json:"id" doc:"Distribution, such as \"ubuntu\"."`
	VersionID string `json:"version_id" doc:"Release, such as \"24.04\"."`
	Codename  string `json:"codename" doc:"Release codename, such as \"noble\"."`
}

// Facts describes a host. In configs it is the read-only `host` object. The
// doc tags are its documentation in docs/reference.md.
type Facts struct {
	OS       OS     `json:"os"`
	Arch     string `json:"arch" doc:"CPU architecture, by Go's name: \"amd64\" or \"arm64\"."`
	Hostname string `json:"hostname" doc:"The host's name."`
	User     string `json:"user" doc:"The login user: the user tend connects as, or the user who ran sudo for a local run."`
	Home     string `json:"home" doc:"The login user's home directory."`
	// Interfaces holds each network interface that has an address, by name:
	// host.interfaces["tailscale0"].ipv4[0].
	Interfaces map[string]Interface `json:"interfaces"`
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
	if f.OS, err = readOSRelease("/etc/os-release"); err != nil {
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
	return f, nil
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

func readOSRelease(path string) (OS, error) {
	fh, err := os.Open(path)
	if err != nil {
		return OS{}, fmt.Errorf("read os-release: %w", err)
	}
	defer fh.Close()
	var o OS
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
		}
	}
	return o, sc.Err()
}
