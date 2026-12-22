package resources

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestGemPackageSpecNormalize(t *testing.T) {
	for _, ok := range []GemPackageSpec{
		{Name: "rake", Version: "13.2.1"},
		{Name: "net-http", Version: "0.4.1"},
		{Name: "ruby_parser", Version: "3.21.0"},
		{Name: "pkg.name", Version: "1.0.a"},
		{Name: "rails", Version: "2.0.0.rc1"},
		{Name: "rack", Version: "3.0.0.beta1"},
		{Name: "2fa", Version: "1"},
		{Name: "gist", Version: "6.0.0", User: "deploy"},
		{Name: "gist", Version: "5.1.0", Source: "/var/tmp/tend gem/gist-5.1.0.gem"},
	} {
		s := ok
		if err := s.Normalize(); err != nil || s != ok {
			t.Errorf("%+v: %v, normalized to %+v", ok, err, s)
		}
	}
	const badName = ` must be a gem name, such as "rake": put the version in version`
	const badVersion = ` must be one exact version, as gem list shows it, such as "13.2.1" or "2.0.0.rc1"`
	for _, tc := range []struct {
		spec GemPackageSpec
		want string
	}{
		{GemPackageSpec{Name: "", Version: "1.0"}, `name ""` + badName},
		{GemPackageSpec{Name: "123", Version: "1.0"}, `name "123"` + badName},
		{GemPackageSpec{Name: ".rake", Version: "1.0"}, `name ".rake"` + badName},
		{GemPackageSpec{Name: "-rake", Version: "1.0"}, `name "-rake"` + badName},
		{GemPackageSpec{Name: "_rake", Version: "1.0"}, `name "_rake"` + badName},
		{GemPackageSpec{Name: "rake:13.0", Version: "1.0"}, `name "rake:13.0"` + badName},
		{GemPackageSpec{Name: "my gem", Version: "1.0"}, `name "my gem"` + badName},
		{GemPackageSpec{Name: "a/b", Version: "1.0"}, `name "a/b"` + badName},
		{GemPackageSpec{Name: "rake=13", Version: "1.0"}, `name "rake=13"` + badName},
		{GemPackageSpec{Name: "rake@13", Version: "1.0"}, `name "rake@13"` + badName},
		{GemPackageSpec{Name: "rake", Version: ""}, `version ""` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "~> 13.0"}, `version "~> 13.0"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: ">= 1.0"}, `version ">= 1.0"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "latest"}, `version "latest"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "v1.0"}, `version "v1.0"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: " 1.0"}, `version " 1.0"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "1..0"}, `version "1..0"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "1.0."}, `version "1.0."` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "1.0.0-rc1"}, `version "1.0.0-rc1"` + badVersion + `: RubyGems writes "1.0.0-rc1" as "1.0.0.pre.rc1"`},
		{GemPackageSpec{Name: "rake", Version: "1.0-"}, `version "1.0-"` + badVersion},
		{GemPackageSpec{Name: "rake", Version: "1.0", User: "-x"}, `user "-x" must be a user or group name`},
		{GemPackageSpec{Name: "rake", Version: "1.0", User: "123"}, `user "123" must be a user or group name`},
		{GemPackageSpec{Name: "rake", Version: "1.0", Source: "gist-5.1.0.gem"}, `source "gist-5.1.0.gem" must be the absolute path of a .gem file`},
		{GemPackageSpec{Name: "rake", Version: "1.0", Source: "./gist-5.1.0.gem"}, `source "./gist-5.1.0.gem" must be the absolute path of a .gem file`},
		{GemPackageSpec{Name: "rake", Version: "1.0", Source: "https://rubygems.org/downloads/gist-5.1.0.gem"}, `source "https://rubygems.org/downloads/gist-5.1.0.gem" must be the absolute path of a .gem file`},
		{GemPackageSpec{Name: "rake", Version: "1.0", Source: "/var/tmp/gist.tar"}, `source "/var/tmp/gist.tar" must be the absolute path of a .gem file`},
		{GemPackageSpec{Name: "rake", Version: "1.0", Source: "/var/tmp/../gist.gem"}, `source: path "/var/tmp/../gist.gem" is not clean; write "/var/gist.gem"`},
	} {
		s := tc.spec
		if err := s.Normalize(); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %s", tc.spec, err, tc.want)
		}
	}
}

