package resources

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SysctlSpec is a kernel parameter.
type SysctlSpec struct {
	Key   string `hcl:"key" json:"key" doc:"The key, as sysctl -a prints it: \"vm.swappiness\", or \"net.ipv4.conf.eth0/100.forwarding\", where a slash is a dot inside a name. The slash form, \"net/ipv4/conf/eth0.100/forwarding\", is accepted too."`
	Value string `hcl:"value" json:"value" doc:"The value as /proc/sys prints it, with every field of a multi-value key, such as \"1024 65000\", and numbers in decimal. Runs of whitespace count as one space. For a secret key, net.ipv4.tcp_fastopen_key or a stable_secret, plans show only its SHA-256 and the drop-in is readable by root alone: pass it with env() or a variable."`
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
	s.Value, err = sysctlValue(s.Value)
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
// no other way.
func (s *SysctlSpec) dropInPath() string {
	return filepath.Join(sysctlRoot, "etc/sysctl.d", "tend-"+strings.ReplaceAll(s.Key, "/", "%")+".conf")
}

func (s *SysctlSpec) dropIn() string { return s.Key + " = " + s.Value + "\n" }

// sysctlSecret reports whether a key's value is a secret, which the kernel
// lets root alone read (mode 0600): the key TCP Fast Open cookies are made
// with, and the one IPv6 stable-privacy addresses are made with.
func sysctlSecret(key string) bool {
	parts := strings.Split(key, ".")
	return key == "net.ipv4.tcp_fastopen_key" ||
		len(parts) == 5 && parts[0] == "net" && parts[1] == "ipv6" && parts[2] == "conf" && parts[4] == "stable_secret"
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

type sysctlData struct {
	// Original is the live value before tend first wrote the key; nil when
	// tend own cleared the undo data, removal then leaving the live value,
	// and for a secret key, whose value never goes into state.
	Original *string `json:"original,omitempty"`
	// OriginalBackup is the file, readable by root alone, that holds a
	// secret key's original value instead.
	OriginalBackup string `json:"original_backup,omitempty"`
	// Coupled holds the live values, before tend first wrote the key, of
	// the keys the kernel changes when it is written (sysctlCoupled).
	Coupled map[string]string `json:"coupled,omitempty"`
	// Backup is where what was at the drop-in's path went before tend
	// wrote it; empty when nothing was there.
	Backup string `json:"backup,omitempty"`
}

type sysctlImpl struct{}

// Sysctl manages a kernel parameter.
var Sysctl = resource.Define[SysctlSpec, sysctlObserved, sysctlData]("sysctl",
	"A kernel parameter: its live value in /proc/sys, and a drop-in, /etc/sysctl.d/tend-<key>.conf, that sets it at boot, over the files that sort before it. An apply fails when a file applied after the drop-in sets the key to another value: one sorting after it, ufw's sysctl file while ufw is enabled, or, where tuned is installed, /etc/sysctl.conf, which tuned applies last at each start. A key that a module provides, such as net.bridge.bridge-nf-call-iptables, needs the module loaded first: a kernel_module in depends_on. Removing it deletes the drop-in, or restores the file that was at its path, and writes back the value the key had before tend set it, with those of the keys the kernel changes with it, such as vm.dirty_ratio with vm.dirty_bytes.",
	false, sysctlImpl{})

func (sysctlImpl) ID(s *SysctlSpec) string { return s.Key }

// DeleteBeforeReplace: two keys can be one kernel variable, as
// net.ipv4.ip_forward and net.ipv4.conf.all.forwarding are, or one can set
// the other, as conf.all.forwarding sets each interface's. The old key goes
// back first, so the new one records the value it had before tend, not
// tend's own, and keeps its value.
func (sysctlImpl) DeleteBeforeReplace() {}

// ManagedPaths keeps the drop-in from a purging directory.
func (sysctlImpl) ManagedPaths(c *resource.Ctx, s *SysctlSpec) ([]string, error) {
	return []string{s.dropInPath()}, nil
}

// readLive reads a key's live value; ok is false when the key does not
// exist. A key without a value yet, which the kernel reads as EIO, such as
// an unset net.ipv6.conf.default.stable_secret, has the value "". A key that
// cannot hold a value fails.
func readLive(s *SysctlSpec) (value string, ok bool, err error) {
	path := s.procPath()
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return "", false, nil
	case errors.Is(err, syscall.EACCES):
		return "", false, fmt.Errorf("%s is write-only: writing it triggers an action rather than setting a value; use an exec resource", s.Key)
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

// sysctlPairs are the keys of which the kernel keeps one in force: writing
// one zeroes the other (mm/page-writeback.c, mm/util.c).
var sysctlPairs = map[string]string{
	"vm.dirty_bytes":            "vm.dirty_ratio",
	"vm.dirty_ratio":            "vm.dirty_bytes",
	"vm.dirty_background_bytes": "vm.dirty_background_ratio",
	"vm.dirty_background_ratio": "vm.dirty_background_bytes",
	"vm.overcommit_kbytes":      "vm.overcommit_ratio",
	"vm.overcommit_ratio":       "vm.overcommit_kbytes",
}

// sysctlCoupled returns the keys the kernel changes when key is written, as
// its handlers do (Linux 6.12): the other of a pair (sysctlPairs); for IPv4
// forwarding, conf.all.accept_redirects, which it sets to the opposite, and
// the default's and every interface's forwarding (net/ipv4/devinet.c); for
// the IPv6 conf.all keys that reach every interface, the default's and
// every interface's (net/ipv6/addrconf.c).
func sysctlCoupled(key string) ([]string, error) {
	if other, ok := sysctlPairs[key]; ok {
		return []string{other}, nil
	}
	switch key {
	case "net.ipv4.ip_forward", "net.ipv4.conf.all.forwarding":
		keys, err := sysctlConfKeys("ipv4", "forwarding")
		return append(keys, "net.ipv4.conf.all.accept_redirects"), err
	case "net.ipv6.conf.all.forwarding", "net.ipv6.conf.all.disable_ipv6", "net.ipv6.conf.all.addr_gen_mode", "net.ipv6.conf.all.ignore_routes_with_linkdown":
		return sysctlConfKeys("ipv6", strings.TrimPrefix(key, "net.ipv6.conf.all."))
	}
	return nil, nil
}

// sysctlConfKeys returns the keys of name under net.<proto>.conf for the
// default and for every interface there is.
func sysctlConfKeys(proto, name string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysctlRoot, "proc/sys/net", proto, "conf"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != "all" {
			keys = append(keys, "net."+proto+".conf."+strings.ReplaceAll(e.Name(), ".", "/")+"."+name)
		}
	}
	return keys, nil
}

// sysctlBefore is what setting a key changes, as it was: its live value,
// and those of the keys the kernel changes with it that exist.
type sysctlBefore struct {
	value   string
	coupled map[string]string
}

// readBefore reads a key's live value, which must exist, and those of the
// keys the kernel changes with it.
func readBefore(s *SysctlSpec) (sysctlBefore, error) {
	value, ok, err := readLive(s)
	if err != nil {
		return sysctlBefore{}, err
	}
	if !ok {
		return sysctlBefore{}, noKey(s)
	}
	keys, err := sysctlCoupled(s.Key)
	if err != nil {
		return sysctlBefore{}, err
	}
	b := sysctlBefore{value: value}
	for _, k := range keys {
		v, ok, err := readLive(&SysctlSpec{Key: k})
		if err != nil {
			return sysctlBefore{}, err
		}
		if ok {
			if b.coupled == nil {
				b.coupled = map[string]string{}
			}
			b.coupled[k] = v
		}
	}
	return b, nil
}

// setLive makes the key's live value s.Value, unless b, what it was, says it
// is already. A value the kernel reads otherwise than written, such as
// "010" (octal) or one field of two, is put back, and fails.
func setLive(s *SysctlSpec, b sysctlBefore) error {
	if b.value == s.Value {
		return nil
	}
	if err := writeLive(s, s.Value); err != nil {
		return err
	}
	got, _, err := readLive(s)
	if err != nil || got == s.Value {
		return err
	}
	err = fmt.Errorf("the kernel set %s to %q, not %q: give the value as /proc/sys prints it, in decimal, with every field", s.Key, s.shown(got), s.shown(s.Value))
	if rerr := restoreLive(s, b.value, b.coupled); rerr != nil {
		return fmt.Errorf("%w; and put back %q: %w", err, s.shown(b.value), rerr)
	}
	return err
}

// tfoNoKey is what net.ipv4.tcp_fastopen_key reads while the kernel has no
// key: it makes one at random when a server first needs it.
const tfoNoKey = "00000000-00000000-00000000-00000000"

// restoreLive writes back a key's value and those of the keys the kernel
// changes with it, each where it differs now: those keys first, then the
// key, and again until all hold. A write the kernel rejects waits for the
// next round, which another write may have made needless: writing
// vm.dirty_ratio back zeroes vm.dirty_bytes, whose own 0 the kernel
// rejects; writing net.ipv4.ip_forward back sets conf.all.accept_redirects,
// which then goes back too. A key that does not exist is left out.
//
// tcp_fastopen_key's "no key" cannot be written back: zeros would make a key
// anyone knows. A new random key stands in, as the kernel would make one.
func restoreLive(s *SysctlSpec, value string, coupled map[string]string) error {
	if s.Key == "net.ipv4.tcp_fastopen_key" && value == tfoNoKey {
		var b [16]byte
		rand.Read(b[:])
		value = fmt.Sprintf("%08x-%08x-%08x-%08x", binary.BigEndian.Uint32(b[0:]), binary.BigEndian.Uint32(b[4:]), binary.BigEndian.Uint32(b[8:]), binary.BigEndian.Uint32(b[12:]))
	}
	keys := append(slices.Sorted(maps.Keys(coupled)), s.Key)
	for range len(keys) + 1 {
		var failed error
		pending, wrote := false, false
		for _, k := range keys {
			ks, want := &SysctlSpec{Key: k}, coupled[k]
			if k == s.Key {
				ks, want = s, value
			}
			cur, ok, err := readLive(ks)
			if err != nil {
				return err
			}
			if !ok || cur == want {
				continue
			}
			pending = true
			if err := writeLive(ks, want); err != nil {
				failed = cmp.Or(failed, err)
				continue
			}
			wrote = true
		}
		if !pending {
			return nil
		}
		if !wrote {
			return failed
		}
	}
	return fmt.Errorf("%s and the keys the kernel changes with it do not keep the values written back", s.Key)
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
// /dev/null, gives "". Anything else there fails, as Create would.
func readDropIn(path string) (string, error) {
	if err := checkDropIn(path); err != nil {
		return "", err
	}
	b, _, err := readRegular(path)
	return string(b), err
}

// checkDropIn fails unless the drop-in's path holds nothing, a file or a
// link: those alone Create moves aside.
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

// Create sets the live value first, so a value the kernel rejects is never
// persisted, then writes the drop-in, moving aside what was at its path.
// A failure puts back what it changed.
func (sysctlImpl) Create(c *resource.Ctx, s *SysctlSpec, _ *sysctlObserved) (sysctlData, error) {
	if err := sysctlGuard(sysctlRoot, s); err != nil {
		return sysctlData{}, err
	}
	path := s.dropInPath()
	if err := checkDropIn(path); err != nil {
		return sysctlData{}, err
	}
	b, err := readBefore(s)
	if err != nil {
		return sysctlData{}, err
	}
	d := sysctlData{Coupled: b.coupled}
	if sysctlSecret(s.Key) {
		if d.OriginalBackup, err = backUpSecret(c, s, b.value); err != nil {
			return sysctlData{}, err
		}
	} else {
		d.Original = &b.value
	}
	if err := setLive(s, b); err != nil {
		return sysctlData{}, errors.Join(err, removeBackup(d.OriginalBackup))
	}
	if err := createDropIn(c, s, &d); err != nil {
		if d.Backup != "" {
			err = errors.Join(err, restoreBackup(d.Backup, path))
		}
		return sysctlData{}, errors.Join(err, restoreLive(s, b.value, b.coupled), removeBackup(d.OriginalBackup))
	}
	return d, nil
}

// backUpSecret keeps a secret key's original value in a file readable by
// root alone, so it never goes into state, and returns the file's path.
func backUpSecret(c *resource.Ctx, s *SysctlSpec, value string) (string, error) {
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	p := backupPath(c, "sysctl "+s.Key, s.procPath())
	if err := removeTree(p); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(value)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
		return "", fmt.Errorf("back up the value of %s: %w", s.Key, err)
	}
	return p, nil
}

// original is the live value before tend first wrote the key; ok is false
// when there is none to write back: tend own cleared the undo data, or an
// earlier removal wrote back a secret key's and removed its backup.
func (d sysctlData) original() (value string, ok bool, err error) {
	if d.Original != nil {
		return *d.Original, true, nil
	}
	if d.OriginalBackup == "" {
		return "", false, nil
	}
	b, err := os.ReadFile(d.OriginalBackup)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return string(b), err == nil, err
}

// createDropIn writes the drop-in, moving aside what is at its path. The
// backup is keyed by the sysctl, not the path, as for editing types: a
// file resource at the path, which fights the sysctl, keeps its own backup
// of the original there.
func createDropIn(c *resource.Ctx, s *SysctlSpec, d *sysctlData) error {
	path := s.dropInPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if fi, err := lstat(path); err != nil {
		return err
	} else if fi != nil {
		if d.Backup, err = moveToBackup(c, "sysctl "+s.Key, path); err != nil {
			return err
		}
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

// Update sets the live value, then writes the drop-in. A failed write puts
// back what setting the value changed, as Create does, so the next plan
// shows the same update rather than tend's own write as a change outside
// tend.
func (sysctlImpl) Update(c *resource.Ctx, s *SysctlSpec, cur sysctlObserved, _ sysctlData) error {
	if err := sysctlGuard(sysctlRoot, s); err != nil {
		return err
	}
	want, _ := sysctlImpl{}.Desired(c, s)
	var b sysctlBefore
	set := cur.Value != want.Value
	if set {
		var err error
		if b, err = readBefore(s); err != nil {
			return err
		}
		if err := setLive(s, b); err != nil {
			return err
		}
	}
	if cur.DropIn == want.DropIn {
		return nil
	}
	err := os.MkdirAll(filepath.Dir(s.dropInPath()), 0o755)
	if err == nil {
		err = writeDropIn(s)
	}
	if err != nil && set {
		err = errors.Join(err, restoreLive(s, b.value, b.coupled))
	}
	return err
}

// Delete writes back the original live value, unless the key is gone, with
// those of the keys the kernel changes with it, then restores what was at
// the drop-in's path, or removes the drop-in. Other files are never
// touched, so the next boot gives the key what they say.
func (sysctlImpl) Delete(c *resource.Ctx, s *SysctlSpec, _ state.Ownership, d sysctlData) error {
	orig, ok, err := d.original()
	if err != nil {
		return err
	}
	if ok {
		cur, exists, err := readLive(s)
		if err != nil {
			return err
		}
		if exists && cur != orig {
			if err := restoreLive(s, orig, d.Coupled); err != nil {
				return fmt.Errorf("cannot restore %s to %q: %v; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Key, s.shown(orig), err)
			}
		}
	}
	if d.Backup != "" {
		err = restoreBackup(d.Backup, s.dropInPath())
	} else {
		err = removeFile(s.dropInPath())
	}
	if err != nil {
		return err
	}
	return removeBackup(d.OriginalBackup)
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
	if file != "" && sysctlFields(value) != s.Value {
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
	if v, ok := sysctlSetting(conf, s.Key); ok && sysctlFields(v) != s.Value {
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
	if v, ok := sysctlSetting(content, s.Key); ok && sysctlFields(v) != s.Value {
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
