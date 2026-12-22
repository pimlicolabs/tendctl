package resources

import (
	"encoding/hex"
	"errors"
	"fmt"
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

func (ufwTool) denyIncoming(c *resource.Ctx, _ fwState) error {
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

// ufwPolicy maps an incoming policy to ufw default's word for it.
var ufwPolicy = map[string]string{"ACCEPT": "allow", "DROP": "deny", "REJECT": "reject"}

func (u ufwTool) restore(c *resource.Ctx, d firewallData) error {
	st, err := u.state(c)
	if err != nil {
		return err
	}
	conf, err := readUfwSettings(ufwConf)
	if err != nil {
		return err
	}
	switch {
	case !d.Running && !d.Enabled:
		// Off now and at boot: ufw disable unloads the rules and sets
		// ENABLED=no.
		if st.Running || strings.EqualFold(conf["enabled"], "yes") {
			if _, err := runLogged(c, "ufw", "disable"); err != nil {
				return err
			}
		}
	case !d.Running:
		// On at boot, but stopped, as systemctl stop ufw leaves it.
		if st.Running {
			if err := ufwStop(c); err != nil {
				return err
			}
		}
	case !d.Enabled && unitEnabled(c, "ufw"):
		if _, err := runLogged(c, "systemctl", "disable", "ufw"); err != nil {
			return err
		}
	}
	// After the state: ufw changes the default in the running firewall
	// only while it runs, and saves it alone while it is off or stopped.
	word := ufwPolicy[strings.ToUpper(d.Incoming)]
	if word == "" || strings.EqualFold(st.Incoming, d.Incoming) {
		return nil
	}
	return ufwRun(c, false, "default", word, "incoming")
}

// ufwInitScript is ufw's boot script, which ufw.service runs. ufw-init itself
// reads its functions from /lib/ufw.
const ufwInitScript = "/lib/ufw/ufw-init"

// ufwStop unloads ufw's rules as ufw.service's ExecStop does, keeping
// ENABLED=yes, so ufw starts again at boot: systemctl stop ufw while the
// unit is active, else ufw-init stop, as the rules were loaded by ufw
// enable, outside the unit.
func ufwStop(c *resource.Ctx) error {
	if systemdBooted() {
		if _, err := c.Exec("systemctl", "is-active", "--quiet", "ufw"); err == nil {
			_, err := runLogged(c, "systemctl", "stop", "ufw")
			return err
		}
	}
	_, err := runLogged(c, ufwInitScript, "stop")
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
	// Comment is the rule's comment, hex-encoded as ufw writes it.
	Comment string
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
	t := ufwTuple{}
	if n := len(f); n > 0 && strings.HasPrefix(f[n-1], "comment=") {
		t.Comment = strings.TrimPrefix(f[n-1], "comment=")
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

// String is a rule's tuple as ufw writes it, for a tuple without an
// application.
func (t ufwTuple) String() string {
	s := strings.Join([]string{t.Action, t.Proto, t.DPort, t.Dst, t.SPort, t.Src, t.Dir}, " ")
	if t.Comment != "" {
		s += " comment=" + t.Comment
	}
	return s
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
// allow or limit, logged or not, incoming on any interface, from anywhere
// to anywhere, application rules included.
func (t ufwTuple) allowsSSH(n int) bool {
	action, _, _ := strings.Cut(t.Action, "_log")
	if action != "allow" && action != "limit" {
		return false
	}
	if t.Dir != "in" && !strings.HasPrefix(t.Dir, "in_") {
		return false
	}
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

// readPort: the rule is saved when each half it needs has an allow.
func (ufwTool) readPort(_ *resource.Ctx, r portRule) (saved, live bool, err error) {
	halves, err := ufwFind(r)
	if err != nil {
		return false, false, err
	}
	return !slices.ContainsFunc(halves, func(h ufwHalf) bool {
		return h.needed(r) && (h.tuple == nil || !h.tuple.allows())
	}), true, nil
}

// ufwOp is a ufw command on a half of a rule: its words before the rule,
// such as "allow", "delete allow log" or "deny log", and its comment, as
// text. A nil verb leaves the half alone.
type ufwOp struct {
	verb    []string
	comment string
}

// ufwCommand is a ufw command's arguments; dormant: it changes a dormant
// IPv6 half, which ufwRun runs ufw for as if it kept IPv6 rules.
type ufwCommand struct {
	args    []string
	dormant bool
}

// ufwCommands are the ufw commands that run ops, one per half, on r: a
// single command, from any, when the rule has no source, every half ufw
// keeps needs the same and no dormant half needs any, as ufw then changes
// the halves it keeps; else one command per half, from that half's every
// address or the source, so the other half is left as it is.
func ufwCommands(r portRule, halves []ufwHalf, ops []ufwOp) []ufwCommand {
	args := func(op ufwOp, from string) []string {
		a := append(slices.Clone(op.verb), "proto", r.Proto, "from", from, "to", "any", "port", ufwPort(r.Port))
		if op.comment != "" {
			a = append(a, "comment", op.comment)
		}
		return a
	}
	same := !r.Source.IsValid()
	var first *ufwOp
	for i, h := range halves {
		switch {
		case !h.kept:
			same = same && ops[i].verb == nil
		case first == nil:
			first = &ops[i]
			same = same && first.verb != nil
		default:
			same = same && slices.Equal(ops[i].verb, first.verb) && ops[i].comment == first.comment
		}
	}
	if same && first != nil {
		return []ufwCommand{{args: args(*first, "any")}}
	}
	var out []ufwCommand
	for i, h := range halves {
		if ops[i].verb == nil {
			continue
		}
		from := ufwAny(h.v6).String()
		if r.Source.IsValid() {
			from = sourceText(r.Source)
		}
		out = append(out, ufwCommand{args: args(ops[i], from), dormant: !h.kept})
	}
	return out
}

// ufwAddOps are the operations that add r: an allow for each half it needs
// without one, which replaces a deny, reject or limit rule in its slot. A
// half that allows already is left alone, its logging and comment kept.
func ufwAddOps(r portRule, halves []ufwHalf) []ufwOp {
	ops := make([]ufwOp, len(halves))
	for i, h := range halves {
		if h.needed(r) && (h.tuple == nil || !h.tuple.allows()) {
			ops[i].verb = []string{"allow"}
		}
	}
	return ops
}

// addPort adds the halves of the rule that do not allow yet, in one call,
// and records the tuple each half had, a dormant one's too, for removal.
// An IPv6 source's half while ufw keeps no IPv6 rules fails with ufw's own
// message.
func (ufwTool) addPort(c *resource.Ctx, r portRule) (portData, error) {
	halves, err := ufwFind(r)
	if err != nil {
		return portData{}, err
	}
	var d portData
	for _, h := range halves {
		if h.tuple == nil {
			continue
		}
		if h.needed(r) && !h.tuple.allows() {
			c.Logf("ufw allow replaces the rule %q: removal puts it back", h.tuple.String())
		}
		if h.v6 {
			d.IPv6 = h.tuple.String()
		} else {
			d.IPv4 = h.tuple.String()
		}
	}
	for _, cmd := range ufwCommands(r, halves, ufwAddOps(r, halves)) {
		if err := ufwRun(c, false, cmd.args...); err != nil {
			return portData{}, err
		}
	}
	return d, nil
}

// ufwUndo decides how removal undoes tend's change to a half, from the
// tuple the half had before tend's Create (before, "" for none) and the
// one in its slot now (now, nil for none): the operation, and the tuple it
// leaves there. A half tend added loses its allow, logged or not, as ufw
// delete matches the logging too; a rule of another action there now is a
// person's, and stays. A half that allowed before is left alone. A rule of
// another action, which ufw allow replaced, is put back with its logging
// and comment, unless it is there already.
func ufwUndo(before string, now *ufwTuple) (ufwOp, *ufwTuple, error) {
	if before == "" {
		if now == nil || !now.allows() {
			return ufwOp{}, now, nil
		}
		_, logType, _ := strings.Cut(now.Action, "_")
		return ufwOp{verb: append([]string{"delete", "allow"}, strings.Fields(logType)...)}, nil, nil
	}
	t, ok := parseUfwTuple(before)
	if !ok {
		return ufwOp{}, nil, fmt.Errorf("ufw rule %q, recorded before tend, cannot be read", before)
	}
	if t.allows() || now != nil && now.String() == t.String() {
		return ufwOp{}, now, nil
	}
	comment, err := hex.DecodeString(t.Comment)
	if err != nil {
		return ufwOp{}, nil, fmt.Errorf("ufw rule %q, recorded before tend, has a comment that cannot be read", before)
	}
	action, logType, _ := strings.Cut(t.Action, "_")
	return ufwOp{verb: append([]string{action}, strings.Fields(logType)...), comment: string(comment)}, &t, nil
}

// ufwDeleteOps are the operations that undo r's halves from d (ufwUndo).
func ufwDeleteOps(halves []ufwHalf, d portData) ([]ufwOp, error) {
	ops := make([]ufwOp, len(halves))
	for i, h := range halves {
		before := d.IPv4
		if h.v6 {
			before = d.IPv6
		}
		op, _, err := ufwUndo(before, h.tuple)
		if err != nil {
			return nil, err
		}
		ops[i] = op
	}
	return ops, nil
}

// deletePort deletes the halves tend added and puts back the rules ufw
// allow replaced, a dormant IPv6 half's too, so the rule does not come
// back once IPv6 is on again. Deleting a rule that is gone already
// succeeds.
func (ufwTool) deletePort(c *resource.Ctx, r portRule, d portData) error {
	halves, err := ufwFind(r)
	if err != nil {
		return err
	}
	ops, err := ufwDeleteOps(halves, d)
	if err != nil {
		return err
	}
	for _, cmd := range ufwCommands(r, halves, ops) {
		if err := ufwRun(c, cmd.dormant, cmd.args...); err != nil {
			return err
		}
	}
	return nil
}

// addLive: ufw's saved rules are live whenever it runs.
func (ufwTool) addLive(*resource.Ctx, portRule) error { return nil }

func (ufwTool) sshBlocked(_ *resource.Ctx, ports []int, del *portRemoval) (int, error) {
	tuples, err := readUfwTuples(ufwRules4)
	if err != nil {
		return 0, err
	}
	if del != nil {
		if tuples, err = ufwAfterDelete(tuples, del.rule, del.data); err != nil {
			return 0, err
		}
	}
	return ufwSSHBlocked(tuples, ports), nil
}

// ufwAfterDelete returns the IPv4 tuples as deletePort(r, d) leaves them
// (ufwUndo).
func ufwAfterDelete(tuples []ufwTuple, r portRule, d portData) ([]ufwTuple, error) {
	i := slices.IndexFunc(tuples, func(t ufwTuple) bool { return t.inSlot(r, false) })
	var now *ufwTuple
	if i >= 0 {
		now = &tuples[i]
	}
	_, after, err := ufwUndo(d.IPv4, now)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(tuples)
	switch {
	case i < 0 && after != nil:
		out = append(out, *after)
	case i >= 0 && after == nil:
		out = slices.Delete(out, i, i+1)
	case i >= 0:
		out[i] = *after
	}
	return out, nil
}

// ufwSSHBlocked is sshBlocked's decision over the IPv4 tuples.
func ufwSSHBlocked(tuples []ufwTuple, ports []int) int {
	for _, n := range ports {
		if !slices.ContainsFunc(tuples, func(t ufwTuple) bool { return t.allowsSSH(n) }) {
			return n
		}
	}
	return 0
}
