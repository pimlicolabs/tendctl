package resources

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SELinuxPortSpec is the SELinux type of a port or a range of ports.
type SELinuxPortSpec struct {
	Port     string `hcl:"port" json:"port" doc:"The port, such as 8080, or a range, such as \"10000-10100\": one record, as semanage port -l lists it. A port inside a range the policy defines is a record of its own, and takes precedence."`
	Protocol string `hcl:"protocol,optional" json:"protocol" doc:"\"tcp\" (default), \"udp\", \"sctp\" or \"dccp\"."`
	Type     string `hcl:"type" json:"type" doc:"The port type, such as \"http_port_t\", as semanage port -l lists it."`
}

// portProtocols are the protocols semanage port takes, as it writes them.
var portProtocols = []string{"tcp", "udp", "sctp", "dccp"}

func (s *SELinuxPortSpec) Normalize() error {
	port, err := checkPort(s.Port)
	if err != nil {
		return err
	}
	s.Port = port
	if s.Protocol == "" {
		s.Protocol = "tcp"
	}
	if !slices.Contains(portProtocols, s.Protocol) {
		return errors.New(`protocol must be "tcp", "udp", "sctp" or "dccp"`)
	}
	// No leading - (semanage would read an option) and no : (Desired
	// builds a context from it).
	if !selinuxTypeName.MatchString(s.Type) {
		return fmt.Errorf("type %q must be an SELinux type name, such as \"http_port_t\"", s.Type)
	}
	return nil
}

// selinuxPortObserved is the record at the port's key.
type selinuxPortObserved struct {
	// Type is the record's type: its local customization's, else the
	// policy's.
	Type string `json:"type"`
}

type selinuxPortData struct {
	// Local is the type of the local record the port had before tend
	// changed it; empty when it had none.
	Local string `json:"local,omitempty"`
}

type selinuxPortImpl struct{}

// SELinuxPort gives a port or a range of ports an SELinux type.
var SELinuxPort = resource.Define[SELinuxPortSpec, selinuxPortObserved, selinuxPortData]("selinux_port",
	"The SELinux type of a port or port range, such as http_port_t for 8080/tcp, so a confined service may use it (semanage port). Needs SELinux enabled, and semanage (policycoreutils-python-utils) installed first; a type that a package's policy module defines needs that package in depends_on. A port the policy defines is modified, not added. Removing it deletes the record tend added, or restores the type the port had: a port the policy defines gets the policy's type back.",
	false, selinuxPortImpl{})

// ID is the record's key in the policy store: protocol, low and high port.
func (selinuxPortImpl) ID(s *SELinuxPortSpec) string { return s.Port + "/" + s.Protocol }

// DeleteBeforeReplace: a resized range overlaps its predecessor, and
// libsemanage refuses overlapping local records.
func (selinuxPortImpl) DeleteBeforeReplace() {}

// Read observes the record at the port's key: the local one, which the
// kernel uses first, else the policy's. It is absent while semanage is
// missing, as the same apply may install it.
func (selinuxPortImpl) Read(c *resource.Ctx, s *SELinuxPortSpec) (selinuxPortObserved, bool, error) {
	if err := selinuxEnabled("selinux_port"); err != nil {
		return selinuxPortObserved{}, false, err
	}
	t, ok, err := listedPort(c, true, s.Protocol, s.Port)
	if err == nil && !ok {
		t, ok, err = listedPort(c, false, s.Protocol, s.Port)
	}
	if errors.Is(err, errSemanageMissing) {
		return selinuxPortObserved{}, false, nil
	}
	return selinuxPortObserved{Type: t}, ok, err
}

// Desired is the type, an alias resolved to the type it names, as
// semanage stores it.
func (selinuxPortImpl) Desired(c *resource.Ctx, s *SELinuxPortSpec) (selinuxPortObserved, error) {
	t, err := selinuxCanonicalType(c, s.Type)
	return selinuxPortObserved{Type: t}, err
}

// Create adds the record, or modifies the one there, keeping the type of
// its local record, if any, to restore. One command changes the host, so a
// failure leaves nothing.
func (impl selinuxPortImpl) Create(c *resource.Ctx, s *SELinuxPortSpec, existing *selinuxPortObserved) (selinuxPortData, error) {
	want, err := impl.Desired(c, s)
	if err != nil {
		return selinuxPortData{}, err
	}
	if existing == nil {
		return selinuxPortData{}, runPort(c, portArgs("-a", s.Protocol, s.Port, want.Type))
	}
	local, _, err := listedPort(c, true, s.Protocol, s.Port)
	if err != nil {
		return selinuxPortData{}, err
	}
	d := selinuxPortData{Local: local}
	if existing.Type == want.Type {
		return d, nil
	}
	return d, runPort(c, portArgs("-m", s.Protocol, s.Port, want.Type))
}

