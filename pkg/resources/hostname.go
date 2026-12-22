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
	"github.com/pimlicolabs/tendctl/pkg/state"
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

type hostnameData struct {
	// The names the host had when tend adopted it, the static one as
	// systemd read it, so hostnamectl takes it back. Name is empty only when
	// tend own cleared the data: the kernel always has a name.
	Name   string `json:"name"`
	Static string `json:"static,omitempty"`
}

type hostnameImpl struct{}

// Hostname manages the host's name.
var Hostname = resource.Define[HostnameSpec, hostnameObserved, hostnameData]("hostname",
	"The host's name, set through systemd-hostnamed: the static name in /etc/hostname, which the host boots with, and the running name. One per host. /etc/hosts is left alone: where nothing else resolves the name (Debian without systemd-resolved), map it to 127.0.1.1 with a hosts_entry. Removing it restores the names the host had before.",
	false, hostnameImpl{})

// The files the names are read from. Unit tests point them elsewhere.
var (
	etcHostname    = "/etc/hostname"
	kernelHostname = "/proc/sys/kernel/hostname"
)

// ID is the type's name: a host has one name, and E2 keeps the resource
// unique. A changed name is then an update, never a replace.
func (hostnameImpl) ID(*HostnameSpec) string { return "hostname" }

// ManagedPaths keeps /etc/hostname from a purging directory.
func (hostnameImpl) ManagedPaths(*resource.Ctx, *HostnameSpec) ([]string, error) {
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
		return 0, fmt.Errorf("systemctl --version printed no version: %q", first)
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

// Create adopts the names the host has: Read always finds them.
func (hostnameImpl) Create(c *resource.Ctx, s *HostnameSpec, existing *hostnameObserved) (hostnameData, error) {
	d := hostnameData(*existing)
	if *existing == (hostnameObserved{Name: s.Name, Static: s.Name}) {
		return d, nil
	}
	return d, setHostname(c, s.Name, d)
}

// Update sets both names. The names to put back if it fails are read
// afresh: current holds the desired value of an attribute the lifecycle
// ignores.
func (hostnameImpl) Update(c *resource.Ctx, s *HostnameSpec, _ hostnameObserved, _ hostnameData) error {
	before, err := readHostname(c)
	if err != nil {
		return err
	}
	return setHostname(c, s.Name, hostnameData(before))
}

// setHostname sets both names through hostnamed, which writes /etc/hostname
// and tells D-Bus listeners such as NetworkManager. --static sets the
// kernel's name too on 249 and later, but not on 239 when only that one
// changed: --transient covers it, and leaves the pretty name alone.
//
// When it fails, it puts back the names before, so a failed create or
// update leaves nothing: systemd 239's hostnamed sets the kernel's name
// before it writes /etc/hostname, so a file it cannot write leaves the
// running name changed.
func setHostname(c *resource.Ctx, name string, before hostnameData) error {
	err := askHostnamed(c, fmt.Sprintf("set %q", name),
		func(o hostnameObserved) bool { return o == hostnameObserved{Name: name, Static: name} },
		[]string{"--static", "--transient", "--", name})
	if err != nil {
		return errors.Join(err, restoreHostname(c, before))
	}
	return nil
}

// restoreHostname puts back the names in d when they differ now: an empty
// static name removes /etc/hostname. Then it asks for the running name
// hostnamed gives the host with that static name (runningWith), which also
// makes hostnamed set the kernel's name again: 249 and later skip a
// --static request for the name the file holds. Asking for d.Name where
// hostnamed runs the static one instead gains nothing and can fail: 249 and
// later refuse a name such as "web_1", which the running name can be when
// it was set by hand.
func restoreHostname(c *resource.Ctx, d hostnameData) error {
	o, err := readHostname(c)
	if err != nil {
		return err
	}
	if o == hostnameObserved(d) {
		return nil
	}
	running, err := runningWith(c, d)
	if err != nil {
		return err
	}
	if o == (hostnameObserved{Name: running, Static: d.Static}) {
		return nil
	}
	// The running name as adopted passes too: from 258 on, a static name
	// with "?" (a template) runs with them filled in, as it ran then.
	return askHostnamed(c, fmt.Sprintf("restore the running name %q and the static name %q", running, d.Static),
		func(o hostnameObserved) bool { return o.Static == d.Static && (o.Name == d.Name || o.Name == running) },
		[]string{"--static", "--", d.Static}, []string{"--transient", "--", running})
}

// runningWith returns the running name hostnamed gives the host once the
// static name is d.Static and the transient one d.Name: the static name
// when there is one, the transient name when there is none. systemd before
// 248 also runs the transient name over a static name for localhost
// (hostname_is_useful).
func runningWith(c *resource.Ctx, d hostnameData) (string, error) {
	if d.Static == "" {
		return d.Name, nil
	}
	if !isLocalhost(d.Static) {
		return d.Static, nil
	}
	v, err := systemdVersion(c)
	if err != nil {
		return "", err
	}
	if v < 248 {
		return d.Name, nil
	}
	return d.Static, nil
}

// askHostnamed runs hostnamectl set-hostname with each list of arguments,
// then reads the names back until done accepts them. systemd 239's hostnamed
// caches both names until it exits, and ignores a request for the name it
// remembers, so a change made by hand while it ran survives: then it is
// restarted, which makes it read them again, and asked once more. 249 and
// later read them at every request. Restarting only then keeps tend clear
// of hostnamed's start limit (5 starts in 10 seconds), which a restart
// before every request hit when names changed in a row.
func askHostnamed(c *resource.Ctx, want string, done func(hostnameObserved) bool, requests ...[]string) error {
	if !systemdBooted() {
		return errors.New("systemd does not run this host: hostname sets the names through systemd-hostnamed")
	}
	for restarted := false; ; restarted = true {
		for _, args := range requests {
			if _, err := c.Exec("hostnamectl", append([]string{"set-hostname"}, args...)...); err != nil {
				return err
			}
		}
		o, err := readHostname(c)
		if err != nil {
			return err
		}
		if done(o) {
			return nil
		}
		if restarted {
			return fmt.Errorf("hostnamectl did not %s: /etc/hostname gives %q, the running name is %q", want, o.Static, o.Name)
		}
		if _, err := c.Exec("systemctl", "try-restart", "systemd-hostnamed.service"); err != nil {
			return err
		}
	}
}

// Delete puts back the names the host had, whatever the ownership. Without
// undo data (tend own cleared it), the names stay: a host is never left
// without one.
func (hostnameImpl) Delete(c *resource.Ctx, s *HostnameSpec, _ state.Ownership, d hostnameData) error {
	if d.Name == "" {
		return nil
	}
	return restoreHostname(c, d)
}
