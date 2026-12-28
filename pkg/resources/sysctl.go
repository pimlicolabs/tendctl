package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SysctlSpec is a kernel parameter.
type SysctlSpec struct {
	Key   string `hcl:"key" json:"key" doc:"The key, as sysctl -a prints it: \"vm.swappiness\", or \"net.ipv4.conf.eth0/100.forwarding\", where a slash is a dot inside a name. The slash form, \"net/ipv4/conf/eth0.100/forwarding\", is accepted too."`
	Value string `hcl:"value" json:"value" doc:"The value as /proc/sys prints it, with every field of a multi-value key, such as \"1024 65000\", and numbers in decimal. Runs of whitespace count as one space. A stable_secret can have any form of an IPv6 address. For a secret key, net.ipv4.tcp_fastopen_key or a stable_secret, plans show only its SHA-256 and the drop-in is readable by root alone: pass it with env() or a variable."`
}

func (s *SysctlSpec) Normalize() error {
	key, err := sysctlKey(s.Key)
	if err != nil {
		return err
	}
	if key == "kernel.hostname" {
		return errors.New("kernel.hostname is the host's name: use a hostname resource")
	}
	s.Key = key
	if s.Value, err = sysctlValue(s.Value); err != nil {
		return err
	}
	s.Value, err = sysctlSecretForm(key, s.Value)
	return err
}

var (
	sysctlTop  = regexp.MustCompile(`^[a-z]+$`)
	sysctlPart = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

// sysctlSwap turns a key in the slash form into the dot form, and back:
// when the first separator is a slash, every dot and slash swap, as
// systemd-sysctl and procps read keys.
func sysctlSwap(key string) string {
	if i := strings.IndexAny(key, "./"); i < 0 || key[i] == '.' {
		return key
	}
	return swapDots(key)
}

// swapDots swaps every dot and slash.
func swapDots(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '.':
			return '/'
		case '/':
			return '.'
		}
		return r
	}, s)
}

// sysctlKey returns the canonical form of a key: dots separate, and a slash
// is a dot inside a name. Each name must stay a plain name under /proc/sys:
// no whitespace, =, ;, #, globs, leading -, and no empty, . or .. part.
func sysctlKey(key string) (string, error) {
	k := sysctlSwap(key)
	parts := strings.Split(k, ".")
	ok := len(parts) >= 2 && sysctlTop.MatchString(parts[0])
	for _, p := range parts {
		ok = ok && sysctlPart.MatchString(strings.ReplaceAll(p, "/", "."))
	}
	if !ok {
		return "", fmt.Errorf(`key %q must be a sysctl key, such as "vm.swappiness" or "net/ipv4/conf/eth0.100/forwarding"`, key)
	}
	return k, nil
}

// sysctlFields joins the fields of a value with one space. The kernel
// separates the fields of a multi-value key with tabs and reads any ASCII
// whitespace between them.
func sysctlFields(v string) string {
	return strings.Join(strings.FieldsFunc(v, asciiSpace), " ")
}

func asciiSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// sysctlValue checks a value and returns its fields joined by one space.
func sysctlValue(v string) (string, error) {
	if !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return unicode.IsControl(r) && !asciiSpace(r) }) {
		return "", errors.New("value must be text")
	}
	v = sysctlFields(v)
	if v == "" {
		return "", errors.New("value must not be empty")
	}
	return v, nil
}

// sysctlRoot is the host's root, under which the type reads and writes
// every path. Unit tests point it at a temporary directory.
var sysctlRoot = "/"

func (s *SysctlSpec) procPath() string {
	return filepath.Join(sysctlRoot, "proc/sys", swapDots(s.Key))
}

// dropInPath is the drop-in's path: % stands for a slash, which keys hold
// no other way. The drop-ins are applied in the order of their names, at
// boot and by udev for a new interface: a key that sets others sorts before
// every other key, so that a sysctl for one of those has the last word.
func (s *SysctlSpec) dropInPath() string {
	name := "tend-"
	if setsOthers(s.Key) {
		name += "00-"
	}
	return filepath.Join(sysctlRoot, "etc/sysctl.d", name+strings.ReplaceAll(s.Key, "/", "%")+".conf")
}

// sysctlChange is a key that the kernel changes when another one is written.
type sysctlChange struct {
	// by is written, key changes. "<if>" is an interface, the same one in
	// both; "*" can be "all" and "default" as well.
	by, key string
	// to returns what key, which held cur, holds after value was written.
	to func(value, cur string) string
	// anew: only when the write gives by another value.
	anew bool
	// tied: the two cannot each have a value of their own. They are two names
	// of one variable, or one of them is always 0.
	tied bool
}

