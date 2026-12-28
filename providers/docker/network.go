package main

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type networkSpec struct {
	Name       string            `hcl:"name" json:"name" doc:"The network's name. Another name is another network: tend creates that one, moves the containers of the config, then removes this one, so it cannot have the same subnet."`
	Driver     string            `hcl:"driver,optional" json:"driver,omitempty" doc:"The network driver, such as \"macvlan\". Default \"bridge\"."`
	Subnet     string            `hcl:"subnet,optional" json:"subnet,omitempty" doc:"The network's addresses, such as \"10.20.0.0/24\". Omit it to let Docker choose; subnet, gateway and ip_range of an existing network are then left alone."`
	Gateway    string            `hcl:"gateway,optional" json:"gateway,omitempty" doc:"The gateway's address in subnet. Omit it for Docker's choice, the first one."`
	IPRange    string            `hcl:"ip_range,optional" json:"ip_range,omitempty" doc:"The part of subnet that containers get their addresses from. Omit it for all of it."`
	IPv6       bool              `hcl:"ipv6,optional" json:"ipv6,omitempty" doc:"Whether containers get IPv6 addresses too. Default false."`
	Internal   bool              `hcl:"internal,optional" json:"internal,omitempty" doc:"Whether the network is cut off from the outside. Default false."`
	Attachable bool              `hcl:"attachable,optional" json:"attachable,omitempty" doc:"Whether containers outside a swarm service can join an overlay network. Default false."`
	Options    map[string]string `hcl:"options,optional" json:"options" doc:"Options of the driver, such as \"com.docker.network.bridge.name\". Omit it to leave those of an existing network alone."`
	Labels     map[string]string `hcl:"labels,optional" json:"labels" doc:"The network's labels. Omit it to leave those of an existing network alone."`
}

func (s *networkSpec) Normalize() error {
	if s.Driver == "" {
		s.Driver = "bridge"
	}
	if s.Name == "bridge" || s.Name == "host" || s.Name == "none" {
		return fmt.Errorf("name %q: that network is Docker's own", s.Name)
	}
	if err := checkName("name", s.Name); err != nil {
		return err
	}
	if s.Subnet == "" {
		if s.Gateway != "" || s.IPRange != "" {
			return errors.New("gateway and ip_range are parts of subnet: set it too")
		}
		return nil
	}
	subnet, err := netip.ParsePrefix(s.Subnet)
	if err != nil || subnet != subnet.Masked() {
		return fmt.Errorf("subnet %q: use the first address and the prefix length, such as \"10.20.0.0/24\"", s.Subnet)
	}
	s.Subnet = subnet.String()
	if s.Gateway != "" {
		ip, err := netip.ParseAddr(s.Gateway)
		if err != nil || !subnet.Contains(ip) {
			return fmt.Errorf("gateway %q: use an address in subnet %s", s.Gateway, s.Subnet)
		}
		s.Gateway = ip.String()
	}
	if s.IPRange != "" {
		r, err := netip.ParsePrefix(s.IPRange)
		if err != nil || !subnet.Contains(r.Addr()) || r.Bits() < subnet.Bits() {
			return fmt.Errorf("ip_range %q: use a part of subnet %s", s.IPRange, s.Subnet)
		}
		s.IPRange = r.Masked().String()
	}
	return nil
}

type networkObserved struct {
	Driver     string            `json:"driver"`
	Subnet     string            `json:"subnet,omitempty"`
	Gateway    string            `json:"gateway,omitempty"`
	IPRange    string            `json:"ip_range,omitempty"`
	IPv6       bool              `json:"ipv6"`
	Internal   bool              `json:"internal"`
	Attachable bool              `json:"attachable"`
	Options    map[string]string `json:"options,omitzero"`
	Labels     map[string]string `json:"labels,omitzero"`
}

type network struct{}

