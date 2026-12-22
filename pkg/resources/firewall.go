package resources

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// FirewallSpec is the host firewall. It has no attributes: the firewall is
// on, now and at boot, and refuses incoming connections no rule allows.
type FirewallSpec struct{}

// firewallObserved is the firewall's state, as tend manages it.
type firewallObserved struct {
	// Enabled: it starts at boot.
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`
	// Incoming is "deny" or "allow": what becomes of incoming connections
	// no rule allows.
	Incoming string `json:"incoming"`
}

// firewallData is the firewall's state when tend took it over, which
// removal puts back.
type firewallData struct {
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`
	// Incoming is as the tool keeps it: ufw's DEFAULT_INPUT_POLICY
	// ("DROP", "REJECT", "ACCEPT"), or the target of firewalld's default
	// zone ("default", "DROP", "%%REJECT%%", "ACCEPT").
	Incoming string `json:"incoming"`
	// Zone is firewalld's default zone, whose target Incoming is.
	Zone string `json:"zone,omitempty"`
}

// undoes reports whether removal has anything to put back: tend turns the
// firewall on and denies incoming connections, and nothing else.
func (d firewallData) undoes() bool {
	return !d.Enabled || !d.Running || incomingOf(d.Incoming) == "allow"
}

type firewallImpl struct{}

// Firewall turns the host firewall on.
var Firewall = resource.Define[FirewallSpec, firewallObserved, firewallData]("firewall",
	"The host firewall, on now and at boot: ufw on the Debian family, firewalld on the RHEL family, installed first (an apt_package or dnf_package in depends_on). Incoming connections no rule allows are refused: ufw's incoming policy, or the target of firewalld's default zone, is kept at deny; outgoing traffic and other settings are left alone. tend will not turn it on while no rule lets new connections reach a port sshd listens on: put the firewall_port for ssh in depends_on. A change in triggers reloads the saved rules. Removing it puts back the state and incoming policy it had before.",
	false, firewallImpl{})

// ID: one firewall per host.
func (firewallImpl) ID(*FirewallSpec) string { return "firewall" }

// Read observes the firewall; it is absent while its tool is not
// installed, as the same apply may install it.
func (firewallImpl) Read(c *resource.Ctx, _ *FirewallSpec) (firewallObserved, bool, error) {
	tool, err := hostFirewall()
	if err != nil {
		return firewallObserved{}, false, err
	}
	if ok, err := toolInstalled(tool); !ok || err != nil {
		return firewallObserved{}, false, err
	}
	st, err := tool.state(c)
	if err != nil {
		return firewallObserved{}, false, err
	}
	return st.observed(), true, nil
}

func (firewallImpl) Desired(*resource.Ctx, *FirewallSpec) (firewallObserved, error) {
	return firewallObserved{Enabled: true, Running: true, Incoming: "deny"}, nil
}

// Create records the state the firewall had, the tool's own values, and
// turns it on.
func (firewallImpl) Create(c *resource.Ctx, _ *FirewallSpec, _ *firewallObserved) (firewallData, error) {
	tool, err := needFirewall()
	if err != nil {
		return firewallData{}, err
	}
	st, err := tool.state(c)
	if err != nil {
		return firewallData{}, err
	}
	if err := convergeFirewall(c, tool, st); err != nil {
		return firewallData{}, err
	}
	return st.data(), nil
}

func (firewallImpl) Update(c *resource.Ctx, _ *FirewallSpec, _ firewallObserved, _ firewallData) error {
	tool, err := needFirewall()
	if err != nil {
		return err
	}
	st, err := tool.state(c)
	if err != nil {
		return err
	}
	return convergeFirewall(c, tool, st)
}

// convergeFirewall denies incoming connections, then turns the firewall
// on, changing only what differs. Before any change, the ssh guard checks
// that the saved rules let ssh in. A failure puts back the state st the
// firewall had (conventions 3.11), so a failed Create leaves nothing for
// the next plan to adopt, such as incoming connections denied and ufw on
// with its unit masked.
func convergeFirewall(c *resource.Ctx, tool firewallTool, st fwState) error {
	deny := incomingOf(st.Incoming) != "deny"
	if !deny && st.Enabled && st.Running {
		return nil
	}
	if err := turnOnGuard(c, tool); err != nil {
		return err
	}
	var err error
	if deny {
		err = tool.denyIncoming(c, st)
	}
	if err == nil {
		err = tool.turnOn(c, st)
	}
	if err == nil {
		return nil
	}
	if rerr := tool.restore(c, st.data()); rerr != nil {
		return errors.Join(err, fmt.Errorf("putting back the firewall's state: %w", rerr))
	}
	return err
}

