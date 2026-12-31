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
	// no rule allows, now and by the saved settings: "deny" is both.
	Incoming string `json:"incoming"`
}

type firewallImpl struct{}

// Firewall turns the host firewall on.
var Firewall = resource.Define[FirewallSpec, firewallObserved, struct{}]("firewall",
	"The host firewall, on now and at boot: ufw on the Debian family, firewalld on the RHEL family, installed first (an apt_package or dnf_package in depends_on). Incoming connections no rule allows are refused: ufw's incoming policy, or the target of firewalld's default zone, is kept at deny; outgoing traffic and other settings are left alone. A firewalld interface or source bound to another zone follows that zone's rules and target, which tend does not change. tend will not turn it on while no rule lets new connections reach a port sshd listens on: put the firewall_port for ssh in depends_on; nor start firewalld while the interface with the default route is in another zone that refuses them, nor change a running one where that zone's saved settings would newly refuse them. A change in triggered_by reloads the saved rules; that fails while only a rule that is not saved lets ssh in. Removing it leaves the firewall on, still refusing them.",
	false, firewallImpl{})

// NeedsSystemd: the unit of ufw or firewalld turns the firewall on at boot, and
// that of firewalld is how it runs.
func (firewallImpl) NeedsSystemd() {}

// ID: one firewall per host.
func (firewallImpl) ID(*FirewallSpec) string { return "firewall" }

// Setting: on or off is a state every host's firewall has.
func (firewallImpl) Setting(*resource.Ctx, *FirewallSpec) bool { return true }