// sysctlChanges lists what kernels 4.18 and 7.3 were seen to change when a key
// was written. Each key that holds a number was tried, but for those whose write
// does something or can harm the host, and those of modules other than
// nf_conntrack, br_netfilter, ip_vs, vrf and 8021q; and so were a congestion
// control and a stable_secret. Left out is what hardly any file sets: the second
// names of vm.nr_hugepages, of net.mptcp.pm_type, of the limits of fanotify and
// of xfs, and of the net.*.neigh keys that also come in milliseconds or bytes,
// the parts of kernel.watchdog, and what kernel.latencytop and
// net.netfilter.nf_conntrack_log_invalid turn on.
var sysctlChanges = []sysctlChange{
	{by: "fs.inotify.max_user_instances", key: "user.max_inotify_instances", to: sameValue, tied: true},
	{by: "fs.inotify.max_user_watches", key: "user.max_inotify_watches", to: sameValue, tied: true},
	{by: "net.ipv4.ip_forward", key: "net.ipv4.conf.*.forwarding", to: sameValue, anew: true},
	{by: "net.ipv4.ip_forward", key: "net.ipv4.conf.all.accept_redirects", to: oppositeValue, anew: true},
	{by: "net.ipv4.conf.all.forwarding", key: "net.ipv4.ip_forward", to: sameValue, tied: true},
	{by: "net.ipv4.conf.all.forwarding", key: "net.ipv4.conf.*.forwarding", to: sameValue, anew: true},
	{by: "net.ipv4.conf.all.forwarding", key: "net.ipv4.conf.all.accept_redirects", to: oppositeValue, anew: true},
	{by: "net.ipv4.tcp_congestion_control", key: "net.ipv4.tcp_allowed_congestion_control", to: joinedValue},
	{by: "net.ipv6.conf.all.addr_gen_mode", key: "net.ipv6.conf.*.addr_gen_mode", to: sameValue},
	{by: "net.ipv6.conf.all.disable_ipv6", key: "net.ipv6.conf.*.disable_ipv6", to: sameValue},
	{by: "net.ipv6.conf.all.force_forwarding", key: "net.ipv6.conf.<if>.force_forwarding", to: sameValue, anew: true},
	{by: "net.ipv6.conf.all.forwarding", key: "net.ipv6.conf.*.forwarding", to: sameValue},
	{by: "net.ipv6.conf.all.forwarding", key: "net.ipv6.conf.<if>.force_forwarding", to: zeroByZero},
	{by: "net.ipv6.conf.all.ignore_routes_with_linkdown", key: "net.ipv6.conf.*.ignore_routes_with_linkdown", to: sameValue},
	{by: "net.ipv6.conf.default.stable_secret", key: "net.ipv6.conf.<if>.addr_gen_mode", to: stablePrivacy},
	{by: "net.ipv6.conf.<if>.stable_secret", key: "net.ipv6.conf.<if>.addr_gen_mode", to: stablePrivacy},
	{by: "net.netfilter.nf_conntrack_max", key: "net.nf_conntrack_max", to: sameValue, tied: true},
	{by: "net.nf_conntrack_max", key: "net.netfilter.nf_conntrack_max", to: sameValue, tied: true},
	{by: "user.max_inotify_instances", key: "fs.inotify.max_user_instances", to: sameValue, tied: true},
	{by: "user.max_inotify_watches", key: "fs.inotify.max_user_watches", to: sameValue, tied: true},
	{by: "vm.dirty_bytes", key: "vm.dirty_ratio", to: zeroValue, anew: true, tied: true},
	{by: "vm.dirty_ratio", key: "vm.dirty_bytes", to: zeroValue, anew: true, tied: true},
	{by: "vm.dirty_background_bytes", key: "vm.dirty_background_ratio", to: zeroValue, anew: true, tied: true}, // it takes no 0
	{by: "vm.dirty_background_ratio", key: "vm.dirty_background_bytes", to: zeroValue, tied: true},
	{by: "vm.overcommit_kbytes", key: "vm.overcommit_ratio", to: zeroValue, tied: true},
	{by: "vm.overcommit_ratio", key: "vm.overcommit_kbytes", to: zeroValue, tied: true},
}

func sameValue(value, _ string) string { return value }

func zeroValue(string, string) string { return "0" }

func oppositeValue(value, _ string) string {
	if value == "0" {
		return "1"
	}
	return "0"
}

// zeroByZero is a key that a 0 resets, and any other value leaves.
func zeroByZero(value, cur string) string {
	if value == "0" {
		return "0"
	}
	return cur
}

// joinedValue is a list that value is in from then on.
func joinedValue(value, cur string) string {
	if slices.Contains(strings.Fields(cur), value) {
		return cur
	}
	return cur + " " + value
}

// stablePrivacy is the addr_gen_mode that a stable_secret turns on.
func stablePrivacy(string, string) string { return "2" }

// sysctlMatch reports whether key is one of pattern, a by or key of
// sysctlChanges, and returns the interface that stands for the "<if>" or "*".
func sysctlMatch(pattern, key string) (iface string, ok bool) {
	ps, ks := strings.Split(pattern, "."), strings.Split(key, ".")
	if len(ps) != len(ks) {
		return "", false
	}
	for i, p := range ps {
		switch {
		case p == "*", p == "<if>" && ks[i] != "all" && ks[i] != "default":
			iface = ks[i]
		case p != ks[i]:
			return "", false
		}
	}
	return iface, true
}

// setsOthers reports whether the kernel, when the key is written, changes
// other keys that can have a value of their own.
func setsOthers(key string) bool {
	return slices.ContainsFunc(sysctlChanges, func(c sysctlChange) bool {
		_, ok := sysctlMatch(c.by, key)
		return ok && !c.tied
	})
}

// sysctlChangers returns the keys that change key when they are written.
func sysctlChangers(key string) []string {
	var by []string
	for _, c := range sysctlChanges {
		if iface, ok := sysctlMatch(c.key, key); ok {
			if k := strings.Replace(c.by, "<if>", iface, 1); k != key {
				by = append(by, k)
			}
		}
	}
	return by
}