func TestGemPackageID(t *testing.T) {
	if id := (gemImpl{}).ID(&GemPackageSpec{Name: "gist", Version: "6.0.0", Source: "/x/gist-6.0.0.gem"}); id != "gist 6.0.0" {
		t.Errorf("every user: %q", id)
	}
	if id := (gemImpl{}).ID(&GemPackageSpec{Name: "bundler", Version: "2.5.22", User: "deploy"}); id != "bundler 2.5.22 (user deploy)" {
		t.Errorf("a user: %q", id)
	}
}

func TestGemCommands(t *testing.T) {
	// gemArgs is cmd's arguments to gem, after gemRunScript and the bin.
	gemArgs := func(cmd resource.Command, bin string) string {
		t.Helper()
		if cmd.Name != "ruby" || len(cmd.Args) < 4 || cmd.Args[0] != "-e" || cmd.Args[1] != gemRunScript || cmd.Args[2] != "--" || cmd.Args[3] != bin {
			t.Fatalf("not gem through gemRunScript with the bin %s: %q", bin, cmd.Args)
		}
		return strings.Join(cmd.Args[4:], " ")
	}
	st := gemState{Install: "/var/lib/gems/3.2.0", UninstallDir: "/data/gems/3.2.0"}
	cmd := gemInstallCommand(everyUser, st, &GemPackageSpec{Name: "gist", Version: "6.0.0"})
	want := "install --no-suggestions --no-user-install --install-dir /var/lib/gems/3.2.0 --bindir /usr/local/bin --no-format-executable --no-force --wrappers --no-document --remote --version 6.0.0 gist"
	if got := gemArgs(cmd, "/usr/local/bin"); got != want || cmd.User != "root" || cmd.Dir != "" {
		t.Errorf("install: %q, %+v", got, cmd)
	}

	user := scope{User: "dev", Owner: account{Name: "dev", Home: "/home/dev"}, Prefix: "/home/dev/.local", Bin: "/home/dev/.local/bin"}
	st = gemState{Install: "/home/dev/.local/share/gem/ruby/3.2.0", UninstallDir: "/srv/dev/.local/share/gem/ruby/3.2.0"}
	cmd = gemInstallCommand(user, st, &GemPackageSpec{Name: "gist", Version: "5.1.0", User: "dev", Source: "/var/tmp/tend gem/gist-5.1.0.gem"})
	want = "install --no-suggestions --no-user-install --install-dir /home/dev/.local/share/gem/ruby/3.2.0 --bindir /home/dev/.local/bin --no-format-executable --no-force --wrappers --no-document /var/tmp/tend gem/gist-5.1.0.gem"
	if got := gemArgs(cmd, "/home/dev/.local/bin"); got != want || cmd.User != "dev" || cmd.Dir != "/var/tmp/tend gem" {
		t.Errorf("install from a source: %q, %+v", got, cmd)
	}

	cmd = gemUninstallCommand(user, st, "gist", "5.1.0", false)
	// The directory as gem uninstall resolves it.
	want = "uninstall --no-user-install --install-dir /srv/dev/.local/share/gem/ruby/3.2.0 --bindir /home/dev/.local/bin --no-format-executable --no-force --no-ignore-dependencies --abort-on-dependent --executables --all --version 5.1.0 gist"
	if got := gemArgs(cmd, "/home/dev/.local/bin"); got != want || cmd.User != "dev" || cmd.Dir != "" {
		t.Errorf("uninstall: %q, %+v", got, cmd)
	}
	cmd = gemUninstallCommand(user, st, "gist", "5.1.0", true)
	want = "uninstall --no-user-install --install-dir /srv/dev/.local/share/gem/ruby/3.2.0 --bindir /home/dev/.local/bin --no-format-executable --no-force --ignore-dependencies --no-executables --all --version 5.1.0 gist"
	if got := gemArgs(cmd, "/home/dev/.local/bin"); got != want {
		t.Errorf("uninstall after a failed install: %q", got)
	}
}