// Read observes the firewall; it is absent while its tool is not
// installed, as the same apply may install it.
func (firewallImpl) Read(c *resource.Ctx, _ *FirewallSpec) (firewallObserved, bool, error) {
	tool, err := hostFirewall()
	if err != nil {
		return firewallObserved{}, false, err
	}
	if ok, err := toolInstalled(tool); !ok || err != nil {
		c.Unseen, c.Unmet.Now = !ok, tool.name()+" is not installed"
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

func (firewallImpl) Create(c *resource.Ctx, _ *FirewallSpec, existing *firewallObserved) (struct{}, error) {
	var none struct{}
	tool, err := needFirewall()
	if err != nil {
		return none, err
	}
	if existing == nil {
		// The tool was installed since Read.
		st, err := tool.state(c)
		if err != nil {
			return none, err
		}
		o := st.observed()
		existing = &o
	}
	return none, convergeFirewall(c, tool, *existing)
}

func (firewallImpl) Update(c *resource.Ctx, _ *FirewallSpec, current firewallObserved, _ struct{}) error {
	tool, err := needFirewall()
	if err != nil {
		return err
	}
	return convergeFirewall(c, tool, current)
}

// convergeFirewall denies incoming connections, then turns the firewall
// on, changing only what differs in current. Before any change, the ssh
// guard checks that the saved rules let ssh in, so a failure halfway locks
// nobody out, and the next apply goes on from there.
func convergeFirewall(c *resource.Ctx, tool firewallTool, current firewallObserved) error {
	deny := current.Incoming != "deny"
	if !deny && current.Enabled && current.Running {
		return nil
	}
	if err := turnOnGuard(c, tool, deny); err != nil {
		return err
	}
	if deny {
		if err := tool.denyIncoming(c); err != nil {
			return err
		}
	}
	c.Started = !current.Running // it loads the saved rules
	return tool.turnOn(c, !current.Enabled, !current.Running)
}

// Trigger reloads the saved rules into a running firewall, unless that
// would shut ssh out.
func (firewallImpl) Trigger(c *resource.Ctx, _ *FirewallSpec) error {
	tool, err := needFirewall()
	if err != nil {
		return err
	}
	if err := reloadGuard(c, tool); err != nil {
		return err
	}
	return tool.reload(c)
}

// Delete leaves the firewall as it is: turning it off would open the host.
func (firewallImpl) Delete(*resource.Ctx, *FirewallSpec, struct{}) error { return nil }

// FirewallPortSpec is an incoming port the host firewall allows.
type FirewallPortSpec struct {
	Port     string `hcl:"port" json:"port" plural:"ports" doc:"The port, such as 443, or a range, such as \"60000-61000\"."`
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
	// Live is false while only a part of the rule is there: firewalld runs
	// without the saved rule (removed without --permanent), or ufw has only
	// its IPv4 or IPv6 half. Always true for a stopped firewalld.
	Live bool `json:"live"`
}

type firewallPortImpl struct{}

// FirewallPort allows an incoming port through the host firewall.
var FirewallPort = resource.Define[FirewallPortSpec, portObserved, struct{}]("firewall_port",
	"An incoming TCP or UDP port, or range, the host firewall allows, saved so it survives a reboot and live while the firewall runs: a ufw rule on the Debian family, a rich rule in firewalld's default zone on the RHEL family, whether or not a firewall resource turns it on. ufw or firewalld has to be installed first (an apt_package or dnf_package in depends_on). It does not open the port on an interface, or to a source, that firewalld has in another zone. The rule goes into the zone that is the default when tend adds it: after a change of the default zone tend adds it to the new one, and the rule in the old zone is yours to delete. Without a source it covers IPv4 and IPv6; with one, that address's family. Other rules are left alone, except a ufw deny, reject or limit rule for the same port and source, which ufw replaces with this one. A rule that refuses the port can still win, and tend does not show it: on firewalld a reject or drop rich rule for the port, on ufw a broader deny listed before this rule. Removing it deletes the rule, saved and live. A ufw rule that this one replaced does not come back: the port is then left to the firewall's other rules and its default policy. The plan fails when the rule is the last one letting new ssh connections in while the firewall is on and denies the rest, also when the firewall resource leaves the config too, as the firewall then stays on: turn the firewall off first, or keep the rule with on_remove = \"forget\". Rules that leave the config are deleted before new ones are added, so swapping that last rule for another resource's takes two applies.",
	false, firewallPortImpl{})

// DeleteUnused: Delete refuses the last rule for the port where sshd listens,
// which its restart can change.
func (firewallPortImpl) DeleteUnused() {}

// ID is "<port>/<protocol>", and " from <source>" with a source.
func (firewallPortImpl) ID(s *FirewallPortSpec) string {
	id := s.Port + "/" + s.Protocol
	if s.Source != "" {
		id += " from " + s.Source
	}
	return id
}

// Read: the rule exists once it is saved, on ufw also when only one of its
// halves is; it is absent while the tool is not installed, as the same
// apply may install it.
func (firewallPortImpl) Read(c *resource.Ctx, s *FirewallPortSpec) (portObserved, bool, error) {
	tool, err := hostFirewall()
	if err != nil {
		return portObserved{}, false, err
	}
	if ok, err := toolInstalled(tool); !ok || err != nil {
		// A package that was removed leaves its rules.
		c.Unseen, c.Unmet.Now = !ok, tool.name()+" is not installed"
		return portObserved{}, false, err
	}
	saved, live, err := tool.readPort(c, s.rule())
	return portObserved{Live: live}, saved, err
}

func (firewallPortImpl) Desired(*resource.Ctx, *FirewallPortSpec) (portObserved, error) {
	return portObserved{Live: true}, nil
}

// Create adds the rule; one saved already is only made live, in full.
func (impl firewallPortImpl) Create(c *resource.Ctx, s *FirewallPortSpec, existing *portObserved) (struct{}, error) {
	var none struct{}
	if existing != nil {
		return none, impl.Update(c, s, *existing, none)
	}
	tool, err := needFirewall()
	if err != nil {
		return none, err
	}
	return none, tool.addPort(c, s.rule())
}

// Update makes the saved rule live again, in full.
func (firewallPortImpl) Update(c *resource.Ctx, s *FirewallPortSpec, current portObserved, _ struct{}) error {
	tool, err := needFirewall()
	if err != nil || current.Live {
		return err
	}
	return tool.addLive(c, s.rule())
}

// CheckRemovals goes through the removals in the order they run, on the
// host's rules as they are: what Delete would refuse is a problem. Those of
// rules that leave the config run before anything in it is applied, so what
// it adds does not count. That of a replaced rule runs last, when the new
// rule is there and sshd may listen on another port: only Delete can tell.
func (firewallPortImpl) CheckRemovals(c *resource.Ctx, specs []*FirewallPortSpec) ([]resource.RemovalCheck, error) {
	tool, err := hostFirewall()
	if err != nil {
		return nil, err
	}
	if ok, err := toolInstalled(tool); !ok || err != nil {
		// Delete says whether it needs the tool.
		return make([]resource.RemovalCheck, len(specs)), err
	}
	return checkPortRemovals(c, tool, specs)
}

func checkPortRemovals(c *resource.Ctx, tool firewallTool, specs []*FirewallPortSpec) ([]resource.RemovalCheck, error) {
	rules := make([]portRule, len(specs))
	for i, s := range specs {
		rules[i] = s.rule()
	}
	sets, ports, err := sshRules(c, tool, rules...)
	if err != nil {
		return nil, err
	}
	checks := make([]resource.RemovalCheck, len(specs))
	var gone []portRule
	for i, r := range rules {
		id := firewallPortImpl{}.ID(specs[i])
		if c.RemovedLast["firewall_port "+id] {
			continue
		}
		n, err := lastForSSH(sets, ports, gone, r)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			gone = append(gone, r)
			continue
		}
		checks[i].Problem = lastRuleRefusal(tool, id, n) + ". " + keepLastRule(tool) +
			". To let ssh in by another rule, take two applies: one that adds it and keeps this one, then one that removes this one"
	}
	return checks, nil
}

// Delete deletes the rule, unless it is the last one letting ssh in.
func (impl firewallPortImpl) Delete(c *resource.Ctx, s *FirewallPortSpec, _ struct{}) error {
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
		return toolNeededToRemove(tool, id)
	}
	if err := deleteGuard(c, tool, s.rule(), id); err != nil {
		return err
	}
	return tool.deletePort(c, s.rule())
}

