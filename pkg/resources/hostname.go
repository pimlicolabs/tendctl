package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"regexp"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// HostnameSpec is the host's name.
type HostnameSpec struct {
	Name string `hcl:"name" json:"name" doc:"The name, such as \"web1\" or \"web1.example.com\": labels of letters, digits and \"-\", separated by dots, at most 63 characters a label and 64 in all."`
}

func (s *HostnameSpec) Normalize() error { return checkHostname(s.Name) }

// hostnameLabel is one label of a name: letters, digits and "-", which
// neither starts nor ends it.
var hostnameLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

// checkHostname accepts the names every supported systemd takes as a static
// hostname: systemd 239 also takes "_" and a label's leading or trailing
// "-", which 249 and later refuse. 64 characters is HOST_NAME_MAX, the
// kernel's limit. Case is kept, as hostnamed and the kernel keep it.
func checkHostname(name string) error {
	bad := fmt.Errorf(`name %q must be a hostname: labels of letters, digits and "-" (not first or last), separated by dots, at most 63 characters a label and 64 in all`, name)
	if name == "" || len(name) > 64 {
		return bad
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) > 63 || !hostnameLabel.MatchString(label) {
			return bad
		}
	}
	if strings.Trim(name, "0123456789.") == "" {
		return fmt.Errorf("name %q reads as an address", name)
	}
	// systemd 239 never makes a static localhost name the running one.
	if isLocalhost(name) {
		return fmt.Errorf("name %q is a name for localhost", name)
	}
	return nil
}

// isLocalhost reports whether name is one of systemd's names for localhost
// (is_localhost), case-insensitively: localhost, localhost.localdomain, or
// a name ending in .localhost or .localhost.localdomain.
func isLocalhost(name string) bool {
	lower := strings.ToLower(name)
	return lower == "localhost" || lower == "localhost.localdomain" ||
		strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".localhost.localdomain")
}

type hostnameObserved struct {
	// Name is the running name: the kernel's, as uname -n prints it.
	Name string `json:"name"`
	// Static is the name in /etc/hostname as the host's systemd reads it,
	// which the host boots with; empty when there is none.
	Static string `json:"static"`
}

type hostnameImpl struct{}

// Hostname manages the host's name.
var Hostname = resource.Define[HostnameSpec, hostnameObserved, struct{}]("hostname",
	"The host's name, set through systemd-hostnamed: the static name in /etc/hostname, which the host boots with, and the running name. When ignore_changes keeps one of the two, tend writes the other directly, without systemd-hostnamed. One per host. /etc/hosts is left alone: where nothing else resolves the name (Debian without systemd-resolved), map it to 127.0.1.1 with a hosts_entry. Removing it leaves the name as it is.",
	false, hostnameImpl{})

// NeedsSystemd: systemd-hostnamed sets the names.
func (hostnameImpl) NeedsSystemd() {}

// The files the names are read from. Unit tests point them elsewhere.
var (
	etcHostname    = "/etc/hostname"
	kernelHostname = "/proc/sys/kernel/hostname"
	// etcHostnameMeta is what hostnamed gives the file.
	etcHostnameMeta = meta{Owner: "root", Group: "root", Mode: "0644"}
)

// Setting: every host has a name.
func (hostnameImpl) Setting(*resource.Ctx, *HostnameSpec) bool { return true }

// ID is the type's name: a host has one name, and the plan refuses a second
// resource with the same ID. A changed name is then an update, never a replace.
func (hostnameImpl) ID(*HostnameSpec) string { return "hostname" }

// OwnedFiles keeps /etc/hostname from a purging directory.
func (hostnameImpl) OwnedFiles(*resource.Ctx, *HostnameSpec) ([]string, error) {
	return []string{etcHostname}, nil
}

