package resources

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestSysctlKey(t *testing.T) {
	for _, tc := range []struct{ key, canonical, proc, dropIn string }{
		{"vm.swappiness", "vm.swappiness", "/proc/sys/vm/swappiness", "/etc/sysctl.d/tend-vm.swappiness.conf"},
		{"vm/swappiness", "vm.swappiness", "/proc/sys/vm/swappiness", "/etc/sysctl.d/tend-vm.swappiness.conf"},
		{"net/ipv4/ip_forward", "net.ipv4.ip_forward", "/proc/sys/net/ipv4/ip_forward", "/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf"},
		{"net/ipv4/conf/eth0.100/forwarding", "net.ipv4.conf.eth0/100.forwarding", "/proc/sys/net/ipv4/conf/eth0.100/forwarding", "/etc/sysctl.d/tend-net.ipv4.conf.eth0%100.forwarding.conf"},
		{"net.ipv4.conf.eth0/100.forwarding", "net.ipv4.conf.eth0/100.forwarding", "/proc/sys/net/ipv4/conf/eth0.100/forwarding", "/etc/sysctl.d/tend-net.ipv4.conf.eth0%100.forwarding.conf"},
		{"net.ipv4.conf.flannel/1.rp_filter", "net.ipv4.conf.flannel/1.rp_filter", "/proc/sys/net/ipv4/conf/flannel.1/rp_filter", "/etc/sysctl.d/tend-net.ipv4.conf.flannel%1.rp_filter.conf"},
		{"net.ipv4.conf.br-1a2b_C.forwarding", "net.ipv4.conf.br-1a2b_C.forwarding", "/proc/sys/net/ipv4/conf/br-1a2b_C/forwarding", "/etc/sysctl.d/tend-net.ipv4.conf.br-1a2b_C.forwarding.conf"},
		{"net.bridge.bridge-nf-call-iptables", "net.bridge.bridge-nf-call-iptables", "/proc/sys/net/bridge/bridge-nf-call-iptables", "/etc/sysctl.d/tend-net.bridge.bridge-nf-call-iptables.conf"},
		{"dev.raid.speed_limit_min", "dev.raid.speed_limit_min", "/proc/sys/dev/raid/speed_limit_min", "/etc/sysctl.d/tend-dev.raid.speed_limit_min.conf"},
	} {
		s := SysctlSpec{Key: tc.key, Value: "1"}
		if err := s.Normalize(); err != nil {
			t.Errorf("%q: %v", tc.key, err)
			continue
		}
		if s.Key != tc.canonical || s.procPath() != tc.proc || s.dropInPath() != tc.dropIn {
			t.Errorf("%q: key %q, %s, %s; want %q, %s, %s", tc.key, s.Key, s.procPath(), s.dropInPath(), tc.canonical, tc.proc, tc.dropIn)
		}
		if id := Sysctl.ID(&s); id != tc.canonical {
			t.Errorf("%q: ID %q", tc.key, id)
		}
	}

	notKey := `must be a sysctl key, such as "vm.swappiness" or "net/ipv4/conf/eth0.100/forwarding"`
	for _, tc := range []struct{ key, want string }{
		{"", `key "" ` + notKey},
		{"vm", notKey},
		{"Foo", `key "Foo" ` + notKey},
		{".vm.swappiness", notKey},
		{"vm.swappiness.", notKey},
		{"vm..swappiness", notKey},
		{"-vm.swappiness", notKey},
		{"VM.swappiness", notKey},
		{"net.ipv4.conf.*.rp_filter", notKey},
		{"net.ipv4.conf.eth?.rp_filter", notKey},
		{"net.ipv4.conf.[ab].rp_filter", notKey},
		{"kern.evil; whoami", `key "kern.evil; whoami" ` + notKey},
		{"vm.swappiness=1", notKey},
		{"vm.swappiness ", notKey},
		{" vm.swappiness", notKey},
		{"vm.swap#x", notKey},
		{"net/../../etc/x", notKey},
		{"net.ipv4.conf.//.x", notKey},
		{"net.ipv4.conf./.x", notKey},
		{"net.ipv4.conf.eth0/.x", notKey},
		{"/proc/sys/vm/swappiness", notKey},
		{"vm.swappiness\n", notKey},
		{"kernel.hostname", "kernel.hostname is the host's name: use a hostname resource"},
		{"kernel/hostname", "kernel.hostname is the host's name: use a hostname resource"},
	} {
		s := SysctlSpec{Key: tc.key, Value: "1"}
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: error %v, want %q", tc.key, err, tc.want)
		}
	}
}

func TestSysctlValue(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"10", "10"},
		{" 4096\t87380  6291456\n", "4096 87380 6291456"},
		{"20000   40000", "20000 40000"},
		{"bbr", "bbr"},
		{"|/usr/lib/systemd/systemd-coredump %P %u %g %s %t %c %h", "|/usr/lib/systemd/systemd-coredump %P %u %g %s %t %c %h"},
		{"a\r\nb", "a b"},
		{"é", "é"},
	} {
		s := SysctlSpec{Key: "vm.swappiness", Value: tc.value}
		if err := s.Normalize(); err != nil || s.Value != tc.want {
			t.Errorf("%q: %v, value %q, want %q", tc.value, err, s.Value, tc.want)
		}
	}
	for _, tc := range []struct{ value, want string }{
		{"", "value must not be empty"},
		{" \t", "value must not be empty"},
		{"\n", "value must not be empty"},
		{"a\x00b", "value must be text"},
		{"\x1b[0m", "value must be text"},
		{"a\x7fb", "value must be text"},
		{"a\u0085b", "value must be text"},
		{"\xff", "value must be text"},
	} {
		s := SysctlSpec{Key: "vm.swappiness", Value: tc.value}
		if err := s.Normalize(); err == nil || err.Error() != tc.want {
			t.Errorf("%q: error %v, want %q", tc.value, err, tc.want)
		}
	}
}

// A secret key's value is kept in the form the kernel prints it, which the
// plan and the check after a write compare digests of.
func TestSysctlSecretForm(t *testing.T) {
	const stable, tfo = "net.ipv6.conf.default.stable_secret", "net.ipv4.tcp_fastopen_key"
	for _, tc := range []struct{ key, value, want string }{
		{stable, "2001:db8:1234::5678", "2001:0db8:1234:0000:0000:0000:0000:5678"},
		{stable, "2001:db8:1:2:3:4:5:6", "2001:0db8:0001:0002:0003:0004:0005:0006"},
		{stable, " 2001:0DB8:1234:0000:0000:0000:0000:5678\n", "2001:0db8:1234:0000:0000:0000:0000:5678"},
		{stable, "::ffff:1.2.3.4", "0000:0000:0000:0000:0000:ffff:0102:0304"},
		{tfo, "0badc0de-11111111-22222222-33333333", "0badc0de-11111111-22222222-33333333"},
		{tfo, "BADC0DE-1-22-33333333", "0badc0de-00000001-00000022-33333333"},
		{tfo, "1-2-3-4,A-b-c-d", "00000001-00000002-00000003-00000004,0000000a-0000000b-0000000c-0000000d"},
	} {
		s := SysctlSpec{Key: tc.key, Value: tc.value}
		if err := s.Normalize(); err != nil || s.Value != tc.want {
			t.Errorf("%s = %q: %v, value %q, want %q", tc.key, tc.value, err, s.Value, tc.want)
		}
	}
	const notAddress = "value must be an IPv6 address without a zone"
	const notKey = `value must be a key as /proc/sys prints it, four groups of eight hexadecimal digits joined by "-", or two such keys joined by ","`
	for _, tc := range []struct{ key, value, want string }{
		{stable, "s3cret", notAddress},
		{stable, "10.0.0.1", notAddress},
		{stable, "fe80::1%eth0", notAddress},
		{stable, "2001:db8::1 2001:db8::2", notAddress},
		{tfo, "s3cret", notKey},
		{tfo, "1-2-3", notKey},
		{tfo, "1-2-3-4-5", notKey},
		{tfo, "1-2-3-123456789", notKey},
		{tfo, "1-2-3-4,", notKey},
	} {
		s := SysctlSpec{Key: tc.key, Value: tc.value}
		if err := s.Normalize(); err == nil || err.Error() != tc.want {
			t.Errorf("%s = %q: error %v, want %q", tc.key, tc.value, err, tc.want)
		}
	}

	// A file applied after the drop-in agrees in any form.
	root := t.TempDir()
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/zz-x.conf": stable + " = 2001:db8::1\n"})
	if err := sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, stable, "2001:db8::1")); err != nil {
		t.Error(err)
	}
	if err := sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, stable, "2001:db8::2")); err == nil {
		t.Error("another address passed")
	}
}