// sysctlLive holds the values of some keys.
type sysctlLive map[string]string

// write gives a key a value, and those of the others that the kernel changes
// along with it theirs.
func (live sysctlLive) write(key, value string) {
	anew := live[key] != value
	live[key] = value
	for _, c := range sysctlChanges {
		iface, ok := sysctlMatch(c.by, key)
		if !ok || c.anew && !anew {
			continue
		}
		for k, cur := range live {
			if of, ok := sysctlMatch(c.key, k); ok && k != key && (iface == "" || iface == of) {
				live[k] = c.to(value, cur)
			}
		}
	}
}

func (s *SysctlSpec) dropIn() string { return s.Key + " = " + s.Value + "\n" }

// sysctlSecret reports whether a key's value is a secret, which the kernel
// lets root alone read (mode 0600): the key TCP Fast Open cookies are made
// with, and the one IPv6 stable-privacy addresses are made with.
func sysctlSecret(key string) bool { return key == tfoKey || isStableSecret(key) }

const tfoKey = "net.ipv4.tcp_fastopen_key"

func isStableSecret(key string) bool {
	parts := strings.Split(key, ".")
	return len(parts) == 5 && parts[0] == "net" && parts[1] == "ipv6" && parts[2] == "conf" && parts[4] == "stable_secret"
}

var (
	tfoKeys  = regexp.MustCompile(`^[0-9a-f]{1,8}(-[0-9a-f]{1,8}){3}(,[0-9a-f]{1,8}(-[0-9a-f]{1,8}){3})?$`)
	tfoGroup = regexp.MustCompile(`[0-9a-f]+`)
)

// sysctlSecretForm returns the value of a secret key as the kernel prints
// it, every digit written out and in lower case, and that of another key as
// it is. Plans compare digests of a secret, and an error shows no more of
// it: neither would tell that only the form differs.
func sysctlSecretForm(key, v string) (string, error) {
	switch {
	case isStableSecret(key):
		addr, err := netip.ParseAddr(v)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", errors.New("value must be an IPv6 address without a zone")
		}
		return addr.StringExpanded(), nil
	case key == tfoKey:
		v = strings.ToLower(v)
		if !tfoKeys.MatchString(v) {
			return "", errors.New(`value must be a key as /proc/sys prints it, four groups of eight hexadecimal digits joined by "-", or two such keys joined by ","`)
		}
		return tfoGroup.ReplaceAllStringFunc(v, func(g string) string { return strings.Repeat("0", 8-len(g)) + g }), nil
	}
	return v, nil
}

// isValue reports whether v, as a file sets it, gives the key s.Value.
func (s *SysctlSpec) isValue(v string) bool {
	form, err := sysctlSecretForm(s.Key, sysctlFields(v))
	return err == nil && form == s.Value
}

// shown is a value of the key, or a drop-in's content, as plans, state and
// messages show it: a secret key's as its digest.
func (s *SysctlSpec) shown(v string) string {
	if v == "" || !sysctlSecret(s.Key) {
		return v
	}
	return "sha256:" + sha256Hex([]byte(v))
}

type sysctlObserved struct {
	// Value is the live value, fields joined by one space; empty when the
	// key does not exist, as before its module is loaded. A secret key's
	// is "sha256:" and the hex digest of it.
	Value string `json:"value"`
	// DropIn is the drop-in's content; empty when it is absent. A secret
	// key's is "sha256:" and the hex digest of it.
	DropIn string `json:"drop_in"`
}

type sysctlImpl struct{}

// Sysctl manages a kernel parameter.
var Sysctl = resource.Define[SysctlSpec, sysctlObserved, struct{}]("sysctl",
	"A kernel parameter: its live value in /proc/sys, and a drop-in, /etc/sysctl.d/tend-<key>.conf, that sets it at boot, over the files that sort before it. For a key that makes the kernel change others, such as net.ipv4.ip_forward or net.ipv6.conf.all.disable_ipv6, it is tend-00-<key>.conf, so that a sysctl for one of those others wins at boot too. An apply fails when a file applied after the drop-in sets the key to another value, or sets a key that changes it, as net.ipv4.conf.all.forwarding does net.ipv4.ip_forward: one sorting after it, ufw's sysctl file while ufw is enabled, or, where tuned is installed, /etc/sysctl.conf, which tuned applies last at each start. It also fails when an earlier file sets the key to the same value and a key that changes it is set after that line: at boot only the first of two equal lines counts, not the drop-in. It fails too when a later file has the line -<key>, without a value, which takes the drop-in out of what is applied at boot. Where tuned runs with reapply_sysctl off, or with the key in its reapply_sysctl_exclude, the value of its profile wins at each start: set the key in a tuned profile instead. A key that a module provides, such as net.bridge.bridge-nf-call-iptables, needs the module loaded first: a kernel_module in depends_on. When setting the value makes the kernel change the key of another sysctl in the config, as net.ipv4.ip_forward does net.ipv4.conf.all.accept_redirects, that one is put back in the same apply. Removing it deletes the drop-in; the live value stays until something sets it, such as the next boot.",
	false, sysctlImpl{})

func (sysctlImpl) ID(s *SysctlSpec) string { return s.Key }

