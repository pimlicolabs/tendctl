package resources

import (
	"errors"
	"fmt"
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
}

// fwdAnswerWait is how long a running firewalld gets to answer on D-Bus.
// From firewalld 2.0 its unit is Type=simple: systemd says it is active as
// soon as it has started, before it takes its name on the bus.
const fwdAnswerWait = 30 * time.Second

// openFirewalld finds whether firewalld runs, as systemd says, and its
// default zone.
func openFirewalld(c *resource.Ctx) (*fwd, error) {
	f := &fwd{c: c}
	if systemdBooted() {
		_, err := c.Exec("systemctl", "is-active", "--quiet", "firewalld")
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
	return parseBusctl(out)
}

// callString calls a method that returns a string or an object path.
func (f *fwd) callString(path, iface, method string, args ...string) (string, error) {
	v, err := f.call(path, iface, method, args...)
	if err != nil {
		return "", err
	}
	if len(v) != 2 || (v[0] != "s" && v[0] != "o") {
		return "", fmt.Errorf("busctl %s: unexpected reply %q", method, v)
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
		return false, fmt.Errorf("busctl %s: unexpected reply %q", method, v)
	}
	return v[1] == "true", nil
}

// callStrings calls a method that returns a list of strings, or of pairs
// of strings (a port and a protocol), which come back as "port/protocol".
func (f *fwd) callStrings(path, iface, method string, args ...string) ([]string, error) {
	v, err := f.call(path, iface, method, args...)
	if err != nil {
		return nil, err
	}
	return busctlList(v)
}

// busctlList reads busctl's reply of type as or a(ss).
func busctlList(v []string) ([]string, error) {
	if len(v) < 2 {
		return nil, fmt.Errorf("busctl: unexpected reply %q", v)
	}
	n, err := strconv.Atoi(v[1])
	width := map[string]int{"as": 1, "a(ss)": 2}[v[0]]
	if err != nil || width == 0 || len(v) != 2+n*width {
		return nil, fmt.Errorf("busctl: unexpected reply %q", v)
	}
	out := make([]string, n)
	for i := range n {
		out[i] = strings.Join(v[2+i*width:2+(i+1)*width], "/")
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
		return "", fmt.Errorf("firewall-offline-cmd %s: unexpected output %q", strings.Join(args, " "), out)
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

// setTarget saves a zone's target, and reloads a running firewalld so it
// takes effect.
func (f *fwd) setTarget(zone, target string) error {
	if !f.running {
		f.c.Logf("firewall-offline-cmd --zone=%s --set-target=%s", zone, target)
		_, err := f.offline("--zone="+zone, "--set-target="+target)
		return err
	}
	p, err := f.zonePath(zone)
	if err != nil {
		return err
	}
	f.c.Logf("firewalld: set the target of zone %s to %s, and reload", zone, target)
	if _, err := f.call(p, fwdConfigZone, "setTarget", "s", target); err != nil {
		return err
	}
	_, err = f.call(fwdPath, fwdName, "reload")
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
	return fwState{Enabled: unitEnabled(c, "firewalld"), Running: f.running, Incoming: target, Zone: f.zone}, nil
}

// denyIncoming gives the default zone the target "default", which rejects
// what no rule allows.
func (firewalldTool) denyIncoming(c *resource.Ctx, st fwState) error {
	f, err := openFirewalld(c)
	if err != nil {
		return err
	}
	return f.setTarget(f.zone, "default")
}

func (firewalldTool) turnOn(c *resource.Ctx, st fwState) error {
	if st.Enabled && st.Running {
		return nil
	}
	_, err := runLogged(c, "systemctl", "enable", "--now", "firewalld")
	return err
}

func (t firewalldTool) restore(c *resource.Ctx, d firewallData) error {
	st, err := t.state(c)
	if err != nil {
		return err
	}
	if !d.Running && st.Running {
		if _, err := runLogged(c, "systemctl", "stop", "firewalld"); err != nil {
			return err
		}
	}
	if !d.Enabled && st.Enabled {
		if _, err := runLogged(c, "systemctl", "disable", "firewalld"); err != nil {
			return err
		}
	}
	if d.Zone == "" || d.Incoming == "" {
		return nil
	}
	f, err := openFirewalld(c)
	if err != nil {
		return err
	}
	target, err := f.target(d.Zone)
	if err != nil || target == d.Incoming {
		return err
	}
	return f.setTarget(d.Zone, d.Incoming)
}

func (firewalldTool) reload(c *resource.Ctx) error {
	f, err := openFirewalld(c)
	if err != nil || !f.running {
		return err
	}
	c.Logf("firewalld: reload")
	_, err = f.call(fwdPath, fwdName, "reload")
	return err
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

// addPort saves the rule, then adds it to the running firewall unless it
// is live already, as a rule added without --permanent is; D records that,
// so removal leaves it. A failed runtime add takes back the saved rule it
// added.
func (firewalldTool) addPort(c *resource.Ctx, r portRule) (portData, error) {
	f, err := openFirewalld(c)
	if err != nil {
		return portData{}, err
	}
	rule := richRule(r)
	if !f.running {
		c.Logf("firewall-offline-cmd --zone=%s --add-rich-rule=%s", f.zone, rule)
		_, err := f.offline("--zone="+f.zone, "--add-rich-rule="+rule)
		return portData{}, err
	}
	p, err := f.zonePath(f.zone)
	if err != nil {
		return portData{}, err
	}
	live, err := f.callBool(fwdPath, fwdZone, "queryRichRule", "ss", f.zone, rule)
	if err != nil {
		return portData{}, err
	}
	c.Logf("firewalld: add %s to zone %s", rule, f.zone)
	_, err = f.call(p, fwdConfigZone, "addRichRule", "s", rule)
	added := err == nil
	if err != nil && !fwdFailed(err, "ALREADY_ENABLED") {
		return portData{}, err
	}
	if live {
		return portData{Live: true}, nil
	}
	if err := f.addLive(rule); err != nil {
		if added {
			f.call(p, fwdConfigZone, "removeRichRule", "s", rule)
		}
		return portData{}, err
	}
	return portData{}, nil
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

// deletePort removes the saved rule, and the live one unless it was live
// before tend.
func (firewalldTool) deletePort(c *resource.Ctx, r portRule, d portData) error {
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
	if d.Live {
		c.Logf("firewalld: remove %s from zone %s, saved only: it was live before tend", rule, f.zone)
	} else {
		c.Logf("firewalld: remove %s from zone %s", rule, f.zone)
	}
	if _, err := f.call(p, fwdConfigZone, "removeRichRule", "s", rule); err != nil && !fwdFailed(err, "NOT_ENABLED") {
		return err
	}
	if d.Live {
		return nil
	}
	if _, err := f.call(fwdPath, fwdZone, "removeRichRule", "ss", f.zone, rule); err != nil && !fwdFailed(err, "NOT_ENABLED") {
		return err
	}
	return nil
}

// fwdZoneRules is what a zone's saved configuration allows: its ports and
// services, and its rich rules.
type fwdZoneRules struct {
	Ports, Services, Rich []string
}

// zoneRules reads the default zone's saved configuration.
func (f *fwd) zoneRules() (fwdZoneRules, error) {
	var z fwdZoneRules
	if !f.running {
		zone := "--zone=" + f.zone
		for _, q := range []struct {
			opt  string
			to   *[]string
			list bool
		}{{"--list-ports", &z.Ports, false}, {"--list-services", &z.Services, false}, {"--list-rich-rules", &z.Rich, true}} {
			out, err := f.offline(zone, q.opt)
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
	p, err := f.zonePath(f.zone)
	if err != nil {
		return z, err
	}
	if z.Ports, err = f.callStrings(p, fwdConfigZone, "getPorts"); err != nil {
		return z, err
	}
	if z.Services, err = f.callStrings(p, fwdConfigZone, "getServices"); err != nil {
		return z, err
	}
	z.Rich, err = f.callStrings(p, fwdConfigZone, "getRichRules")
	return z, err
}

// servicePorts lists a service's saved ports, "port/protocol".
func (f *fwd) servicePorts(name string) ([]string, error) {
	if !f.running {
		out, err := f.offline("--service="+name, "--get-ports")
		if err != nil {
			return nil, err
		}
		return strings.Fields(strings.Join(offlineLines(out), " ")), nil
	}
	p, err := f.callString(fwdConfigPath, fwdConfig, "getServiceByName", "s", name)
	if err != nil {
		return nil, err
	}
	return f.callStrings(p, fwdConfigSvc, "getPorts")
}

// sshBlocked: a removal deletes the saved rule, whatever was live.
func (firewalldTool) sshBlocked(c *resource.Ctx, ports []int, del *portRemoval) (int, error) {
	f, err := openFirewalld(c)
	if err != nil {
		return 0, err
	}
	z, err := f.zoneRules()
	if err != nil {
		return 0, err
	}
	var skip []string
	if del != nil {
		skip = richTokens(richRule(del.rule))
	}
	return fwdSSHBlocked(z, ports, skip, f.servicePorts)
}

// fwdSSHBlocked is sshBlocked's decision over the default zone's saved
// rules: a port element, or a service, covering the port, or a rich rule
// whose port or service does, other than the rule skip (tokens).
func fwdSSHBlocked(z fwdZoneRules, ports []int, skip []string, servicePorts func(string) ([]string, error)) (int, error) {
	cache := map[string][]string{}
	serviceCovers := func(name string, n int) (bool, error) {
		sp, ok := cache[name]
		if !ok {
			var err error
			if sp, err = servicePorts(name); err != nil {
				return false, err
			}
			cache[name] = sp
		}
		return slices.ContainsFunc(sp, func(p string) bool { return tcpCovers(p, n) }), nil
	}
	for _, n := range ports {
		allowed := slices.ContainsFunc(z.Ports, func(p string) bool { return tcpCovers(p, n) })
		for _, rule := range z.Rich {
			if allowed {
				break
			}
			tokens := richTokens(rule)
			if skip != nil && slices.Equal(tokens, skip) {
				continue
			}
			ok, err := richAllows(tokens, n, serviceCovers)
			if err != nil {
				return 0, err
			}
			allowed = ok
		}
		for _, s := range z.Services {
			if allowed {
				break
			}
			ok, err := serviceCovers(s, n)
			if err != nil {
				return 0, err
			}
			allowed = ok
		}
		if !allowed {
			return n, nil
		}
	}
	return 0, nil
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

// richAllows reports whether a rich rule lets new IPv4 TCP connections
// reach port n from somewhere: it accepts, is not IPv6 only, names no
// destination and inverts nothing, and its port, service or protocol
// element covers the port.
func richAllows(tokens []string, n int, serviceCovers func(string, int) (bool, error)) (bool, error) {
	if !slices.Contains(tokens, "accept") {
		return false, nil
	}
	for _, t := range tokens {
		if t == "NOT" || t == "destination" || t == `family=ipv6` {
			return false, nil
		}
	}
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
			if attrs["protocol"] == "tcp" && portCovers(attrs["port"], n) {
				return true, nil
			}
		case "protocol":
			if attrs["value"] == "tcp" {
				return true, nil
			}
		case "service":
			if ok, err := serviceCovers(attrs["name"], n); ok || err != nil {
				return ok, err
			}
		}
	}
	return false, nil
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