func TestParseGemProbe(t *testing.T) {
	const ext = "/usr/local/lib64/gems/ruby/nokogiri-1.16.0"
	out := "Ignoring bcrypt-3.1.20 because its extensions are not built. Try: gem pristine bcrypt --version 3.1.20\n" +
		"tend-dirs\t/usr/local/share/gems\t/data/gems\t/usr/local/lib64/gems/ruby\tlibruby.so.3.3\n" +
		"tend-gem\t1.16.0\tx86_64-linux\t1\t/usr/local/share/gems/specifications/nokogiri-1.16.0-x86_64-linux.gemspec\t/usr/local/share/gems/gems/nokogiri-1.16.0-x86_64-linux\tok\t0\t\tnokogiri\tok\n" +
		"tend-gem\t1.16.0\truby\t1\t/usr/local/share/gems/specifications/nokogiri-1.16.0.gemspec\t/usr/local/share/gems/gems/nokogiri-1.16.0\tmissing\t1\t" + ext + "\tnokogiri\tforeign\n" +
		"warning: something\n" +
		"tend-gem\t2.0.0.rc1\truby\t0\t/usr/share/gems/specifications/nokogiri-2.0.0.rc1.gemspec\t/usr/share/gems/gems/nokogiri-2.0.0.rc1\t-\t0\t\tnokogiri\t-\n" +
		"tend-gem\t1.0\truby\t1\t/s/nokogiri-1.0.gemspec\t/g/nokogiri-1.0\tnotdir\t0\t\tone\tmissing\ttwo\tnotfile\n" +
		"tend-dependent\trails-html-sanitizer\t1.6.0\n" +
		"tend-dependent\tloofah\t2.22.0\n" +
		"tend-dependent\tloofah\t2.22.0\n" +
		"tend-source\tnokogiri\t1.16.0\n"
	st, err := parseGemProbe(out)
	if err != nil {
		t.Fatal(err)
	}
	want := gemState{
		Install:      "/usr/local/share/gems",
		UninstallDir: "/data/gems",
		Extensions:   "/usr/local/lib64/gems/ruby",
		Soname:       "libruby.so.3.3",
		Specs: []gemSpec{
			{Version: "1.16.0", Platform: "x86_64-linux", Here: true, SpecFile: "/usr/local/share/gems/specifications/nokogiri-1.16.0-x86_64-linux.gemspec", GemDir: "/usr/local/share/gems/gems/nokogiri-1.16.0-x86_64-linux", Dir: "ok", Commands: []gemCommand{{"nokogiri", "ok"}}},
			{Version: "1.16.0", Platform: "ruby", Here: true, SpecFile: "/usr/local/share/gems/specifications/nokogiri-1.16.0.gemspec", GemDir: "/usr/local/share/gems/gems/nokogiri-1.16.0", Dir: "missing", Missing: true, ExtDir: ext, Commands: []gemCommand{{"nokogiri", "foreign"}}},
			{Version: "2.0.0.rc1", Platform: "ruby", SpecFile: "/usr/share/gems/specifications/nokogiri-2.0.0.rc1.gemspec", GemDir: "/usr/share/gems/gems/nokogiri-2.0.0.rc1", Dir: "-", Commands: []gemCommand{{"nokogiri", "-"}}},
			{Version: "1.0", Platform: "ruby", Here: true, SpecFile: "/s/nokogiri-1.0.gemspec", GemDir: "/g/nokogiri-1.0", Dir: "notdir", Commands: []gemCommand{{"one", "missing"}, {"two", "notfile"}}},
		},
		Dependents: []string{"rails-html-sanitizer 1.6.0", "loofah 2.22.0"},
		Source:     "nokogiri 1.16.0",
	}
	if !gemStatesEqual(st, want) {
		t.Errorf("got %+v\nwant %+v", st, want)
	}
	if !st.has("2.0.0.rc1") || st.has("2.0.0") || st.has("1.16") {
		t.Error("has")
	}
	if got := st.installed("1.16.0"); len(got) != 2 {
		t.Errorf("installed 1.16.0: %+v", got)
	}
	if got := st.installed("2.0.0.rc1"); len(got) != 0 {
		t.Errorf("installed 2.0.0.rc1, which the distribution has: %+v", got)
	}
	if got := st.versionsIn(); !slices.Equal(got, []string{"1.16.0", "1.0"}) {
		t.Errorf("versionsIn: %v", got)
	}

	// No gem at all, and a static Ruby.
	st, err = parseGemProbe("tend-dirs\t/home/dev/.gem/ruby\t/home/dev/.gem/ruby\t\t\n")
	if err != nil || st.Install != "/home/dev/.gem/ruby" || st.UninstallDir != st.Install || st.Extensions != "" || st.Soname != "" || len(st.Specs) != 0 || st.has("1.0") {
		t.Errorf("empty: %+v, %v", st, err)
	}

	// Ruby without RubyGems: Read reads the gem as absent.
	if _, err := parseGemProbe("`RubyGems' were not loaded.\ntend-norubygems\n"); !errors.Is(err, errNoRubyGems) || !gemMissing(err) {
		t.Errorf("no RubyGems: %v", err)
	}

	const dirs = "tend-dirs\t/x\t/x\t\ty\n"
	for _, bad := range []string{
		"", "Successfully installed\n", "tend-dirs\t\t\t\tlibruby.so.3.3\n", "tend-dirs\t/x\t\t\tlibruby.so.3.3\n", "tend-dirs\t/x\t/x\tlibruby.so.3.3\n",
		dirs + "tend-gem\t1.0\truby\t1\t/s\t/g\tok\t0\n",                 // no extension dir
		dirs + "tend-gem\t1.0\truby\t1\t/s\t/g\tok\t0\t\tgist\n",         // a command without its state
		dirs + "tend-gem\t1.0\truby\t1\t/s\t/g\tok\t0\t\tgist\tbroken\n", // an unknown state
		dirs + "tend-gem\t1.0\truby\t1\t/s\t/g\tgone\t0\t\n",             // an unknown state of the files
		dirs + "tend-dependent\tx\n",
	} {
		if _, err := parseGemProbe(bad); err == nil {
			t.Errorf("parseGemProbe(%q): no error", bad)
		}
	}
}

