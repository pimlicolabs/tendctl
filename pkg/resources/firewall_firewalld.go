package resources

import (
	"errors"
	"fmt"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// firewalld's D-Bus name, object paths and interfaces.
const (
	fwdName       = "org.fedoraproject.FirewallD1"
	fwdPath       = "/org/fedoraproject/FirewallD1"
	fwdConfigPath = fwdPath + "/config"
	fwdZone       = fwdName + ".zone"
	fwdConfig     = fwdName + ".config"
	fwdConfigZone = fwdName + ".config.zone"
	fwdConfigSvc  = fwdName + ".config.service"
)

// firewalldTool is the firewall on the RHEL family. A running firewalld is
// reached over D-Bus with busctl, 40 times faster than firewall-cmd; a
// stopped one is changed with firewall-offline-cmd, whose writes a running
// daemon would overwrite.
type firewalldTool struct{}

func (firewalldTool) name() string      { return "firewalld" }
func (firewalldTool) program() string   { return "firewall-offline-cmd" }
func (firewalldTool) configDir() string { return "/etc/firewalld" }

// fwd is firewalld as one operation finds it: running or not, and its
// default zone.
type fwd struct {
	c       *resource.Ctx
	running bool
	zone    string
	// services holds the ports of the services servicePorts has read.
	services map[string][]string
}

// fwdAnswerWait is how long a running firewalld gets to answer on D-Bus.
// From firewalld 2.0 its unit is Type=simple: systemd says it is active as
// soon as it has started, before it takes its name on the bus.
const fwdAnswerWait = 30 * time.Second

// openFirewalld finds whether firewalld runs, as systemd says, and its
// default zone.
func openFirewalld(c *resource.Ctx) (*fwd, error) {
	f := &fwd{c: c, services: map[string][]string{}}
	if systemdBooted() {
		_, err := c.Exec("systemctl", "is-active", "--quiet", "firewalld")
		if resource.Interrupted(err) {
			return nil, err
		}
		f.running = err == nil
	}
	var err error
	if f.running {
		f.zone, err = f.answer()
	} else {
		f.zone, err = f.offlineLine("--get-default-zone")
	}
	return f, err
}

// answer asks a running firewalld for its default zone, waiting while
// it is not on the bus yet: busctl fails without firewalld's error code.
func (f *fwd) answer() (string, error) {
	deadline := time.Now().Add(fwdAnswerWait)
	for logged := false; ; logged = true {
		zone, err := f.callString(fwdPath, fwdName, "getDefaultZone")
		var fe *fwdError
		if err == nil || !errors.As(err, &fe) || fe.Code != "" || !time.Now().Before(deadline) {
			return zone, err
		}
		if !logged {
			f.c.Logf("waiting: firewalld to answer on D-Bus")
		}
		select {
		case <-f.c.Done():
			return "", err
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// fwdError is a failed firewalld call; Code is firewalld's error code, such
// as ALREADY_ENABLED, when it gave one.
type fwdError struct {
	Code string
	err  error
}

func (e *fwdError) Error() string { return e.err.Error() }
func (e *fwdError) Unwrap() error { return e.err }

// fwdFailed reports whether err is firewalld's error code.
func fwdFailed(err error, code string) bool {
	var fe *fwdError
	return errors.As(err, &fe) && fe.Code == code
}

// fwdCode reads firewalld's error code from busctl's message: "CODE: ...",
// after "Call failed: " from systemd 248 on.
func fwdCode(out string) string {
	text := strings.TrimPrefix(strings.TrimSpace(out), "Call failed: ")
	code, _, ok := strings.Cut(text, ":")
	if !ok || code == "" || strings.IndexFunc(code, func(r rune) bool { return !unicode.IsUpper(r) && r != '_' }) >= 0 {
		return ""
	}
	return code
}

// call calls a firewalld method over D-Bus, never starting firewalld, and
// returns the reply's values.
func (f *fwd) call(path, iface, method string, args ...string) ([]string, error) {
	out, err := f.c.Exec("busctl", append([]string{"--system", "--auto-start=no", "call", fwdName, path, iface, method}, args...)...)
	if err != nil {
		return nil, &fwdError{Code: fwdCode(out), err: err}
	}
	v, err := parseBusctl(out)
	return v, f.c.Misread("busctl", err)
}

// callString calls a method that returns a string or an object path.
func (f *fwd) callString(path, iface, method string, args ...string) (string, error) {
	v, err := f.call(path, iface, method, args...)
	if err != nil {
		return "", err
	}
	if len(v) != 2 || (v[0] != "s" && v[0] != "o") {
		return "", fmt.Errorf("busctl %s: unexpected reply %s", method, f.c.Shown(fmt.Sprintf("%q", v)))
	}
	return v[1], nil
}

// callBool calls a method that returns a boolean.
func (f *fwd) callBool(path, iface, method string, args ...string) (bool, error) {
	v, err := f.call(path, iface, method, args...)
	if err != nil {
		return false, err
	}
	if len(v) != 2 || v[0] != "b" {
		return false, fmt.Errorf("busctl %s: unexpected reply %s", method, f.c.Shown(fmt.Sprintf("%q", v)))
	}
	return v[1] == "true", nil
}

// callStrings calls a method that returns a list of strings, or of ports,
// each a port and a protocol, which come back as "port/protocol".
func (f *fwd) callStrings(path, iface, method string, args ...string) ([]string, error) {
	v, err := f.call(path, iface, method, args...)
	if err != nil {
		return nil, err
	}
	return busctlList(v)
}

// busctlList reads busctl's reply of type as, a(ss), or aas, where each
// port's length, 2, comes before it.
func busctlList(v []string) ([]string, error) {
	if len(v) < 2 {
		return nil, fmt.Errorf("busctl: unexpected reply %q", v)
	}
	n, err := strconv.Atoi(v[1])
	width := map[string]int{"as": 1, "a(ss)": 2, "aas": 3}[v[0]]
	if err != nil || width == 0 || len(v) != 2+n*width {
		return nil, fmt.Errorf("busctl: unexpected reply %q", v)
	}
	out := make([]string, n)
	for i := range n {
		e := v[2+i*width : 2+(i+1)*width]
		if v[0] == "aas" {
			if e[0] != "2" {
				return nil, fmt.Errorf("busctl: unexpected reply %q", v)
			}
			e = e[1:]
		}
		out[i] = strings.Join(e, "/")
	}
	return out, nil
}

// zonePath is the D-Bus object of a zone's permanent configuration.
func (f *fwd) zonePath(zone string) (string, error) {
	return f.callString(fwdConfigPath, fwdConfig, "getZoneByName", "s", zone)
}

// offline runs firewall-offline-cmd, which changes the saved configuration
// of a stopped firewalld.
func (f *fwd) offline(args ...string) (string, error) {
	return f.c.Exec("firewall-offline-cmd", args...)
}

// offlineLine runs a firewall-offline-cmd query that prints one value.
func (f *fwd) offlineLine(args ...string) (string, error) {
	out, err := f.offline(args...)
	if err != nil {
		return "", err
	}
	lines := offlineLines(out)
	if len(lines) != 1 {
		return "", fmt.Errorf("firewall-offline-cmd %s: unexpected output %q", strings.Join(args, " "), f.c.Shown(out))
	}
	return lines[0], nil
}

// offlineLines are the lines of firewall-offline-cmd's output, without
// blank lines and the warnings it may print.
func offlineLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(strings.ToUpper(l), "WARNING:") {
			continue
		}
		lines = append(lines, l)
	}
	return lines
}

// offlineQuery runs a firewall-offline-cmd query: exit 0 is yes, 1 no.
func (f *fwd) offlineQuery(args ...string) (bool, error) {
	_, err := f.offline(args...)
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// target is a zone's saved target.
func (f *fwd) target(zone string) (string, error) {
	if !f.running {
		return f.offlineLine("--zone="+zone, "--get-target")
	}
	p, err := f.zonePath(zone)
	if err != nil {
		return "", err
	}
	return f.callString(p, fwdConfigZone, "getTarget")
}

// setTarget saves the default zone's target, and reloads a running
// firewalld so it takes effect.
func (f *fwd) setTarget(target string) error {
	if !f.running {
		f.c.Logf("firewall-offline-cmd --zone=%s --set-target=%s", f.zone, target)
		_, err := f.offline("--zone="+f.zone, "--set-target="+target)
		return err
	}
	p, err := f.zonePath(f.zone)
	if err != nil {
		return err
	}
	f.c.Logf("firewalld: set the target of zone %s to %s, and reload", f.zone, target)
	if _, err := f.call(p, fwdConfigZone, "setTarget", "s", target); err != nil {
		return err
	}
	return f.reload()
}

// reload loads the saved configuration into a running firewalld.
func (f *fwd) reload() error {
	_, err := f.call(fwdPath, fwdName, "reload")
	return err
}

func (firewalldTool) state(c *resource.Ctx) (fwState, error) {
	f, err := openFirewalld(c)
	if err != nil {
		return fwState{}, err
	}
	target, err := f.target(f.zone)
	if err != nil {
		return fwState{}, err
	}
	if f.running && incomingOf(target) == "deny" {
		live, err := f.liveTarget(f.zone)
		if err != nil {
			return fwState{}, err
		}
		if incomingOf(live) == "allow" {
			target = live
		}
	}
	return fwState{Enabled: unitEnabled(c, "firewalld"), Running: f.running, Incoming: target}, nil
}

// denyIncoming gives the default zone the target "default", which rejects
// what no rule allows. A saved target that refuses it too, such as DROP, is
// kept: it only has to be loaded.
func (t firewalldTool) denyIncoming(c *resource.Ctx) error {
	f, err := openFirewalld(c)
	if err != nil {
		return err
	}
	target, err := f.target(f.zone)
	if err != nil {
		return err
	}
	if incomingOf(target) == "deny" {
		return t.reload(c)
	}
	return f.setTarget("default")
}

func (firewalldTool) turnOn(c *resource.Ctx, enable, start bool) (err error) {
	switch {
	case enable && start:
		_, err = runLogged(c, "systemctl", "enable", "--now", "firewalld")
	case enable:
		_, err = runLogged(c, "systemctl", "enable", "firewalld")
	case start:
		_, err = runLogged(c, "systemctl", "start", "firewalld")
	}
	return err
}

func (firewalldTool) reload(c *resource.Ctx) error {
	f, err := openFirewalld(c)
	if err != nil || !f.running {
		return err
	}
	c.Logf("firewalld: reload")
	return f.reload()
}

// richRule is the rule as firewalld prints it: a rich rule never merges
// with others, as port elements do.
func richRule(r portRule) string {
	port := fmt.Sprintf(`port port="%s" protocol="%s" accept`, r.Port, r.Proto)
	if !r.Source.IsValid() {
		return "rule " + port
	}
	family := "ipv4"
	if r.Source.Addr().Is6() {
		family = "ipv6"
	}
	return fmt.Sprintf(`rule family="%s" source address="%s" %s`, family, sourceText(r.Source), port)
}

func (firewalldTool) readPort(c *resource.Ctx, r portRule) (saved, live bool, err error) {
	f, err := openFirewalld(c)
	if err != nil {
		return false, false, err
	}
	rule := richRule(r)
	if !f.running {
		saved, err = f.offlineQuery("--zone="+f.zone, "--query-rich-rule="+rule)
		return saved, true, err
	}
	p, err := f.zonePath(f.zone)
	if err != nil {
		return false, false, err
	}
	if saved, err = f.callBool(p, fwdConfigZone, "queryRichRule", "s", rule); err != nil {
		return false, false, err
	}
	live, err = f.callBool(fwdPath, fwdZone, "queryRichRule", "ss", f.zone, rule)
	return saved, live, err
}

// addPort adds the rule to the running firewall, unless it is live already,
// as a rule added without --permanent is, and saves it. It is saved last: a
// failure leaves no saved rule, which the next plan would take for one that
// was there before tend.
func (firewalldTool) addPort(c *resource.Ctx, r portRule) error {
	f, err := openFirewalld(c)
	if err != nil {
		return err
	}
	rule := richRule(r)
	if !f.running {
		c.Logf("firewall-offline-cmd --zone=%s --add-rich-rule=%s", f.zone, rule)
		_, err := f.offline("--zone="+f.zone, "--add-rich-rule="+rule)
		return err
	}
	p, err := f.zonePath(f.zone)
	if err != nil {
		return err
	}
	c.Logf("firewalld: add %s to zone %s", rule, f.zone)
	if err := f.addLive(rule); err != nil {
		return err
	}
	_, err = f.call(p, fwdConfigZone, "addRichRule", "s", rule)
	return err
}

// addLive adds a rule to the running firewall only.
func (f *fwd) addLive(rule string) error {
	_, err := f.call(fwdPath, fwdZone, "addRichRule", "ssi", f.zone, rule, "0")
	if fwdFailed(err, "ALREADY_ENABLED") {
		return nil
	}
	return err
}

func (firewalldTool) addLive(c *resource.Ctx, r portRule) error {
	f, err := openFirewalld(c)
	if err != nil || !f.running {
		return err
	}
	c.Logf("firewalld: add %s to zone %s, runtime only", richRule(r), f.zone)
	return f.addLive(richRule(r))
}

// deletePort removes the saved rule and the live one.
func (firewalldTool) deletePort(c *resource.Ctx, r portRule) error {
	f, err := openFirewalld(c)
	if err != nil {
		return err
	}
	rule := richRule(r)
	if !f.running {
		c.Logf("firewall-offline-cmd --zone=%s --remove-rich-rule=%s", f.zone, rule)
		_, err := f.offline("--zone="+f.zone, "--remove-rich-rule="+rule)
		return err
	}
	p, err := f.zonePath(f.zone)
	if err != nil {
		return err
	}
	c.Logf("firewalld: remove %s from zone %s", rule, f.zone)
	if _, err := f.call(p, fwdConfigZone, "removeRichRule", "s", rule); err != nil && !fwdFailed(err, "NOT_ENABLED") {
		return err
	}
	if _, err := f.call(fwdPath, fwdZone, "removeRichRule", "ss", f.zone, rule); err != nil && !fwdFailed(err, "NOT_ENABLED") {
		return err
	}
	return nil
}

// fwdZoneRules is what a zone's configuration, saved or live, lets in: what
// its target does with the rest, its ports and services, and its rich
// rules.
type fwdZoneRules struct {
	Target                string
	Ports, Services, Rich []string
}

// savedRules reads a zone's saved configuration.
func (f *fwd) savedRules(zone string) (fwdZoneRules, error) {
	target, err := f.target(zone)
	z := fwdZoneRules{Target: target}
	if err != nil {
		return z, err
	}
	if !f.running {
		for _, q := range []struct {
			opt  string
			to   *[]string
			list bool
		}{{"--list-ports", &z.Ports, false}, {"--list-services", &z.Services, false}, {"--list-rich-rules", &z.Rich, true}} {
			out, err := f.offline("--zone="+zone, q.opt)
			if err != nil {
				return z, err
			}
			for _, l := range offlineLines(out) {
				if q.list {
					*q.to = append(*q.to, l)
				} else {
					*q.to = append(*q.to, strings.Fields(l)...)
				}
			}
		}
		return z, nil
	}
	p, err := f.zonePath(zone)
	if err != nil {
		return z, err
	}
	err = f.lists(&z, p, fwdConfigZone)
	return z, err
}

// liveRules reads what a zone of a running firewalld has in force.
func (f *fwd) liveRules(zone string) (fwdZoneRules, error) {
	target, err := f.liveTarget(zone)
	z := fwdZoneRules{Target: target}
	if err != nil {
		return z, err
	}
	err = f.lists(&z, fwdPath, fwdZone, "s", zone)
	return z, err
}

// liveTarget is a zone's target in force in a running firewalld: a saved
// one is not until the next reload.
func (f *fwd) liveTarget(zone string) (string, error) {
	// (version, name, description, unused, target, ...)
	v, err := f.call(fwdPath, fwdName, "getZoneSettings", "s", zone)
	if err != nil {
		return "", err
	}
	if len(v) < 6 || !strings.HasPrefix(v[0], "(sssbs") {
		return "", fmt.Errorf("busctl getZoneSettings: unexpected reply %q", v)
	}
	return v[5], nil
}

// lists reads a zone's ports, services and rich rules, from its saved
// configuration's object, or the live ones, whose methods take the zone.
func (f *fwd) lists(z *fwdZoneRules, path, iface string, args ...string) (err error) {
	if z.Ports, err = f.callStrings(path, iface, "getPorts", args...); err != nil {
		return err
	}
	if z.Services, err = f.callStrings(path, iface, "getServices", args...); err != nil {
		return err
	}
	z.Rich, err = f.callStrings(path, iface, "getRichRules", args...)
	return err
}

// servicePorts lists a service's saved ports, "port/protocol".
func (f *fwd) servicePorts(name string) ([]string, error) {
	ports, ok := f.services[name]
	if ok {
		return ports, nil
	}
	if f.running {
		p, err := f.callString(fwdConfigPath, fwdConfig, "getServiceByName", "s", name)
		if err != nil {
			return nil, err
		}
		if ports, err = f.callStrings(p, fwdConfigSvc, "getPorts"); err != nil {
			return nil, err
		}
	} else {
		out, err := f.offline("--service="+name, "--get-ports")
		if err != nil {
			return nil, err
		}
		ports = strings.Fields(strings.Join(offlineLines(out), " "))
	}
	f.services[name] = ports
	return ports, nil
}

// ruleSets: the default zone's saved rules, and those a running firewalld
// has in force, which rules added or removed without --permanent make
// another set. Each says when the interface with the default route is in
// another zone, which judges what comes in there.
func (firewalldTool) ruleSets(c *resource.Ctx) (saved ruleSet, live *ruleSet, err error) {
	f, err := openFirewalld(c)
	if err != nil {
		return saved, nil, err
	}
	iface, err := defaultRouteInterface(procRoot)
	if err != nil {
		return saved, nil, err
	}
	if saved, err = f.zoneSet(iface, f.savedZone, f.savedRules); err != nil {
		return saved, nil, err
	}
	if f.running {
		set, err := f.zoneSet(iface, f.liveZone, f.liveRules)
		if err != nil {
			return saved, nil, err
		}
		live = &set
	}
	return saved, live, nil
}

// zoneSet is the default zone's rules, with those of the zone iface is in
// when that is another one.
func (f *fwd) zoneSet(iface string, zoneOf func(string) (string, error), rules func(string) (fwdZoneRules, error)) (ruleSet, error) {
	z, err := rules(f.zone)
	if err != nil {
		return ruleSet{}, err
	}
	set := f.ruleSet(z)
	if iface == "" {
		return set, nil
	}
	zone, err := zoneOf(iface)
	if err != nil {
		return set, fmt.Errorf("find firewalld's zone of %s: %w", iface, err)
	}
	if zone == "" || zone == f.zone {
		return set, nil
	}
	if z, err = rules(zone); err != nil {
		return set, fmt.Errorf("read firewalld's zone %s, which %s is in: %w", zone, iface, err)
	}
	set.other = &otherZone{ruleSet: f.ruleSet(z), iface: iface, zone: zone, dflt: f.zone}
	return set, nil
}

// liveZone is the zone iface is in now, "" for the default one.
func (f *fwd) liveZone(iface string) (string, error) {
	return f.callString(fwdPath, fwdZone, "getZoneOfInterface", "s", iface)
}

// savedZone is the zone iface is in once firewalld starts or reloads, ""
// for the default one: NetworkManager's for its connections, whatever
// firewalld saved, else firewalld's.
func (f *fwd) savedZone(iface string) (string, error) {
	if zone, ok, err := f.networkManagerZone(iface); ok || err != nil {
		return zone, err
	}
	if f.running {
		return f.callString(fwdConfigPath, fwdConfig, "getZoneOfInterface", "s", iface)
	}
	out, err := f.offline("--get-zone-of-interface=" + iface)
	lines := offlineLines(out)
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 2 && slices.Equal(lines, []string{"no zone"}) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(lines) != 1 {
		return "", fmt.Errorf("firewall-offline-cmd --get-zone-of-interface: unexpected output %q", f.c.Shown(out))
	}
	return lines[0], nil
}

// networkManagerZone is the zone in iface's NetworkManager connection, ""
// for the default one. ok is false when NetworkManager gives iface none: it
// does not run or manage it, or only shows what others set up ("externally").
func (f *fwd) networkManagerZone(iface string) (zone string, ok bool, err error) {
	if !systemdBooted() {
		return "", false, nil
	}
	if _, err := f.c.Exec("systemctl", "is-active", "--quiet", "NetworkManager"); resource.Interrupted(err) {
		return "", false, err
	} else if err != nil {
		return "", false, nil
	}
	nmcli := func(args ...string) (string, error) {
		out, err := f.c.Output(resource.Command{Name: "nmcli", Args: args, Env: []string{"LC_ALL=C"}})
		return strings.TrimSpace(out), err
	}
	out, err := nmcli("-g", "GENERAL.STATE,GENERAL.CON-UUID", "device", "show", iface)
	if err != nil {
		return "", false, err
	}
	state, uuid, _ := strings.Cut(out, "\n")
	if uuid == "" || strings.Contains(state, "externally") {
		return "", false, nil
	}
	zone, err = nmcli("-g", "connection.zone", "connection", "show", "uuid", uuid)
	return zone, err == nil, err
}

func (f *fwd) ruleSet(z fwdZoneRules) ruleSet {
	return ruleSet{
		accept: incomingOf(z.Target) == "allow",
		lets: func(n int, v6 bool, without []portRule) (bool, error) {
			return z.lets(n, v6, without, f.servicePorts)
		},
	}
}

// lets is ruleSet.lets over a zone's rules: a port or service, or a rich
// rule that accepts, covers the port, and no rich rule that refuses it from
// everywhere comes before. firewalld applies rich rules by priority, the
// lowest first, and of one priority those that refuse first; ports and
// services come at priority 0, after its rich rules that refuse.
func (z fwdZoneRules) lets(n int, v6 bool, without []portRule, servicePorts func(string) ([]string, error)) (bool, error) {
	covered := func(service string) (bool, error) {
		ports, err := servicePorts(service)
		return slices.ContainsFunc(ports, func(p string) bool { return tcpCovers(p, n) }), err
	}
	accepted, refused := math.MaxInt, math.MaxInt
	for _, rule := range z.Rich {
		tokens := richTokens(rule)
		if slices.ContainsFunc(without, func(r portRule) bool { return slices.Equal(tokens, richTokens(richRule(r))) }) {
			continue
		}
		accepts, refuses := richVerdict(tokens, v6)
		if !accepts && !refuses {
			continue
		}
		ok, err := richCovers(tokens, n, covered)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		if accepts {
			accepted = min(accepted, richPriority(tokens))
		} else {
			refused = min(refused, richPriority(tokens))
		}
	}
	if accepted < refused {
		return true, nil
	}
	if refused <= 0 {
		return false, nil
	}
	if slices.ContainsFunc(z.Ports, func(p string) bool { return tcpCovers(p, n) }) {
		return true, nil
	}
	for _, s := range z.Services {
		if ok, err := covered(s); ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

// tcpCovers reports whether "port/protocol" covers TCP port n.
func tcpCovers(pp string, n int) bool {
	port, proto, _ := strings.Cut(pp, "/")
	return proto == "tcp" && portCovers(port, n)
}

// richTokens splits a rich rule into its words and attributes, an
// attribute as name=value, unquoted.
func richTokens(rule string) []string {
	var tokens []string
	for i := 0; i < len(rule); {
		if rule[i] == ' ' {
			i++
			continue
		}
		j := i
		for j < len(rule) && rule[j] != ' ' && rule[j] != '=' {
			j++
		}
		if j < len(rule) && rule[j] == '=' {
			name := rule[i:j]
			j++
			var value string
			if j < len(rule) && rule[j] == '"' {
				end := strings.IndexByte(rule[j+1:], '"')
				if end < 0 {
					end = len(rule) - j - 1
				}
				value, j = rule[j+1:j+1+end], j+2+end
			} else {
				k := j
				for k < len(rule) && rule[k] != ' ' {
					k++
				}
				value, j = rule[j:k], k
			}
			tokens = append(tokens, name+"="+value)
		} else {
			tokens = append(tokens, rule[i:j])
		}
		i = j
	}
	return tokens
}

// richVerdict reports what a rich rule does with new connections of the
// family that its element covers: accept them, from somewhere, or refuse
// them, from everywhere. It is neither for a rule that names a destination,
// inverts something or only logs, or that refuses some alone.
func richVerdict(tokens []string, v6 bool) (accepts, refuses bool) {
	other := "family=ipv6"
	if v6 {
		other = "family=ipv4"
	}
	has := func(t string) bool { return slices.Contains(tokens, t) }
	if has("NOT") || has("destination") || has(other) {
		return false, false
	}
	return has("accept"), (has("reject") || has("drop")) && !has("source") && !has("limit")
}

// richPriority is a rich rule's priority, 0 when it names none.
func richPriority(tokens []string) int {
	for _, t := range tokens {
		if v, ok := strings.CutPrefix(t, "priority="); ok {
			p, _ := strconv.Atoi(v)
			return p
		}
	}
	return 0
}

// richCovers reports whether a rich rule's element covers TCP port n: a
// port, service or protocol. A rule without an element covers every port.
func richCovers(tokens []string, n int, serviceCovers func(string) (bool, error)) (bool, error) {
	for i, t := range tokens {
		attrs := map[string]string{}
		for _, a := range tokens[i+1:] {
			k, v, ok := strings.Cut(a, "=")
			if !ok {
				break
			}
			attrs[k] = v
		}
		switch t {
		case "port":
			return attrs["protocol"] == "tcp" && portCovers(attrs["port"], n), nil
		case "protocol":
			return attrs["value"] == "tcp", nil
		case "service":
			return serviceCovers(attrs["name"])
		case "source-port", "forward-port", "icmp-block", "icmp-type", "masquerade", "tcp-mss-clamp":
			return false, nil
		}
	}
	return true, nil
}

// parseBusctl splits busctl call's reply as it prints it into its
// signature and values: strings unquoted, their C escapes undone, other
// values as printed. An array's length comes before its elements.
func parseBusctl(out string) ([]string, error) {
	var v []string
	for i := 0; i < len(out); {
		switch c := out[i]; {
		case c == ' ' || c == '\n' || c == '\t':
			i++
		case c == '"':
			s, n, err := unescapeBusctl(out[i+1:])
			if err != nil {
				return nil, fmt.Errorf("busctl reply %q: %w", out, err)
			}
			v = append(v, s)
			i += 1 + n
		default:
			j := i
			for j < len(out) && out[j] != ' ' && out[j] != '\n' && out[j] != '\t' {
				j++
			}
			v = append(v, out[i:j])
			i = j
		}
	}
	return v, nil
}

// unescapeBusctl reads a quoted string up to its closing quote, undoing
// systemd's cescape: \a \b \f \n \r \t \v \\ \" \' and octal \ooo, and
// \xhh. It returns the string and the bytes read, the quote included.
func unescapeBusctl(s string) (string, int, error) {
	var b strings.Builder
	simple := map[byte]byte{'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\', '"': '"', '\'': '\''}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), i + 1, nil
		case '\\':
			if i+1 >= len(s) {
				return "", 0, errors.New("unterminated escape")
			}
			if c, ok := simple[s[i+1]]; ok {
				b.WriteByte(c)
				i++
				continue
			}
			base, digits := 8, s[i+1:min(i+4, len(s))]
			if s[i+1] == 'x' {
				base, digits = 16, s[i+2:min(i+4, len(s))]
			}
			if len(digits) != map[int]int{8: 3, 16: 2}[base] {
				return "", 0, fmt.Errorf("bad escape at %q", s[i:])
			}
			c, err := strconv.ParseUint(digits, base, 8)
			if err != nil {
				return "", 0, fmt.Errorf("bad escape at %q", s[i:])
			}
			b.WriteByte(byte(c))
			i += len(digits)
			if base == 16 {
				i++
			}
		default:
			b.WriteByte(s[i])
		}
	}
	return "", 0, errors.New("unterminated string")
}