// readHostname reads both names from their files, not through hostnamed:
// systemd 239's caches them and would hide a change made by hand.
func readHostname(c *resource.Ctx) (hostnameObserved, error) {
	var o hostnameObserved
	b, err := os.ReadFile(kernelHostname)
	if err != nil {
		return o, err
	}
	o.Name = strings.TrimSuffix(string(b), "\n")
	b, err = os.ReadFile(etcHostname)
	switch {
	case errors.Is(err, fs.ErrNotExist), err == nil && len(b) == 0:
		return o, nil
	case err != nil:
		return o, err
	}
	v, err := systemdVersion(c)
	if err != nil {
		return o, err
	}
	if line := etcHostnameLine(string(b), v); line != "" {
		o.Static = cleanHostname(line, v)
	}
	return o, nil
}

// etcHostnameLine returns the line of /etc/hostname systemd version v reads
// the name from: the first that, stripped of spaces, tabs, "\r" and "\n"
// (strstrip), is neither empty nor a comment. "" when there is none: the
// host has no static name. A line ends at "\n" or "\0", and from 240 on at
// "\r" too (read_line); line ends in a row only make empty lines, which
// are skipped.
func etcHostnameLine(content string, v int) string {
	ends := "\n\x00"
	if v >= 240 {
		ends += "\r"
	}
	lines := strings.FieldsFunc(content, func(r rune) bool { return strings.ContainsRune(ends, r) })
	for _, line := range lines {
		line = strings.Trim(line, " \t\r\n")
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return ""
}

// cleanHostname returns the static name systemd version v reads from line,
// as read_etc_hostname does: hostname_cleanup, then hostname_is_valid, ""
// when that fails (no static name). hostnamed compares a requested name with
// this one and writes nothing when they match, so tend must read the file
// the same way.
//
// Every version drops leading and doubled dots, a trailing dot and
// characters other than letters, digits, "-" and those below, and keeps at
// most 64 characters. Then:
//   - 239 keeps "_" and every "-", and cuts the line to 64 characters
//     before it drops any.
//   - 240 and later drop "_", a "-" that starts a label, a "." after a "-",
//     and one trailing "-"; a name still ending in "-" is not valid.
//   - 258 and later keep "?" (a template), 262 and later "$" too, and drop
//     every trailing "-".
func cleanHostname(line string, v int) string {
	alnum := func(ch byte) bool {
		return 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || '0' <= ch && ch <= '9'
	}
	var name []byte
	if v < 240 {
		if len(line) > 64 {
			line = line[:64]
		}
		dot := true
		for i := range len(line) {
			switch ch := line[i]; {
			case ch == '.':
				if !dot {
					name, dot = append(name, ch), true
				}
			case alnum(ch) || ch == '-' || ch == '_':
				name, dot = append(name, ch), false
			}
		}
		if dot && len(name) > 0 {
			name = name[:len(name)-1]
		}
		return string(name)
	}
	dot, hyphen := true, true
	for i := 0; i < len(line) && len(name) < 64; i++ {
		switch ch := line[i]; {
		case ch == '.':
			if !dot && !hyphen {
				name, dot, hyphen = append(name, ch), true, false
			}
		case ch == '-':
			if !dot {
				name, dot, hyphen = append(name, ch), false, true
			}
		case alnum(ch) || ch == '?' && v >= 258 || ch == '$' && v >= 262:
			name, dot, hyphen = append(name, ch), false, false
		}
	}
	for len(name) > 0 && (name[len(name)-1] == '-' || name[len(name)-1] == '.') {
		name = name[:len(name)-1]
		if v < 262 {
			break
		}
	}
	if len(name) > 0 && name[len(name)-1] == '-' {
		return ""
	}
	return string(name)
}

// systemdVersion returns the version of the host's systemd, which decides
// how /etc/hostname reads. A host without systemd (a container) boots with
// no systemd to read the file: it is read as the newest one reads it.
func systemdVersion(c *resource.Ctx) (int, error) {
	out, err := c.Exec("systemctl", "--version")
	if resource.CommandMissing(err) {
		return math.MaxInt, nil
	}
	if err != nil {
		return 0, err
	}
	// "systemd 257 (257.9-1~deb13u1)", then the features.
	var v int
	if _, err := fmt.Sscanf(out, "systemd %d", &v); err != nil {
		first, _, _ := strings.Cut(out, "\n")
		return 0, fmt.Errorf("systemctl --version printed no version: %q", c.Shown(first))
	}
	return v, nil
}

// Read always finds the names: every host has them.
func (hostnameImpl) Read(c *resource.Ctx, s *HostnameSpec) (hostnameObserved, bool, error) {
	o, err := readHostname(c)
	return o, err == nil, err
}

func (hostnameImpl) Desired(c *resource.Ctx, s *HostnameSpec) (hostnameObserved, error) {
	return hostnameObserved{Name: s.Name, Static: s.Name}, nil
}

func (hostnameImpl) Create(c *resource.Ctx, s *HostnameSpec, existing *hostnameObserved) (struct{}, error) {
	if *existing == (hostnameObserved{Name: s.Name, Static: s.Name}) {
		return struct{}{}, nil
	}
	return struct{}{}, setHostname(c, s.Name)
}

func (hostnameImpl) Update(c *resource.Ctx, s *HostnameSpec, cur hostnameObserved, _ struct{}) error {
	live, err := readHostname(c)
	if err != nil {
		return err
	}
	// Where ignore_changes keeps one of the names at another, the other one is
	// written to its file. hostnamed would not leave the running name alone:
	// from 249 on it runs the host under its static name, and NetworkManager
	// does so as soon as hostnamed says that the static name changed.
	if cur.Static == s.Name && live.Static != s.Name {
		return os.WriteFile(kernelHostname, []byte(s.Name+"\n"), 0o644)
	}
	if cur.Name == s.Name && live.Name != s.Name {
		if err := writeFile(etcHostname, []byte(s.Name+"\n"), etcHostnameMeta, nil, ""); err != nil {
			return err
		}
		// A new file has /etc's label, with which SELinux keeps hostnamed
		// from changing it.
		return labelNew(c, etcHostname)
	}
	return setHostname(c, s.Name)
}

// setHostname sets both names through hostnamed, which writes /etc/hostname
// and tells D-Bus listeners such as NetworkManager. --static sets the
// kernel's name too on 249 and later, but not on 239 when only that one
// changed: --transient covers it, and leaves the pretty name alone.
//
// Then it reads the names back. systemd 239's hostnamed caches both names
// until it exits, and ignores a request for the name it remembers, so a
// change made by hand while it ran survives: then it is restarted, which
// makes it read them again, and asked once more. 249 and later read them at
// every request. Restarting only then keeps tend clear of hostnamed's start
// limit (5 starts in 10 seconds), which a restart before every request hit
// when names changed in a row.
func setHostname(c *resource.Ctx, name string) error {
	if !systemdBooted() {
		return errors.New("systemd does not run this host: hostname sets the names through systemd-hostnamed")
	}
	for restarted := false; ; restarted = true {
		if _, err := c.Exec("hostnamectl", "set-hostname", "--static", "--transient", "--", name); err != nil {
			return err
		}
		o, err := readHostname(c)
		if err != nil {
			return err
		}
		if o == (hostnameObserved{Name: name, Static: name}) {
			return nil
		}
		if restarted {
			return fmt.Errorf("hostnamectl did not set %q: /etc/hostname gives %q, the running name is %q", name, o.Static, o.Name)
		}
		if _, err := c.Exec("systemctl", "try-restart", "systemd-hostnamed.service"); err != nil {
			return err
		}
	}
}

// Delete leaves the name: a host is never without one.
func (hostnameImpl) Delete(*resource.Ctx, *HostnameSpec, struct{}) error { return nil }