// fwState is the firewall's state as its tool keeps it.
type fwState struct {
	Enabled bool
	Running bool
	// Incoming is ufw's DEFAULT_INPUT_POLICY ("DROP", "REJECT", "ACCEPT"),
	// or the target of firewalld's default zone ("default", "DROP",
	// "%%REJECT%%", "ACCEPT"): the saved one, or ACCEPT while the running
	// firewall still has that in force.
	Incoming string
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
	// to deny, in a running firewall too, and neither starts nor enables it.
	// A saved one that denies already is only loaded, as it is.
	denyIncoming(c *resource.Ctx) error
	// turnOn enables the firewall at boot, starts it now, or both.
	turnOn(c *resource.Ctx, enable, start bool) error
	// reload loads the saved rules into a running firewall.
	reload(c *resource.Ctx) error

	// readPort reports whether the rule is saved, and live in full.
	readPort(c *resource.Ctx, r portRule) (saved, live bool, err error)
	// addPort saves the rule and makes it live.
	addPort(c *resource.Ctx, r portRule) error
	// addLive makes a saved rule live in full.
	addLive(c *resource.Ctx, r portRule) error
	// deletePort deletes the rule, saved and live; one that is gone already
	// is no error.
	deletePort(c *resource.Ctx, r portRule) error
	// ruleSets reads what the firewall lets in, for the ssh guards: by its
	// saved rules, and by those in force where they can differ (live).
	ruleSets(c *resource.Ctx) (saved ruleSet, live *ruleSet, err error)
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

// toolNeededToRemove is the answer to deleting the firewall_port id when
// the tool is gone: an error while its saved rules remain, which a
// reinstall would bring back, and nothing once they are purged.
func toolNeededToRemove(tool firewallTool, id string) error {
	if _, err := os.Lstat(tool.configDir()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("%s is needed to remove firewall_port %q: remove it before %s (depends_on), or forget it with a removed block (on_remove = \"forget\")", tool.name(), id, tool.name())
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