// Setting: every key has a value.
func (sysctlImpl) Setting(*resource.Ctx, *SysctlSpec) bool { return true }

// OwnedFiles keeps the drop-in from a purging directory.
func (sysctlImpl) OwnedFiles(c *resource.Ctx, s *SysctlSpec) ([]string, error) {
	return []string{s.dropInPath()}, nil
}

// readLive reads a key's live value; ok is false when the key does not
// exist. A key without a value yet, which the kernel reads as EIO, such as
// an unset net.ipv6.conf.default.stable_secret, has the value "". A key that
// cannot hold a value fails: vm.drop_caches by its name, as EL8's kernel lets
// it be read, as the number last written.
func readLive(s *SysctlSpec) (value string, ok bool, err error) {
	if s.Key == "vm.drop_caches" {
		return "", false, writeOnly(s)
	}
	path := s.procPath()
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return "", false, nil
	case errors.Is(err, syscall.EACCES):
		return "", false, writeOnly(s)
	case errors.Is(err, syscall.EISDIR):
		return "", false, fmt.Errorf("%s is a directory of keys", s.Key)
	case errors.Is(err, syscall.EIO):
		b = nil
	case err != nil:
		return "", false, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", false, err
	}
	if fi.Mode().Perm()&0o200 == 0 {
		return "", false, fmt.Errorf("%s is read-only", s.Key)
	}
	return sysctlFields(string(b)), true, nil
}

func writeOnly(s *SysctlSpec) error {
	return fmt.Errorf("%s is write-only: writing it triggers an action rather than setting a value; use an exec resource", s.Key)
}

func noKey(s *SysctlSpec) error {
	return fmt.Errorf("no key %s (%s does not exist): check its name, or load the module that provides it first, with a kernel_module in depends_on", s.Key, s.procPath())
}

// writeLive writes value to the key in one write.
func writeLive(s *SysctlSpec, value string) error {
	f, err := os.OpenFile(s.procPath(), os.O_WRONLY, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return noKey(s)
	case errors.Is(err, syscall.EROFS):
		return errors.New("/proc/sys is read-only here: a container cannot set kernel parameters")
	case err != nil:
		return err
	}
	defer f.Close()
	_, err = f.Write([]byte(value + "\n"))
	var errno syscall.Errno
	switch {
	case err == nil:
		return f.Close()
	case errors.Is(err, syscall.EINVAL):
		return fmt.Errorf("the kernel rejected %q for %s", s.shown(value), s.Key)
	case errors.As(err, &errno):
		return fmt.Errorf("the kernel rejected %q for %s: %v", s.shown(value), s.Key, errno)
	}
	return err
}

// tfoNoKey is what net.ipv4.tcp_fastopen_key reads while the kernel has no
// key: it makes one at random when a server first needs it.
const tfoNoKey = "00000000-00000000-00000000-00000000"

var (
	sysctlDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	sysctlBased   = regexp.MustCompile(`^-?0[0-9xX]`)
)

// otherBase reports whether value has a field in octal or hexadecimal ("010",
// "0x1") for a key that reads as before. Only a key that prints plain
// decimal numbers counts: a CPU mask prints leading zeros itself.
func otherBase(before, value string) bool {
	fields := strings.Fields(before)
	return len(fields) > 0 &&
		!slices.ContainsFunc(fields, func(f string) bool { return !sysctlDecimal.MatchString(f) }) &&
		slices.ContainsFunc(strings.Fields(value), sysctlBased.MatchString)
}

// setLive makes the key's live value s.Value. A value the kernel reads
// otherwise than written is one nobody asked for. One in another base fails
// before it is written, as the write could not always be undone: the kernel
// takes no 0 for vm.dirty_bytes, which sets vm.dirty_ratio to 0. After
// another, such as one field of two, the value before is put back.
func setLive(c *resource.Ctx, s *SysctlSpec) error {
	before, ok, err := readLive(s)
	if err != nil {
		return err
	}
	if !ok {
		return noKey(s)
	}
	if otherBase(before, s.Value) {
		return fmt.Errorf("the kernel reads %q for %s as octal or hexadecimal: give the value as /proc/sys prints it, in decimal", s.Value, s.Key)
	}
	others := otherSysctls(c, s)
	got, err := writeAlone(s, s.Value, others)
	if err != nil || got == s.Value {
		return err
	}
	err = fmt.Errorf("the kernel set %s to %q, not %q: give the value as /proc/sys prints it, in decimal, with every field", s.Key, s.shown(got), s.shown(s.Value))
	if before == tfoNoKey {
		// Written back, zeros would be a key anyone knows.
		return err
	}
	if _, rerr := writeAlone(s, before, others); rerr != nil {
		return fmt.Errorf("%w; and put back %q: %w", err, s.shown(before), rerr)
	}
	return err
}

// otherSysctl is a sysctl of the config and its key's live value.
type otherSysctl struct {
	spec  *SysctlSpec
	value string
}

// otherSysctls returns the config's sysctls but s that have a live value.
// One whose key cannot be read is its own resource's to report.
func otherSysctls(c *resource.Ctx, s *SysctlSpec) []otherSysctl {
	var others []otherSysctl
	for _, o := range declaredSysctls(c, s) {
		if v, _, err := readLive(o); err == nil && v != "" {
			others = append(others, otherSysctl{o, v})
		}
	}
	return others
}

