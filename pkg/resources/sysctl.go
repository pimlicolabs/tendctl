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

// setsOthers reports whether the kernel, when the key is written, changes
// other keys that can have a value of their own. Two names of one variable
// do not count, nor two of which only one can be set (vm.dirty_bytes and
// vm.dirty_ratio), nor net.ipv4.conf.default.*, which leaves an interface
// whose own key was written.
func setsOthers(key string) bool {
	switch key {
	case "net.ipv4.ip_forward", "net.ipv4.conf.all.forwarding":
		// The forwarding of default and of every interface, and
		// net.ipv4.conf.all.accept_redirects.
		return true
	case "net.ipv4.tcp_congestion_control":
		// It joins net.ipv4.tcp_allowed_congestion_control.
		return true
	case "net.ipv6.conf.all.addr_gen_mode",
		"net.ipv6.conf.all.disable_ipv6",
		"net.ipv6.conf.all.force_forwarding",
		"net.ipv6.conf.all.forwarding",
		"net.ipv6.conf.all.ignore_routes_with_linkdown":
		// The same key of every interface.
		return true
	}
	return isStableSecret(key) // addr_gen_mode of the interface, or of all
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
	"A kernel parameter: its live value in /proc/sys, and a drop-in, /etc/sysctl.d/tend-<key>.conf, that sets it at boot, over the files that sort before it. For a key that makes the kernel change others, such as net.ipv4.ip_forward or net.ipv6.conf.all.disable_ipv6, it is tend-00-<key>.conf, so that a sysctl for one of those others wins at boot too. An apply fails when a file applied after the drop-in sets the key to another value: one sorting after it, ufw's sysctl file while ufw is enabled, or, where tuned is installed, /etc/sysctl.conf, which tuned applies last at each start. Where tuned runs with reapply_sysctl off, or with the key in its reapply_sysctl_exclude, the value of its profile wins at each start: set the key in a tuned profile instead. A key that a module provides, such as net.bridge.bridge-nf-call-iptables, needs the module loaded first: a kernel_module in depends_on. When setting the value makes the kernel change the key of another sysctl in the config, as net.ipv4.ip_forward does net.ipv4.conf.all.accept_redirects, that one is put back in the same apply. Removing it deletes the drop-in; the live value stays until something sets it, such as the next boot.",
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
	for _, id := range slices.Sorted(maps.Keys(c.Declared)) {
		o, ok := c.Declared[id].(*SysctlSpec)
		if !ok || o.Key == s.Key {
			continue
		}
		if v, _, err := readLive(o); err == nil && v != "" {
			others = append(others, otherSysctl{o, v})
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
	if err := sysctlGuard(sysctlRoot, s); err != nil {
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

// sysctlGuard fails when a file applied after the drop-in sets the key to
// other fields: a drop-in whose name sorts after it, which systemd-sysctl
// applies later at boot; /etc/sysctl.conf where tuned applies it last at
// each start; ufw's sysctl file while ufw is enabled, which ufw applies at
// each start. Every path is read under root.
func sysctlGuard(root string, s *SysctlSpec) error {
	own := filepath.Base(s.dropInPath())
	later := map[string]string{} // name → path
	for _, dir := range sysctlConfDirs {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if _, seen := later[name]; seen || name <= own || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
				continue
			}
			later[name] = dir + "/" + name
		}
	}
	var file, value string
	for _, name := range slices.Sorted(maps.Keys(later)) {
		// A link to nothing or to /dev/null, a directory or a FIFO holds
		// nothing systemd-sysctl applies.
		content, ok, err := readRegular(filepath.Join(root, later[name]))
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if v, ok := sysctlSetting(content, s.Key); ok {
			file, value = later[name], v
		}
	}
	if file != "" && !s.isValue(value) {
		return fmt.Errorf("%s sets %s = %q and is applied after tend's drop-in at boot: remove that line, or mask the file with a symlink to /dev/null at /etc/sysctl.d/%s", file, s.Key, s.shown(value), filepath.Base(file))
	}
	if err := tunedGuard(root, s); err != nil {
		return err
	}
	return ufwGuard(root, s)
}

// tunedGuard fails when tuned applies /etc/sysctl.conf after the drop-in
// and the file sets the key to other fields. At each start, boot included,
// tuned applies its profile, then, unless reapply_sysctl in its
// tuned-main.conf is off, the drop-ins in /run/sysctl.d and /etc/sysctl.d
// in name order and /etc/sysctl.conf last (its sysctl plugin).
func tunedGuard(root string, s *SysctlSpec) error {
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
	if v, ok := sysctlSetting(conf, s.Key); ok && !s.isValue(v) {
		return fmt.Errorf("/etc/sysctl.conf sets %s = %q and tuned applies it at each start, after tend's drop-in: remove that line there", s.Key, s.shown(v))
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
// (IPT_SYSCTL in /etc/default/ufw) sets the key to other fields: ufw-init
// applies it at each start, after the drop-in at boot.
func ufwGuard(root string, s *SysctlSpec) error {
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
	if v, ok := sysctlSetting(content, s.Key); ok && !s.isValue(v) {
		return fmt.Errorf("%s sets %s = %q and ufw applies it at each start, after tend's drop-in: remove that line there", file, s.Key, s.shown(v))
	}
	return nil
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

// sysctlSetting is the value the last line of a sysctl.d file that sets
// key gives it, trimmed. Lines are read as systemd-sysctl reads them: #
// and ; start comments, the first = separates, a leading - only allows
// the key to be missing, and a key names the path sysctlPath makes of it.
// A glob never counts: an explicit key wins over globs in any file.
func sysctlSetting(content []byte, key string) (value string, ok bool) {
	want := sysctlPath(key)
	for line := range strings.Lines(string(content)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		k = strings.TrimSpace(strings.TrimPrefix(k, "-"))
		if strings.ContainsAny(k, "*?[") || sysctlPath(k) != want {
			continue
		}
		value, ok = strings.TrimSpace(v), true
	}
	return value, ok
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