// Trigger reloads the saved rules into a running firewall.
func (firewallImpl) Trigger(c *resource.Ctx, _ *FirewallSpec) error {
	tool, err := needFirewall()
	if err != nil {
		return err
	}
	return tool.reload(c)
}

// Delete puts back the state the firewall had, from D, whatever the
// ownership: the firewall is always there to adopt once its tool is.
func (firewallImpl) Delete(c *resource.Ctx, _ *FirewallSpec, _ state.Ownership, d firewallData) error {
	tool, err := hostFirewall()
	if err != nil {
		return err
	}
	ok, err := toolInstalled(tool)
	if err != nil {
		return err
	}
	if !ok {
		if !d.undoes() {
			return nil
		}
		return toolNeededToRemove(tool, `firewall "firewall"`)
	}
	return tool.restore(c, d)
}

// FirewallPortSpec is an incoming port the host firewall allows.
type FirewallPortSpec struct {
	Port     string `hcl:"port" json:"port" doc:"The port, such as 443, or a range, such as \"60000-61000\"."`
	Protocol string `hcl:"protocol,optional" json:"protocol" doc:"\"tcp\" (default) or \"udp\"."`
	Source   string `hcl:"source,optional" json:"source,omitempty" doc:"Allow only connections from this address or network, IPv4 or IPv6, such as \"10.0.0.0/8\". Omit it to allow every address."`
}

func (s *FirewallPortSpec) Normalize() error {
	port, err := checkPort(s.Port)
	if err != nil {
		return err
	}
	s.Port = port
	switch s.Protocol {
	case "":
		s.Protocol = "tcp"
	case "tcp", "udp":
	default:
		return errors.New(`protocol must be "tcp" or "udp"`)
	}
	if s.Source != "" {
		p, err := checkFirewallSource(s.Source)
		if err != nil {
			return err
		}
		s.Source = sourceText(p)
	}
	return nil
}