// declaredSysctls returns the config's sysctls but s.
func declaredSysctls(c *resource.Ctx, s *SysctlSpec) []*SysctlSpec {
	var others []*SysctlSpec
	for _, id := range slices.Sorted(maps.Keys(c.Declared)) {
		if o, ok := c.Declared[id].(*SysctlSpec); ok && o.Key != s.Key {
			others = append(others, o)
		}
	}
	return others
}

// writeAlone writes value to the key, puts back the others the kernel
// changed along with it, and returns the key's value then. Writing
// net.ipv4.ip_forward, for one, sets net.ipv4.conf.all.accept_redirects to
// its opposite, and a sysctl whose turn has passed, or that has nothing to
// change, would not set it again.
func writeAlone(s *SysctlSpec, value string, others []otherSysctl) (got string, err error) {
	if err := writeLive(s, value); err != nil {
		return "", err
	}
	if got, _, err = readLive(s); err != nil {
		return "", err
	}
	for _, o := range others {
		now, ok, err := readLive(o.spec)
		// One the write gave the value the config has for it is as it
		// should be, such as the same variable under its other key.
		if err != nil || !ok || now == o.value || now == o.spec.Value {
			continue
		}
		if err := writeLive(o.spec, o.value); err != nil {
			return "", fmt.Errorf("put back %s, which %s changed: %w", o.spec.Key, s.Key, err)
		}
		// Of two keys that cannot both have their value, such as
		// vm.dirty_bytes and vm.dirty_ratio, this one's turn it is.
		if again, _, err := readLive(s); err != nil {
			return "", err
		} else if again != got {
			if err := writeLive(s, value); err != nil {
				return "", err
			}
		}
	}
	return got, nil
}

func (sysctlImpl) Read(c *resource.Ctx, s *SysctlSpec) (sysctlObserved, bool, error) {
	value, _, err := readLive(s)
	if err != nil {
		return sysctlObserved{}, false, err
	}
	dropIn, err := readDropIn(s.dropInPath())
	if err != nil {
		return sysctlObserved{}, false, err
	}
	return sysctlObserved{Value: s.shown(value), DropIn: s.shown(dropIn)}, true, nil
}

// readDropIn reads what is at the drop-in's path: a file, or a link to
// one, gives its content; nothing, or a link to anything else, such as
// /dev/null, gives "". Anything else there fails: tend does not replace it.
func readDropIn(path string) (string, error) {
	if err := checkDropIn(path); err != nil {
		return "", err
	}
	b, _, err := readRegular(path)
	return string(b), err
}

// checkDropIn fails unless the drop-in's path holds nothing, a file or a
// link: those alone tend replaces.
func checkDropIn(path string) error {
	fi, err := lstat(path)
	if err != nil || fi == nil || fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return err
	}
	kind := "directory"
	if !fi.IsDir() {
		kind = fileKind(fi.Mode())
	}
	return fmt.Errorf("%s is a %s; tend replaces only a file or a link", path, kind)
}

// readRegular reads the regular file at path, following links. ok is false
// when nothing is there, a link leads nowhere, or it is something else, such
// as /dev/null, a directory or a FIFO, which it never opens: a FIFO would
// block until a writer came.
func readRegular(path string) (content []byte, ok bool, err error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, false, nil
	}
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false, err
	}
	return readText(path)
}

func (sysctlImpl) Desired(c *resource.Ctx, s *SysctlSpec) (sysctlObserved, error) {
	return sysctlObserved{Value: s.shown(s.Value), DropIn: s.shown(s.dropIn())}, nil
}

// Create writes the drop-in also where a file there reads the same: that one
// can be a link, or a secret key's that everyone can read.
func (i sysctlImpl) Create(c *resource.Ctx, s *SysctlSpec, existing *sysctlObserved) (struct{}, error) {
	return struct{}{}, i.Update(c, s, sysctlObserved{Value: existing.Value}, struct{}{})
}

// Update sets the live value first, so a value the kernel rejects is never
// persisted, then writes the drop-in.
func (i sysctlImpl) Update(c *resource.Ctx, s *SysctlSpec, cur sysctlObserved, _ struct{}) error {
	if err := sysctlGuard(c, sysctlRoot, s); err != nil {
		return err
	}
	want, err := i.Desired(c, s)
	if err != nil {
		return err
	}
	if cur.Value != want.Value {
		if err := setLive(c, s); err != nil {
			return err
		}
	}
	if cur.DropIn == want.DropIn {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.dropInPath()), 0o755); err != nil {
		return err
	}
	return writeDropIn(s)
}

// writeDropIn writes the drop-in: a secret key's readable by root alone,
// as the key is.
func writeDropIn(s *SysctlSpec) error {
	mode := "0644"
	if sysctlSecret(s.Key) {
		mode = "0600"
	}
	return writeFile(s.dropInPath(), []byte(s.dropIn()), meta{Mode: mode, Owner: "root", Group: "root"}, nil, "")
}

// Delete deletes the drop-in, so the next boot gives the key what other
// files say, and leaves the live value.
func (sysctlImpl) Delete(c *resource.Ctx, s *SysctlSpec, _ struct{}) error {
	if leftToAnother(c, s.dropInPath()) {
		return nil
	}
	return removeFile(s.dropInPath())
}

