package resources

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// ufw's files: its own settings, the defaults it reads with them, and the
// saved user rules, IPv4 and IPv6.
const (
	ufwConf     = "/etc/ufw/ufw.conf"
	ufwDefaults = "/etc/default/ufw"
	ufwRules4   = "/etc/ufw/user.rules"
	ufwRules6   = "/etc/ufw/user6.rules"
)

// ufwIPv6Dir exists when the kernel has IPv6; ufw writes IPv6 rules only
// then. Unit tests point it elsewhere.
var ufwIPv6Dir = "/proc/sys/net/ipv6"

// ufwTool is the firewall on the Debian family. tend reads ufw's saved
// rules from its tuple files and changes them with its commands, which keep
// the files and the live chains together.
type ufwTool struct{}

func (ufwTool) name() string      { return "ufw" }
func (ufwTool) program() string   { return "ufw" }
func (ufwTool) configDir() string { return "/etc/ufw" }

// ufwSetting is a line ufw reads a setting from: ufw matches this at the
// start of each line of ufw.conf and /etc/default/ufw.
var ufwSetting = regexp.MustCompile(`^\w+="?\w+"?`)

// ufwSettings reads ufw's settings from a file's content as ufw does:
// keys lowercased, values unquoted, the last one winning. Values keep
// their case.
func ufwSettings(content string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		if !ufwSetting.MatchString(line) {
			continue
		}
		f := strings.Split(strings.TrimSpace(line), "=")
		out[strings.ToLower(f[0])] = strings.Trim(f[1], `"'`)
	}
	return out
}

// readUfwSettings reads a settings file; a missing one has none.
func readUfwSettings(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	return ufwSettings(string(b)), err
}

// ufwStatusActive reports whether ufw status says the firewall is loaded.
func ufwStatusActive(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "Status: active" {
			return true
		}
	}
	return false
}

func (ufwTool) state(c *resource.Ctx) (fwState, error) {
	conf, err := readUfwSettings(ufwConf)
	if err != nil {
		return fwState{}, err
	}
	defaults, err := readUfwSettings(ufwDefaults)
	if err != nil {
		return fwState{}, err
	}
	out, err := c.Exec("ufw", "status")
	if err != nil {
		return fwState{}, err
	}
	return fwState{
		Enabled:  strings.EqualFold(conf["enabled"], "yes") && unitEnabled(c, "ufw"),
		Running:  ufwStatusActive(out),
		Incoming: defaults["default_input_policy"],
	}, nil
}

func (ufwTool) denyIncoming(c *resource.Ctx) error {
	return ufwRun(c, false, "default", "deny", "incoming")
}

// turnOn: ufw enable loads the rules and sets ENABLED=yes in ufw.conf,
// which ufw.service reads at boot.
func (ufwTool) turnOn(c *resource.Ctx, st fwState) error {
	conf, err := readUfwSettings(ufwConf)
	if err != nil {
		return err
	}
	if !st.Running || !strings.EqualFold(conf["enabled"], "yes") {
		if _, err := runLogged(c, "ufw", "--force", "enable"); err != nil {
			return err
		}
	}
	if !unitEnabled(c, "ufw") {
		_, err = runLogged(c, "systemctl", "enable", "ufw")
	}
	return err
}

// ufwRun runs a ufw command that changes its saved rules or defaults,
// such as "allow ...", "delete allow ..." or "default deny incoming".
// While ENABLED=yes ufw changes the running firewall too, and on at boot
// but stopped (its rules not loaded, as systemctl stop ufw leaves it) it
// cannot: a rule's change fails after saving its IPv4 half, and a
// default's change starts the firewall. Then, and for a rule's dormant
// IPv6 half (ufw keeps no IPv6 rules now, and refuses to change them),
// tend runs ufw as while off, on ufwView: it changes its saved files only,
// as the next start loads them.
func ufwRun(c *resource.Ctx, dormant bool, args ...string) error {
	why := "ufw keeps no IPv6 rules now (IPV6 in /etc/default/ufw)"
	if !dormant {
		stopped, err := ufwOnButStopped(c)
		if err != nil {
			return err
		}
		if !stopped {
			_, err := runLogged(c, "ufw", args...)
			return err
		}
		why = "ufw is on at boot but stopped"
	}
	c.Logf("ufw %s, on its saved rules only: %s", strings.Join(args, " "), why)
	dir, err := ufwView(dormant)
	if dir != "" {
		defer os.RemoveAll(dir)
	}
	if err != nil {
		return err
	}
	_, err = c.Exec("ufw", append([]string{"--datadir=" + dir}, args...)...)
	return err
}