// checkFirewallSource parses a source address or network. It rejects what
// ufw and firewalld would store in another form, or match otherwise: a
// zone, an IPv4-mapped address, a network of every address, and host bits.
func checkFirewallSource(s string) (netip.Prefix, error) {
	bad := fmt.Errorf("source %q must be an IPv4 or IPv6 address or network, such as \"10.0.0.0/8\"", s)
	var p netip.Prefix
	if strings.Contains(s, "/") {
		var err error
		if p, err = netip.ParsePrefix(s); err != nil {
			return p, bad
		}
	} else {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return p, bad
		}
		if a.Zone() != "" {
			return p, fmt.Errorf("source %q has a zone, which firewall rules cannot match: write %q", s, a.WithZone("").String())
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if a := p.Addr(); a.Is4In6() {
		if p.Bits() < 96 {
			return p, bad
		}
		return p, fmt.Errorf("source %q is an IPv4-mapped IPv6 address: write %q", s, sourceText(netip.PrefixFrom(a.Unmap(), p.Bits()-96)))
	}
	if p.Bits() == 0 {
		return p, fmt.Errorf("source %q is every address: omit source to allow every address", s)
	}
	if m := p.Masked(); m != p {
		return p, fmt.Errorf("source %q has host bits set: write %q", s, sourceText(m))
	}
	return p, nil
}

// sourceText is a source's canonical form: a single address bare, as ufw
// stores it, else the network.
func sourceText(p netip.Prefix) string {
	if p.Bits() == p.Addr().BitLen() {
		return p.Addr().String()
	}
	return p.String()
}

// portRule is a firewall_port's rule.
type portRule struct {
	// Port is "A" or "A-B".
	Port  string
	Proto string
	// Source is the zero Prefix for every address.
	Source netip.Prefix
}

func (s *FirewallPortSpec) rule() portRule {
	r := portRule{Port: s.Port, Proto: s.Protocol}
	if s.Source != "" {
		r.Source, _ = checkFirewallSource(s.Source)
	}
	return r
}

// v4 and v6 report whether the rule covers IPv4 and IPv6 connections.
func (r portRule) v4() bool { return !r.Source.IsValid() || r.Source.Addr().Is4() }
func (r portRule) v6() bool { return !r.Source.IsValid() || r.Source.Addr().Is6() }

// portBounds returns the ends of a port or a range, "A", "A-B" or "A:B";
// ok is false for anything else.
func portBounds(p string) (lo, hi int, ok bool) {
	a, b, isRange := strings.Cut(p, "-")
	if !isRange {
		a, b, isRange = strings.Cut(p, ":")
	}
	lo, err := strconv.Atoi(a)
	if err != nil {
		return 0, 0, false
	}
	hi = lo
	if isRange {
		if hi, err = strconv.Atoi(b); err != nil {
			return 0, 0, false
		}
	}
	return lo, hi, true
}

// portCovers reports whether a port or range covers port n.
func portCovers(p string, n int) bool {
	lo, hi, ok := portBounds(p)
	return ok && lo <= n && n <= hi
}

// portObserved is a firewall_port's rule as the firewall holds it.
type portObserved struct {
	// Live is false while firewalld runs without the saved rule (removed
	// without --permanent). Always true for ufw and a stopped firewalld.
	Live bool `json:"live"`
}

// portData is what removal needs: what was there before tend's Create.
type portData struct {
	// Existed: the rule was saved before tend's Create; removal leaves it.
	Existed bool `json:"existed,omitempty"`
	// IPv4 and IPv6 are, on ufw, the tuples the rule's halves had before
	// tend's Create, as user.rules and user6.rules held them, such as
	// "deny tcp 23 0.0.0.0/0 any 0.0.0.0/0 in". Removal leaves an allow,
	// puts back a deny, reject or limit rule, which ufw allow replaced, and
	// deletes a half that had none.
	IPv4 string `json:"ipv4,omitempty"`
	IPv6 string `json:"ipv6,omitempty"`
	// Live: on firewalld, the rule was live, though not saved, before
	// tend's Create; removal deletes only the saved rule.
	Live bool `json:"live,omitempty"`
}

// portRemoval is a firewall_port's removal: its rule, and what was there
// before tend.
type portRemoval struct {
	rule portRule
	data portData
}

type firewallPortImpl struct{}

// FirewallPort allows an incoming port through the host firewall.
var FirewallPort = resource.Define[FirewallPortSpec, portObserved, portData]("firewall_port",
	"An incoming TCP or UDP port, or range, the host firewall allows, saved so it survives a reboot and live while the firewall runs: a ufw rule on the Debian family, a rich rule in firewalld's default zone on the RHEL family, whether or not a firewall resource turns it on. Without a source it covers IPv4 and IPv6; with one, that address's family. Rules tend did not create are left alone, except a ufw deny, reject or limit rule for the same port and source, which ufw replaces with this one until removal puts it back. Removing it deletes only what tend added; tend will not delete the last rule letting new ssh connections in while the firewall is on.",
	false, firewallPortImpl{})

// ID is "<port>/<protocol>", and " from <source>" with a source.
func (firewallPortImpl) ID(s *FirewallPortSpec) string {
	id := s.Port + "/" + s.Protocol
	if s.Source != "" {
		id += " from " + s.Source
	}
	return id
}

// Read: the rule exists once it is saved; it is absent while the tool is
// not installed, as the same apply may install it.
func (firewallPortImpl) Read(c *resource.Ctx, s *FirewallPortSpec) (portObserved, bool, error) {
	tool, err := hostFirewall()
	if err != nil {
		return portObserved{}, false, err
	}
	if ok, err := toolInstalled(tool); !ok || err != nil {
		return portObserved{}, false, err
	}
	saved, live, err := tool.readPort(c, s.rule())
	return portObserved{Live: live}, saved, err
}

func (firewallPortImpl) Desired(*resource.Ctx, *FirewallPortSpec) (portObserved, error) {
	return portObserved{Live: true}, nil
}

// Create adds the rule. A rule saved before is only made live, and kept at
// removal; otherwise D records what was there, which removal keeps or puts
// back.
func (firewallPortImpl) Create(c *resource.Ctx, s *FirewallPortSpec, existing *portObserved) (portData, error) {
	tool, err := needFirewall()
	if err != nil {
		return portData{}, err
	}
	if existing == nil {
		return tool.addPort(c, s.rule())
	}
	d := portData{Existed: true}
	if !existing.Live {
		return d, tool.addLive(c, s.rule())
	}
	return d, nil
}

// Update makes the saved rule live again.
func (firewallPortImpl) Update(c *resource.Ctx, s *FirewallPortSpec, current portObserved, _ portData) error {
	tool, err := needFirewall()
	if err != nil || current.Live {
		return err
	}
	return tool.addLive(c, s.rule())
}

// Delete deletes what tend added and puts back what it replaced, from D,
// whatever the ownership: a rule saved before tend stays.
func (impl firewallPortImpl) Delete(c *resource.Ctx, s *FirewallPortSpec, _ state.Ownership, d portData) error {
	if d.Existed {
		return nil
	}
	tool, err := hostFirewall()
	if err != nil {
		return err
	}
	ok, err := toolInstalled(tool)
	if err != nil {
		return err
	}
	id := impl.ID(s)
	if !ok {
		return toolNeededToRemove(tool, fmt.Sprintf("firewall_port %q", id))
	}
	del := portRemoval{rule: s.rule(), data: d}
	if err := deleteGuard(c, tool, del, id); err != nil {
		return err
	}
	return tool.deletePort(c, del.rule, d)
}

// fwState is the firewall's state as its tool keeps it.
type fwState struct {
	Enabled bool
	Running bool
	// Incoming and Zone are firewallData's.
	Incoming string
	Zone     string
}

// data is the state as undo data, which restore puts back.
func (st fwState) data() firewallData {
	return firewallData{Enabled: st.Enabled, Running: st.Running, Incoming: st.Incoming, Zone: st.Zone}
}

func (st fwState) observed() firewallObserved {
	return firewallObserved{Enabled: st.Enabled, Running: st.Running, Incoming: incomingOf(st.Incoming)}
}

// incomingOf maps the tool's incoming policy or zone target to "allow"
// (ACCEPT) or "deny" (anything else: ufw's DROP and REJECT, firewalld's
// default, DROP and %%REJECT%%).
func incomingOf(raw string) string {
	if strings.EqualFold(raw, "ACCEPT") {
		return "allow"
	}
	return "deny"
}

// firewallTool is the host's firewall program: ufw on the Debian family,
// firewalld on the RHEL family.
type firewallTool interface {
	// name is the tool as messages name it, and as its package is named.
	name() string
	// program is the command whose presence says the tool is installed.
	program() string
	// configDir holds the saved rules and state, which a reinstall finds.
	configDir() string

	// state reads the firewall's state.
	state(c *resource.Ctx) (fwState, error)
	// denyIncoming sets the incoming policy, or the default zone's target,
	// to deny.
	denyIncoming(c *resource.Ctx, st fwState) error
	// turnOn starts the firewall and enables it at boot.
	turnOn(c *resource.Ctx, st fwState) error
	// restore puts back the state d recorded, changing only what differs.
	restore(c *resource.Ctx, d firewallData) error
	// reload loads the saved rules into a running firewall.
	reload(c *resource.Ctx) error

	// readPort reports whether the rule is saved, and live.
	readPort(c *resource.Ctx, r portRule) (saved, live bool, err error)
	// addPort saves the rule and makes it live, and returns what was there
	// before, for removal.
	addPort(c *resource.Ctx, r portRule) (portData, error)
	// addLive makes a saved rule live.
	addLive(c *resource.Ctx, r portRule) error
	// deletePort deletes what addPort added, saved and live, and puts back
	// what it replaced, as d records; what is gone already is no error.
	deletePort(c *resource.Ctx, r portRule, d portData) error
	// sshBlocked returns the first of ports that the saved rules would not
	// let new IPv4 TCP connections reach once incoming connections are
	// denied, 0 when none: the rules as they are, or, with del, as its
	// deletePort leaves them.
	sshBlocked(c *resource.Ctx, ports []int, del *portRemoval) (int, error)
}

// hostFirewall is the firewall tool of the host's family.
func hostFirewall() (firewallTool, error) {
	o, err := facts.ReadOS()
	if err != nil {
		return nil, err
	}
	switch o.Family {
	case "debian":
		return ufwTool{}, nil
	case "rhel":
		return firewalldTool{}, nil
	}
	return nil, fmt.Errorf("the host firewall is ufw on the Debian family or firewalld on the RHEL family, and this host is %s (%s family)", o.ID, o.Family)
}

// toolInstalled reports whether the tool's program is on PATH.
func toolInstalled(tool firewallTool) (bool, error) {
	_, err := exec.LookPath(tool.program())
	if resource.CommandMissing(err) {
		return false, nil
	}
	return err == nil, err
}

// needFirewall is hostFirewall for Create, Update and Trigger: the tool
// must be installed.
func needFirewall() (firewallTool, error) {
	tool, err := hostFirewall()
	if err != nil {
		return nil, err
	}
	ok, err := toolInstalled(tool)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s is not installed: install it first, with an apt_package or dnf_package in depends_on", tool.name())
	}
	return tool, nil
}

// toolNeededToRemove is Delete's answer when the tool is gone: an error
// while its saved state remains, which a reinstall would bring back, and
// nothing once it is purged.
func toolNeededToRemove(tool firewallTool, what string) error {
	if _, err := os.Lstat(tool.configDir()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("%s is needed to remove %s: remove it before %s (depends_on), or set lifecycle { on_remove = \"forget\" }", tool.name(), what, tool.name())
}

// unitEnabled reports whether systemctl is-enabled says enabled; systemctl
// reads unit files, so this works without systemd running too.
func unitEnabled(c *resource.Ctx, unit string) bool {
	out, _ := c.Exec("systemctl", "is-enabled", unit)
	first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	return first == "enabled"
}

// runLogged runs a command that changes the host, and logs it.
func runLogged(c *resource.Ctx, name string, args ...string) (string, error) {
	c.Logf("%s %s", name, strings.Join(args, " "))
	return c.Exec(name, args...)
}