func TestSysctlManagedPaths(t *testing.T) {
	s := SysctlSpec{Key: "net/ipv4/conf/tend.1/forwarding", Value: "1"}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	paths, err := Sysctl.ManagedPaths(&resource.Ctx{}, &s)
	if want := []string{"/etc/sysctl.d/tend-net.ipv4.conf.tend%1.forwarding.conf"}; err != nil || !reflect.DeepEqual(paths, want) {
		t.Fatalf("%q, %v; want %q", paths, err, want)
	}
}

// TestSysctlOrder: the drop-in of a key that sets another sorts before that
// one's, by which systemd-sysctl applies them.
func TestSysctlOrder(t *testing.T) {
	dropIn := func(key string) string { return filepath.Base((&SysctlSpec{Key: key}).dropInPath()) }
	for _, tc := range []struct {
		key  string
		sets []string
	}{
		{"net.ipv4.ip_forward", []string{"net.ipv4.conf.all.accept_redirects", "net.ipv4.conf.default.forwarding", "net.ipv4.conf.eth0.forwarding"}},
		{"net.ipv4.conf.all.forwarding", []string{"net.ipv4.conf.all.accept_redirects", "net.ipv4.conf.default.forwarding", "net.ipv4.conf.a0.forwarding"}},
		{"net.ipv4.tcp_congestion_control", []string{"net.ipv4.tcp_allowed_congestion_control"}},
		{"net.ipv6.conf.all.forwarding", []string{"net.ipv6.conf.default.forwarding", "net.ipv6.conf.a0.forwarding"}},
		{"net.ipv6.conf.all.force_forwarding", []string{"net.ipv6.conf.a0.force_forwarding"}},
		{"net.ipv6.conf.all.disable_ipv6", []string{"net.ipv6.conf.lo.disable_ipv6", "net.ipv6.conf.a0.disable_ipv6"}},
		{"net.ipv6.conf.all.ignore_routes_with_linkdown", []string{"net.ipv6.conf.a0.ignore_routes_with_linkdown"}},
		{"net.ipv6.conf.all.addr_gen_mode", []string{"net.ipv6.conf.default.addr_gen_mode", "net.ipv6.conf.a0.addr_gen_mode"}},
		{"net.ipv6.conf.default.stable_secret", []string{"net.ipv6.conf.a0.addr_gen_mode"}},
		{"net.ipv6.conf.eth0.stable_secret", []string{"net.ipv6.conf.eth0.addr_gen_mode"}},
	} {
		for _, other := range tc.sets {
			if first, last := dropIn(tc.key), dropIn(other); first >= last {
				t.Errorf("%s, which sets %s, is applied after %s", first, other, last)
			}
		}
	}
	// Over the files of a distribution or a person all the same.
	if name := dropIn("net.ipv4.ip_forward"); name <= "99-sysctl.conf" {
		t.Errorf("%s is applied before 99-sysctl.conf", name)
	}
	// Of two names of one variable, and of two keys of which only one can be
	// set, neither has to come first.
	for _, key := range []string{"vm.dirty_bytes", "net.nf_conntrack_max", "net.netfilter.nf_conntrack_max"} {
		if name := dropIn(key); name != "tend-"+key+".conf" {
			t.Errorf("the drop-in of %s is %s", key, name)
		}
	}
}

func TestSysctlLines(t *testing.T) {
	// setting is what the last line that sets key gives it.
	setting := func(content, key string) (value string, ok bool) {
		for _, l := range sysctlWrites(sysctlLines("x", []byte(content)), nil) {
			if l.key == key {
				value, ok = l.value, true
			}
		}
		return value, ok
	}
	for _, tc := range []struct {
		content, value string
		ok             bool
	}{
		{"", "", false},
		{"vm.swappiness = 10\n", "10", true},
		{"vm.swappiness=10", "10", true},
		{"  vm.swappiness\t=\t10  \n", "10", true},
		{"vm/swappiness = 10\n", "10", true},
		{"-vm.swappiness = 10\n", "10", true},
		{"- vm.swappiness = 10\n", "10", true},
		{"vm.swappiness = 10\nvm.swappiness = 20\n", "20", true},
		{"vm.swappiness = 10\r\n", "10", true},
		{"vm.swappiness =\n", "", true},
		{"vm.swappiness = a = b\n", "a = b", true},
		{"vm.swappiness = 10 # not a comment\n", "10 # not a comment", true},
		{"# vm.swappiness = 10\n", "", false},
		{"; vm.swappiness = 10\n", "", false},
		{"  # vm.swappiness = 10\n", "", false},
		{"vm.swappiness\n", "", false},
		{"-vm.swappiness\n", "", false},
		{"vm.swappines* = 10\n", "", false},
		{"vm.swappines? = 10\n", "", false},
		{"vm.swappines[s] = 10\n", "", false},
		{"vm.swappiness2 = 10\n", "", false},
		{"xvm.swappiness = 10\n", "", false},
		// The paths systemd-sysctl (sysctl_normalize) and procps write.
		{"/vm/swappiness = 10\n", "10", true},
		{"//vm/swappiness = 10\n", "10", true},
		{"vm//swappiness = 10\n", "10", true},
		{"vm..swappiness = 10\n", "10", true},
		{".vm.swappiness = 10\n", "10", true},
		{"vm/swappiness/ = 10\n", "10", true},
		{"vm.swappiness. = 10\n", "10", true},
		{"vm/./swappiness = 10\n", "10", true},
		{"net/../vm/swappiness = 10\n", "10", true},
		{"-/vm/swappiness = 10\n", "10", true},
		{"../vm/swappiness = 10\n", "", false},
		{"vm/swappiness/x = 10\n", "", false},
	} {
		value, ok := setting(tc.content, "vm.swappiness")
		if value != tc.value || ok != tc.ok {
			t.Errorf("%q: %q, %v; want %q, %v", tc.content, value, ok, tc.value, tc.ok)
		}
	}
	// A name with a dot, in either form.
	for _, content := range []string{"net.ipv4.conf.eth0/100.forwarding = 1", "net/ipv4/conf/eth0.100/forwarding = 1"} {
		if value, ok := setting(content, "net.ipv4.conf.eth0/100.forwarding"); value != "1" || !ok {
			t.Errorf("%q: %q, %v", content, value, ok)
		}
	}
}