// ufwOnButStopped reports whether ufw is on at boot (ENABLED=yes) while
// its rules are not loaded. ufw status is run only when ENABLED=yes: it
// fails where ufw cannot run, as in a container.
func ufwOnButStopped(c *resource.Ctx) (bool, error) {
	conf, err := readUfwSettings(ufwConf)
	if err != nil || !strings.EqualFold(conf["enabled"], "yes") {
		return false, err
	}
	out, err := c.Exec("ufw", "status")
	if err != nil {
		return false, err
	}
	return !ufwStatusActive(out), nil
}

// ufwLock is the lock every ufw command takes.
const ufwLock = "/run/ufw.lock"

// ufwView makes a data directory for ufw --datadir in which ufw runs as
// while off: its etc/ufw links to the files of /etc/ufw but ufw.conf, a
// copy that ends with ENABLED=no; its etc/default/ufw links to
// /etc/default/ufw, or, with ipv6, is a copy that ends with IPV6=yes, so
// ufw keeps IPv6 rules; its lib/ufw/ufw.lock links to ufw's lock. ufw
// takes a setting's last value and writes through the links, so it changes
// its saved rules and defaults in place, under its own lock, and never the
// running firewall; /etc/ufw/ufw.conf and /etc/default/ufw stay as they
// are. The caller removes the directory, also after an error.
func ufwView(ipv6 bool) (string, error) {
	dir, err := os.MkdirTemp("/run", "tend-ufw-")
	if err != nil {
		return "", err
	}
	etc := filepath.Join(dir, "etc", "ufw")
	for _, d := range []string{etc, filepath.Join(dir, "etc", "default"), filepath.Join(dir, "lib", "ufw")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return dir, err
		}
	}
	entries, err := os.ReadDir(filepath.Dir(ufwConf))
	if err != nil {
		return dir, err
	}
	for _, e := range entries {
		if e.Name() == filepath.Base(ufwConf) {
			continue
		}
		if err := os.Symlink(filepath.Join(filepath.Dir(ufwConf), e.Name()), filepath.Join(etc, e.Name())); err != nil {
			return dir, err
		}
	}
	appendSetting := func(src, dst, line string) error {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, append(b, "\n"+line+"\n"...), 0o644)
	}
	if err := appendSetting(ufwConf, filepath.Join(etc, "ufw.conf"), "ENABLED=no"); err != nil {
		return dir, err
	}
	defaults := filepath.Join(dir, "etc", "default", "ufw")
	if ipv6 {
		err = appendSetting(ufwDefaults, defaults, "IPV6=yes")
	} else {
		err = os.Symlink(ufwDefaults, defaults)
	}
	if err != nil {
		return dir, err
	}
	return dir, os.Symlink(ufwLock, filepath.Join(dir, "lib", "ufw", "ufw.lock"))
}

func (u ufwTool) reload(c *resource.Ctx) error {
	st, err := u.state(c)
	if err != nil || !st.Running {
		return err
	}
	_, err = runLogged(c, "ufw", "reload")
	return err
}

// ufwTuple is one rule of a user rules file, from its "### tuple ###"
// line: action proto dport dst sport src [dapp sapp] dir [comment=<hex>].
type ufwTuple struct {
	// Action is the action and its logging: "allow", "deny_log",
	// "limit_log-all", "route:allow"...
	Action, Proto, DPort, Dst, SPort, Src string
	// App is set for an application profile's rule (dapp and sapp).
	App bool
	Dir string
	// Text is the tuple as ufw wrote it, its comment included.
	Text string
}

// parseUfwTuples reads the tuples of a user rules file.
func parseUfwTuples(content string) []ufwTuple {
	var out []ufwTuple
	for _, line := range strings.Split(content, "\n") {
		rest, ok := strings.CutPrefix(line, "### tuple ### ")
		if !ok {
			continue
		}
		if t, ok := parseUfwTuple(rest); ok {
			out = append(out, t)
		}
	}
	return out
}