// Update modifies the record Read found.
func (impl selinuxPortImpl) Update(c *resource.Ctx, s *SELinuxPortSpec, _ selinuxPortObserved, _ selinuxPortData) error {
	want, err := impl.Desired(c, s)
	if err != nil {
		return err
	}
	return runPort(c, portArgs("-m", s.Protocol, s.Port, want.Type))
}

// Delete puts back the local record the port had, from D alone, whatever
// the ownership: deleteArgs.
func (impl selinuxPortImpl) Delete(c *resource.Ctx, s *SELinuxPortSpec, _ state.Ownership, d selinuxPortData) error {
	if err := selinuxEnabled("selinux_port"); err != nil {
		return err
	}
	local, exists, err := listedPort(c, true, s.Protocol, s.Port)
	if err == nil && !exists && d.Local != "" {
		_, exists, err = listedPort(c, false, s.Protocol, s.Port)
	}
	if errors.Is(err, errSemanageMissing) {
		return fmt.Errorf("semanage is needed to remove selinux_port %q: remove it before policycoreutils-python-utils (depends_on), or set lifecycle { on_remove = \"forget\" }", impl.ID(s))
	}
	if err != nil {
		return err
	}
	if args := deleteArgs(s.Protocol, s.Port, local, exists, d); args != nil {
		return runPort(c, args)
	}
	return nil
}

// deleteArgs are the semanage arguments that put back the local record a
// port had, from the local record at its key now (local, "" for none) and
// whether any record, the policy's included, is there (exists). Nil: there
// is nothing to do. Without a local record before tend, tend's is deleted,
// so the policy's record, if any, applies again.
func deleteArgs(proto, port, local string, exists bool, d selinuxPortData) []string {
	switch {
	case d.Local == "" && local != "":
		return []string{"port", "-d", "-p", proto, port}
	case d.Local == "" || local == d.Local:
		return nil
	case exists:
		return portArgs("-m", proto, port, d.Local)
	}
	return portArgs("-a", proto, port, d.Local)
}

// portArgs gives a port's key a type: op is -a (add) or -m (modify).
func portArgs(op, proto, port, typ string) []string {
	return []string{"port", op, "-t", typ, "-p", proto, port}
}

// runPort runs semanage with args, which commits the store and reloads the
// policy, and logs the command.
func runPort(c *resource.Ctx, args []string) error {
	c.Logf("semanage %s", strings.Join(args, " "))
	out, err := semanage(c, args...)
	if err != nil && strings.Contains(out, "port overlap between ranges") {
		return fmt.Errorf("%w\nlocal port records cannot overlap: remove the other one first", err)
	}
	return err
}

// listedPort finds the record at a port's key in semanage's list of the
// local records, or of every record, the policy's and the local ones. The
// full list holds a policy key that a local record modifies under both
// types, in the order of their names, so callers look in the local list
// first.
func listedPort(c *resource.Ctx, local bool, proto, port string) (typ string, ok bool, err error) {
	args := []string{"port", "--list", "--noheading"}
	if local {
		args = append(args, "--locallist")
	}
	out, err := semanage(c, args...)
	if err != nil {
		return "", false, err
	}
	for _, r := range parseSemanagePorts(out) {
		if r.Proto == proto && r.Port == port {
			return r.Type, true, nil
		}
	}
	return "", false, nil
}

// portRecord is one record of semanage port --list: a type for a port, or a
// range of ports, "%d" or "%d-%d" as checkPort writes them too.
type portRecord struct {
	Type, Proto, Port string
}

// semanagePortLine is a line of semanage port --list: seobject prints
// "%-30s %-8s " % (type, protocol), then that pair's records joined by
// ", ". A type of 30 characters or more pushes the protocol right, so it
// is read by fields.
var semanagePortLine = regexp.MustCompile(`^(\S+)\s+(tcp|udp|sctp|dccp)\s+(\d+(?:-\d+)?(?:,\s*\d+(?:-\d+)?)*)\s*$`)

// parseSemanagePorts reads semanage port --list --noheading, in its order.
// Other lines, such as a heading or Python's warnings, are skipped.
func parseSemanagePorts(out string) []portRecord {
	var records []portRecord
	for _, line := range strings.Split(out, "\n") {
		m := semanagePortLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, port := range strings.Split(m[3], ",") {
			records = append(records, portRecord{Type: m[1], Proto: m[2], Port: strings.TrimSpace(port)})
		}
	}
	return records
}
