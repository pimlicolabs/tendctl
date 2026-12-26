package resources

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestKernelModuleNormalize(t *testing.T) {
	long := strings.Repeat("a", 55)
	for _, tc := range []struct {
		spec       KernelModuleSpec
		wantParams map[string]string
	}{
		{KernelModuleSpec{Name: "br_netfilter"}, nil},
		{KernelModuleSpec{Name: "8021q"}, nil},
		{KernelModuleSpec{Name: long}, nil},
		{KernelModuleSpec{Name: "dummy", Params: map[string]string{"numdummies": "2"}}, map[string]string{"numdummies": "2"}},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"x": "a,b#c"}}, map[string]string{"x": "a,b#c"}},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"_x1": "-1"}}, map[string]string{"_x1": "-1"}},
		{KernelModuleSpec{Name: "x", Params: map[string]string{}}, nil},
		{KernelModuleSpec{Name: "cramfs", Absent: true}, nil},
		{KernelModuleSpec{Name: "cramfs", Absent: true, Params: map[string]string{}}, nil},
	} {
		s := tc.spec
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", tc.spec, err)
			continue
		}
		if !reflect.DeepEqual(s.Params, tc.wantParams) {
			t.Errorf("%+v: params %#v, want %#v", tc.spec, s.Params, tc.wantParams)
		}
	}

	notName := `must be a module name, such as "br_netfilter"`
	for _, tc := range []struct {
		spec KernelModuleSpec
		want string
	}{
		{KernelModuleSpec{Name: ""}, `name "" ` + notName},
		{KernelModuleSpec{Name: long + "a"}, notName},
		{KernelModuleSpec{Name: "dm-crypt"}, `name "dm-crypt": write "dm_crypt", as the kernel lists it`},
		{KernelModuleSpec{Name: "evil; rm -rf /"}, notName},
		{KernelModuleSpec{Name: "-r"}, `name "-r": write "_r"`},
		{KernelModuleSpec{Name: "a/b"}, notName},
		{KernelModuleSpec{Name: "dummy.ko"}, notName},
		{KernelModuleSpec{Name: "héllo"}, notName},
		{KernelModuleSpec{Name: "dummy\n"}, notName},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"num-dummies": "2"}}, `params: write "num_dummies", not "num-dummies"`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"1x": "2"}}, `params: "1x" must be a parameter name`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"a.b": "2"}}, `params: "a.b" must be a parameter name`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"": "2"}}, `params: "" must be a parameter name`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": ""}}, `params.k: "" must not be empty or contain spaces, quotes, backslashes or control characters`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": "a b"}}, `params.k: "a b" must not be empty`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": `"x"`}}, `params.k: "\"x\"" must not be empty`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": `a\b`}}, `params.k: "a\\b" must not be empty`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": "a\nb"}}, `params.k: "a\nb" must not be empty`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": "a\tb"}}, `must not be empty`},
		{KernelModuleSpec{Name: "x", Params: map[string]string{"k": "a\x00b"}}, `must not be empty`},
		{KernelModuleSpec{Name: "dummy", Absent: true, Params: map[string]string{"numdummies": "2"}}, "absent excludes params"},
	} {
		s := tc.spec
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: error %v, want %q", tc.spec, err, tc.want)
		}
	}
}

// ubuntuShowconfig is the start of modprobe --showconfig on Ubuntu 24.04
// with Ansible's /etc/modprobe.d/dummy.conf, systemd's
// /usr/lib/modprobe.d/systemd.conf and tend's tend-dummy.conf, and
// dummy.numdummies=5 on the kernel command line for the second case.
const ubuntuShowconfig = `blacklist ath_pci
blacklist dummyx
install algif_aead /bin/false
remove iwlwifi (/sbin/lsmod | grep -o -e ^iwlmvm -e ^iwldvm -e ^iwlwifi | xargs /sbin/rmmod) && /sbin/modprobe -r mac80211
options snd_pcsp index=-2
options dummy numdummies=2
options md_mod start_ro=1
options bonding max_bonds=0
options dummy numdummies=0
options ifb numifbs=0
options dummy numdummies=3
softdep uhci_hcd pre: ehci-hcd

# End of configuration files. Dumping indexes now:

alias dummy dummy
options dummy numdummies=9
`

func TestParseModprobeConfig(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      modprobeConfig
	}{
		{"systemd's 0 loses to tend's file", ubuntuShowconfig, modprobeConfig{Params: map[string]string{"numdummies": "3"}}},
		{"the command line comes last", strings.Replace(ubuntuShowconfig, "softdep", "options dummy numdummies=5\nsoftdep", 1), modprobeConfig{Params: map[string]string{"numdummies": "5"}}},
		{"other modules", ubuntuShowconfig, modprobeConfig{Params: map[string]string{}}},
		{"blacklist dummyx is not dummy's", "blacklist dummyx\nblacklist xdummy\n", modprobeConfig{Params: map[string]string{}}},
		{"blacklisted", "blacklist pcspkr\n", modprobeConfig{Params: map[string]string{}, Blacklisted: true}},
		{"quotes, bare keys, dashes", "options kvm_intel b=\"x y\" nested num-dummies=1\n", modprobeConfig{Params: map[string]string{"b": "x y", "nested": "", "num_dummies": "1"}}},
		{"a comment is a parameter", "options dummy x=1 #Comment\n", modprobeConfig{Params: map[string]string{"x": "1", "#Comment": ""}}},
		{"the last value wins", "options dummy x=1 y=2\noptions dummy x=3\n", modprobeConfig{Params: map[string]string{"x": "3", "y": "2"}}},
		{"kmod's messages", "modprobe: WARNING: /etc/modprobe.d/x.conf line 1: ignoring bad line starting with 'options'\noptions dummy x=1\n", modprobeConfig{Params: map[string]string{"x": "1"}}},
		{"tabs and no final newline", "options\tdummy\tx=1\ty=2", modprobeConfig{Params: map[string]string{"x": "1", "y": "2"}}},
		{"a module written with -", "options dm-mod x=1\nblacklist dm-mod\n", modprobeConfig{Params: map[string]string{"x": "1"}, Blacklisted: true}},
		{"tend's block file", moduleBlockContent("dummy"), modprobeConfig{Params: map[string]string{}, Blacklisted: true, Install: "install dummy /bin/false"}},
		{"the first install line wins", "install dummyx /bin/true\ninstall dummy /sbin/modprobe --ignore-install dummy\ninstall dummy /bin/false\n",
			modprobeConfig{Params: map[string]string{}, Install: "install dummy /sbin/modprobe --ignore-install dummy"}},
		{"an install pattern", "install dumm? /bin/true\ninstall dummy /bin/false\n", modprobeConfig{Params: map[string]string{}, Install: "install dumm? /bin/true"}},
		{"an install pattern with a range", "install [a-c]ummy /bin/true\ninstall [c-e]ummy /bin/false\n", modprobeConfig{Params: map[string]string{}, Install: "install [c-e]ummy /bin/false"}},
		{"an install pattern with a negated range", "install dumm[!y] /bin/true\ninstall dumm[!x] /bin/false\n", modprobeConfig{Params: map[string]string{}, Install: "install dumm[!x] /bin/false"}},
		{"the same, written with ^", "install dumm[^y] /bin/true\ninstall dumm[^x] /bin/false\n", modprobeConfig{Params: map[string]string{}, Install: "install dumm[^x] /bin/false"}},
		{"a ! that is not first in its range", "install dumm[x!y] /bin/true\n", modprobeConfig{Params: map[string]string{}, Install: "install dumm[x!y] /bin/true"}},
		{"a [ in a range", "install dumm[[!x] /bin/true\n", modprobeConfig{Params: map[string]string{}}},
		{"an install line written with -", "install\tdm-mod\t/bin/true \n", modprobeConfig{Params: map[string]string{}, Install: "install\tdm-mod\t/bin/true"}},
		{"Ubuntu's algif_aead", ubuntuShowconfig, modprobeConfig{Params: map[string]string{}, Install: "install algif_aead /bin/false"}},
		{"empty", "", modprobeConfig{Params: map[string]string{}}},
	} {
		name := "dummy"
		switch tc.name {
		case "other modules":
			name = "ifb"
			tc.want.Params["numifbs"] = "0"
		case "blacklisted":
			name = "pcspkr"
		case "quotes, bare keys, dashes":
			name = "kvm_intel"
		case "a module written with -", "an install line written with -":
			name = "dm_mod"
		case "Ubuntu's algif_aead":
			name = "algif_aead"
		}
		if got := parseModprobeConfig(tc.out, name); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestModprobeConfigBlocks(t *testing.T) {
	for _, tc := range []struct {
		cfg                    modprobeConfig
		loadsNothing, fromBoot bool
	}{
		{modprobeConfig{}, false, false},
		{modprobeConfig{Blacklisted: true}, false, true},
		{modprobeConfig{Install: "install dummy /bin/false"}, true, true},
		{modprobeConfig{Install: "install dummy /usr/bin/false"}, true, true},
		{modprobeConfig{Install: "install cramfs /bin/true"}, true, true},
		{modprobeConfig{Install: "install\tcramfs\t true"}, true, true},
		{modprobeConfig{Install: "install dummy /sbin/modprobe --ignore-install dummy"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/false; modprobe -i dummy"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true # CIS"}, true, true},
		{modprobeConfig{Install: "install dummy /bin/true # CIS 1.1.1 (off; see $wiki)"}, true, true},
		{modprobeConfig{Install: "install dummy /bin/true\t# don't load (off)"}, true, true},
		{modprobeConfig{Install: "install dummy /bin/false dummy is disabled"}, true, true},
		{modprobeConfig{Install: "install dummy /bin/true || modprobe -i dummy"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true && modprobe -i dummy # CIS"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true $(modprobe -i dummy)"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true `modprobe -i dummy`"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true && modprobe -i dummy\t# CIS"}, false, false},
		{modprobeConfig{Install: `install dummy /bin/true " #" ; modprobe -i dummy`}, false, false},
		{modprobeConfig{Install: `install dummy /bin/true \ #; modprobe -i dummy`}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true#; modprobe -i dummy"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true x#; modprobe -i dummy"}, false, false},
		{modprobeConfig{Install: "install dummy /bin/true;modprobe -i dummy"}, false, false},
		{modprobeConfig{Install: `install dummy /bin/echo "dummy is disabled"`}, false, false},
		{modprobeConfig{Install: "install dummy"}, false, false},
		{modprobeConfig{Blacklisted: true, Install: "install nf_conntrack /usr/sbin/modprobe --ignore-install nf_conntrack $CMDLINE_OPTS"}, false, true},
	} {
		if got := tc.cfg.installLoadsNothing(); got != tc.loadsNothing {
			t.Errorf("%+v: loads nothing %v, want %v", tc.cfg, got, tc.loadsNothing)
		}
		if got := tc.cfg.keepsFromBoot(); got != tc.fromBoot {
			t.Errorf("%+v: keeps from boot %v, want %v", tc.cfg, got, tc.fromBoot)
		}
	}
}