// parseUfwTuple reads a tuple from the text after "### tuple ### ".
func parseUfwTuple(text string) (ufwTuple, bool) {
	f := strings.Fields(text)
	t := ufwTuple{Text: text}
	if n := len(f); n > 0 && strings.HasPrefix(f[n-1], "comment=") {
		f = f[:n-1]
	}
	switch len(f) {
	case 7:
		t.Dir = f[6]
	case 9:
		t.App, t.Dir = true, f[8]
	default:
		return t, false
	}
	t.Action, t.Proto, t.DPort, t.Dst, t.SPort, t.Src = f[0], f[1], f[2], f[3], f[4], f[5]
	return t, true
}

func readUfwTuples(path string) ([]ufwTuple, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return parseUfwTuples(string(b)), err
}

// ufwAny is the network of every address of the family, as ufw writes it.
func ufwAny(v6 bool) netip.Prefix {
	if v6 {
		return netip.MustParsePrefix("::/0")
	}
	return netip.MustParsePrefix("0.0.0.0/0")
}

// ufwAddr parses an address or network of a tuple; ufw writes a single
// address bare.
func ufwAddr(s string) (netip.Prefix, bool) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p, err == nil
	}
	a, err := netip.ParseAddr(s)
	return netip.PrefixFrom(a, a.BitLen()), err == nil
}

// inSlot reports whether t is r's rule in the file of family v6 whatever
// its action, logging and comment: ufw keeps one rule there, and ufw allow
// replaces a deny, reject or limit rule in it, where it stands.
func (t ufwTuple) inSlot(r portRule, v6 bool) bool {
	if t.App || strings.HasPrefix(t.Action, "route:") || t.Proto != r.Proto || t.DPort != ufwPort(r.Port) ||
		t.SPort != "any" || t.Dir != "in" {
		return false
	}
	dst, ok := ufwAddr(t.Dst)
	if !ok || dst != ufwAny(v6) {
		return false
	}
	src, ok := ufwAddr(t.Src)
	want := r.Source
	if !want.IsValid() {
		want = ufwAny(v6)
	}
	return ok && src == want
}

// allows reports whether t allows, logged or not: ufw allow would only
// rewrite its logging and comment, so tend takes it as the rule.
func (t ufwTuple) allows() bool {
	action, _, _ := strings.Cut(t.Action, "_")
	return action == "allow"
}

// allowsSSH reports whether t lets new TCP connections reach port n:
// allow or limit, logged or not, incoming on any interface, whatever the
// addresses, application rules included.
func (t ufwTuple) allowsSSH(n int) bool {
	action, _, _ := strings.Cut(t.Action, "_log")
	if action != "allow" && action != "limit" {
		return false
	}
	return (t.Dir == "in" || strings.HasPrefix(t.Dir, "in_")) && t.SPort == "any" && t.covers(n)
}

// covers reports whether t is about TCP connections to port n.
func (t ufwTuple) covers(n int) bool {
	if t.Proto != "tcp" && t.Proto != "any" {
		return false
	}
	if t.DPort == "any" {
		return true
	}
	for _, p := range strings.Split(t.DPort, ",") {
		if portCovers(p, n) {
			return true
		}
	}
	return false
}

// shutsSSH reports whether t keeps every new TCP connection from port n: a
// deny or reject, logged or not, incoming from anywhere to anywhere.
func (t ufwTuple) shutsSSH(n int, v6 bool) bool {
	action, _, _ := strings.Cut(t.Action, "_log")
	if action != "deny" && action != "reject" || t.Dir != "in" || t.SPort != "any" {
		return false
	}
	src, okSrc := ufwAddr(t.Src)
	dst, okDst := ufwAddr(t.Dst)
	return okSrc && okDst && src == ufwAny(v6) && dst == ufwAny(v6) && t.covers(n)
}

// ufwPort is a port or range as ufw writes it: "A" or "A:B".
func ufwPort(port string) string { return strings.ReplaceAll(port, "-", ":") }