func gemStatesEqual(a, b gemState) bool {
	if a.Install != b.Install || a.UninstallDir != b.UninstallDir || a.Extensions != b.Extensions || a.Soname != b.Soname || a.Source != b.Source ||
		!slices.Equal(a.Dependents, b.Dependents) || len(a.Specs) != len(b.Specs) {
		return false
	}
	for i := range a.Specs {
		x, y := a.Specs[i], b.Specs[i]
		if x.Version != y.Version || x.Platform != y.Platform || x.Here != y.Here || x.SpecFile != y.SpecFile || x.GemDir != y.GemDir || x.Dir != y.Dir ||
			x.Missing != y.Missing || x.ExtDir != y.ExtDir || !slices.Equal(x.Commands, y.Commands) {
			return false
		}
	}
	return true
}

func TestGemTool(t *testing.T) {
	missing := &exec.Error{Name: "ruby", Err: exec.ErrNotFound}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{missing, "ruby is not installed: install it first, with an apt_package or dnf_package in depends_on"},
		{errNoRubyGems, `gem is not installed: install it first, with apt_package "ruby" (Debian family) or dnf_package "rubygems" (RHEL family) in depends_on`},
		{errors.New("exit status 1"), "exit status 1"},
	} {
		if got := gemTool(tc.err); got == nil || got.Error() != tc.want {
			t.Errorf("gemTool(%v) = %v, want %s", tc.err, got, tc.want)
		}
	}
}

func TestGemAdded(t *testing.T) {
	before := gemState{Install: "/g", Specs: []gemSpec{{Version: "5.1.0", Here: true}, {Version: "6.0.0"}}}
	after := gemState{Install: "/g", Specs: []gemSpec{{Version: "6.0.0", Here: true}, {Version: "5.1.0", Here: true}, {Version: "6.0.0"}}}
	if got := gemAdded(before, after); !slices.Equal(got, []string{"6.0.0"}) {
		t.Errorf("got %v", got)
	}
	if got := gemAdded(after, after); got != nil {
		t.Errorf("nothing added: %v", got)
	}
}