// Network is the docker_network type.
var Network = resource.Define[networkSpec, networkObserved, struct{}](
	"docker_network",
	"A network of the host's Docker Engine. Docker cannot change one, so a change makes it again: tend takes its containers off it and puts them back, with their aliases and fixed addresses, and they lose their connections. It changes nothing when a container has a fixed address that is not in the new subnet. Removing the resource deletes the network, once the containers of the config that used it are gone or have moved on.",
	false,
	network{},
)

func (network) DeleteLast() {}

func (network) ID(s *networkSpec) string { return s.Name }

// live is the network with everything that the types' attributes can say.
func (network) live(c *resource.Ctx, name string) (o networkObserved, exists bool, err error) {
	var info struct {
		Driver                           string
		EnableIPv6, Internal, Attachable bool
		IPAM                             struct {
			Config []struct{ Subnet, Gateway, IPRange string }
		}
		Options, Labels map[string]string
	}
	exists, err = inspect(c, "network", name, &info)
	o = networkObserved{Driver: info.Driver, IPv6: info.EnableIPv6, Internal: info.Internal, Attachable: info.Attachable,
		Options: info.Options, Labels: info.Labels}
	// With IPv6 there is a second one, which Docker chose.
	if len(info.IPAM.Config) > 0 {
		first := info.IPAM.Config[0]
		o.Subnet, o.Gateway, o.IPRange = first.Subnet, first.Gateway, first.IPRange
	}
	if o.Options == nil {
		o.Options = map[string]string{}
	}
	// Docker adds it to those of an overlay network.
	delete(o.Options, "com.docker.network.driver.overlay.vxlanid_list")
	if o.Labels == nil {
		o.Labels = map[string]string{}
	}
	return o, exists, err
}

func (t network) Read(c *resource.Ctx, s *networkSpec) (networkObserved, bool, error) {
	o, exists, err := t.live(c, s.Name)
	if errors.Is(err, errNoDocker) {
		c.Unseen, c.Unmet.Now = true, errNoDocker.Error() // the same apply can install or start it
		return o, false, nil
	}
	// What the spec leaves to Docker is not observed.
	if s.Subnet == "" {
		o.Subnet = ""
	}
	if s.Gateway == "" {
		o.Gateway = ""
	}
	if s.IPRange == "" && s.Subnet == "" {
		o.IPRange = ""
	}
	if s.Options == nil {
		o.Options = nil
	}
	if s.Labels == nil {
		o.Labels = nil
	}
	return o, exists, err
}

func (network) Desired(_ *resource.Ctx, s *networkSpec) (networkObserved, error) {
	return networkObserved{s.Driver, s.Subnet, s.Gateway, s.IPRange, s.IPv6, s.Internal, s.Attachable, s.Options, s.Labels}, nil
}

func (t network) Create(c *resource.Ctx, s *networkSpec, existing *networkObserved) (struct{}, error) {
	want, err := t.Desired(c, s)
	if err != nil {
		return struct{}{}, err
	}
	if existing == nil {
		return struct{}{}, t.create(c, s.Name, want)
	}
	if same(want, *existing) {
		return struct{}{}, nil
	}
	return struct{}{}, t.Update(c, s, *existing, struct{}{})
}

func (network) create(c *resource.Ctx, name string, o networkObserved) error {
	args := []string{"network", "create", "--driver=" + o.Driver}
	args = flags(args, "--subnet", o.Subnet)
	args = flags(args, "--gateway", o.Gateway)
	args = flags(args, "--ip-range", o.IPRange)
	args = flags(args, "--opt", pairs(o.Options)...)
	args = flags(args, "--label", pairs(o.Labels)...)
	for flag, on := range map[string]bool{"--ipv6": o.IPv6, "--internal": o.Internal, "--attachable": o.Attachable} {
		if on {
			args = append(args, flag)
		}
	}
	_, err := docker(c, append(args, name)...)
	return err
}