// sysctlConfDirs are the directories systemd-sysctl reads drop-ins from,
// in order: a name in an earlier one masks it in the later ones.
var sysctlConfDirs = []string{"/etc/sysctl.d", "/run/sysctl.d", "/usr/local/lib/sysctl.d", "/usr/lib/sysctl.d"}

// sysctlGuard fails when a file on the host undoes the drop-in: by a line that
// gives the key other fields, or one for a key that changes it (sysctlChanges).
// It follows what systemd-sysctl does at boot, then /etc/sysctl.conf where
// tuned applies it last at each start, and ufw's sysctl file while ufw is
// enabled, which ufw applies at each start. It fails as well when the drop-in
// undoes that of another sysctl of the config at boot, which may have nothing
// to change itself. Every path is read under root.
func sysctlGuard(c *resource.Ctx, root string, s *SysctlSpec) error {
	others := declaredSysctls(c, s)
	lines, err := sysctlBootLines(c, root, append(others, s))
	if err != nil {
		return err
	}
	live, err := bootGuard(c, lines, s, s)
	if err != nil {
		return err
	}
	for _, o := range others {
		if slices.Contains(sysctlChangers(o.Key), s.Key) {
			if _, err := bootGuard(c, lines, o, s); err != nil {
				return err
			}
		}
	}
	if err := tunedGuard(root, s, live); err != nil {
		return err
	}
	return ufwGuard(c, root, s, live)
}

// sysctlLine is an assignment in a file of sysctl.d.
type sysctlLine struct {
	file   string // its path
	name   string // the key in the file, in the form of SysctlSpec.Key; it can be a glob
	key    string // the key it writes: name, or one that the glob matches
	value  string // trimmed
	except bool   // it is "-key" without a value, which keeps globs from the key
	ours   bool   // it is the drop-in of a sysctl in the config
}

func (l sysctlLine) glob() bool { return strings.ContainsAny(l.name, "*?[") }

// names reports whether the line has the key, or a glob that matches it.
func (l sysctlLine) names(key string) bool {
	if !l.glob() {
		return l.name == key
	}
	// systemd-sysctl uses glob(3), which negates a class with ! too.
	pattern := strings.ReplaceAll(sysctlPath(l.name), "[!", "[^")
	ok, _ := path.Match(pattern, sysctlPath(key))
	return ok
}

// sysctlBootLines returns the lines of the files that systemd-sysctl reads, in
// its order, with tend's drop-ins as the apply leaves them: one that it deletes
// can still be there.
func sysctlBootLines(c *resource.Ctx, root string, config []*SysctlSpec) ([]sysctlLine, error) {
	files, ours, going := map[string]string{}, map[string]*SysctlSpec{}, map[string]bool{} // by name
	for _, o := range config {
		name := filepath.Base(o.dropInPath())
		files[name], ours[name] = sysctlConfDirs[0]+"/"+name, o
	}
	for _, spec := range c.Removing {
		if o, ok := spec.(*SysctlSpec); ok {
			going[filepath.Base(o.dropInPath())] = true
		}
	}
	for _, dir := range sysctlConfDirs {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if files[name] != "" || dir == sysctlConfDirs[0] && going[name] || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
				continue
			}
			files[name] = dir + "/" + name
		}
	}
	var lines []sysctlLine
	for _, name := range slices.Sorted(maps.Keys(files)) {
		file := files[name]
		if o := ours[name]; o != nil {
			lines = append(lines, sysctlLine{file: file, name: o.Key, key: o.Key, value: o.Value, ours: true})
			continue
		}
		// A link to nothing or to /dev/null, a directory or a FIFO holds
		// nothing systemd-sysctl applies.
		content, _, err := readRegular(filepath.Join(root, file))
		if err != nil {
			return nil, err
		}
		lines = append(lines, sysctlLines(file, content)...)
	}
	return lines, nil
}

// sysctlBootWrites returns what systemd-sysctl writes to key and its changers
// at boot, in its order, of the lines it reads, and the line that counts for
// key, which can be a "-key" that writes nothing. It makes one list of all
// lines before it writes any. A key that comes again with another value moves
// to the end of the list; with the same value it keeps its first place. No glob
// writes key, which the drop-in names.
func sysctlBootWrites(lines []sysctlLine, key string, changers []string, version int) (writes []sysctlLine, own sysctlLine) {
	var list []sysctlLine
	for _, l := range lines {
		if l.name != key && !slices.ContainsFunc(changers, l.names) ||
			(l.glob() || l.except) && version < 245 { // which reads neither
			continue
		}
		if i := slices.IndexFunc(list, func(o sysctlLine) bool { return o.name == l.name }); i >= 0 {
			if list[i].value == l.value && list[i].except == l.except {
				continue
			}
			list = slices.Delete(list, i, i+1)
		}
		list = append(list, l)
	}
	for _, l := range list {
		if l.name == key {
			own = l
		}
	}
	return sysctlWrites(list, changers), own
}

// sysctlWrites returns what lines write when they are applied one after the
// other. A glob writes those of keys that it matches and no line names, in the
// order of their names.
func sysctlWrites(lines []sysctlLine, keys []string) []sysctlLine {
	keys = slices.Sorted(slices.Values(keys))
	var writes []sysctlLine
	for _, l := range lines {
		switch {
		case l.except:
		case !l.glob():
			writes = append(writes, l)
		default:
			for _, k := range keys {
				if l.names(k) && !slices.ContainsFunc(lines, func(o sysctlLine) bool { return o.name == k }) {
					l.key = k
					writes = append(writes, l)
				}
			}
		}
	}
	return writes
}