func TestGemCopy(t *testing.T) {
	st := gemState{
		Install:    "/usr/local/share/gems",
		Extensions: "/usr/local/lib64/gems/ruby",
		Specs: []gemSpec{
			{Version: "3.1.20", Here: true, SpecFile: "/usr/local/share/gems/specifications/bcrypt-3.1.20.gemspec", GemDir: "/usr/local/share/gems/gems/bcrypt-3.1.20", ExtDir: "/usr/local/lib64/gems/ruby/bcrypt-3.1.20"},
			{Version: "3.1.20", Here: true, Platform: "java", SpecFile: "/usr/local/share/gems/specifications/bcrypt-3.1.20-java.gemspec", GemDir: "/usr/local/share/gems/gems/bcrypt-3.1.20-java", ExtDir: "/usr/local/lib64/gems/ruby/bcrypt-3.1.20"},
			{Version: "3.1.20", SpecFile: "/usr/share/gems/specifications/bcrypt-3.1.20.gemspec", GemDir: "/usr/share/gems/gems/bcrypt-3.1.20"},
			{Version: "3.1.19", Here: true, SpecFile: "/usr/local/share/gems/specifications/bcrypt-3.1.19.gemspec", GemDir: "/usr/local/share/gems/gems/bcrypt-3.1.19"},
			{Version: "3.1.20", Here: true, SpecFile: "/usr/local/share/gems", GemDir: "/etc", ExtDir: "/usr/local/share/gems/../../../etc"},
		},
	}
	want := []string{
		"/usr/local/share/gems/specifications/bcrypt-3.1.20.gemspec",
		"/usr/local/share/gems/gems/bcrypt-3.1.20",
		"/usr/local/lib64/gems/ruby/bcrypt-3.1.20",
		"/usr/local/share/gems/specifications/bcrypt-3.1.20-java.gemspec",
		"/usr/local/share/gems/gems/bcrypt-3.1.20-java",
	}
	if got := gemCopy(st, "3.1.20"); !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if got := gemCopy(st, "1.0"); got != nil {
		t.Errorf("no copy: %q", got)
	}
	if got := gemAsidePath("/g/gems/bcrypt-3.1.20"); got != "/g/gems/.tend-replaced-bcrypt-3.1.20" {
		t.Errorf("aside: %q", got)
	}
}

// TestGemAsideScripts runs the scripts that move a copy aside and put it
// back on a temporary tree.
func TestGemAsideScripts(t *testing.T) {
	dir := t.TempDir()
	run := func(script, p string) {
		t.Helper()
		if out, err := exec.Command("sh", "-c", script, "sh", p, gemAsidePath(p)).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
	}
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(b)
	}
	gemDir, spec, gone := filepath.Join(dir, "gems", "x-1.0"), filepath.Join(dir, "x-1.0.gemspec"), filepath.Join(dir, "ext", "x-1.0")
	if err := os.MkdirAll(gemDir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(gemDir, "lib.rb"), []byte("old"), 0o644)
	os.WriteFile(spec, []byte("spec"), 0o644)
	// A stale aside an interrupted run left is replaced.
	os.MkdirAll(gemAsidePath(gemDir), 0o755)
	os.WriteFile(filepath.Join(gemAsidePath(gemDir), "stale"), nil, 0o644)

	for _, p := range []string{gemDir, spec, gone} {
		run(gemAsideScript, p)
	}
	if _, err := os.Lstat(gemDir); err == nil || read(filepath.Join(gemAsidePath(gemDir), "lib.rb")) != "old" || read(gemAsidePath(spec)) != "spec" {
		t.Fatal("not moved aside")
	}
	if _, err := os.Lstat(filepath.Join(gemAsidePath(gemDir), "stale")); err == nil {
		t.Fatal("stale aside kept")
	}
	// What a failed install left goes; what was there comes back, and what
	// was not stays absent.
	os.MkdirAll(gemDir, 0o755)
	os.WriteFile(filepath.Join(gemDir, "half"), nil, 0o644)
	os.MkdirAll(gone, 0o755)
	for _, p := range []string{gemDir, spec, gone} {
		run(gemPutBackScript, p)
	}
	if read(filepath.Join(gemDir, "lib.rb")) != "old" || read(spec) != "spec" {
		t.Fatal("not put back")
	}
	for _, p := range []string{filepath.Join(gemDir, "half"), gone, gemAsidePath(gemDir), gemAsidePath(spec), gemAsidePath(gone)} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s is left", p)
		}
	}
}