// ufwHalf is one half of a rule, IPv4 or IPv6, and the tuple in its slot,
// nil for none. kept: ufw keeps the half's rules now. An IPv6 half is
// dormant while ufw keeps no IPv6 rules (IPV6=no in /etc/default/ufw): ufw
// then neither loads nor changes user6.rules, and loads it again once
// IPV6=yes.
type ufwHalf struct {
	v6    bool
	kept  bool
	tuple *ufwTuple
}

// needed reports whether r is saved only with this half: each half ufw
// keeps, and an IPv6 source's, which ufw refuses to add while it keeps no
// IPv6 rules.
func (h ufwHalf) needed(r portRule) bool { return h.kept || r.Source.IsValid() }

// ufwHalves lists the halves of r, without their tuples: IPv4 unless the
// source is IPv6; IPv6 unless the source is IPv4, and, without a source,
// while the kernel has IPv6, as ufw writes none otherwise. ufw keeps IPv6
// rules while IPV6=yes and the kernel has IPv6.
func ufwHalves(r portRule, ipv6 string, kernelIPv6 bool) []ufwHalf {
	var halves []ufwHalf
	if r.v4() {
		halves = append(halves, ufwHalf{kept: true})
	}
	if r.v6() && (r.Source.IsValid() || kernelIPv6) {
		halves = append(halves, ufwHalf{v6: true, kept: strings.EqualFold(ipv6, "yes") && kernelIPv6})
	}
	return halves
}

// ufwFind reads the halves of r, with their tuples.
func ufwFind(r portRule) ([]ufwHalf, error) {
	defaults, err := readUfwSettings(ufwDefaults)
	if err != nil {
		return nil, err
	}
	_, statErr := os.Stat(ufwIPv6Dir)
	halves := ufwHalves(r, defaults["ipv6"], statErr == nil)
	for i, h := range halves {
		path := ufwRules4
		if h.v6 {
			path = ufwRules6
		}
		tuples, err := readUfwTuples(path)
		if err != nil {
			return nil, err
		}
		if j := slices.IndexFunc(tuples, func(t ufwTuple) bool { return t.inSlot(r, h.v6) }); j >= 0 {
			halves[i].tuple = &tuples[j]
		}
	}
	return halves, nil
}

// readPort: the rule is saved when a half it needs has an allow, and live
// in full when each has one. One half alone is what ufw allow made while
// ufw kept no IPv6 rules, or from 0.0.0.0/0.
func (ufwTool) readPort(_ *resource.Ctx, r portRule) (saved, live bool, err error) {
	halves, err := ufwFind(r)
	if err != nil {
		return false, false, err
	}
	saved, live = ufwSaved(r, halves)
	return saved, live, nil
}

// ufwSaved is readPort's decision over r's halves.
func ufwSaved(r portRule, halves []ufwHalf) (saved, live bool) {
	live = true
	for _, h := range halves {
		if h.needed(r) {
			ok := h.tuple != nil && h.tuple.allows()
			saved, live = saved || ok, live && ok
		}
	}
	return saved, live
}

// ufwCommand is a ufw command's arguments; dormant: it changes a dormant
// IPv6 half, which ufwRun runs ufw for as if it kept IPv6 rules.
type ufwCommand struct {
	args    []string
	dormant bool
}

// ufwCommands are the ufw commands that change r's halves, each by its verb
// in verbs, the words before the rule, such as "allow" or "delete allow
// log"; nil leaves the half alone. They are a single command, from any, when
// the rule has no source, every half ufw keeps has the same verb and no
// dormant half has one, as ufw then changes the halves it keeps; else one
// command per half, from that half's every address or the source, so the
// other half is left as it is.
func ufwCommands(r portRule, halves []ufwHalf, verbs [][]string) []ufwCommand {
	args := func(verb []string, from string) []string {
		return append(slices.Clone(verb), "proto", r.Proto, "from", from, "to", "any", "port", ufwPort(r.Port))
	}
	same := !r.Source.IsValid()
	var first []string
	for i, h := range halves {
		switch {
		case !h.kept:
			same = same && verbs[i] == nil
		case first == nil:
			first = verbs[i]
			same = same && first != nil
		default:
			same = same && slices.Equal(verbs[i], first)
		}
	}
	if same && first != nil {
		return []ufwCommand{{args: args(first, "any")}}
	}
	var out []ufwCommand
	for i, h := range halves {
		if verbs[i] == nil {
			continue
		}
		from := ufwAny(h.v6).String()
		if r.Source.IsValid() {
			from = sourceText(r.Source)
		}
		out = append(out, ufwCommand{args: args(verbs[i], from), dormant: !h.kept})
	}
	return out
}