// sysctlFiles writes files under root: content "@" plus a target makes a
// symlink, "|" a FIFO; a path ending in "/", a directory.
func sysctlFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.HasSuffix(path, "/"):
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
		case strings.HasPrefix(content, "@"):
			if err := os.Symlink(content[1:], full); err != nil {
				t.Fatal(err)
			}
		case content == "|":
			if err := syscall.Mkfifo(full, 0o644); err != nil {
				t.Fatal(err)
			}
		default:
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func sysctlSpec(t *testing.T, key, value string) *SysctlSpec {
	t.Helper()
	s := &SysctlSpec{Key: key, Value: value}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSysctlGuard(t *testing.T) {
	later := func(file, value string) string {
		return file + ` sets vm.swappiness = "` + value + `" and is applied after tend's drop-in at boot: remove that line, or mask the file with a symlink to /dev/null at /etc/sysctl.d/` + filepath.Base(file)
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string // the error; "" passes
	}{
		{"no directories", nil, ""},
		{"empty directories", map[string]string{"/etc/sysctl.d/": "", "/usr/lib/sysctl.d/": ""}, ""},
		{"a later file sets another value", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"the same value", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappiness=17\n"}, ""},
		{"the same value, other whitespace", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappiness =\t 17  \n"}, ""},
		{"an earlier file", map[string]string{"/etc/sysctl.d/99-sysctl.conf": "vm.swappiness = 33\n", "/usr/lib/sysctl.d/50-x.conf": "vm.swappiness = 33\n"}, ""},
		{"another key", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappiness2 = 33\nvm.dirty_ratio = 33\n"}, ""},
		{"/run", map[string]string{"/run/sysctl.d/zz-x.conf": "vm.swappiness = 33\n"}, later("/run/sysctl.d/zz-x.conf", "33")},
		{"/usr/local/lib", map[string]string{"/usr/local/lib/sysctl.d/zz-x.conf": "vm.swappiness = 33\n"}, later("/usr/local/lib/sysctl.d/zz-x.conf", "33")},
		{"/usr/lib", map[string]string{"/usr/lib/sysctl.d/zz-x.conf": "vm.swappiness = 33\n"}, later("/usr/lib/sysctl.d/zz-x.conf", "33")},
		{"an /etc name masks /usr/lib's", map[string]string{
			"/etc/sysctl.d/zz-x.conf":     "# nothing\n",
			"/usr/lib/sysctl.d/zz-x.conf": "vm.swappiness = 33\n",
		}, ""},
		{"an /etc name masks /usr/lib's, which agrees", map[string]string{
			"/etc/sysctl.d/zz-x.conf":     "vm.swappiness = 33\n",
			"/usr/lib/sysctl.d/zz-x.conf": "vm.swappiness = 17\n",
		}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"a /dev/null link masks", map[string]string{
			"/etc/sysctl.d/zz-x.conf":     "@/dev/null",
			"/usr/lib/sysctl.d/zz-x.conf": "vm.swappiness = 33\n",
		}, ""},
		{"a link is followed", map[string]string{
			"/etc/sysctl.conf":           "vm.swappiness = 33\n",
			"/etc/sysctl.d/zz-link.conf": "@../sysctl.conf",
		}, later("/etc/sysctl.d/zz-link.conf", "33")},
		{"a broken link", map[string]string{"/etc/sysctl.d/zz-x.conf": "@missing"}, ""},
		{"a directory", map[string]string{"/etc/sysctl.d/zz-x.conf/": ""}, ""},
		{"a FIFO", map[string]string{"/etc/sysctl.d/zz-x.conf": "|"}, ""},
		{"a link to a FIFO", map[string]string{"/run/tend-fifo": "|", "/etc/sysctl.d/zz-x.conf": "@../../run/tend-fifo"}, ""},
		{"- prefix", map[string]string{"/etc/sysctl.d/zz-x.conf": "-vm.swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"slash form", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm/swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"a leading slash", map[string]string{"/etc/sysctl.d/zz-x.conf": "/vm/swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"a doubled slash", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm//swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"a doubled dot", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm..swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"globs and comments", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappines* = 33\nvm.swappines? = 33\n# vm.swappiness = 33\n; vm.swappiness = 33\nvm.swappiness\n"}, ""},
		{"the last line wins", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappiness = 17\nvm.swappiness = 33\n"}, later("/etc/sysctl.d/zz-x.conf", "33")},
		{"the last line wins, agreeing", map[string]string{"/etc/sysctl.d/zz-x.conf": "vm.swappiness = 33\nvm.swappiness = 17\n"}, ""},
		{"the last file wins", map[string]string{
			"/etc/sysctl.d/zz-a.conf":     "vm.swappiness = 33\n",
			"/usr/lib/sysctl.d/zz-b.conf": "vm.swappiness = 17\n",
		}, ""},
		{"the last file wins, disagreeing", map[string]string{
			"/usr/lib/sysctl.d/zz-a.conf": "vm.swappiness = 17\n",
			"/etc/sysctl.d/zz-b.conf":     "vm.swappiness = 44\n",
		}, later("/etc/sysctl.d/zz-b.conf", "44")},
		{"hidden and other names", map[string]string{
			"/etc/sysctl.d/.zz-x.conf":     "vm.swappiness = 33\n",
			"/etc/sysctl.d/zz-x.conf.bak":  "vm.swappiness = 33\n",
			"/etc/sysctl.d/zz-x.conf~":     "vm.swappiness = 33\n",
			"/etc/sysctl.d/zz-x.conf.d/":   "",
			"/etc/sysctl.d/zz-x.conf.d/50": "vm.swappiness = 33\n",
		}, ""},
		{"tend's own name elsewhere", map[string]string{"/usr/lib/sysctl.d/tend-vm.swappiness.conf": "vm.swappiness = 33\n"}, ""},
		{"a name sorting just after tend's", map[string]string{"/etc/sysctl.d/tend-vm.swappinessz.conf": "vm.swappiness = 33\n"}, later("/etc/sysctl.d/tend-vm.swappinessz.conf", "33")},
		{"a capital letter sorts before tend's", map[string]string{"/etc/sysctl.d/ZZ-x.conf": "vm.swappiness = 33\n"}, ""},
		{"/etc/sysctl.conf itself", map[string]string{"/etc/sysctl.conf": "vm.swappiness = 33\n"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sysctlFiles(t, root, tc.files)
			var err error
			within(t, func() {
				err = sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, "vm.swappiness", "17"))
			})
			if got := errString(err); got != tc.want {
				t.Fatalf("error %q\nwant  %q", got, tc.want)
			}
		})
	}

	// Fields compared, in a multi-value key's file.
	root := t.TempDir()
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/zz-x.conf": "net.ipv4.ip_local_port_range = 20000\t40000\n"})
	if err := sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, "net/ipv4/ip_local_port_range", "20000 40000")); err != nil {
		t.Fatal(err)
	}
	if err := sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, "net.ipv4.ip_local_port_range", "20000 40001")); err == nil {
		t.Fatal("another range passed")
	}
}

// within fails the test unless f returns within 10 seconds, as reading a
// FIFO would not.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("no answer in 10 s")
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestSysctlGuardUfw(t *testing.T) {
	sysctlConf, err := os.ReadFile("testdata/ufw/sysctl.conf")
	if err != nil {
		t.Fatal(err)
	}
	defaultUfw, err := os.ReadFile("testdata/ufw/default-ufw")
	if err != nil {
		t.Fatal(err)
	}
	ubuntu := func(enabled string) map[string]string {
		return map[string]string{
			"/usr/lib/ufw/ufw-init-functions": "ufw_start() {\n",
			"/etc/ufw/ufw.conf":               "# /etc/ufw/ufw.conf\n#\n\n# Set to yes to start on boot.\n" + enabled + "\n\nLOGLEVEL=low\n",
			"/etc/default/ufw":                string(defaultUfw),
			"/etc/ufw/sysctl.conf":            string(sysctlConf),
		}
	}
	const redirects = "net.ipv4.conf.all.accept_redirects"
	const refused = `/etc/ufw/sysctl.conf sets net.ipv4.conf.all.accept_redirects = "0" and ufw applies it at each start, after tend's drop-in: remove that line there`
	with := func(files map[string]string, changes map[string]string) map[string]string {
		for k, v := range changes {
			if v == "-" {
				delete(files, k)
			} else {
				files[k] = v
			}
		}
		return files
	}
	for _, tc := range []struct {
		name       string
		files      map[string]string
		key, value string
		want       string
	}{
		{"disabled", ubuntu("ENABLED=no"), redirects, "1", ""},
		{"enabled", ubuntu("ENABLED=yes"), redirects, "1", refused},
		{"enabled, the same value", ubuntu("ENABLED=yes"), redirects, "0", ""},
		{"enabled, the same value in whitespace", ubuntu("ENABLED=yes"), redirects, " 0 ", ""},
		{"enabled, a key it does not set", ubuntu("ENABLED=yes"), "vm.swappiness", "17", ""},
		{"enabled, a commented line", ubuntu("ENABLED=yes"), "net.ipv4.ip_forward", "0", ""},
		{"double quotes", ubuntu(`ENABLED="yes"`), redirects, "1", refused},
		{"single quotes", ubuntu(`ENABLED='yes'`), redirects, "1", refused},
		{"YES", ubuntu("ENABLED=YES"), redirects, "1", refused},
		{"leading blanks", ubuntu("  \tENABLED=yes  "), redirects, "1", refused},
		{"Yes is not yes", ubuntu("ENABLED=Yes"), redirects, "1", ""},
		{"commented", ubuntu("#ENABLED=yes"), redirects, "1", ""},
		{"the last ENABLED wins: no", ubuntu("ENABLED=yes\nENABLED=no"), redirects, "1", ""},
		{"the last ENABLED wins: yes", ubuntu("ENABLED=no\nENABLED=yes"), redirects, "1", refused},
		{"no ufw.conf", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/ufw/ufw.conf": "-"}), redirects, "1", ""},
		// apt-get remove, not purge: ufw.conf stays, the init goes.
		{"removed, its configuration left", with(ubuntu("ENABLED=yes"), map[string]string{"/usr/lib/ufw/ufw-init-functions": "-"}), redirects, "1", ""},
		{"Ubuntu 22.04's /lib/ufw", with(ubuntu("ENABLED=yes"), map[string]string{
			"/usr/lib/ufw/ufw-init-functions": "-",
			"/lib/ufw/ufw-init-functions":     "ufw_start() {\n",
		}), redirects, "1", refused},
		{"Fedora's and EPEL's /usr/libexec/ufw", with(ubuntu("ENABLED=yes"), map[string]string{
			"/usr/lib/ufw/ufw-init-functions":     "-",
			"/usr/libexec/ufw/ufw-init-functions": "ufw_start() {\n",
		}), redirects, "1", refused},
		{"IPT_SYSCTL a FIFO", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/ufw/sysctl.conf": "|"}), redirects, "1", ""},
		{"IPT_SYSCTL elsewhere", with(ubuntu("ENABLED=yes"), map[string]string{
			"/etc/default/ufw":   "IPT_SYSCTL=/etc/ufw/sysctl.conf\nIPT_SYSCTL=\"/etc/tend-ufw.conf\"\n",
			"/etc/tend-ufw.conf": "net/ipv4/ip_forward=1\n",
		}), "net.ipv4.ip_forward", "0", `/etc/tend-ufw.conf sets net.ipv4.ip_forward = "1" and ufw applies it at each start, after tend's drop-in: remove that line there`},
		{"IPT_SYSCTL elsewhere, not ufw's file", with(ubuntu("ENABLED=yes"), map[string]string{
			"/etc/default/ufw":   "IPT_SYSCTL=/etc/tend-ufw.conf\n",
			"/etc/tend-ufw.conf": "net/ipv4/tcp_sack=1\n",
		}), redirects, "1", ""},
		{"a key that changes the resource's", with(ubuntu("ENABLED=yes"), map[string]string{
			"/etc/ufw/sysctl.conf": "net/ipv4/ip_forward=1\nnet/ipv6/conf/all/forwarding=1\n",
		}), "net.ipv6.conf.eth0.forwarding", "0", `/etc/ufw/sysctl.conf sets net.ipv6.conf.all.forwarding = "1" (which makes net.ipv6.conf.eth0.forwarding "1") and ufw applies it at each start, after tend's drop-in: remove that line there`},
		{"no IPT_SYSCTL line", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/default/ufw": "IPV6=yes\n#IPT_SYSCTL=/etc/tend-ufw.conf\n"}), redirects, "1", refused},
		{"no /etc/default/ufw", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/default/ufw": "-"}), redirects, "1", refused},
		{"IPT_SYSCTL empty", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/default/ufw": "IPT_SYSCTL=\n"}), redirects, "1", ""},
		{"IPT_SYSCTL quoted empty", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/default/ufw": "IPT_SYSCTL=\"\"\n"}), redirects, "1", ""},
		{"the file missing", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/ufw/sysctl.conf": "-"}), redirects, "1", ""},
		{"the file empty", with(ubuntu("ENABLED=yes"), map[string]string{"/etc/ufw/sysctl.conf": ""}), redirects, "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sysctlFiles(t, root, tc.files)
			var err error
			within(t, func() { err = sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, tc.key, tc.value)) })
			if got := errString(err); got != tc.want {
				t.Fatalf("error %q\nwant  %q", got, tc.want)
			}
		})
	}

	// What sysctl answers to the glob that asks whether it applies them: those that
	// do write the keys that no line of the file names, in the order of their names.
	const el9, el10 = `echo 'sysctl: setting key "kernel.ostype"'`, `echo 'sysctl: setting key "kernel.ostype": Operation not permitted'; exit 1`
	const ubuntu2204 = `echo 'sysctl: cannot stat /proc/sys/kernel/ostyp[e]: No such file or directory'; exit 255`
	sysctlOf := func(t *testing.T, answer string) {
		dir := t.TempDir()
		onPath(t, dir)
		fakeTool(t, dir, "systemctl", systemctlOf(257))
		fakeTool(t, dir, "sysctl", `[ "$*" = "-p -" ] && [ "$(cat)" = "kernel/ostyp[e]=Linux" ] || exit 2`+"\nexec >&2\n"+answer+"\n")
	}
	const glob = "net/ipv4/conf/*/forwarding=0\n"
	undone := func(set string) string {
		return "/etc/ufw/sysctl.conf sets " + set + " and ufw applies it at each start, after tend's drop-in: remove that line there"
	}
	forwardUndone := undone(`net.ipv4.conf.*.forwarding = "0" (which makes net.ipv4.ip_forward "0")`)
	for _, tc := range []struct {
		name, lines string
		key, value  string
		want        string // where sysctl applies globs: elsewhere it passes
	}{
		{"a glob for a key that changes it", glob, "net.ipv4.ip_forward", "1", forwardUndone},
		{"the same value", glob, "net.ipv4.ip_forward", "0", ""},
		{"a glob for the key", "net/ipv4/conf/*/accept_redirects=0\n", redirects, "1", undone(`net.ipv4.conf.*.accept_redirects = "0"`)},
		{"a glob that matches neither", "net/ipv4/conf/e*/forwarding=0\n", "net.ipv4.ip_forward", "1", ""},
		{"a line for the key it matches", "net/ipv4/conf/all/forwarding=1\n" + glob, "net.ipv4.ip_forward", "1", ""},
		{"a line for the key it matches, after it", glob + "net/ipv4/conf/all/forwarding=1\n", "net.ipv4.ip_forward", "1", ""},
		{"a line that keeps globs from the key", glob + "-net/ipv4/conf/all/forwarding\n", "net.ipv4.ip_forward", "1", ""},
		{"a line for the resource's key, after it", glob + "net/ipv4/ip_forward=1\n", "net.ipv4.ip_forward", "1", ""},
		{"a line for the resource's key, before it", "net/ipv4/ip_forward=1\n" + glob, "net.ipv4.ip_forward", "1", forwardUndone},
		{"the last of two globs", glob + "net/ipv4/conf/*/forwarding=1\n", "net.ipv4.ip_forward", "1", ""},
		{"a glob for two keys, the resource's last", "vm/dirty_background_*=5\n", "vm.dirty_background_ratio", "5", ""},
		{"a glob for two keys, the resource's first", "vm/dirty_background_*=5\n", "vm.dirty_background_bytes", "5", undone(`vm.dirty_background_* = "5" (which makes vm.dirty_background_bytes "0")`)},
	} {
		for _, sysctl := range []struct {
			name, answer string
			globs        bool
		}{{"EL9", el9, true}, {"EL10", el10, true}, {"Ubuntu 22.04", ubuntu2204, false}} {
			t.Run(tc.name+", the sysctl of "+sysctl.name, func(t *testing.T) {
				sysctlOf(t, sysctl.answer)
				want := tc.want
				if !sysctl.globs {
					want = ""
				}
				root := t.TempDir()
				sysctlFiles(t, root, with(ubuntu("ENABLED=yes"), map[string]string{"/etc/ufw/sysctl.conf": tc.lines}))
				if got := errString(sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, tc.key, tc.value))); got != want {
					t.Fatalf("error %q\nwant  %q", got, want)
				}
			})
		}
	}
	globOf := func(t *testing.T) string {
		root := t.TempDir()
		sysctlFiles(t, root, with(ubuntu("ENABLED=yes"), map[string]string{"/etc/ufw/sysctl.conf": glob}))
		return errString(sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, "net.ipv4.ip_forward", "1")))
	}
	t.Run("a glob, and no sysctl, without which ufw applies nothing", func(t *testing.T) {
		sysctlOf(t, "")
		offPath(t, "sysctl")
		if got := globOf(t); got != "" {
			t.Fatalf("error %q", got)
		}
	})
	t.Run("a glob, and an answer that names neither", func(t *testing.T) {
		sysctlOf(t, "echo what?")
		if got, want := globOf(t), `sysctl -p does not say whether it applies a glob: "what?"`; got != want {
			t.Fatalf("error %q\nwant  %q", got, want)
		}
	})

	// A later drop-in is named first.
	root := t.TempDir()
	sysctlFiles(t, root, ubuntu("ENABLED=yes"))
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/zz-x.conf": redirects + " = 2\n"})
	if err := sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, redirects, "1")); err == nil || !strings.HasPrefix(err.Error(), "/etc/sysctl.d/zz-x.conf sets") {
		t.Fatalf("error %v", err)
	}
}