// tinyELF is a 64-bit little-endian ELF shared object with nothing but a
// dynamic section that needs libs.
func tinyELF(libs ...string) []byte {
	le := binary.LittleEndian
	dynstr := []byte{0}
	var dyn bytes.Buffer
	for _, l := range libs {
		binary.Write(&dyn, le, elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: uint64(len(dynstr))})
		dynstr = append(append(dynstr, l...), 0)
	}
	binary.Write(&dyn, le, elf.Dyn64{})
	shstrtab := []byte("\x00.dynstr\x00.dynamic\x00.shstrtab\x00")
	align := func(n int) int { return (n + 7) &^ 7 }
	dynstrOff := 64
	dynOff := align(dynstrOff + len(dynstr))
	shstrOff := dynOff + dyn.Len()
	shOff := align(shstrOff + len(shstrtab))
	var b bytes.Buffer
	binary.Write(&b, le, elf.Header64{
		Ident:     [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:      uint16(elf.ET_DYN),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     uint64(shOff),
		Ehsize:    64,
		Shentsize: 64,
		Shnum:     4,
		Shstrndx:  3,
	})
	pad := func(to int) { b.Write(make([]byte, to-b.Len())) }
	pad(dynstrOff)
	b.Write(dynstr)
	pad(dynOff)
	b.Write(dyn.Bytes())
	b.Write(shstrtab)
	pad(shOff)
	for _, s := range []elf.Section64{
		{},
		{Name: 1, Type: uint32(elf.SHT_STRTAB), Off: uint64(dynstrOff), Size: uint64(len(dynstr)), Addralign: 1},
		{Name: 9, Type: uint32(elf.SHT_DYNAMIC), Off: uint64(dynOff), Size: uint64(dyn.Len()), Link: 1, Addralign: 8, Entsize: 16},
		{Name: 18, Type: uint32(elf.SHT_STRTAB), Off: uint64(shstrOff), Size: uint64(len(shstrtab)), Addralign: 1},
	} {
		binary.Write(&b, le, s)
	}
	return b.Bytes()
}

func TestStaleLibruby(t *testing.T) {
	for _, tc := range []struct {
		libs   []string
		soname string
		want   string
	}{
		{[]string{"libc.so.6", "libruby-3.3.so.3.3"}, "libruby-3.3.so.3.3", ""},
		{[]string{"libruby.so.3.0", "libc.so.6"}, "libruby.so.3.3", "libruby.so.3.0"},
		{[]string{"libruby-3.2.so.3.2"}, "libruby-3.3.so.3.3", "libruby-3.2.so.3.2"},
		{[]string{"libc.so.6"}, "libruby.so.3.3", ""},
		{nil, "libruby.so.3.3", ""},
		{[]string{"libruby.so.3.0"}, "", "libruby.so.3.0"},
	} {
		lib, ok := staleLibruby(tc.libs, tc.soname)
		if lib != tc.want || ok != (tc.want != "") {
			t.Errorf("staleLibruby(%v, %q) = %q, %v, want %q", tc.libs, tc.soname, lib, ok, tc.want)
		}
	}
}