// ufwAddVerbs add r: an allow for each half it needs without one, which
// replaces a deny, reject or limit rule in its slot. A half that allows
// already is left alone, its logging and comment kept.
func ufwAddVerbs(r portRule, halves []ufwHalf) [][]string {
	verbs := make([][]string, len(halves))
	for i, h := range halves {
		if h.needed(r) && (h.tuple == nil || !h.tuple.allows()) {
			verbs[i] = []string{"allow"}
		}
	}
	return verbs
}

// ufwDeleteVerbs delete the allow in each half, logged or not, as ufw
// delete matches the logging too. A rule of another action there was made
// since by hand, and stays.
func ufwDeleteVerbs(halves []ufwHalf) [][]string {
	verbs := make([][]string, len(halves))
	for i, h := range halves {
		if h.tuple != nil && h.tuple.allows() {
			_, logType, _ := strings.Cut(h.tuple.Action, "_")
			verbs[i] = append([]string{"delete", "allow"}, strings.Fields(logType)...)
		}
	}
	return verbs
}

// addPort adds the halves of the rule that do not allow yet. An IPv6
// source's half while ufw keeps no IPv6 rules fails with ufw's own message.
func (ufwTool) addPort(c *resource.Ctx, r portRule) error {
	halves, err := ufwFind(r)
	if err != nil {
		return err
	}
	verbs := ufwAddVerbs(r, halves)
	for i, h := range halves {
		if verbs[i] != nil && h.tuple != nil {
			c.Logf("ufw allow replaces the rule %q", h.tuple.Text)
		}
	}
	for _, cmd := range ufwCommands(r, halves, verbs) {
		if err := ufwRun(c, false, cmd.args...); err != nil {
			return err
		}
	}
	return nil
}

// deletePort deletes both halves, a dormant IPv6 one too, so the rule does
// not come back once IPv6 is on again.
func (ufwTool) deletePort(c *resource.Ctx, r portRule) error {
	halves, err := ufwFind(r)
	if err != nil {
		return err
	}
	for _, cmd := range ufwCommands(r, halves, ufwDeleteVerbs(halves)) {
		if err := ufwRun(c, cmd.dormant, cmd.args...); err != nil {
			return err
		}
	}
	return nil
}

// addLive adds the half that is missing: ufw's saved rules are live
// whenever it runs.
func (u ufwTool) addLive(c *resource.Ctx, r portRule) error { return u.addPort(c, r) }

// ruleSets: ufw's saved rules are those in force.
func (ufwTool) ruleSets(*resource.Ctx) (ruleSet, *ruleSet, error) {
	defaults, err := readUfwSettings(ufwDefaults)
	if err != nil {
		return ruleSet{}, nil, err
	}
	v4, err := readUfwTuples(ufwRules4)
	if err != nil {
		return ruleSet{}, nil, err
	}
	// Without its IPv6 rules, ufw lets no IPv6 connection in.
	var v6 []ufwTuple
	if _, err := os.Stat(ufwIPv6Dir); err == nil && strings.EqualFold(defaults["ipv6"], "yes") {
		if v6, err = readUfwTuples(ufwRules6); err != nil {
			return ruleSet{}, nil, err
		}
	}
	return ruleSet{
		accept: incomingOf(defaults["default_input_policy"]) == "allow",
		lets: func(n int, ipv6 bool, without *portRule) (bool, error) {
			if ipv6 {
				return ufwLets(v6, n, true, without), nil
			}
			return ufwLets(v4, n, false, without), nil
		},
	}, nil, nil
}

// ufwLets is ruleSet.lets over one family's tuples, which ufw applies in
// order, as deletePort of without, if any, leaves them.
func ufwLets(tuples []ufwTuple, n int, v6 bool, without *portRule) bool {
	for _, t := range tuples {
		switch {
		case without != nil && t.inSlot(*without, v6) && t.allows():
		case t.allowsSSH(n):
			return true
		case t.shutsSSH(n, v6):
			return false
		}
	}
	return false
}