// undoneBy makes the writes on live, and returns the last that is for the key
// or changed its value, when that is not s.Value then. With onlyNew, a value
// that is there already is not written again.
func (s *SysctlSpec) undoneBy(live sysctlLive, writes []sysctlLine, onlyNew bool) (by sysctlLine, undone bool) {
	for _, l := range writes {
		before := live[s.Key]
		if !onlyNew || live[l.key] != l.value {
			live.write(l.key, l.value)
		}
		if l.key == s.Key || live[s.Key] != before {
			by, undone = l, true
		}
	}
	return by, undone && !s.isValue(live[s.Key])
}

// setBy says what l sets, and what that made of the key.
func (s *SysctlSpec) setBy(l sysctlLine, live sysctlLive) string {
	set := fmt.Sprintf("%s = %q", l.name, (&SysctlSpec{Key: l.key}).shown(l.value))
	if l.key != s.Key {
		set += fmt.Sprintf(" (which makes %s %q)", s.Key, s.shown(live[s.Key]))
	}
	return set
}

// bootGuard fails when a line of a file undoes the drop-in of o at boot. It is in
// a file that sorts after the drop-in, also as a "-key", which takes the drop-in's
// line out of the list; or in an earlier file, and gives the key the same value:
// systemd-sysctl then writes the key in the place of that line, before a key that
// changes it. Of another sysctl than s, the one to apply, it reports only what the
// drop-in of s undoes: the rest is for o to report. bootGuard returns the values
// after the boot.
func bootGuard(c *resource.Ctx, lines []sysctlLine, o, s *SysctlSpec) (sysctlLive, error) {
	changers, version := sysctlChangers(o.Key), 0
	if len(changers) > 0 || slices.ContainsFunc(lines, func(l sysctlLine) bool { return l.except && l.name == o.Key }) {
		var err error
		if version, err = systemdVersion(c); err != nil {
			return nil, err
		}
	}
	live := sysctlLive{o.Key: ""}
	for _, key := range changers {
		live[key] = "0" // what the kernel starts with, where that matters
		if key == "net.ipv4.tcp_congestion_control" {
			live[key] = "cubic"
		}
	}
	writes, own := sysctlBootWrites(lines, o.Key, changers, version)
	by, undone := o.undoneBy(live, writes, version >= 250) // which reads a key before it writes it
	if o != s && !(by.ours && by.key == s.Key) {
		return live, nil
	}
	if own.except && !o.isValue(live[o.Key]) {
		return nil, fmt.Errorf("%s has the line -%s, which takes tend's drop-in out of what is applied at boot: remove that line, or mask the file with a symlink to /dev/null at /etc/sysctl.d/%s", own.file, own.name, filepath.Base(own.file))
	}
	if !undone {
		return live, nil
	}
	if name := filepath.Base(by.file); name > filepath.Base(o.dropInPath()) {
		if by.ours { // the config has two sysctls that cannot both hold
			return live, nil
		}
		return nil, fmt.Errorf("%s sets %s and is applied after tend's drop-in at boot: remove that line, or mask the file with a symlink to /dev/null at /etc/sysctl.d/%s", by.file, o.setBy(by, live), name)
	}
	return nil, fmt.Errorf("%s sets %s = %q as tend's drop-in does, so at boot the key is set there alone, before %s sets %s: remove that line from %s, or mask the file with a symlink to /dev/null at /etc/sysctl.d/%s",
		own.file, o.Key, o.shown(o.Value), by.file, o.setBy(by, live), own.file, filepath.Base(own.file))
}

// tunedGuard fails when tuned applies /etc/sysctl.conf after the drop-in
// and the file gives the key another value. At each start, boot included,
// tuned applies its profile, then, unless reapply_sysctl in its
// tuned-main.conf is off, the drop-ins in /run/sysctl.d and /etc/sysctl.d
// in name order and /etc/sysctl.conf last (its sysctl plugin). live holds the
// values before that.
func tunedGuard(root string, s *SysctlSpec, live sysctlLive) error {
	if _, err := os.Stat(filepath.Join(root, "/usr/sbin/tuned")); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	main, _, err := readRegular(filepath.Join(root, "/etc/tuned/tuned-main.conf"))
	if err != nil {
		return err
	}
	if !tunedReapplies(main) {
		return nil
	}
	conf, _, err := readRegular(filepath.Join(root, "/etc/sysctl.conf"))
	if err != nil {
		return err
	}
	live = maps.Clone(live)
	writes := sysctlWrites(sysctlLines("/etc/sysctl.conf", conf), nil) // tuned reads no globs
	if by, undone := s.undoneBy(live, writes, false); undone {
		return fmt.Errorf("/etc/sysctl.conf sets %s and tuned applies it at each start, after tend's drop-in: remove that line there", s.setBy(by, live))
	}
	return nil
}