// tuned applies /etc/sysctl.conf last at each start, after tend's drop-in,
// unless reapply_sysctl is off.
func TestSysctlGuardTuned(t *testing.T) {
	const refused = `/etc/sysctl.conf sets vm.swappiness = "33" and tuned applies it at each start, after tend's drop-in: remove that line there`
	tuned := func(main, conf string) map[string]string {
		files := map[string]string{"/usr/sbin/tuned": "#!/usr/bin/python3\n", "/etc/sysctl.conf": conf}
		if main != "-" {
			files["/etc/tuned/tuned-main.conf"] = main
		}
		return files
	}
	// As tuned 2.28's tuned-main.conf has it.
	const shipped = "# Whether to reapply sysctl from /run/sysctl.d/, /etc/sysctl.d/ and\n# /etc/sysctl.conf.\nreapply_sysctl = 1\n\n# reapply_sysctl_exclude =\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"no tuned", map[string]string{"/etc/sysctl.conf": "vm.swappiness = 33\n", "/etc/tuned/tuned-main.conf": shipped}, ""},
		{"tuned, as shipped", tuned(shipped, "vm.swappiness = 33\n"), refused},
		{"the same value", tuned(shipped, "vm.swappiness = 17\n"), ""},
		{"another key", tuned(shipped, "vm.dirty_ratio = 33\n"), ""},
		{"commented", tuned(shipped, "# vm.swappiness = 33\n"), ""},
		{"the slash form", tuned(shipped, "vm/swappiness = 33\n"), refused},
		{"the last line wins", tuned(shipped, "vm.swappiness = 33\nvm.swappiness = 17\n"), ""},
		{"no /etc/sysctl.conf", tuned(shipped, "-"), ""},
		{"no tuned-main.conf", tuned("-", "vm.swappiness = 33\n"), refused},
		{"reapply_sysctl = 0", tuned("reapply_sysctl = 0\n", "vm.swappiness = 33\n"), ""},
		{"reapply_sysctl=false", tuned("reapply_sysctl=false\n", "vm.swappiness = 33\n"), ""},
		{"reapply_sysctl = Off # comment", tuned("reapply_sysctl = Off # comment\n", "vm.swappiness = 33\n"), ""},
		{"a key that does not change it", tuned(shipped, "net.ipv4.ip_forward = 1\n"), ""},
		{"the last reapply_sysctl wins", tuned("reapply_sysctl = 0\nreapply_sysctl = yes\n", "vm.swappiness = 33\n"), refused},
		{"commented reapply_sysctl", tuned("# reapply_sysctl = 0\n; reapply_sysctl = 0\n", "vm.swappiness = 33\n"), refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			files := tc.files
			if files["/etc/sysctl.conf"] == "-" {
				delete(files, "/etc/sysctl.conf")
			}
			sysctlFiles(t, root, files)
			if got := errString(sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, "vm.swappiness", "17"))); got != tc.want {
				t.Fatalf("error %q\nwant  %q", got, tc.want)
			}
		})
	}

	// A key that changes the resource's.
	root := t.TempDir()
	sysctlFiles(t, root, tuned(shipped, "vm.dirty_ratio = 15\n"))
	const want = `/etc/sysctl.conf sets vm.dirty_ratio = "15" (which makes vm.dirty_bytes "0") and tuned applies it at each start, after tend's drop-in: remove that line there`
	if got := errString(sysctlGuard(&resource.Ctx{Context: t.Context()}, root, sysctlSpec(t, "vm.dirty_bytes", "268435456"))); got != want {
		t.Fatalf("error %q\nwant  %q", got, want)
	}
}