func TestSplitModuleArgs(t *testing.T) {
	for _, tc := range []struct {
		args string
		want [][2]string
	}{
		{"", nil},
		{"  \t\n", nil},
		{"a=1", [][2]string{{"a", "1"}}},
		{"  a=1 \t b=2  ", [][2]string{{"a", "1"}, {"b", "2"}}},
		{"nested", [][2]string{{"nested", ""}}},
		{"a=", [][2]string{{"a", ""}}},
		{`b="x y" c`, [][2]string{{"b", "x y"}, {"c", ""}}},
		{`"b=x y" c`, [][2]string{{"b", "x y"}, {"c", ""}}},
		{`"nested"`, [][2]string{{"nested", ""}}},
		{`b=a"x y"`, [][2]string{{"b", `a"x y"`}}},
		{`b="`, [][2]string{{"b", ""}}},
		{`b="x`, [][2]string{{"b", "x"}}},
		{`b=x=y`, [][2]string{{"b", "x=y"}}},
		{`num-dummies=1`, [][2]string{{"num_dummies", "1"}}},
		{`x=1 #Comment`, [][2]string{{"x", "1"}, {"#Comment", ""}}},
	} {
		if got := splitModuleArgs(tc.args); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestModulesLoadLists(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"dummy\n", true},
		{"dummy", true},
		{"  dummy \t\n", true},
		{"# by hand\ndummy\n", true},
		{"8021q\ndummy\n", true},
		{"", false},
		{"\n\n", false},
		{"# dummy\n", false},
		{"; dummy\n", false},
		{"#dummy\n;dummy\n", false},
		{"dummyx\n", false},
		{"dummy x\n", false},
		{"dummy.ko\n", false},
	} {
		if got := listsModule(tc.content, "dummy"); got != tc.want {
			t.Errorf("%q: %v, want %v", tc.content, got, tc.want)
		}
	}
	if !listsModule("br-netfilter\n", "br_netfilter") {
		t.Error("br-netfilter does not list br_netfilter")
	}
}

func TestModuleFileName(t *testing.T) {
	for p, want := range map[string]string{
		// modules.builtin lines.
		"kernel/drivers/md/dm-mod.ko":    "dm_mod",
		"kernel/net/ipv4/tcp_cubic.ko":   "tcp_cubic",
		"kernel/net/packet/af_packet.ko": "af_packet",
		"kernel/drivers/block/loop.ko":   "loop",
		// Files in initramfs images.
		"usr/lib/modules/6.8.0-155-generic/kernel/drivers/md/raid0.ko.zst":                       "raid0",
		"usr/lib/modules/5.14.0-687.66.1.el9_8.x86_64/kernel/drivers/md/raid0.ko.xz":             "raid0",
		"usr/lib/modules/6.12.0/kernel/drivers/usb/storage/usb-storage.ko.gz":                    "usb_storage",
		"usr/lib/modules/6.8.0-155-generic/modules.dep":                                          "",
		"usr/lib/modules/6.8.0-155-generic/kernel/drivers/md":                                    "",
		"usr/lib/firmware/raid0.zst":                                                             "",
		"usr/lib/modules/6.8.0-155-generic/kernel/drivers/md/raid0.ko.zst.sig":                   "",
		"usr/lib/modules/5.14.0-687.66.1.el9_8.x86_64/kernel/arch/x86/crypto/crc32c-intel.ko.xz": "crc32c_intel",
	} {
		if got := moduleFileName(p); got != want {
			t.Errorf("%q: %q, want %q", p, got, want)
		}
	}
}

func TestRenderModuleOptions(t *testing.T) {
	got := renderModuleOptions("dummy", map[string]string{"numdummies": "2", "b": "x", "a_z": "1"})
	if want := "options dummy a_z=1 b=x numdummies=2\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := parseModprobeConfig(got, "dummy").Params, map[string]string{"numdummies": "2", "b": "x", "a_z": "1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("read back %v, want %v", got, want)
	}
}

func TestModuleBlockContent(t *testing.T) {
	if got, want := moduleBlockContent("dummy"), "blacklist dummy\ninstall dummy /bin/false\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestModuleHolders(t *testing.T) {
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{nil, "none listed"},
		{[]string{"stp"}, "stp"},
		{[]string{"bridge", "stp"}, "bridge, stp"},
	} {
		if got := moduleHolders(tc.names); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.names, got, tc.want)
		}
	}
}

