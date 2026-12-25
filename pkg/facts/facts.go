// Package facts gathers what configs may know about a host.
package facts

import (
	"bufio"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/nss"
)

// OS identifies the system: a Linux distribution, from /etc/os-release, or
// macOS, from its SystemVersion.plist.
type OS struct {
	ID        string `json:"id" doc:"Distribution, such as \"ubuntu\" or \"fedora\"; \"macos\" on a Mac."`
	VersionID string `json:"version_id" doc:"Release, such as \"24.04\"; on a Mac the version of macOS, such as \"27.3.1\"."`
	Codename  string `json:"codename" doc:"Release codename, such as \"noble\". Empty on the RHEL family and on macOS."`
	Family    string `json:"family" doc:"\"debian\" for Debian and its derivatives, such as Ubuntu; \"rhel\" for Fedora, RHEL and its rebuilds; \"macos\" for macOS; empty for others."`
}

// Facts describes a host. In configs it is the read-only `host` object. The
// doc tags are its documentation.
type Facts struct {
	OS       OS     `json:"os"`
	Arch     string `json:"arch" doc:"CPU architecture, by Go's name: \"amd64\" or \"arm64\"."`
	Hostname string `json:"hostname" doc:"The host's name."`
	User     string `json:"user" doc:"The login user: the user tend connects as, or the user who ran sudo for a local run."`
	Group    string `json:"group" doc:"The login user's primary group: \"staff\" on a Mac, on most Linux hosts a group of the user's own name."`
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
	if f.Group, err = groupName(u.Gid); err != nil {
		return f, err
	}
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

// groupName is the name of the group gid, or gid itself when it has none, as
// in a container that runs as a number.
func groupName(gid string) (string, error) {
	id, err := strconv.Atoi(gid)
	if err != nil {
		return "", fmt.Errorf("the login user's group: %w", err)
	}
	g, err := nss.LookupGroupID(id)
	if errors.As(err, new(user.UnknownGroupIdError)) {
		return gid, nil
	}
	if err != nil {
		return "", fmt.Errorf("the login user's group: %w", err)
	}
	return g.Name, nil
}

// ReadOS identifies the system of the host it runs on.
func ReadOS() (OS, error) {
	if runtime.GOOS == "darwin" {
		return readSystemVersion("/System/Library/CoreServices/SystemVersion.plist")
	}
	return readOSRelease("/etc/os-release")
}

// macOS is the ID and the family of macOS.
const macOS = "macos"

// readSystemVersion reads the version of macOS from its SystemVersion.plist,
// a property list whose top is a dictionary: a <key>, then its value.
func readSystemVersion(path string) (OS, error) {
	fh, err := os.Open(path)
	if err != nil {
		return OS{}, fmt.Errorf("read the version of macOS: %w", err)
	}
	defer fh.Close()
	o := OS{ID: macOS, Family: macOS}
	dec, key, in := xml.NewDecoder(fh), "", ""
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return OS{}, fmt.Errorf("read the version of macOS: %s: %w", path, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			in = t.Name.Local
		case xml.EndElement:
			in = ""
		case xml.CharData:
			switch {
			case in == "key":
				key = string(t)
			case in == "string" && key == "ProductVersion":
				o.VersionID = string(t)
			}
		}
	}
	if o.VersionID == "" {
		return OS{}, fmt.Errorf("read the version of macOS: %s has no ProductVersion", path)
	}
	return o, nil
}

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