// Update makes the network again, with what the spec does not manage as it was.
func (t network) Update(c *resource.Ctx, s *networkSpec, _ networkObserved, _ struct{}) error {
	old, exists, err := t.live(c, s.Name)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("the network %s %w", s.Name, resource.ErrDisappeared)
	}
	want, err := t.Desired(c, s)
	if err != nil {
		return err
	}
	if want.Options == nil {
		want.Options = old.Options
	}
	if want.Labels == nil {
		want.Labels = old.Labels
	}
	if want, err = keepIgnored(c, want, old); err != nil {
		return err
	}
	// Containers and people may count on the addresses Docker chose before.
	if want.Subnet == "" && want.Driver == old.Driver {
		want.Subnet, want.Gateway, want.IPRange = old.Subnet, old.Gateway, old.IPRange
	}
	members, err := t.members(c, s.Name)
	if err != nil {
		return err
	}
	for _, m := range members {
		if !inSubnet(want.Subnet, m.ip) || !inSubnet(want.Subnet, m.ip6) {
			return fmt.Errorf("the container %s has the fixed address %s, which the network as the config has it cannot give: change or remove the container first", m.name, strings.TrimSpace(m.ip+" "+m.ip6))
		}
	}
	for i, m := range members {
		if _, err := docker(c, "network", "disconnect", "--force", s.Name, m.id); err != nil {
			return errors.Join(err, t.connect(c, s.Name, members[:i]))
		}
	}
	if _, err := docker(c, "network", "rm", s.Name); err != nil {
		return errors.Join(err, t.connect(c, s.Name, members))
	}
	err = t.create(c, s.Name, want)
	if err == nil {
		err = t.connect(c, s.Name, members)
	}
	if err == nil {
		return nil
	}
	// Back to the network as it was. Those that are on the new one keep it from
	// being removed.
	for _, m := range members {
		docker(c, "network", "disconnect", "--force", s.Name, m.id)
	}
	back := removeNamed(c, "network", s.Name)
	if back == nil {
		back = t.create(c, s.Name, old)
	}
	if back == nil {
		back = t.connect(c, s.Name, members)
	}
	if back != nil {
		return fmt.Errorf("%w\nand the network as it was cannot be put back: %w", err, back)
	}
	return err
}

// inSubnet reports whether a container can have the fixed address ip, "" for
// none, on a network of that subnet.
func inSubnet(subnet, ip string) bool {
	if ip == "" {
		return true
	}
	p, err := netip.ParsePrefix(subnet)
	addr, err2 := netip.ParseAddr(ip)
	return err == nil && err2 == nil && p.Contains(addr)
}

// member is a container on a network, running or not.
type member struct {
	id, name string
	aliases  []string
	ip, ip6  string // that it asked for
}

func (network) members(c *resource.Ctx, name string) ([]member, error) {
	all, err := containers(c, "network="+name)
	if err != nil {
		return nil, err
	}
	var out []member
	for _, info := range all {
		// The filter takes a part of a network's ID for its name, too.
		on, is := info.NetworkSettings.Networks[name]
		if !is {
			continue
		}
		m := member{id: info.ID, name: strings.TrimPrefix(info.Name, "/"), ip: on.IPAMConfig.IPv4Address, ip6: on.IPAMConfig.IPv6Address}
		for _, a := range on.Aliases {
			if !strings.HasPrefix(info.ID, a) { // Docker adds that itself
				m.aliases = append(m.aliases, a)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (network) connect(c *resource.Ctx, name string, members []member) error {
	var errs []error
	for _, m := range members {
		args := flags([]string{"network", "connect"}, "--alias", m.aliases...)
		args = flags(args, "--ip", m.ip)
		args = flags(args, "--ip6", m.ip6)
		if _, err := docker(c, append(args, name, m.id)...); err != nil {
			errs = append(errs, fmt.Errorf("put a container back on the network: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (network) Delete(c *resource.Ctx, s *networkSpec, _ struct{}) error {
	return removeNamed(c, "network", s.Name)
}

func (t network) CheckRemovals(c *resource.Ctx, specs []*networkSpec) ([]resource.RemovalCheck, error) {
	return checkRunning(c, len(specs))
}