func TestGemProblems(t *testing.T) {
	dir := t.TempDir()
	ext := filepath.Join(dir, "ext", "bcrypt-3.1.20")
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ext, "bcrypt_ext.so"), tinyELF("libruby.so.3.0", "libc.so.6"))
	write(filepath.Join(ext, "lib", "deep.so"), tinyELF("libruby.so.3.3"))
	write(filepath.Join(ext, "notelf.so"), []byte("not an ELF file"))
	write(filepath.Join(ext, "gem.build_complete"), nil)
	if err := os.Symlink("/nonexistent/x.so", filepath.Join(ext, "dangling.so")); err != nil {
		t.Fatal(err)
	}
	if libs := gemLibraries(filepath.Join(ext, "bcrypt_ext.so")); !slices.Equal(libs, []string{"libruby.so.3.0", "libc.so.6"}) {
		t.Fatalf("libraries: %v", libs)
	}

	const bin, gem = "/usr/local/bin", "/var/lib/gems/3.3.0/gems/gist-5.1.0"
	stale := "extensions built for libruby.so.3.0, not libruby.so.3.3"
	for _, tc := range []struct {
		name  string
		every bool
		specs []gemSpec
		want  []string
	}{
		{"good", true, []gemSpec{{GemDir: gem, Dir: "ok", Commands: []gemCommand{{"gist", "ok"}}}}, nil},
		{"no commands", true, []gemSpec{{GemDir: gem, Dir: "ok"}}, nil},
		{"a command missing", true, []gemSpec{{GemDir: gem, Dir: "ok", Commands: []gemCommand{{"gist", "ok"}, {"gone", "missing"}}}}, []string{bin + "/gone is missing"}},
		{"other files", true, []gemSpec{{GemDir: gem, Dir: "ok", Commands: []gemCommand{{"script", "foreign"}, {"dir", "notfile"}, {"secret", "unreadable"}}}},
			[]string{bin + "/dir is not a regular file", bin + "/script is not gist's command", bin + "/secret cannot be read"}},
		{"files deleted", true, []gemSpec{{GemDir: gem, Dir: "missing", Commands: []gemCommand{{"gist", "ok"}}}}, []string{gem + " is missing"}},
		{"files not a directory", false, []gemSpec{{GemDir: gem, Dir: "notdir"}}, []string{gem + " is not a directory"}},
		{"extensions not built", true, []gemSpec{{GemDir: gem, Dir: "ok", Missing: true, ExtDir: ext}}, []string{"extensions are not built"}},
		{"extensions of another Ruby", true, []gemSpec{{GemDir: gem, Dir: "ok", ExtDir: ext}}, []string{stale}},
		// A user's extensions are in a directory of their Ruby's API
		// version: tend does not read them.
		{"a user's extensions", false, []gemSpec{{GemDir: gem, Dir: "ok", ExtDir: ext}}, nil},
		{"two platforms", true, []gemSpec{{GemDir: gem, Dir: "ok", ExtDir: ext, Commands: []gemCommand{{"gone", "missing"}}}, {GemDir: gem, Dir: "ok", Platform: "x86_64-linux", Commands: []gemCommand{{"gone", "missing"}}}},
			[]string{bin + "/gone is missing", stale}},
		{"no extension dir", true, []gemSpec{{GemDir: gem, Dir: "ok", ExtDir: filepath.Join(dir, "none")}}, nil},
	} {
		if got := gemProblems(bin, "gist", "libruby.so.3.3", tc.every, tc.specs); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := gemProblems(bin, "gist", "", true, []gemSpec{{GemDir: gem, Dir: "ok", ExtDir: ext}}); !slices.Equal(got, []string{"extensions built for libruby.so.3.0, not this Ruby", "extensions built for libruby.so.3.3, not this Ruby"}) {
		t.Errorf("a Ruby without libruby: %q", got)
	}
}

func TestGemNew(t *testing.T) {
	before, err := parseGemEntries("a warning\ntend-entry\t/g/specifications/a-1.gemspec\ta\t1\ntend-entry\t/g/gems/a-1\ntend-entry\t/g/gems/broken-1\n")
	if err != nil || !slices.Equal(before, []gemEntry{{"/g/specifications/a-1.gemspec", "a", "1"}, {"/g/gems/a-1", "", ""}, {"/g/gems/broken-1", "", ""}}) {
		t.Fatalf("entries: %q, %v", before, err)
	}
	for _, bad := range []string{"tend-entry\n", "tend-entry\t\n", "tend-entry\t/g\ta\n"} {
		if _, err := parseGemEntries(bad); err == nil {
			t.Errorf("parseGemEntries(%q): no error", bad)
		}
	}
	after := append([]gemEntry{
		{"/g/specifications/a-1-java.gemspec", "a", "1"}, // another platform of one that was there
		{"/g/specifications/a-2.gemspec", "a", "2"},
		{"/g/specifications/a-2-java.gemspec", "a", "2"},
		{"/g/gems/a-2", "", ""},
		{"/e/c-1", "", ""},
	}, before...)
	gems, paths := gemNew(before, after)
	if !slices.Equal(gems, after[1:2]) {
		t.Errorf("gems: %q", gems)
	}
	if !slices.Equal(paths, []string{after[0].Path, after[1].Path, after[2].Path, "/g/gems/a-2", "/e/c-1"}) {
		t.Errorf("paths: %q", paths)
	}
	if gems, paths := gemNew(after, after); gems != nil || paths != nil {
		t.Errorf("nothing new: %q, %q", gems, paths)
	}
}