// A sysctl of the config is undone at boot by a file that sets a key which
// changes it, after the drop-in or after an earlier line that systemd-sysctl
// takes for it.
func TestSysctlGuardRelatedKeys(t *testing.T) {
	const (
		// Files that sort before tend's drop-ins and after them.
		early, early2, late = "/etc/sysctl.d/50-a.conf", "/etc/sysctl.d/60-b.conf", "/etc/sysctl.d/zz-c.conf"

		forward, noForward       = "net.ipv4.ip_forward = 1", "net.ipv4.ip_forward = 0"
		allForward, noAllForward = "net.ipv4.conf.all.forwarding = 1", "net.ipv4.conf.all.forwarding = 0"
		loForward, loNoForward   = "net.ipv4.conf.lo.forwarding = 1", "net.ipv4.conf.lo.forwarding = 0"
		redirects, noRedirects   = "net.ipv4.conf.all.accept_redirects = 1", "net.ipv4.conf.all.accept_redirects = 0"

		off6, loOff6, loOn6    = "net.ipv6.conf.all.disable_ipv6 = 1", "net.ipv6.conf.lo.disable_ipv6 = 1", "net.ipv6.conf.lo.disable_ipv6 = 0"
		forward6, loNoForward6 = "net.ipv6.conf.all.forwarding = 1", "net.ipv6.conf.lo.forwarding = 0"
		loForced6              = "net.ipv6.conf.lo.force_forwarding = 1"
		loEUI64                = "net.ipv6.conf.lo.addr_gen_mode = 0"
		glob                   = "net.ipv4.conf.*.forwarding = 0"
		secret                 = "2001:0db8:0000:0000:0000:0000:0000:0001"
	)
	quoted := func(line string) string {
		key, value, _ := strings.Cut(line, " = ")
		return fmt.Sprintf("%s = %q", key, value)
	}
	mask := func(file string) string {
		return " with a symlink to /dev/null at /etc/sysctl.d/" + filepath.Base(file)
	}
	// after: the line of file, after the drop-in, makes the key what made says.
	after := func(file, line, made string) string {
		return fmt.Sprintf("%s sets %s (which makes %s) and is applied after tend's drop-in at boot: remove that line, or mask the file%s", file, quoted(line), made, mask(file))
	}
	// itself: the line of file, after the drop-in, is for the key.
	itself := func(file, line string) string {
		return fmt.Sprintf("%s sets %s and is applied after tend's drop-in at boot: remove that line, or mask the file%s", file, quoted(line), mask(file))
	}
	// dropped: the line of file, after the drop-in, is the key's without a value.
	dropped := func(file, key string) string {
		return fmt.Sprintf("%s has the line -%s, which takes tend's drop-in out of what is applied at boot: remove that line, or mask the file%s", file, key, mask(file))
	}
	// before: the line of file counts, not the drop-in, and that of by follows.
	before := func(file, line, by, byLine, made string) string {
		return fmt.Sprintf("%s sets %s as tend's drop-in does, so at boot the key is set there alone, before %s sets %s (which makes %s): remove that line from %s, or mask the file%s", file, quoted(line), by, quoted(byLine), made, file, mask(file))
	}
	loUndone := func(file string) string {
		return before(file, loOn6, "/etc/sysctl.d/tend-00-net.ipv6.conf.all.disable_ipv6.conf", off6, `net.ipv6.conf.lo.disable_ipv6 "1"`)
	}
	forwardUndone := after(late, noAllForward, `net.ipv4.ip_forward "0"`)
	// rewritten: systemd before 250 also writes a value that is there already,
	// after which the kernel changes the others.
	rewritten := func(want string) map[int]string { return map[int]string{239: want, 249: want} }
	ufw := func(line string) map[string]string {
		return map[string]string{"/usr/lib/ufw/ufw-init-functions": "", "/etc/ufw/ufw.conf": "ENABLED=yes\n", "/etc/ufw/sysctl.conf": line}
	}
	tuned := func(line string) map[string]string {
		return map[string]string{"/usr/sbin/tuned": "", "/etc/sysctl.conf": line}
	}

	for _, tc := range []struct {
		name  string
		keys  []string // of the config's sysctls; the first one is applied
		files map[string]string
		want  string         // the error; "" passes
		but   map[int]string // that of older versions of systemd, where it differs
	}{
		{"no file", []string{loOn6, off6}, nil, "", nil},
		{"an earlier line", []string{loOn6, off6}, map[string]string{early: loOn6}, loUndone(early), nil},
		{"an earlier line, on the sysctl that undoes the other", []string{off6, loOn6}, map[string]string{early: loOn6}, loUndone(early), nil},
		{"in /run", []string{loOn6, off6}, map[string]string{"/run/sysctl.d/50-a.conf": loOn6}, loUndone("/run/sysctl.d/50-a.conf"), nil},
		{"in /usr/lib", []string{loOn6, off6}, map[string]string{"/usr/lib/sysctl.d/50-a.conf": loOn6}, loUndone("/usr/lib/sysctl.d/50-a.conf"), nil},
		{"masked", []string{loOn6, off6}, map[string]string{early: "@/dev/null", "/usr/lib/sysctl.d/50-a.conf": loOn6}, "", nil},
		{"with a dash and slashes", []string{loOn6, off6}, map[string]string{early: "-net/ipv6/conf/lo/disable_ipv6=0"}, loUndone(early), nil},
		{"in two files", []string{loOn6, off6}, map[string]string{early: loOn6, early2: loOn6}, loUndone(early), nil},
		{"another value", []string{loOn6, off6}, map[string]string{early: "net.ipv6.conf.lo.disable_ipv6 = 1"}, "", nil},
		{"nothing that undoes it", []string{loOn6}, map[string]string{early: loOn6}, "", nil},
		{"a later line with the same value", []string{loOn6, off6}, map[string]string{late: loOn6}, "", nil},
		{"both lines earlier", []string{loOn6, off6}, map[string]string{early: off6 + "\n" + loOn6}, "", nil},
		{"a later line for the key itself", []string{loOn6, off6}, map[string]string{late: loOff6}, itself(late, loOff6), nil},
		{"a later line for the key itself, IPv4 forwarding", []string{loNoForward, forward}, map[string]string{late: loForward}, itself(late, loForward), nil},
		{"a later line for the key itself, redirects", []string{redirects, forward}, map[string]string{late: noRedirects}, itself(late, noRedirects), nil},
		{"a later line for the key itself, after an earlier related one", []string{loOn6}, map[string]string{early: off6, late: loOff6}, itself(late, loOff6), nil},
		{"both lines earlier, in the wrong order", []string{loOn6, off6}, map[string]string{early: loOn6 + "\n" + off6}, before(early, loOn6, early, off6, `net.ipv6.conf.lo.disable_ipv6 "1"`), nil},
		{"IPv4 forwarding", []string{loNoForward, forward}, map[string]string{early: loNoForward}, before(early, loNoForward, "/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf", forward, `net.ipv4.conf.lo.forwarding "1"`), nil},
		{"redirects", []string{redirects, forward}, map[string]string{early: redirects}, before(early, redirects, "/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf", forward, `net.ipv4.conf.all.accept_redirects "0"`), nil},
		{"no redirects, which forwarding turns off too", []string{noRedirects, forward}, map[string]string{early: noRedirects}, "", nil},
		{"no redirects and no forwarding, as at the start", []string{noRedirects, noForward}, map[string]string{early: noRedirects}, "", nil},
		{"undone by a file between", []string{forward}, map[string]string{early: forward, early2: noAllForward}, before(early, forward, early2, noAllForward, `net.ipv4.ip_forward "0"`), nil},
		{"undone by a file before both", []string{forward}, map[string]string{early: noAllForward, early2: forward}, "", nil},

		{"the other name of the key", []string{forward}, map[string]string{late: noAllForward}, forwardUndone, nil},
		{"the other name of the key, earlier", []string{forward}, map[string]string{early: noAllForward}, "", nil},
		{"the other name, with the same value", []string{forward}, map[string]string{late: allForward}, "", nil},
		{"the last line counts", []string{forward}, map[string]string{late: noAllForward + "\n" + allForward}, "", nil},
		{"a line for one interface", []string{forward}, map[string]string{late: loNoForward}, "", nil},
		{"a line for all interfaces", []string{loNoForward}, map[string]string{late: forward}, after(late, forward, `net.ipv4.conf.lo.forwarding "1"`), nil},
		{"no forwarding, as at the start", []string{"net.ipv4.conf.lo.forwarding = 1"}, map[string]string{late: noForward}, "", nil},
		{"IPv6 off", []string{loOn6}, map[string]string{late: off6}, after(late, off6, `net.ipv6.conf.lo.disable_ipv6 "1"`), nil},
		{"IPv6 on, as at the start", []string{"net.ipv6.conf.lo.disable_ipv6 = 1"}, map[string]string{late: "net.ipv6.conf.all.disable_ipv6 = 0"}, "", rewritten(after(late, "net.ipv6.conf.all.disable_ipv6 = 0", `net.ipv6.conf.lo.disable_ipv6 "0"`))},
		{"a line that the config has too", []string{loNoForward6, forward6}, map[string]string{late: forward6}, "", nil},
		{"followed by the key itself, which counts in the drop-in's place", []string{loNoForward6}, map[string]string{late: forward6 + "\n" + loNoForward6}, after(late, forward6, `net.ipv6.conf.lo.forwarding "1"`), nil},
		{"forced forwarding, reset", []string{loForced6}, map[string]string{late: "net.ipv6.conf.all.forwarding = 0"}, "", rewritten(after(late, "net.ipv6.conf.all.forwarding = 0", `net.ipv6.conf.lo.force_forwarding "0"`))},
		{"forced forwarding, left", []string{loForced6}, map[string]string{late: forward6}, "", nil},
		{"a congestion control", []string{"net.ipv4.tcp_allowed_congestion_control = reno"}, map[string]string{late: "net.ipv4.tcp_congestion_control = cubic"}, "", rewritten(after(late, "net.ipv4.tcp_congestion_control = cubic", `net.ipv4.tcp_allowed_congestion_control "reno cubic"`))},
		{"a congestion control in the list", []string{"net.ipv4.tcp_allowed_congestion_control = reno cubic"}, map[string]string{late: "net.ipv4.tcp_congestion_control = cubic"}, "", nil},
		{"one of two", []string{"vm.dirty_bytes = 268435456"}, map[string]string{late: "vm.dirty_ratio = 15"}, after(late, "vm.dirty_ratio = 15", `vm.dirty_bytes "0"`), nil},
		{"one of two, earlier", []string{"vm.dirty_bytes = 268435456"}, map[string]string{early: "vm.dirty_ratio = 15"}, "", nil},
		{"one of two, 0 already", []string{"vm.dirty_bytes = 268435456"}, map[string]string{late: "vm.dirty_ratio = 0"}, "", nil},
		{"one of two, which 0 resets", []string{"vm.dirty_background_bytes = 134217728"}, map[string]string{late: "vm.dirty_background_ratio = 0"}, "", rewritten(after(late, "vm.dirty_background_ratio = 0", `vm.dirty_background_bytes "0"`))},
		{"one of two, which refuses 0", []string{"vm.dirty_background_ratio = 7"}, map[string]string{late: "vm.dirty_background_bytes = 0"}, "", nil},
		{"two names of one variable", []string{"net.netfilter.nf_conntrack_max = 1000000"}, map[string]string{late: "net.nf_conntrack_max = 65536"}, after(late, "net.nf_conntrack_max = 65536", `net.netfilter.nf_conntrack_max "65536"`), nil},
		{"two names of one variable, the other way", []string{"net.nf_conntrack_max = 1000000"}, map[string]string{late: "net.netfilter.nf_conntrack_max = 65536"}, after(late, "net.netfilter.nf_conntrack_max = 65536", `net.nf_conntrack_max "65536"`), nil},
		{"two names of one variable, earlier", []string{"net.netfilter.nf_conntrack_max = 1000000"}, map[string]string{early: "net.nf_conntrack_max = 65536"}, "", nil},
		{"two names of a limit of inotify", []string{"fs.inotify.max_user_watches = 1000000"}, map[string]string{late: "user.max_inotify_watches = 65536"}, after(late, "user.max_inotify_watches = 65536", `fs.inotify.max_user_watches "65536"`), nil},
		{"overcommit", []string{"vm.overcommit_kbytes = 100000"}, map[string]string{late: "vm.overcommit_ratio = 40"}, after(late, "vm.overcommit_ratio = 40", `vm.overcommit_kbytes "0"`), nil},
		// A secret shows as its digest.
		{"a stable_secret", []string{loEUI64}, map[string]string{late: "net.ipv6.conf.lo.stable_secret = " + secret}, after(late, "net.ipv6.conf.lo.stable_secret = sha256:"+sha256Hex([]byte(secret)), `net.ipv6.conf.lo.addr_gen_mode "2"`), nil},
		{"the stable_secret of all", []string{loEUI64}, map[string]string{late: "net.ipv6.conf.default.stable_secret = " + secret}, after(late, "net.ipv6.conf.default.stable_secret = sha256:"+sha256Hex([]byte(secret)), `net.ipv6.conf.lo.addr_gen_mode "2"`), nil},
		{"the stable_secret of another", []string{loEUI64}, map[string]string{late: "net.ipv6.conf.eth0.stable_secret = " + secret}, "", nil},

		// What undoes another sysctl is its own to report, unless it is this one.
		{"a later line for another sysctl", []string{forward, redirects}, map[string]string{late: noRedirects}, "", nil},
		{"another sysctl, by ufw", []string{forward, redirects}, ufw("net/ipv4/conf/all/accept_redirects=0\n"), "", nil},
		{"another sysctl, by tuned", []string{forward, redirects}, tuned(noRedirects + "\n"), "", nil},

		// tend's own drop-ins count as the apply leaves them.
		{"two sysctls that cannot both hold", []string{noAllForward, forward}, nil, "", nil},
		{"the drop-in of a sysctl that nothing removes", []string{allForward}, map[string]string{"/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf": noForward}, after("/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf", noForward, `net.ipv4.conf.all.forwarding "0"`), nil},
		{"a drop-in that is still to change", []string{loNoForward6, "net.ipv6.conf.all.forwarding = 0"}, map[string]string{early: loNoForward6, "/etc/sysctl.d/tend-00-net.ipv6.conf.all.forwarding.conf": forward6}, "", nil},
		{"a name that tend does not give", []string{allForward}, map[string]string{"/etc/sysctl.d/tend-net.ipv4.ip_forward.conf": noForward}, after("/etc/sysctl.d/tend-net.ipv4.ip_forward.conf", noForward, `net.ipv4.conf.all.forwarding "0"`), nil},

		// Globs, and lines that keep them from a key.
		{"a glob", []string{forward}, map[string]string{late: glob}, after(late, glob, `net.ipv4.ip_forward "0"`), map[int]string{239: ""}},
		{"a glob with classes", []string{forward}, map[string]string{late: "net.ipv4.conf.[!d]??.forwarding = 0"}, after(late, "net.ipv4.conf.[!d]??.forwarding = 0", `net.ipv4.ip_forward "0"`), map[int]string{239: ""}},
		{"a glob that does not match", []string{forward}, map[string]string{late: "net.ipv4.conf.e*.forwarding = 0"}, "", nil},
		{"an earlier glob", []string{forward}, map[string]string{early: glob}, "", nil},
		{"a glob, with a line for the other name", []string{forward}, map[string]string{early: allForward, late: glob}, "", nil},
		{"a glob that is kept from the other name", []string{forward}, map[string]string{early: "-net.ipv4.conf.all.forwarding", late: glob}, "", nil},
		{"an earlier glob for the key", []string{loOn6, off6}, map[string]string{early: "net.ipv6.conf.l*.disable_ipv6 = 0"}, "", nil},
		{"an earlier line, taken back", []string{loOn6, off6}, map[string]string{early: loOn6, early2: "-net.ipv6.conf.lo.disable_ipv6"}, "", map[int]string{239: loUndone(early)}},
		{"a line that takes the drop-in back", []string{forward}, map[string]string{late: "-net.ipv4.ip_forward"}, dropped(late, "net.ipv4.ip_forward"), map[int]string{239: ""}},
		{"that of a key that nothing changes", []string{"vm.swappiness = 17"}, map[string]string{late: "-vm/swappiness"}, dropped(late, "vm.swappiness"), map[int]string{239: ""}},
		{"that and the other name", []string{forward}, map[string]string{late: "-net.ipv4.ip_forward\n" + noAllForward}, dropped(late, "net.ipv4.ip_forward"), map[int]string{239: forwardUndone}},
		{"that and the other name, with the same value", []string{forward}, map[string]string{late: "-net.ipv4.ip_forward\n" + allForward}, "", nil},
		{"that of another sysctl, which this one then changes", []string{off6, loOn6}, map[string]string{late: "-net.ipv6.conf.lo.disable_ipv6"}, dropped(late, "net.ipv6.conf.lo.disable_ipv6"), map[int]string{239: ""}},
		{"an earlier one", []string{forward}, map[string]string{early: "-net.ipv4.ip_forward"}, "", nil},
	} {
		for _, version := range []int{239, 249, 257} {
			t.Run(fmt.Sprintf("%s, systemd %d", tc.name, version), func(t *testing.T) {
				dir := t.TempDir()
				onPath(t, dir)
				fakeTool(t, dir, "systemctl", systemctlOf(version))
				c := &resource.Ctx{Context: t.Context(), Declared: map[string]any{"kernel_module dummy": &KernelModuleSpec{Name: "dummy"}}}
				var first *SysctlSpec
				for _, line := range tc.keys {
					key, value, _ := strings.Cut(line, " = ")
					s := sysctlSpec(t, key, value)
					c.Declared["sysctl "+s.Key] = s
					if first == nil {
						first = s
					}
				}
				want := tc.want
				if but, ok := tc.but[version]; ok {
					want = but
				}
				root := t.TempDir()
				sysctlFiles(t, root, tc.files)
				if got := errString(sysctlGuard(c, root, first)); got != want {
					t.Fatalf("error %q\nwant  %q", got, want)
				}
			})
		}
	}

	// The drop-in of a sysctl that leaves the config can go after this one is
	// applied. That of one that is forgotten stays, as the case above has it.
	root := t.TempDir()
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/tend-00-net.ipv4.ip_forward.conf": noForward})
	c := &resource.Ctx{Context: t.Context(), Removing: map[string]any{"sysctl net.ipv4.ip_forward": sysctlSpec(t, "net.ipv4.ip_forward", "0")}}
	if err := sysctlGuard(c, root, sysctlSpec(t, "net.ipv4.conf.all.forwarding", "1")); err != nil {
		t.Fatal(err)
	}
}