// tunedReapplies reads reapply_sysctl from tuned-main.conf, as tuned's
// configparser does: key = value lines, # and ; comments, a # after the
// value ending it, and a boolean in either case; on when no line sets it.
func tunedReapplies(main []byte) bool {
	reapply := true
	for line := range strings.Lines(string(main)) {
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "reapply_sysctl" {
			continue
		}
		v, _, _ = strings.Cut(v, "#")
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "no", "off":
			reapply = false
		case "1", "true", "yes", "on":
			reapply = true
		}
	}
	return reapply
}

// ufwInit holds the shell functions ufw's init runs at each start, which
// apply IPT_SYSCTL: Debian's and Ubuntu's, /lib/ufw on Ubuntu 22.04, then
// Fedora's and EPEL's. A ufw removed but not purged keeps its configuration
// and loses these, and applies nothing.
var ufwInit = []string{"/usr/lib/ufw/ufw-init-functions", "/lib/ufw/ufw-init-functions", "/usr/libexec/ufw/ufw-init-functions"}

// ufwGuard fails when ufw is installed and enabled and its sysctl file
// (IPT_SYSCTL in /etc/default/ufw) gives the key another value: ufw-init
// applies it at each start, after the drop-in at boot. live holds the values
// before that.
func ufwGuard(c *resource.Ctx, root string, s *SysctlSpec, live sysctlLive) error {
	if !slices.ContainsFunc(ufwInit, func(p string) bool {
		_, err := os.Stat(filepath.Join(root, p))
		return err == nil
	}) {
		return nil
	}
	conf, ok, err := readRegular(filepath.Join(root, "/etc/ufw/ufw.conf"))
	if err != nil || !ok {
		return err
	}
	if enabled, _ := shellSetting(conf, "ENABLED"); enabled != "yes" && enabled != "YES" {
		return nil
	}
	def, _, err := readRegular(filepath.Join(root, "/etc/default/ufw"))
	if err != nil {
		return err
	}
	file, set := shellSetting(def, "IPT_SYSCTL")
	if !set {
		file = "/etc/ufw/sysctl.conf"
	}
	if file == "" {
		return nil
	}
	content, ok, err := readRegular(filepath.Join(root, file))
	if err != nil || !ok {
		return err
	}
	lines, keys := sysctlLines(file, content), append(sysctlChangers(s.Key), s.Key)
	if slices.ContainsFunc(lines, func(l sysctlLine) bool { return l.glob() && slices.ContainsFunc(keys, l.names) }) {
		if globs, err := sysctlGlobs(c); err != nil {
			return err
		} else if !globs {
			keys = nil
		}
	}
	live = maps.Clone(live)
	if by, undone := s.undoneBy(live, sysctlWrites(lines, keys), false); undone {
		return fmt.Errorf("%s sets %s and ufw applies it at each start, after tend's drop-in: remove that line there", file, s.setBy(by, live))
	}
	return nil
}

// sysctlGlobs reports whether the host's sysctl, which ufw runs, applies a glob in
// a file. Its version does not tell: 3.3.17 applies them on EL9, and not on Ubuntu
// 22.04. So sysctl is given one for a key that nobody can write. Its error names
// the key, or the glob where it takes that for the name of a key.
func sysctlGlobs(c *resource.Ctx) (bool, error) {
	const key, glob = "kernel.ostype", "kernel/ostyp[e]"
	out, err := c.Run(resource.Command{Name: "sysctl", Args: []string{"-p", "-"}, Stdin: glob + "=Linux\n"})
	switch {
	case resource.CommandMissing(err): // ufw then applies nothing
		return false, nil
	case strings.Contains(out, key):
		return true, nil
	case strings.Contains(out, glob):
		return false, nil
	case err != nil:
		return false, err
	}
	return false, fmt.Errorf("sysctl -p does not say whether it applies a glob: %q", c.Shown(strings.TrimSpace(out)))
}

// shellSetting is the value of the last line of a shell variable file
// that, less leading blanks, sets name: trimmed, with one pair of quotes
// around it removed.
func shellSetting(content []byte, name string) (value string, set bool) {
	for line := range strings.Lines(string(content)) {
		v, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), name+"=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		value, set = v, true
	}
	return value, set
}

// sysctlLines returns the lines of a sysctl.d file as systemd-sysctl reads
// them: # and ; start comments, the first = separates, a leading - only allows
// the key to be missing, and a key names the path sysctlPath makes of it.
func sysctlLines(file string, content []byte) []sysctlLine {
	var lines []sysctlLine
	for line := range strings.Lines(string(content)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		key, dash := strings.CutPrefix(key, "-")
		if !found && !dash {
			continue
		}
		key = swapDots(sysctlPath(strings.TrimSpace(key)))
		lines = append(lines, sysctlLine{file: file, name: key, key: key, value: strings.TrimSpace(value), except: !found})
	}
	return lines
}

// sysctlPath is the path under /proc/sys that systemd-sysctl and procps
// write for a key in a file: when its first separator is a dot, every dot
// and slash swap; then, as systemd's sysctl_normalize and the kernel's
// path lookup read it, repeated slashes, . parts, a trailing slash and a
// leading one go, and a .. part takes the one before it. "/vm/swappiness",
// "vm//swappiness" and "vm..swappiness" are all "vm/swappiness".
func sysctlPath(key string) string {
	if i := strings.IndexAny(key, "./"); i >= 0 && key[i] == '.' {
		key = swapDots(key)
	}
	return strings.TrimPrefix(path.Clean(key), "/")
}
