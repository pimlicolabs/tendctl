package resources

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SELinuxPortSpec is the SELinux type of a port or a range of ports.
type SELinuxPortSpec struct {
	Port     string `hcl:"port" json:"port" plural:"ports" doc:"The port, such as 8080, or a range, such as \"10000-10100\": one record, as semanage port -l lists it. A port inside a range the policy defines is a record of its own, and takes precedence."`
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

// selinuxPortObserved is the local record at the port's key.
type selinuxPortObserved struct {
	Type string `json:"type"`
}

type selinuxPortImpl struct{}

// SELinuxPort gives a port or a range of ports an SELinux type.
var SELinuxPort = resource.Define[SELinuxPortSpec, selinuxPortObserved, struct{}]("selinux_port",
	"The SELinux type of a port or port range, such as http_port_t for 8080/tcp, so a confined service may use it (semanage port). Needs SELinux enabled, and semanage (policycoreutils-python-utils) installed first; a type that a package's policy module defines needs that package in depends_on. The resource is the port's local record, which takes precedence over the policy's. Removing it deletes that record: a port the policy defines gets the policy's type back.",
	false, selinuxPortImpl{})

// ID is the record's key in the policy store: protocol, low and high port.
func (selinuxPortImpl) ID(s *SELinuxPortSpec) string { return s.Port + "/" + s.Protocol }

// DeleteBeforeReplace: a resized range overlaps its predecessor, and
// libsemanage refuses overlapping local records.
func (selinuxPortImpl) DeleteBeforeReplace() {}

// Read observes the local record at the port's key. The policy's own is not
// the resource: a port that only the policy defines is absent. So is every
// port while semanage is missing, as the same apply may install it.
func (selinuxPortImpl) Read(c *resource.Ctx, s *SELinuxPortSpec) (selinuxPortObserved, bool, error) {
	if err := selinuxEnabled("selinux_port"); err != nil {
		return selinuxPortObserved{}, false, err
	}
	t, ok, err := listedPort(c, true, s.Protocol, s.Port)
	if errors.Is(err, errSemanageMissing) {
		c.Unseen, c.Unmet.Now = true, "semanage is not installed"
		return selinuxPortObserved{}, false, nil
	}
	return selinuxPortObserved{Type: t}, ok, err
}

// Follows: the loaded policy says which type an alias is.
func (selinuxPortImpl) Follows() map[string][]string {
	return map[string][]string{"type": {"type"}}
}

// Desired is the type, an alias resolved to the type it names, as
// semanage stores it.
func (selinuxPortImpl) Desired(c *resource.Ctx, s *SELinuxPortSpec) (selinuxPortObserved, error) {
	t, err := selinuxCanonicalType(c, s.Type)
	return selinuxPortObserved{Type: t}, err
}

// Create adds the local record. Where the policy defines the port, semanage
// adds none, but modifying the policy's makes a local one.
func (impl selinuxPortImpl) Create(c *resource.Ctx, s *SELinuxPortSpec, existing *selinuxPortObserved) (struct{}, error) {
	var none struct{}
	if existing != nil {
		return none, impl.Update(c, s, *existing, none)
	}
	want, err := impl.Desired(c, s)
	if err != nil {
		return none, err
	}
	_, inPolicy, err := listedPort(c, false, s.Protocol, s.Port)
	if err != nil {
		return none, err
	}
	op := "-a"
	if inPolicy {
		op = "-m"
	}
	return none, runPort(c, portArgs(op, s.Protocol, s.Port, want.Type))
}

// Update modifies the local record.
func (impl selinuxPortImpl) Update(c *resource.Ctx, s *SELinuxPortSpec, current selinuxPortObserved, _ struct{}) error {
	want, err := impl.Desired(c, s)
	if err != nil || current == want {
		return err
	}
	return runPort(c, portArgs("-m", s.Protocol, s.Port, want.Type))
}

// Delete deletes the local record, so the policy's, if any, applies again.
// With SELinux disabled, semanage still deletes it from the policy store.
func (impl selinuxPortImpl) Delete(c *resource.Ctx, s *SELinuxPortSpec, _ struct{}) error {
	_, ok, err := listedPort(c, true, s.Protocol, s.Port)
	if errors.Is(err, errSemanageMissing) {
		return fmt.Errorf("semanage is needed to remove selinux_port %q: remove it before policycoreutils-python-utils (depends_on), or forget it with a removed block (on_remove = \"forget\")", impl.ID(s))
	}
	if err != nil || !ok {
		return err
	}
	return runPort(c, []string{"port", "-d", "-p", s.Protocol, s.Port})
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
// local records, or of every record, the policy's and the local ones.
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