// A secret key's values show only as digests: in plans and state through
// Read and Desired, and in messages.
func TestSysctlSecret(t *testing.T) {
	for key, secret := range map[string]bool{
		"net.ipv4.tcp_fastopen_key":             true,
		"net/ipv4/tcp_fastopen_key":             true,
		"net.ipv6.conf.default.stable_secret":   true,
		"net.ipv6.conf.eth0/100.stable_secret":  true,
		"net.ipv4.tcp_fastopen":                 false,
		"net.ipv6.conf.default.stable_secret_x": false,
		"vm.swappiness":                         false,
	} {
		canonical, err := sysctlKey(key)
		if err != nil {
			t.Fatal(err)
		}
		if got := sysctlSecret(canonical); got != secret {
			t.Errorf("%s: secret %v", key, got)
		}
	}

	root, proc := sysctlAt(t)
	const hostKey, configKey = "0badc0de-11111111-22222222-33333333", "44444444-55555555-66666666-77777777"
	digest := func(v string) string { return "sha256:" + sha256Hex([]byte(v)) }
	sysctlFiles(t, proc, map[string]string{"net/ipv4/tcp_fastopen_key": hostKey + "\n"})
	s := sysctlSpec(t, "net.ipv4.tcp_fastopen_key", configKey)
	sysctlFiles(t, "/", map[string]string{s.dropInPath(): "net.ipv4.tcp_fastopen_key = " + hostKey + "\n"})
	o, _, err := sysctlImpl{}.Read(&resource.Ctx{}, s)
	if want := (sysctlObserved{Value: digest(hostKey), DropIn: digest("net.ipv4.tcp_fastopen_key = " + hostKey + "\n")}); err != nil || o != want {
		t.Fatalf("Read: %+v, %v", o, err)
	}
	desired, _ := sysctlImpl{}.Desired(&resource.Ctx{}, s)
	if want := (sysctlObserved{Value: digest(configKey), DropIn: digest(s.dropIn())}); desired != want {
		t.Fatalf("Desired: %+v", desired)
	}

	// A later file's value, in the guard's message.
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/zz-x.conf": "net.ipv4.tcp_fastopen_key = " + hostKey + "\n"})
	err = sysctlGuard(&resource.Ctx{Context: t.Context()}, root, s)
	if err == nil || strings.Contains(err.Error(), hostKey) || !strings.Contains(err.Error(), digest(hostKey)) {
		t.Fatalf("error %v", err)
	}
}

