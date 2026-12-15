// Package facts gathers what configs may know about a host.
package facts

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"strings"
)

// OS identifies the distribution, from /etc/os-release.
type OS struct {
	ID        string `json:"id"`         // "ubuntu"
	VersionID string `json:"version_id"` // "24.04"
	Codename  string `json:"codename"`   // "noble"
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
	return f, nil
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
