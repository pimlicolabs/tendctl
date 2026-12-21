package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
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
		{"net/ipv4/ip_forward", "net.ipv4.ip_forward", "/proc/sys/net/ipv4/ip_forward", "/etc/sysctl.d/tend-net.ipv4.ip_forward.conf"},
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

func TestSysctlSetting(t *testing.T) {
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
		value, ok := sysctlSetting([]byte(tc.content), "vm.swappiness")
		if value != tc.value || ok != tc.ok {
			t.Errorf("%q: %q, %v; want %q, %v", tc.content, value, ok, tc.value, tc.ok)
		}
	}
	// A name with a dot, in either form.
	for _, content := range []string{"net.ipv4.conf.eth0/100.forwarding = 1", "net/ipv4/conf/eth0.100/forwarding = 1"} {
		if value, ok := sysctlSetting([]byte(content), "net.ipv4.conf.eth0/100.forwarding"); value != "1" || !ok {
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
			within(t, func() { err = sysctlGuard(root, sysctlSpec(t, "vm.swappiness", "17")) })
			if got := errString(err); got != tc.want {
				t.Fatalf("error %q\nwant  %q", got, tc.want)
			}
		})
	}

	// Fields compared, in a multi-value key's file.
	root := t.TempDir()
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/zz-x.conf": "net.ipv4.ip_local_port_range = 20000\t40000\n"})
	if err := sysctlGuard(root, sysctlSpec(t, "net/ipv4/ip_local_port_range", "20000 40000")); err != nil {
		t.Fatal(err)
	}
	if err := sysctlGuard(root, sysctlSpec(t, "net.ipv4.ip_local_port_range", "20000 40001")); err == nil {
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
			"/etc/tend-ufw.conf": "net/ipv4/ip_forward=1\n",
		}), redirects, "1", ""},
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
			within(t, func() { err = sysctlGuard(root, sysctlSpec(t, tc.key, tc.value)) })
			if got := errString(err); got != tc.want {
				t.Fatalf("error %q\nwant  %q", got, tc.want)
			}
		})
	}

	// A later drop-in is named first.
	root := t.TempDir()
	sysctlFiles(t, root, ubuntu("ENABLED=yes"))
	sysctlFiles(t, root, map[string]string{"/etc/sysctl.d/zz-x.conf": redirects + " = 2\n"})
	if err := sysctlGuard(root, sysctlSpec(t, redirects, "1")); err == nil || !strings.HasPrefix(err.Error(), "/etc/sysctl.d/zz-x.conf sets") {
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
			if got := errString(sysctlGuard(root, sysctlSpec(t, "vm.swappiness", "17"))); got != tc.want {
				t.Fatalf("error %q\nwant  %q", got, tc.want)
			}
		})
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
		if got := sysctlSecret(sysctlSpec(t, key, "1").Key); got != secret {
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
	err = sysctlGuard(root, s)
	if err == nil || strings.Contains(err.Error(), hostKey) || !strings.Contains(err.Error(), digest(hostKey)) {
		t.Fatalf("error %v", err)
	}
}

// A secret key's original value goes to a backup readable by root alone,
// not into state; removal writes it back and removes the backup.
func TestSysctlSecretOriginal(t *testing.T) {
	const hostKey, configKey = "0badc0de-11111111-22222222-33333333", "44444444-55555555-66666666-77777777"
	_, proc := sysctlAt(t)
	live := filepath.Join(proc, "net/ipv4/tcp_fastopen_key")
	sysctlFiles(t, proc, map[string]string{"net/ipv4/tcp_fastopen_key": hostKey + "\n"})
	c := &resource.Ctx{BackupDir: t.TempDir()}
	s := sysctlSpec(t, "net.ipv4.tcp_fastopen_key", configKey)

	// As root, Create succeeds; otherwise writing the drop-in fails at its
	// owner, and Create puts back the key and removes the backup.
	d, err := sysctlImpl{}.Create(c, s, &sysctlObserved{})
	if err != nil {
		t.Logf("create, not as root: %v", err)
		if b, _ := os.ReadFile(live); string(b) != hostKey+"\n" {
			t.Fatalf("live %q after a failed create", b)
		}
		if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 {
			t.Fatalf("backups left: %v", entries)
		}
		if d.OriginalBackup, err = backUpSecret(c, s, hostKey); err != nil {
			t.Fatal(err)
		}
		sysctlFiles(t, proc, map[string]string{"net/ipv4/tcp_fastopen_key": configKey + "\n"})
	} else if fi, err := os.Stat(s.dropInPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("drop-in: %v, %v", fi, err)
	}
	if b := string(sysctlJSON(t, d)); d.Original != nil || strings.Contains(b, hostKey) {
		t.Fatalf("undo data %s", b)
	}
	if fi, err := os.Stat(d.OriginalBackup); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup: %v, %v", fi, err)
	}
	for range 2 {
		if err := Sysctl.Delete(c, &state.Record{Spec: sysctlJSON(t, s), Data: sysctlJSON(t, d)}); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(live); string(b) != hostKey+"\n" {
		t.Fatalf("live %q", b)
	}
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 {
		t.Fatalf("backups left: %v", entries)
	}
}