// A secret key's drop-in is readable by root alone, also where one that
// reads the same was not, and state holds neither the host's key nor a copy
// of it.
func TestSysctlSecretDropIn(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the drop-in is root's")
	}
	if runtime.GOOS != "linux" {
		t.Skip("the drop-in's group is root, which macOS does not have")
	}
	const hostKey, configKey = "0badc0de-11111111-22222222-33333333", "44444444-55555555-66666666-77777777"
	_, proc := sysctlAt(t)
	sysctlFiles(t, proc, map[string]string{"net/ipv4/tcp_fastopen_key": hostKey + "\n"})
	s := sysctlSpec(t, "net.ipv4.tcp_fastopen_key", configKey)
	sysctlFiles(t, "/", map[string]string{s.dropInPath(): s.dropIn()})
	d, _, err := Sysctl.Create(&resource.Ctx{}, s)
	if err != nil || string(d) != "{}" {
		t.Fatalf("%s, %v", d, err)
	}
	if fi, err := os.Stat(s.dropInPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("drop-in: %v, %v", fi, err)
	}
}

// sysctlAt points the type at a temporary root for one test, and returns
// it and where the keys are under it.
func sysctlAt(t *testing.T) (root, proc string) {
	t.Helper()
	root = t.TempDir()
	old := sysctlRoot
	sysctlRoot = root
	t.Cleanup(func() { sysctlRoot = old })
	return root, filepath.Join(root, "proc/sys")
}

func TestSysctlReadLive(t *testing.T) {
	_, proc := sysctlAt(t)
	sysctlFiles(t, proc, map[string]string{
		"vm/swappiness":                     "60\n",
		"net/ipv4/tcp_rmem":                 "4096\t131072\t6291456\n",
		"net/ipv4/ip_local_reserved_ports":  "\n",
		"net/ipv4/conf/eth0.100/forwarding": "1\n",
		"net/ipv4/conf/":                    "",
		"kernel/random/boot_id":             "x\n",
		"net/ipv4/route/flush":              "",
		"vm/drop_caches":                    "3\n", // as EL8's kernel has it
	})
	if err := os.Chmod(filepath.Join(proc, "kernel/random/boot_id"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(proc, "net/ipv4/route/flush"), 0o200); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, value string
		ok         bool
		err        string
	}{
		{"vm.swappiness", "60", true, ""},
		{"net.ipv4.tcp_rmem", "4096 131072 6291456", true, ""},
		{"net.ipv4.ip_local_reserved_ports", "", true, ""},
		{"net.ipv4.conf.eth0/100.forwarding", "1", true, ""},
		{"net.ipv4.conf.tend/1.forwarding", "", false, ""},
		{"vm.swappiness.x", "", false, ""}, // ENOTDIR
		{"net.ipv4.conf", "", false, "net.ipv4.conf is a directory of keys"},
		{"kernel.random.boot_id", "", false, "kernel.random.boot_id is read-only"},
		{"net.ipv4.route.flush", "", false, "net.ipv4.route.flush is write-only: writing it triggers an action rather than setting a value; use an exec resource"},
		{"vm.drop_caches", "", false, "vm.drop_caches is write-only: writing it triggers an action rather than setting a value; use an exec resource"},
	} {
		if tc.key == "net.ipv4.route.flush" && os.Geteuid() == 0 {
			continue // root reads any file outside /proc
		}
		s := &SysctlSpec{Key: tc.key, Value: "1"}
		value, ok, err := readLive(s)
		if value != tc.value || ok != tc.ok || errString(err) != tc.err {
			t.Errorf("%s: %q, %v, %v; want %q, %v, %q", tc.key, value, ok, err, tc.value, tc.ok, tc.err)
		}
		// Read reports the plan's errors, and exists otherwise.
		_, exists, rerr := Sysctl.Read(&resource.Ctx{}, &SysctlSpec{Key: tc.key, Value: "1"})
		if errString(rerr) != tc.err || exists != (tc.err == "") {
			t.Errorf("%s: Read: %v, %v", tc.key, exists, rerr)
		}
	}
}