func TestKernelModulePaths(t *testing.T) {
	got, err := KernelModule.ManagedPaths(&resource.Ctx{}, &KernelModuleSpec{Name: "dummy"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/etc/modules-load.d/tend-dummy.conf", "/etc/modprobe.d/tend-dummy.conf"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	for _, p := range got {
		if checkPath(p) != nil {
			t.Errorf("%q is not absolute and clean", p)
		}
	}
	if got, _ := KernelModule.ManagedPaths(&resource.Ctx{}, &KernelModuleSpec{Name: "dummy", Absent: true}); !reflect.DeepEqual(got, want) {
		t.Errorf("with absent: %q, want %q", got, want)
	}
}

// modulesAt points the type's directories at a temporary tree and returns
// a Ctx whose data directory is there too.
func modulesAt(t *testing.T) *resource.Ctx {
	t.Helper()
	dir := t.TempDir()
	oldLoad, oldProbe, oldSys, oldModules, oldBoot, oldRelease, oldMeta := modulesLoadDir, modprobeDir, sysModuleDir, kernelModulesDir, bootDir, kernelReleasePath, moduleFileMeta
	modulesLoadDir, modprobeDir, sysModuleDir = dir+"/modules-load.d", dir+"/modprobe.d", dir+"/sys/module"
	kernelModulesDir, bootDir, kernelReleasePath = dir+"/lib/modules", dir+"/boot", dir+"/osrelease"
	// tend's files are root's; the test's own user writes them here.
	moduleFileMeta = myMeta(t, "0644")
	t.Cleanup(func() {
		modulesLoadDir, modprobeDir, sysModuleDir, kernelModulesDir, bootDir, kernelReleasePath, moduleFileMeta = oldLoad, oldProbe, oldSys, oldModules, oldBoot, oldRelease, oldMeta
	})
	for _, d := range []string{modulesLoadDir, modprobeDir, sysModuleDir, kernelModulesDir, bootDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeModuleFile(t, kernelReleasePath, "6.12.0-test\n")
	return &resource.Ctx{Context: context.Background(), DataDir: dir + "/data"}
}

func writeModuleFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// moduleFileIs fails the test unless path holds content, or, for "", nothing.
func moduleFileIs(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	switch {
	case content == "" && !os.IsNotExist(err):
		t.Errorf("%s: %q, %v; want nothing there", path, got, err)
	case content != "" && (err != nil || string(got) != content):
		t.Errorf("%s: %q, %v; want %q", path, got, err, content)
	}
}

// Removal deletes both files, whatever they hold, and neither loads nor
// unloads the module, with or without absent.
func TestKernelModuleDelete(t *testing.T) {
	for _, tc := range []struct {
		spec          string
		live          bool
		load, options string
	}{
		{`{"name":"dummy","params":{"x":"1"}}`, true, "dummy\n", "options dummy x=1\n"},
		{`{"name":"dummy","absent":true}`, false, "", moduleBlockContent("dummy")},
	} {
		c := modulesAt(t)
		runs := fakeModuleTools(t, "")
		if tc.live {
			liveModule(t, "dummy")
		}
		if tc.load != "" {
			writeModuleFile(t, moduleLoadPath("dummy"), tc.load)
		}
		writeModuleFile(t, moduleOptionsPath("dummy"), tc.options)
		if !KernelModule.IsSetting(c, &KernelModuleSpec{Name: "dummy"}) {
			t.Error("not a setting")
		}
		for range 2 { // idempotent
			if err := KernelModule.Delete(c, &state.Record{Spec: []byte(tc.spec), Data: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
		}
		moduleFileIs(t, moduleLoadPath("dummy"), "")
		moduleFileIs(t, moduleOptionsPath("dummy"), "")
		if got := readRuns(t, runs); got != nil {
			t.Errorf("%s: runs %q", tc.spec, got)
		}
		if live, err := moduleLive("dummy"); live != tc.live || err != nil {
			t.Errorf("%s: loaded %v, %v", tc.spec, live, err)
		}
	}
}

func TestSaveModuleFiles(t *testing.T) {
	modulesAt(t)
	load, options := moduleLoadPath("dummy"), moduleOptionsPath("dummy")
	writeModuleFile(t, load, "dummy\n")
	if err := os.Chmod(load, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := saveModuleFiles("dummy")
	if err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, load, "x\n")
	writeModuleFile(t, options, moduleBlockContent("dummy"))
	for _, f := range saved {
		if err := f.restore(); err != nil {
			t.Fatal(err)
		}
	}
	moduleFileIs(t, load, "dummy\n")
	moduleFileIs(t, options, "")
	if fi, err := os.Stat(load); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v; want 0600", fi.Mode(), err)
	}

	if err := os.Mkdir(options, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := saveModuleFiles("dummy"); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
		t.Errorf("a directory: %v", err)
	}
}

func TestModuleLiveAndInUse(t *testing.T) {
	modulesAt(t)
	if live, err := moduleLive("dummy"); live || err != nil {
		t.Errorf("not loaded: %v, %v", live, err)
	}
	writeModuleFile(t, sysModuleDir+"/dummy/initstate", "coming\n")
	if live, err := moduleLive("dummy"); live || err != nil {
		t.Errorf("coming: %v, %v", live, err)
	}
	writeModuleFile(t, sysModuleDir+"/dummy/initstate", "live\n")
	writeModuleFile(t, sysModuleDir+"/dummy/refcnt", "0\n")
	if live, err := moduleLive("dummy"); !live || err != nil {
		t.Errorf("live: %v, %v", live, err)
	}
	if inUse, holders, err := moduleInUse("dummy"); inUse || holders != "none listed" || err != nil {
		t.Errorf("unused: %v %q %v", inUse, holders, err)
	}

	writeModuleFile(t, sysModuleDir+"/llc/refcnt", "2\n")
	if inUse, holders, err := moduleInUse("llc"); !inUse || holders != "none listed" || err != nil {
		t.Errorf("held by a mount: %v %q %v", inUse, holders, err)
	}
	for _, h := range []string{"stp", "bridge"} {
		if err := os.MkdirAll(sysModuleDir+"/llc/holders/"+h, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if inUse, holders, err := moduleInUse("llc"); !inUse || holders != "bridge, stp" || err != nil {
		t.Errorf("held by modules: %v %q %v", inUse, holders, err)
	}
}

// fakeModuleTools puts fake modprobe, rmmod, lsinitramfs and
// update-initramfs alone on PATH, so no real one runs, and returns the file
// each run is logged to, a line each. modprobe loads and rmmod unloads in
// the fake /sys/module; modprobe -R names the module itself, and
// modprobe --showconfig prints the files of the fake modprobe.d in name
// order. lsinitramfs prints listing; update-initramfs fails for the
// releases in failFor.
func fakeModuleTools(t *testing.T, listing string, failFor ...string) (runs string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	runs = filepath.Join(dir, "runs")
	log := "echo \"${0##*/} $*\" >> " + runs + "\n"
	fail := ""
	for _, r := range failFor {
		fail += "if [ \"$3\" = " + r + " ]; then echo 'E: mkinitramfs failure'; exit 1; fi\n"
	}
	for name, body := range map[string]string{
		"modprobe": `case "$1" in
-R) echo "$2" ;;
--showconfig) /bin/cat ` + modprobeDir + `/*.conf 2>/dev/null; true ;;
*) echo live > ` + sysModuleDir + `/"$1"/initstate ;;
esac
`,
		"rmmod":            "echo going > " + sysModuleDir + "/\"$1\"/initstate\n",
		"lsinitramfs":      "printf '%s' '" + listing + "'\n",
		"update-initramfs": fail,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+log+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return runs
}

// liveModule makes the module loaded and unused in the fake /sys/module.
func liveModule(t *testing.T, name string) {
	t.Helper()
	writeModuleFile(t, sysModuleDir+"/"+name+"/initstate", "live\n")
	writeModuleFile(t, sysModuleDir+"/"+name+"/refcnt", "0\n")
}

// initramfsFor makes an installed kernel with an initramfs-tools image.
func initramfsFor(t *testing.T, release string) (image string) {
	t.Helper()
	if err := os.MkdirAll(kernelModulesDir+"/"+release, 0o755); err != nil {
		t.Fatal(err)
	}
	image = bootDir + "/initrd.img-" + release
	writeModuleFile(t, image, "image of "+release)
	return image
}

func readRuns(t *testing.T, runs string) []string {
	t.Helper()
	b, err := os.ReadFile(runs)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	os.Remove(runs)
	return lines
}

// TestBlockModuleUnloadsItAlone: absent unloads the module with rmmod, not
// modprobe -r, which would also unload the modules it pulled in: bridge
// with its bridges under br_netfilter, or llc that another kernel_module
// keeps loaded.
func TestBlockModuleUnloadsItAlone(t *testing.T) {
	c := modulesAt(t)
	runs := fakeModuleTools(t, "")
	liveModule(t, "br_netfilter")
	if err := blockModule(c, "br_netfilter", moduleChange{Loaded: true, Blocked: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := readRuns(t, runs), []string{"modprobe --showconfig", "rmmod br_netfilter"}; !reflect.DeepEqual(got, want) {
		t.Errorf("runs %q, want %q", got, want)
	}
	moduleFileIs(t, moduleOptionsPath("br_netfilter"), moduleBlockContent("br_netfilter"))
}

func TestParseInitramfsListing(t *testing.T) {
	// lsinitramfs, Ubuntu 24.04: initramfs-tools copies /etc/modprobe.d
	// into every image.
	tools := `usr/lib/modules/6.8.0-155-generic/kernel/drivers/md/raid0.ko.zst
usr/lib/modules/6.8.0-155-generic/kernel/drivers/usb/storage/usb-storage.ko.zst
usr/lib/modules/6.8.0-155-generic/modules.dep
etc/modprobe.d
etc/modprobe.d/blacklist.conf
`
	// lsinitrd, Rocky 9: the cloud image's generic one, then a hostonly one.
	generic := `Image: /boot/initramfs-5.14.0-687.66.1.el9_8.x86_64.img: 78M
========================================================================
Early CPIO image
========================================================================
-rw-r--r--   1 root     root     23323648 Aug 14 03:21 kernel/x86/microcode/GenuineIntel.bin
========================================================================
Version: dracut-057-120.git20260728.el9_8

dracut modules:
kernel-modules
mdraid
========================================================================
drwxr-xr-x   2 root     root            0 Aug 14 03:21 etc/modprobe.d
-rw-r--r--   1 root     root          387 Aug 14 03:21 etc/modprobe.d/fips.conf
-rw-r--r--   1 root     root        10588 Aug 14 03:21 usr/lib/modules/5.14.0-687.66.1.el9_8.x86_64/kernel/drivers/md/raid0.ko.xz
-rw-r--r--   1 root     root         6472 Aug 14 03:21 usr/lib/modules/5.14.0-687.66.1.el9_8.x86_64/kernel/arch/x86/crypto/crc32c-intel.ko.xz
-rw-r--r--   1 root     root           15 Aug 14 03:21 usr/lib/dracut/build-parameter.txt
`
	hostonly := generic + "-rw-r--r--   1 root     root          297 Aug 14 03:21 usr/lib/dracut/hostonly-files\n"
	for _, tc := range []struct {
		listing string
		dracut  bool
		want    initramfsContent
	}{
		{tools, false, initramfsContent{Copies: true, Modules: []string{"raid0", "usb_storage"}}},
		{generic, true, initramfsContent{Copies: false, Modules: []string{"crc32c_intel", "raid0"}}},
		{hostonly, true, initramfsContent{Copies: true, Modules: []string{"crc32c_intel", "raid0"}}},
		{"", false, initramfsContent{Copies: true}},
	} {
		if got := parseInitramfsListing(tc.listing, tc.dracut); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%.40q (dracut %v): %+v, want %+v", tc.listing, tc.dracut, got, tc.want)
		}
	}
}

// TestKernelModuleInitramfs: a module an initramfs image holds, with a copy
// of /etc/modprobe.d, has that image built again after each change; a
// failed build puts the files back, and builds the images built before it
// again.
func TestKernelModuleInitramfs(t *testing.T) {
	c := modulesAt(t)
	runs := fakeModuleTools(t, "usr/lib/modules/6.8.0-a/kernel/drivers/md/raid0.ko.zst\n", "6.8.0-c")
	image := initramfsFor(t, "6.8.0-a")
	liveModule(t, "raid0")
	s := &KernelModuleSpec{Name: "raid0", Absent: true}

	if _, err := (kernelModuleImpl{}).Create(c, s, &moduleObserved{Loaded: true}); err != nil {
		t.Fatal(err)
	}
	want := []string{"modprobe -R raid0", "lsinitramfs " + image, "modprobe --showconfig", "rmmod raid0", "update-initramfs -u -k 6.8.0-a"}
	if got := readRuns(t, runs); !reflect.DeepEqual(got, want) {
		t.Errorf("create: %q, want %q", got, want)
	}
	moduleFileIs(t, moduleOptionsPath("raid0"), moduleBlockContent("raid0"))

	// The image did not change: its content is kept in the data directory.
	if err := (kernelModuleImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	want = []string{"update-initramfs -u -k 6.8.0-a"}
	if got := readRuns(t, runs); !reflect.DeepEqual(got, want) {
		t.Errorf("delete: %q, want %q", got, want)
	}
	moduleFileIs(t, moduleOptionsPath("raid0"), "")

	// Another module, which the image does not hold: no build.
	liveModule(t, "dummy")
	if _, err := (kernelModuleImpl{}).Create(c, &KernelModuleSpec{Name: "dummy", Absent: true}, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := readRuns(t, runs), []string{"modprobe -R dummy", "modprobe --showconfig", "rmmod dummy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("not in the image: %q, want %q", got, want)
	}

	// A build writes another image: it is listed again.
	writeModuleFile(t, image, "image of 6.8.0-a, built again")
	if err := (kernelModuleImpl{}).Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	want = []string{"lsinitramfs " + image, "update-initramfs -u -k 6.8.0-a"}
	if got := readRuns(t, runs); !reflect.DeepEqual(got, want) {
		t.Errorf("changed image: %q, want %q", got, want)
	}

	// A second kernel's image fails to build: the block goes, and the first
	// image is built again without it.
	liveModule(t, "raid0")
	image2 := initramfsFor(t, "6.8.0-c")
	if _, err := (kernelModuleImpl{}).Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "E: mkinitramfs failure") {
		t.Fatalf("failed build: %v", err)
	}
	want = []string{"modprobe -R raid0", "lsinitramfs " + image2, "modprobe --showconfig", "rmmod raid0",
		"update-initramfs -u -k 6.8.0-a", "update-initramfs -u -k 6.8.0-c",
		"update-initramfs -u -k 6.8.0-a"}
	if got := readRuns(t, runs); !reflect.DeepEqual(got, want) {
		t.Errorf("failed build: %q, want %q", got, want)
	}
	moduleFileIs(t, moduleOptionsPath("raid0"), "")

	// The second kernel is removed: its entry goes at the next listing.
	if err := os.RemoveAll(kernelModulesDir + "/6.8.0-c"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(image2); err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, image, "image of 6.8.0-a, built once more")
	if builds, err := moduleInitramfs(c, "raid0"); err != nil || !reflect.DeepEqual(builds, [][]string{{"update-initramfs", "-u", "-k", "6.8.0-a"}}) {
		t.Errorf("builds %q, %v", builds, err)
	}
	b, err := os.ReadFile(initramfsCachePath(c))
	if err != nil {
		t.Fatal(err)
	}
	var cache map[string]initramfsContent
	if err := json.Unmarshal(b, &cache); err != nil || len(cache) != 1 || cache[image].Modules[0] != "raid0" {
		t.Errorf("cache %s, %v", b, err)
	}
}

// TestBlockModuleEarlierInstall: kmod runs only the first install command
// it reads for a module, so one in a file read before tend's wins over the
// block unless it loads nothing. The block then fails before the module is
// unloaded, and the failed Create leaves nothing; Read shows the block as
// not holding.
func TestBlockModuleEarlierInstall(t *testing.T) {
	c := modulesAt(t)
	runs := fakeModuleTools(t, "")
	liveModule(t, "dummy")
	s := &KernelModuleSpec{Name: "dummy", Absent: true}
	options, earlier := moduleOptionsPath("dummy"), modprobeDir+"/aa.conf"
	read := func(want moduleObserved) {
		t.Helper()
		if o, exists, err := (kernelModuleImpl{}).Read(c, s); err != nil || !exists || !reflect.DeepEqual(o, want) {
			t.Errorf("read: %+v, %v, %v; want %+v", o, exists, err, want)
		}
	}

	writeModuleFile(t, earlier, "install dummy /sbin/modprobe --ignore-install dummy\n")
	_, err := (kernelModuleImpl{}).Create(c, s, &moduleObserved{Loaded: true})
	if want := `module dummy cannot be blocked: kmod runs only the first install command it reads for a module, and a file read before tend-dummy.conf gives it "install dummy /sbin/modprobe --ignore-install dummy" (modprobe --showconfig | grep "^install ")`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("create: %v, want %q", err, want)
	}
	if got, want := readRuns(t, runs), []string{"modprobe -R dummy", "modprobe --showconfig"}; !reflect.DeepEqual(got, want) {
		t.Errorf("create runs %q, want %q", got, want)
	}
	moduleFileIs(t, options, "")
	if live, err := moduleLive("dummy"); !live || err != nil {
		t.Errorf("dummy was unloaded: %v, %v", live, err)
	}

	// tend's block in place, as an apply left it before the other line
	// came: it does not hold.
	writeModuleFile(t, options, moduleBlockContent("dummy"))
	read(moduleObserved{Loaded: true})
	if err := os.Remove(options); err != nil {
		t.Fatal(err)
	}
	readRuns(t, runs)

	// An earlier install command that loads nothing, as CIS writes them:
	// the block holds.
	writeModuleFile(t, earlier, "install dummy /bin/true\n")
	if _, err := (kernelModuleImpl{}).Create(c, s, &moduleObserved{Loaded: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := readRuns(t, runs), []string{"modprobe -R dummy", "modprobe --showconfig", "rmmod dummy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("create runs %q, want %q", got, want)
	}
	read(moduleObserved{Blocked: true})
}

// TestKernelModuleReadBlocked: without absent, what keeps the module from
// loading at boot shows as blocked, tend's own block among it. That block
// also makes an unloaded module exist, so switching absent off, even after
// an apply that stopped halfway, is an update, and the update loads it.
func TestKernelModuleReadBlocked(t *testing.T) {
	c := modulesAt(t)
	runs := fakeModuleTools(t, "")
	s := &KernelModuleSpec{Name: "dummy"}
	load, options, other := moduleLoadPath("dummy"), moduleOptionsPath("dummy"), modprobeDir+"/zz.conf"
	read := func(want moduleObserved, wantExists bool) {
		t.Helper()
		if o, exists, err := (kernelModuleImpl{}).Read(c, s); err != nil || exists != wantExists || !reflect.DeepEqual(o, want) {
			t.Errorf("read: %+v, %v, %v; want %+v, %v", o, exists, err, want, wantExists)
		}
	}
	if want, err := (kernelModuleImpl{}).Desired(c, s); err != nil || !reflect.DeepEqual(want, moduleObserved{Boot: true}) {
		t.Fatalf("desired: %+v, %v", want, err)
	}
	writeModuleFile(t, load, "dummy\n")
	liveModule(t, "dummy")
	read(moduleObserved{Boot: true}, true)

	// tend's block, with the module unloaded: written by hand and the
	// module unloaded as the next boot would, or left by an apply that
	// switched absent off and stopped after writing the load file.
	writeModuleFile(t, options, moduleBlockContent("dummy"))
	writeModuleFile(t, sysModuleDir+"/dummy/initstate", "going\n")
	read(moduleObserved{Boot: true, Blocked: true}, true)
	readRuns(t, runs)
	if err := (kernelModuleImpl{}).Update(c, s, moduleObserved{Boot: true, Blocked: true}, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got, want := readRuns(t, runs), []string{"modprobe --showconfig", "modprobe dummy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("update runs %q, want %q", got, want)
	}
	moduleFileIs(t, options, "")
	read(moduleObserved{Boot: true}, true)

	// Another file keeps it from loading at boot.
	for content, blocked := range map[string]bool{
		"blacklist dummy\n":                                     true,
		"install dummy /bin/false\n":                            true,
		"install dummy /sbin/modprobe --ignore-install dummy\n": false,
		"blacklist dummyx\n":                                    false,
	} {
		writeModuleFile(t, other, content)
		read(moduleObserved{Boot: true, Blocked: blocked}, true)
	}

	// Unloaded without tend's block: gone.
	writeModuleFile(t, other, "blacklist dummy\n")
	writeModuleFile(t, sysModuleDir+"/dummy/initstate", "going\n")
	read(moduleObserved{}, false)

	// Built in: nothing keeps it from loading.
	release, err := kernelRelease()
	if err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, kernelModulesDir+"/"+release+"/modules.builtin", "kernel/drivers/net/dummy.ko\n")
	read(moduleObserved{Boot: true}, true)
}

// TestKernelModuleUpdate: an update changes only what differs from current,
// where an attribute that ignore_changes keeps shows its desired value.
func TestKernelModuleUpdate(t *testing.T) {
	const blacklist = "blacklist dummy\n"
	params := map[string]string{"numdummies": "3"}
	block := moduleBlockContent("dummy")
	for _, tc := range []struct {
		name          string
		load, options string // tend's files before
		absent        bool
		unloaded      bool
		current       moduleObserved
		wantLoad      string
		wantOptions   string
		runs          []string
	}{
		{"boot kept", "", "options dummy numdummies=2\n", false, false, moduleObserved{Boot: true, Params: map[string]string{"numdummies": "2"}},
			"", "options dummy numdummies=3\n", []string{"modprobe --showconfig"}},
		{"params kept", "", "options dummy numdummies=5\n", false, false, moduleObserved{Params: params},
			"dummy\n", "options dummy numdummies=5\n", []string{"modprobe --showconfig"}},
		{"params kept, the block beside them not", "dummy\n", "# by hand\noptions dummy numdummies=5\n" + blacklist, false, false, moduleObserved{Boot: true, Params: params, Blocked: true},
			"dummy\n", "options dummy numdummies=5\n", []string{"modprobe --showconfig"}},
		{"a block kept, the params beside it not", "dummy\n", "options dummy numdummies=2\n" + blacklist, false, false, moduleObserved{Boot: true, Params: map[string]string{"numdummies": "2"}},
			"dummy\n", "options dummy numdummies=3\n" + blacklist, []string{"modprobe --showconfig"}},
		{"a block kept, the module unloaded", "", block, false, true, moduleObserved{Params: params},
			"dummy\n", block, []string{"modprobe --showconfig"}},
		{"loaded kept", "dummy\n", "", true, false, moduleObserved{},
			"", block, []string{"modprobe --showconfig"}},
		{"absent, the block kept away", "dummy\n", "", true, false, moduleObserved{Loaded: true, Blocked: true},
			"dummy\n", "", []string{"rmmod dummy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := modulesAt(t)
			runs := fakeModuleTools(t, "")
			if !tc.unloaded {
				liveModule(t, "dummy")
			}
			load, options := moduleLoadPath("dummy"), moduleOptionsPath("dummy")
			if tc.load != "" {
				writeModuleFile(t, load, tc.load)
			}
			if tc.options != "" {
				writeModuleFile(t, options, tc.options)
			}
			s := &KernelModuleSpec{Name: "dummy", Absent: tc.absent}
			if !tc.absent {
				s.Params = params
			}
			if err := (kernelModuleImpl{}).Update(c, s, tc.current, struct{}{}); err != nil {
				t.Fatal(err)
			}
			moduleFileIs(t, load, tc.wantLoad)
			moduleFileIs(t, options, tc.wantOptions)
			if got := readRuns(t, runs); !reflect.DeepEqual(got, tc.runs) {
				t.Errorf("runs %q, want %q", got, tc.runs)
			}
		})
	}
}

// TestKernelModuleInstallLoadsNothing: another file's install command that
// loads nothing keeps the module from loading at boot, as a blacklist does.
// Create fails, leaving the module loaded and no file of tend's. A
// built-in module loads whatever kmod's configuration says.
func TestKernelModuleInstallLoadsNothing(t *testing.T) {
	c := modulesAt(t)
	runs := fakeModuleTools(t, "")
	liveModule(t, "dummy")
	writeModuleFile(t, modprobeDir+"/zz.conf", "install dummy /bin/false\n")
	s := &KernelModuleSpec{Name: "dummy"}
	_, err := (kernelModuleImpl{}).Create(c, s, &moduleObserved{})
	if want := `module dummy has an install command that loads nothing (modprobe --showconfig lists "install dummy /bin/false"), so systemd-modules-load cannot load it at boot`; err == nil || err.Error() != want {
		t.Fatalf("create: %v, want %q", err, want)
	}
	if got, want := readRuns(t, runs), []string{"modprobe -R dummy", "modprobe --showconfig"}; !reflect.DeepEqual(got, want) {
		t.Errorf("create runs %q, want %q", got, want)
	}
	moduleFileIs(t, moduleLoadPath("dummy"), "")
	moduleFileIs(t, moduleOptionsPath("dummy"), "")
	if live, err := moduleLive("dummy"); !live || err != nil {
		t.Errorf("dummy was unloaded: %v, %v", live, err)
	}

	release, err := kernelRelease()
	if err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, kernelModulesDir+"/"+release+"/modules.builtin", "kernel/drivers/net/dummy.ko\n")
	if err := os.RemoveAll(sysModuleDir + "/dummy"); err != nil {
		t.Fatal(err)
	}
	if _, err := (kernelModuleImpl{}).Create(c, s, &moduleObserved{}); err != nil {
		t.Fatalf("built in: %v", err)
	}
	moduleFileIs(t, moduleLoadPath("dummy"), "dummy\n")
}

// TestKernelModuleBuildFails: a failed initramfs build puts back the files,
// with their modes, so the next plan shows the change again and the next
// apply builds the image.
func TestKernelModuleBuildFails(t *testing.T) {
	c := modulesAt(t)
	fakeModuleTools(t, "usr/lib/modules/6.8.0-a/kernel/net/8021q/8021q.ko.zst\n", "6.8.0-a")
	initramfsFor(t, "6.8.0-a")
	load, options := moduleLoadPath("8021q"), moduleOptionsPath("8021q")
	liveModule(t, "8021q")
	writeModuleFile(t, load, "8021q\n")

	s := &KernelModuleSpec{Name: "8021q", Absent: true}
	err := (kernelModuleImpl{}).Update(c, s, moduleObserved{}, struct{}{})
	if err == nil || !strings.Contains(err.Error(), "E: mkinitramfs failure") {
		t.Fatalf("absent on: %v", err)
	}
	moduleFileIs(t, load, "8021q\n")
	moduleFileIs(t, options, "")
	if o, _, err := (kernelModuleImpl{}).Read(c, s); err != nil || o.Blocked {
		t.Errorf("absent on: %+v, %v", o, err)
	}

	writeModuleFile(t, options, moduleBlockContent("8021q"))
	if err := os.Remove(load); err != nil {
		t.Fatal(err)
	}
	s = &KernelModuleSpec{Name: "8021q"}
	err = (kernelModuleImpl{}).Update(c, s, moduleObserved{Blocked: true}, struct{}{})
	if err == nil || !strings.Contains(err.Error(), "E: mkinitramfs failure") {
		t.Fatalf("absent off: %v", err)
	}
	moduleFileIs(t, load, "")
	moduleFileIs(t, options, moduleBlockContent("8021q"))
	if o, exists, err := (kernelModuleImpl{}).Read(c, s); err != nil || !exists || o.Boot {
		t.Errorf("absent off: %+v, %v, %v", o, exists, err)
	}
}