// A tcp_fastopen_key the host had not set reads as zeros, which would be a
// key anyone knows: removal writes a new random key instead.
func TestSysctlFastOpenNoKey(t *testing.T) {
	const configKey = "44444444-55555555-66666666-77777777"
	_, proc := sysctlAt(t)
	live := filepath.Join(proc, "net/ipv4/tcp_fastopen_key")
	sysctlFiles(t, proc, map[string]string{"net/ipv4/tcp_fastopen_key": configKey + "\n"})
	c := &resource.Ctx{BackupDir: t.TempDir()}
	s := sysctlSpec(t, "net.ipv4.tcp_fastopen_key", configKey)
	backup, err := backUpSecret(c, s, tfoNoKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := Sysctl.Delete(c, &state.Record{Spec: sysctlJSON(t, s), Data: sysctlJSON(t, sysctlData{OriginalBackup: backup})}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(live)
	if got := sysctlFields(string(b)); got == tfoNoKey || got == configKey || !regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{8}){3}$`).MatchString(got) {
		t.Fatalf("live %q", b)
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
		"vm/drop_caches":                    "",
	})
	if err := os.Chmod(filepath.Join(proc, "kernel/random/boot_id"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(proc, "vm/drop_caches"), 0o200); err != nil {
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
		{"vm.drop_caches", "", false, "vm.drop_caches is write-only: writing it triggers an action rather than setting a value; use an exec resource"},
	} {
		if tc.key == "vm.drop_caches" && os.Geteuid() == 0 {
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
	sysctlFiles(t, proc, map[string]string{"vm/swappiness": "60\n", "vm/dirty_bytes": "0\n"})
	s := sysctlSpec(t, "vm.swappiness", "17")
	b, err := readBefore(s)
	if err != nil || b.value != "60" || b.coupled != nil {
		t.Fatalf("%+v, %v", b, err)
	}
	if err := setLive(s, b); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(proc, "vm/swappiness")); string(b) != "17\n" {
		t.Fatalf("%q", b)
	}
	// vm.dirty_bytes's other, vm.dirty_ratio, does not exist here: left out.
	if b, err := readBefore(sysctlSpec(t, "vm.dirty_bytes", "67108864")); err != nil || b.value != "0" || b.coupled != nil {
		t.Fatalf("%+v, %v", b, err)
	}
	if _, err := readBefore(sysctlSpec(t, "vm.dirty_ratio", "17")); err == nil || !strings.HasPrefix(err.Error(), "no key vm.dirty_ratio ("+proc+"/vm/dirty_ratio does not exist): check its name, or load the module that provides it first, with a kernel_module in depends_on") {
		t.Fatalf("error %v", err)
	}
}

// The keys the kernel changes when a key is written, from its handlers.
func TestSysctlCoupled(t *testing.T) {
	_, proc := sysctlAt(t)
	sysctlFiles(t, proc, map[string]string{
		"net/ipv4/conf/all/":      "",
		"net/ipv4/conf/default/":  "",
		"net/ipv4/conf/eth0/":     "",
		"net/ipv4/conf/eth0.100/": "",
		"net/ipv4/conf/lo/":       "",
		"net/ipv6/conf/all/":      "",
		"net/ipv6/conf/default/":  "",
		"net/ipv6/conf/eth0/":     "",
	})
	ipv4 := []string{"net.ipv4.conf.default.forwarding", "net.ipv4.conf.eth0.forwarding", "net.ipv4.conf.eth0/100.forwarding", "net.ipv4.conf.lo.forwarding", "net.ipv4.conf.all.accept_redirects"}
	for key, want := range map[string][]string{
		"vm.dirty_bytes":                                {"vm.dirty_ratio"},
		"vm.dirty_ratio":                                {"vm.dirty_bytes"},
		"vm.dirty_background_bytes":                     {"vm.dirty_background_ratio"},
		"vm.dirty_background_ratio":                     {"vm.dirty_background_bytes"},
		"vm.overcommit_kbytes":                          {"vm.overcommit_ratio"},
		"vm.overcommit_ratio":                           {"vm.overcommit_kbytes"},
		"net.ipv4.ip_forward":                           ipv4,
		"net.ipv4.conf.all.forwarding":                  ipv4,
		"net.ipv6.conf.all.forwarding":                  {"net.ipv6.conf.default.forwarding", "net.ipv6.conf.eth0.forwarding"},
		"net.ipv6.conf.all.disable_ipv6":                {"net.ipv6.conf.default.disable_ipv6", "net.ipv6.conf.eth0.disable_ipv6"},
		"net.ipv6.conf.all.addr_gen_mode":               {"net.ipv6.conf.default.addr_gen_mode", "net.ipv6.conf.eth0.addr_gen_mode"},
		"net.ipv6.conf.all.ignore_routes_with_linkdown": {"net.ipv6.conf.default.ignore_routes_with_linkdown", "net.ipv6.conf.eth0.ignore_routes_with_linkdown"},
		"vm.swappiness":                                 nil,
		"net.ipv4.conf.eth0.forwarding":                 nil,
		"net.ipv4.conf.default.forwarding":              nil,
		"net.ipv6.conf.all.accept_ra":                   nil,
	} {
		if got, err := sysctlCoupled(key); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, %v; want %q", key, got, err, want)
		}
	}
}

// Removal writes back, besides the key, the keys the kernel changed with
// it, when the key itself differs; otherwise it leaves them.
func TestSysctlDeleteRestoresCoupled(t *testing.T) {
	for _, tc := range []struct {
		name      string
		live      string
		wantRatio string
	}{
		// A regular file keeps the bytes a shorter write leaves: one digit.
		{"tend's value", "9\n", "20"},
		// A person wrote dirty_ratio since, which zeroed dirty_bytes.
		{"set back by hand", "0\n", "15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, proc := sysctlAt(t)
			sysctlFiles(t, proc, map[string]string{"vm/dirty_bytes": tc.live, "vm/dirty_ratio": "15\n"})
			if tc.live != "0\n" {
				sysctlFiles(t, proc, map[string]string{"vm/dirty_ratio": "0\n"})
			}
			s := sysctlSpec(t, "vm.dirty_bytes", "67108864")
			zero := "0"
			d := sysctlData{Original: &zero, Coupled: map[string]string{"vm.dirty_ratio": "20"}}
			for range 2 {
				if err := Sysctl.Delete(&resource.Ctx{BackupDir: t.TempDir()}, &state.Record{Spec: sysctlJSON(t, s), Data: sysctlJSON(t, d)}); err != nil {
					t.Fatal(err)
				}
			}
			for file, want := range map[string]string{"vm/dirty_bytes": "0", "vm/dirty_ratio": tc.wantRatio} {
				if b, _ := os.ReadFile(filepath.Join(proc, file)); sysctlFields(string(b)) != want {
					t.Errorf("%s: %q, want %q", file, b, want)
				}
			}
		})
	}
}

func TestSysctlDelete(t *testing.T) {
	sixty := "60"
	empty := ""
	for _, tc := range []struct {
		name     string
		live     *string // nil: the key is gone
		data     sysctlData
		backup   string  // what the backup holds; "" for none
		wantLive *string // its fields
		wantFile string  // the drop-in's path afterwards; "" for none
	}{
		{"created", ptr("17\n"), sysctlData{Original: &sixty}, "", ptr("60"), ""},
		{"the original is back already", ptr("60\n"), sysctlData{Original: &sixty}, "", ptr("60"), ""},
		// A regular file keeps the bytes a shorter write leaves; the kernel
		// reads the write alone.
		{"an empty original", ptr("8\n"), sysctlData{Original: &empty}, "", ptr(""), ""},
		{"tend own cleared the data", ptr("17\n"), sysctlData{}, "", ptr("17"), ""},
		{"the key is gone", nil, sysctlData{Original: &sixty}, "", nil, ""},
		{"a file was there", ptr("17\n"), sysctlData{Original: &sixty}, "vm.swappiness=33\n", ptr("60"), "vm.swappiness=33\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, proc := sysctlAt(t)
			c := &resource.Ctx{BackupDir: t.TempDir()}
			s := sysctlSpec(t, "vm.swappiness", "17")
			if tc.live != nil {
				sysctlFiles(t, proc, map[string]string{"vm/swappiness": *tc.live})
			}
			path := s.dropInPath()
			if tc.backup != "" {
				sysctlFiles(t, "/", map[string]string{path: tc.backup})
				b, err := moveToBackup(c, "sysctl "+s.Key, path)
				if err != nil {
					t.Fatal(err)
				}
				tc.data.Backup = b
			}
			sysctlFiles(t, "/", map[string]string{path: s.dropIn()})
			// Twice: Delete is idempotent.
			for range 2 {
				if err := Sysctl.Delete(c, &state.Record{Spec: sysctlJSON(t, s), Data: sysctlJSON(t, tc.data)}); err != nil {
					t.Fatal(err)
				}
			}
			b, err := os.ReadFile(filepath.Join(proc, "vm/swappiness"))
			if tc.wantLive == nil {
				if !os.IsNotExist(err) {
					t.Fatalf("the key exists: %q, %v", b, err)
				}
			} else if sysctlFields(string(b)) != *tc.wantLive {
				t.Fatalf("live %q, want %q", b, *tc.wantLive)
			}
			b, err = os.ReadFile(path)
			if tc.wantFile == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("the drop-in is left: %q, %v", b, err)
				}
			} else if string(b) != tc.wantFile {
				t.Fatalf("drop-in path holds %q, want %q", b, tc.wantFile)
			}
			if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 {
				t.Fatalf("backups left: %v", entries)
			}
		})
	}
}

func sysctlJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Read observes what Create would move aside: a file or a link. A link to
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

// A file resource at the drop-in's path fights the sysctl, but each keeps
// its own backup: the sysctl's never replaces the file's of the original.
func TestSysctlBackupIsItsOwn(t *testing.T) {
	_, proc := sysctlAt(t)
	sysctlFiles(t, proc, map[string]string{"vm/swappiness": "60\n"})
	c := &resource.Ctx{BackupDir: t.TempDir()}
	s := sysctlSpec(t, "vm.swappiness", "17")
	path := s.dropInPath()
	// The file resource adopted the path: its backup holds the original, the
	// path what it wrote.
	fileBackup := backupPath(c, path, path)
	sysctlFiles(t, "/", map[string]string{fileBackup: "vm.swappiness=33\n", path: "vm.swappiness = 40\n"})

	// As root, Create writes the drop-in, and Delete undoes it; otherwise
	// writing it fails at its owner, and Create puts back what it moved.
	// Either way the path ends as the file resource left it.
	d, err := sysctlImpl{}.Create(c, s, &sysctlObserved{})
	if err == nil {
		if b, _ := os.ReadFile(path); string(b) != s.dropIn() {
			t.Fatalf("drop-in %q", b)
		}
		err = sysctlImpl{}.Delete(c, s, state.Adopted, d)
	} else {
		t.Logf("create, not as root: %v", err)
		err = nil
	}
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{fileBackup: "vm.swappiness=33\n", path: "vm.swappiness = 40\n", filepath.Join(proc, "vm/swappiness"): "60\n"} {
		if b, err := os.ReadFile(file); string(b) != want {
			t.Errorf("%s holds %q, %v; want %q", file, b, err, want)
		}
	}
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 1 {
		t.Errorf("backups: %v", entries)
	}
}

// A failed write of the drop-in puts the live value back, as Create does:
// the next plan shows the same update, not tend's own write as drift.
func TestSysctlUpdateFailurePutsBack(t *testing.T) {
	_, proc := sysctlAt(t)
	sysctlFiles(t, proc, map[string]string{"vm/swappiness": "17\n"})
	s := sysctlSpec(t, "vm.swappiness", "19")
	// A directory at the drop-in's path: the write fails, for root too.
	sysctlFiles(t, "/", map[string]string{s.dropInPath() + "/x/": ""})
	err := sysctlImpl{}.Update(&resource.Ctx{}, s, sysctlObserved{Value: "17", DropIn: "vm.swappiness = 17\n"}, sysctlData{})
	if err == nil {
		t.Fatal("the update succeeded")
	}
	if b, _ := os.ReadFile(filepath.Join(proc, "vm/swappiness")); sysctlFields(string(b)) != "17" {
		t.Fatalf("live %q after %v", b, err)
	}
}

// Two keys can be one kernel variable: the old key goes back before the new
// one is set, so the new one records the value from before tend.
func TestSysctlReplaceDeletesFirst(t *testing.T) {
	if !Sysctl.DeletesBeforeReplace() {
		t.Fatal("a changed key is created before the old one goes back")
	}
}