func TestSysctlSetLive(t *testing.T) {
	_, proc := sysctlAt(t)
	sysctlFiles(t, proc, map[string]string{"vm/swappiness": "60\n"})
	if err := setLive(&resource.Ctx{}, sysctlSpec(t, "vm.swappiness", "17")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(proc, "vm/swappiness")); string(b) != "17\n" {
		t.Fatalf("%q", b)
	}
	if err := setLive(&resource.Ctx{}, sysctlSpec(t, "vm.dirty_ratio", "17")); err == nil || !strings.HasPrefix(err.Error(), "no key vm.dirty_ratio ("+proc+"/vm/dirty_ratio does not exist): check its name, or load the module that provides it first, with a kernel_module in depends_on") {
		t.Fatalf("error %v", err)
	}
}

// One variable under two keys, for which a hard link stands in: the write
// of one is not undone for the other, whatever the config gives that one.
func TestSysctlSetLiveSameVariable(t *testing.T) {
	for _, other := range []string{"1", "0"} {
		_, proc := sysctlAt(t)
		sysctlFiles(t, proc, map[string]string{"net/ipv4/ip_forward": "0\n", "net/ipv4/conf/all/": "", "vm/swappiness": "60\n"})
		if err := os.Link(filepath.Join(proc, "net/ipv4/ip_forward"), filepath.Join(proc, "net/ipv4/conf/all/forwarding")); err != nil {
			t.Fatal(err)
		}
		s := sysctlSpec(t, "net.ipv4.ip_forward", "1")
		c := &resource.Ctx{Declared: map[string]any{
			"sysctl net.ipv4.ip_forward":          s,
			"sysctl net.ipv4.conf.all.forwarding": sysctlSpec(t, "net.ipv4.conf.all.forwarding", other),
			"sysctl vm.swappiness":                sysctlSpec(t, "vm.swappiness", "17"),
			"sysctl vm.missing":                   sysctlSpec(t, "vm.missing", "17"),
			"kernel_module dummy":                 &KernelModuleSpec{Name: "dummy"},
		}}
		if err := setLive(c, s); err != nil {
			t.Fatal(err)
		}
		if v, _, _ := readLive(s); v != "1" {
			t.Errorf("the other key at %s: ip_forward %s", other, v)
		}
		if b, _ := os.ReadFile(filepath.Join(proc, "vm/swappiness")); string(b) != "60\n" {
			t.Errorf("vm.swappiness %q", b)
		}
	}
}

// A value in another base than the kernel prints is not written.
func TestSysctlSetLiveOtherBase(t *testing.T) {
	_, proc := sysctlAt(t)
	for _, tc := range []struct {
		before, value string
		refused       bool
	}{
		{"0", "0x10000000", true},
		{"60", "010", true},
		{"60", "00", true},
		{"-1", "-01", true},
		{"32768 60999", "2000 0X9c40", true},
		{"60", "0", false},
		{"60", "10", false},
		{"60", "-1", false},
		// Keys whose own values can start with 0.
		{"00000000,00000003", "00000000,00000001", false},
		{"ff", "0f", false},
		{"", "0-3", false},
	} {
		s := sysctlSpec(t, "vm.x", tc.value)
		sysctlFiles(t, proc, map[string]string{"vm/x": tc.before + "\n"})
		err := setLive(&resource.Ctx{}, s)
		want, live := "", tc.value
		if tc.refused {
			want, live = `the kernel reads "`+tc.value+`" for vm.x as octal or hexadecimal: give the value as /proc/sys prints it, in decimal`, tc.before
		}
		b, _ := os.ReadFile(filepath.Join(proc, "vm/x"))
		if got, _, _ := strings.Cut(string(b), "\n"); errString(err) != want || got != live {
			t.Errorf("%q over %q: error %v, live %q; want %q, %q", tc.value, tc.before, err, got, want, live)
		}
	}
}

// A value read back otherwise than written fails, and the value before is
// put back, unless it is tcp_fastopen_key's "no key": zeros written back
// would be a key anyone knows. A regular file keeps the bytes a shorter
// write leaves, which stands in for a kernel that reads another value.
func TestSysctlSetLiveMisread(t *testing.T) {
	_, proc := sysctlAt(t)
	for _, tc := range []struct{ key, before, value, want string }{
		{"vm.swappiness", "1000", "17", "1000"},
		{"net.ipv4.tcp_fastopen_key", tfoNoKey, "1-2-3-4", "1-2-3-4"},
	} {
		// Not normalized: that writes the key in the kernel's form.
		s := &SysctlSpec{Key: tc.key, Value: tc.value}
		sysctlFiles(t, "/", map[string]string{s.procPath(): tc.before + "\n"})
		err := setLive(&resource.Ctx{}, s)
		if err == nil || !strings.HasPrefix(err.Error(), "the kernel set "+tc.key+" to ") {
			t.Fatalf("%s: error %v", tc.key, err)
		}
		b, _ := os.ReadFile(filepath.Join(proc, swapDots(tc.key)))
		if got, _, _ := strings.Cut(string(b), "\n"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.key, got, tc.want)
		}
	}
}

// Removal deletes the drop-in, whatever is there now, and leaves the live
// value, also when the key is gone.
func TestSysctlDelete(t *testing.T) {
	s := sysctlSpec(t, "vm.swappiness", "17")
	if !Sysctl.IsSetting(&resource.Ctx{}, s) {
		t.Error("not a setting")
	}
	for _, tc := range []struct{ name, live, dropIn string }{
		{"as applied", "17\n", "vm.swappiness = 17\n"},
		{"changed by hand", "33\n", "vm.swappiness = 33\n"},
		{"a link", "17\n", "@/dev/null"},
		{"the key is gone", "", "vm.swappiness = 17\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, proc := sysctlAt(t)
			if tc.live != "" {
				sysctlFiles(t, proc, map[string]string{"vm/swappiness": tc.live})
			}
			sysctlFiles(t, "/", map[string]string{s.dropInPath(): tc.dropIn})
			for range 2 { // idempotent
				if err := Sysctl.Delete(&resource.Ctx{}, &state.Record{Spec: []byte(`{"key":"vm.swappiness","value":"17"}`), Data: []byte("{}")}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Lstat(s.dropInPath()); !os.IsNotExist(err) {
				t.Fatalf("the drop-in is left: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(proc, "vm/swappiness")); string(b) != tc.live {
				t.Fatalf("live %q, want %q", b, tc.live)
			}
		})
	}
}

// Read observes what tend would replace: a file or a link. A link to
// something other than a file reads as empty; anything else fails the plan,
// without opening it.
func TestSysctlReadDropIn(t *testing.T) {
	s := sysctlSpec(t, "vm.swappiness", "17")
	for _, tc := range []struct {
		name, content, dropIn, err string
	}{
		{"nothing", "", "", ""},
		{"a file", "vm.swappiness=33\n", "vm.swappiness=33\n", ""},
		{"a link to a file", "@../sysctl.conf", "vm.swappiness = 40\n", ""},
		{"a link to nothing", "@missing", "", ""},
		{"a link to /dev/null", "@/dev/null", "", ""},
		{"a link to a FIFO", "@../tend-fifo", "", ""},
		{"a directory", "/", "", "/etc/sysctl.d/tend-vm.swappiness.conf is a directory; tend replaces only a file or a link"},
		{"a FIFO", "|", "", "/etc/sysctl.d/tend-vm.swappiness.conf is a FIFO; tend replaces only a file or a link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := sysctlAt(t)
			sysctlFiles(t, root, map[string]string{"/etc/sysctl.conf": "vm.swappiness = 40\n", "/etc/tend-fifo": "|"})
			path := "/etc/sysctl.d/tend-vm.swappiness.conf"
			switch tc.content {
			case "":
			case "/":
				sysctlFiles(t, root, map[string]string{path + "/": ""})
			default:
				sysctlFiles(t, root, map[string]string{path: tc.content})
			}
			var o sysctlObserved
			var exists bool
			var err error
			within(t, func() { o, exists, err = sysctlImpl{}.Read(&resource.Ctx{}, s) })
			if want := strings.ReplaceAll(tc.err, "/etc/", root+"/etc/"); errString(err) != want || exists != (err == nil) || o.DropIn != tc.dropIn {
				t.Fatalf("%q, %v, %v; want %q, %q", o.DropIn, exists, err, tc.dropIn, want)
			}
		})
	}
}