func TestGemOnly(t *testing.T) {
	st := gemState{Specs: []gemSpec{
		{Version: "5.1.0", Here: true, Commands: []gemCommand{{"gist", "ok"}, {"shared", "ok"}}},
		{Version: "5.1.0", Here: true, Platform: "java", Commands: []gemCommand{{"gist", "ok"}}},
		{Version: "6.0.0", Here: true, Commands: []gemCommand{{"shared", "ok"}}},
		{Version: "7.0.0", Commands: []gemCommand{{"gist", "-"}}}, // Ruby's own copy
	}}
	if got := gemOnly(st, "5.1.0"); !slices.Equal(got, []string{"gist"}) {
		t.Errorf("got %q", got)
	}
	if got := gemOnly(st, "4.0.0"); got != nil {
		t.Errorf("another version: %q", got)
	}
}

func TestGemRemoveOwn(t *testing.T) {
	home := t.TempDir()
	install := filepath.Join(home, "gems")
	mine := func(exe string) string { return "load Gem.activate_bin_path('gist', '" + exe + "', version)\n" }
	files := map[string]string{
		filepath.Join(install, "bin/gist"):     mine("gist"),
		filepath.Join(home, "bin/gist"):        mine("gist"),
		filepath.Join(home, ".local/bin/gist"): mine("gist"),
		filepath.Join(home, "bin/other"):       mine("other"), // not among exes
		filepath.Join(home, "bin/script"):      "#!/bin/sh\n",
		filepath.Join(install, "bin/taken"):    "load Gem.activate_bin_path('taken', 'taken', version)\n",
	}
	for p, content := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, p, content, 0o755)
	}
	name := goCurrentUser(t)
	goFakeUser(t, name, home)
	c := &resource.Ctx{Context: context.Background()}
	sc, err := needScope(c, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := gemRemoveOwn(c, sc, install, "gist", []string{"gist", "script", "taken", "gone"}); err != nil {
		t.Fatal(err)
	}
	for p := range files {
		_, err := os.Lstat(p)
		if gone := os.IsNotExist(err); gone != (filepath.Base(p) == "gist") {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestGemForeign(t *testing.T) {
	specs := []gemSpec{
		{Commands: []gemCommand{{"gist", "ok"}, {"mine", "foreign"}, {"gone", "missing"}, {"dir", "notfile"}}},
		{Platform: "java", Commands: []gemCommand{{"mine", "foreign"}, {"secret", "unreadable"}}},
	}
	if got := gemForeign("/b", specs); !slices.Equal(got, []string{"/b/mine", "/b/dir", "/b/secret"}) {
		t.Errorf("got %q", got)
	}
}

func TestGemKeepLog(t *testing.T) {
	for _, tc := range []struct {
		dependents []string
		want       string
	}{
		{[]string{"rack-test 2.1.0"}, "keeping rack 2.2.9: rack-test 2.1.0 needs it"},
		{[]string{"rack-test 2.1.0", "sinatra 4.0.0"}, "keeping rack 2.2.9: rack-test 2.1.0, sinatra 4.0.0 needs it"},
		{nil, "keeping rack 2.2.9: another installed gem needs it"},
	} {
		if got := gemKeepLog("rack", "2.2.9", tc.dependents); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.dependents, got, tc.want)
		}
	}
}
