package resources

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestSwapFileNormalize(t *testing.T) {
	for _, c := range []struct{ in, want SwapFileSpec }{
		{SwapFileSpec{Path: "/swapfile", Size: "512M"}, SwapFileSpec{Path: "/swapfile", Size: "512M"}},
		{SwapFileSpec{Path: "/swapfile", Size: "1024M"}, SwapFileSpec{Path: "/swapfile", Size: "1G"}},
		{SwapFileSpec{Path: "/swapfile", Size: "3072M"}, SwapFileSpec{Path: "/swapfile", Size: "3G"}},
		{SwapFileSpec{Path: "/swapfile", Size: "1536M"}, SwapFileSpec{Path: "/swapfile", Size: "1536M"}},
		{SwapFileSpec{Path: "/var/swap/tend.swap", Size: "2G"}, SwapFileSpec{Path: "/var/swap/tend.swap", Size: "2G"}},
		{SwapFileSpec{Path: "/swap.img", Absent: true}, SwapFileSpec{Path: "/swap.img", Absent: true}},
	} {
		s := c.in
		if err := s.Normalize(); err != nil || s != c.want {
			t.Errorf("%+v: %+v %v, want %+v", c.in, s, err, c.want)
		}
	}
	for _, c := range []struct {
		s    SwapFileSpec
		want string
	}{
		{SwapFileSpec{Path: "swapfile", Size: "1G"}, "must be absolute"},
		{SwapFileSpec{Path: "/swap/../file", Size: "1G"}, "is not clean"},
		{SwapFileSpec{Path: "/", Size: "1G"}, "root directory"},
		{SwapFileSpec{Path: "/swap file", Size: "1G"}, "holds whitespace, a backslash or a control character"},
		{SwapFileSpec{Path: "/swap\tfile", Size: "1G"}, "holds whitespace"},
		{SwapFileSpec{Path: `/swap\file`, Size: "1G"}, "a backslash"},
		{SwapFileSpec{Path: "/swap\x01", Size: "1G"}, "control character"},
		{SwapFileSpec{Path: "/swapfile", Size: "1G", Absent: true}, "absent excludes size"},
		{SwapFileSpec{Path: "/swapfile"}, "size is required unless absent is set"},
		{SwapFileSpec{Path: "/swapfile", Size: "512"}, `size "512" must be mebibytes or gibibytes, such as "512M" or "2G"`},
		{SwapFileSpec{Path: "/swapfile", Size: "0M"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: "01G"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: "1.5G"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: "512k"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: "2g"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: "1024B"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: " 1G"}, "must be mebibytes or gibibytes"},
		{SwapFileSpec{Path: "/swapfile", Size: "9999999999999G"}, `size "9999999999999G" is too large`},
	} {
		s := c.s
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.s, err, c.want)
		}
	}
}

func TestSwapSizes(t *testing.T) {
	for n, want := range map[int64]string{
		1 << 30:           "1G",
		3 << 30:           "3G",
		512 << 20:         "512M",
		1536 << 20:        "1536M",
		64<<20 + 4096:     "67112960B",
		0:                 "0B",
		(1 << 30) + 1<<20: "1025M",
	} {
		if got := sizeString(n); got != want {
			t.Errorf("sizeString(%d) = %q, want %q", n, got, want)
		}
		if back, err := sizeBytes(want); err != nil || back != n {
			t.Errorf("sizeBytes(%q) = %d %v, want %d", want, back, err, n)
		}
	}
	for _, bad := range []string{"", "G", "1K", "-1G", "1.5G", "99999999999999G", "x"} {
		if _, err := sizeBytes(bad); err == nil {
			t.Errorf("sizeBytes(%q) passed", bad)
		}
	}
}

func TestSwapSignature(t *testing.T) {
	page := make([]byte, 4096)
	copy(page[4096-10:], "SWAPSPACE2")
	if !hasSwapSignature(bytes.NewReader(page), 4096) {
		t.Error("mkswap's page has no signature")
	}
	if hasSwapSignature(bytes.NewReader(page), 16384) {
		t.Error("a signature at another page size")
	}
	if hasSwapSignature(bytes.NewReader(make([]byte, 4096)), 4096) {
		t.Error("zeros have a signature")
	}
	if hasSwapSignature(bytes.NewReader(page[:100]), 4096) {
		t.Error("a short file has a signature")
	}
	copy(page[4096-10:], "SWAP-SPACE")
	if hasSwapSignature(bytes.NewReader(page), 4096) {
		t.Error("the old signature counts")
	}
}

func TestSwapActive(t *testing.T) {
	swaps := []byte("Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n" +
		"/tend-swapfile\\040(deleted)              file\t\t65532\t\t0\t\t-2\n" +
		"/swap.img                               file\t\t2097148\t\t0\t\t-3\n" +
		"/var/my\\040disk/swapfile\u00a0x         file\t\t65532\t\t0\t\t-4\n" +
		"/dev/zram0                              partition\t8388604\t\t0\t\t100\n")
	for path, want := range map[string]bool{
		"/swap.img":                        true,
		"/var/my disk/swapfile\u00a0x":     true, // escaped by the kernel
		"/var/my\\040disk/swapfile\u00a0x": false,
		"/dev/zram0":                       true,
		"/tend-swapfile":                   false, // deleted while active: another file
		"/swap":                            false,
		"Filename":                         true, // never an absolute path
	} {
		if got := swapActive(swaps, path); got != want {
			t.Errorf("swapActive(%s) = %v, want %v", path, got, want)
		}
	}
}

func TestSwapSteps(t *testing.T) {
	file := func(size, mode, owner string, active bool) swapObserved {
		return swapObserved{Size: size, Mode: mode, Owner: owner, Active: active}
	}
	on := func(size string) swapObserved { return file(size, "0600", "root", true) }
	var none swapObserved
	for _, c := range []struct {
		name      string
		cur, want swapObserved
		out       string
	}{
		{"new", none, on("64M"), "make fstab swapon"},
		{"converged", on("64M"), on("64M"), "fstab"},
		{"turned off by hand", file("64M", "0600", "root", false), on("64M"), "fstab swapon"},
		{"others could read", file("64M", "0644", "root", true), on("64M"), "swapoff make fstab swapon"},
		{"others could write", file("64M", "0602", "root", true), on("64M"), "swapoff make fstab swapon"},
		{"the group could read, off", file("64M", "0640", "root", false), on("64M"), "make fstab swapon"},
		{"nobody else let in", file("64M", "0400", "root", true), on("64M"), "chown, chmod fstab"},
		{"a mode that lets others in kept", file("64M", "0644", "root", true), file("64M", "0644", "root", true), "fstab"},
		{"another user's", file("64M", "0600", "daemon", false), on("64M"), "make fstab swapon"},
		{"another user's, active", file("64M", "0644", "daemon", true), on("64M"), "swapoff make fstab swapon"},
		{"another user's, its owner kept", file("64M", "0644", "daemon", true), file("64M", "0600", "daemon", true), "swapoff make chown, chmod fstab swapon"},
		{"rolled back to another user's", file("64M", "0600", "root", false), file("64M", "0644", "daemon", true), "chown, chmod fstab swapon"},
		{"resized", on("64M"), on("128M"), "swapoff make fstab swapon"},
		{"resized while off", file("64M", "0644", "root", false), on("128M"), "make fstab swapon"},
		{"deleted, active", on("64M"), none, "swapoff remove fstab"},
		{"deleted, off", file("64M", "0600", "root", false), none, "remove fstab"},
		{"deleted already", none, none, "fstab"},
		{"rolled back to inactive", on("64M"), file("64M", "0600", "root", false), "swapoff fstab"},
		{"rolled back after a resize", none, file("67112960B", "0644", "daemon", true), "make chown, chmod fstab swapon"},
	} {
		if got := strings.Join(swapSteps(c.cur, c.want), " "); got != c.out {
			t.Errorf("%s: %q, want %q", c.name, got, c.out)
		}
	}
}

// TestKeepSwap: an attribute that current shows as wanted keeps its live
// value, which the lifecycle ignores, while others converge.
func TestKeepSwap(t *testing.T) {
	file := func(size, mode, owner string, active bool) swapObserved {
		return swapObserved{Size: size, Mode: mode, Owner: owner, Active: active}
	}
	on := file("64M", "0600", "root", true)
	var none swapObserved
	for _, c := range []struct {
		name            string
		want, cur, live swapObserved
		steps           string
		keep            swapObserved
	}{
		{"size kept, turned off", on, file("64M", "0600", "root", false), file("128M", "0600", "root", false), "fstab swapon", file("128M", "0600", "root", true)},
		{"size kept, chmod", on, file("64M", "0644", "root", true), file("128M", "0644", "root", true), "swapoff make fstab swapon", file("128M", "0600", "root", true)},
		{"mode kept, turned off", on, file("64M", "0600", "root", false), file("64M", "0640", "root", false), "fstab swapon", file("64M", "0640", "root", true)},
		{"mode and owner kept, resized", on, file("32M", "0600", "root", true), file("32M", "0640", "daemon", true), "swapoff make chown, chmod fstab swapon", file("64M", "0640", "daemon", true)},
		{"off kept, resized", on, file("32M", "0600", "root", true), file("32M", "0600", "root", false), "make fstab", file("64M", "0600", "root", false)},
		{"off kept, chmod", on, file("64M", "0644", "root", true), file("64M", "0644", "root", false), "make fstab", file("64M", "0600", "root", false)},
		{"nothing there", on, none, none, "make fstab swapon", on},
		{"absent, the file kept", none, file("", "0600", "root", true), on, "swapoff fstab", file("64M", "0600", "root", false)},
		{"absent, on kept", none, file("64M", "0600", "root", false), on, "swapoff remove fstab", none},
	} {
		got := keepSwap(c.want, c.cur, c.live)
		if !reflect.DeepEqual(got, c.keep) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.keep)
		}
		if steps := strings.Join(swapSteps(c.live, got), " "); steps != c.steps {
			t.Errorf("%s: %q, want %q", c.name, steps, c.steps)
		}
	}
}

// TestSwapFileDelete: removal turns the file off and deletes it with its
// entries; a file gone already leaves the entries to delete, and absent
// nothing at all.
func TestSwapFileDelete(t *testing.T) {
	bootedAt(t, filepath.Join(t.TempDir(), "none"))
	dir := t.TempDir()
	onPath(t, dir)
	off := fakeTool(t, dir, "swapoff", "")
	fstab, swaps := filepath.Join(dir, "fstab"), filepath.Join(dir, "swaps")
	fstabAt(t, fstab)
	old := swapsPath
	swapsPath = swaps
	t.Cleanup(func() { swapsPath = old })
	path := filepath.Join(dir, "swapfile")
	write := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(swaps, path+" file 2044 0 -2\n")
	write(fstab, "# fstab\n"+path+" none swap defaults 0 0\n")
	page := make([]byte, 2<<20)
	copy(page[os.Getpagesize()-10:], "SWAPSPACE2")
	write(path, string(page))
	c := &resource.Ctx{Context: context.Background()}

	absent := &SwapFileSpec{Path: path, Absent: true}
	if !(swapFileImpl{}).Absent(absent) || (swapFileImpl{}).Absent(&SwapFileSpec{Path: path, Size: "2M"}) {
		t.Fatal("only absent is absent")
	}
	if err := (swapFileImpl{}).Delete(c, absent, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("absent: %v", err)
	}

	s := &SwapFileSpec{Path: path, Size: "1G"}
	for range 2 {
		if err := (swapFileImpl{}).Delete(c, s, struct{}{}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("left: %v", err)
		}
		if b, _ := os.ReadFile(fstab); string(b) != "# fstab\n" {
			t.Fatalf("fstab: %q", b)
		}
		if got := readLines(t, off); !reflect.DeepEqual(got, []string{path}) {
			t.Fatalf("swapoff ran with %q", got)
		}
		write(fstab, "# fstab\n"+path+" none swap defaults 0 0\n") // for the second run
	}
}

// TestSwapFileUpdateKeepsIgnoredEntry: an update leaves an ignored fstab entry
// as it is written, also when it says what the config does.
func TestSwapFileUpdateKeepsIgnoredEntry(t *testing.T) {
	bootedAt(t, filepath.Join(t.TempDir(), "none"))
	dir := t.TempDir()
	onPath(t, dir)
	on := fakeTool(t, dir, "swapon", "")
	fstab, swaps := filepath.Join(dir, "fstab"), filepath.Join(dir, "swaps")
	fstabAt(t, fstab)
	old := swapsPath
	swapsPath = swaps
	t.Cleanup(func() { swapsPath = old })
	path := filepath.Join(dir, "swapfile")
	page := make([]byte, 2<<20)
	copy(page[os.Getpagesize()-10:], "SWAPSPACE2")
	for p, content := range map[string]string{swaps: "", path: string(page)} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &SwapFileSpec{Path: path, Size: "2M"}
	c := &resource.Ctx{Context: context.Background(), Ignored: map[string]any{"fstab": nil}}
	for _, entry := range []string{path + "\tnone\tswap\tsw\t0\t0\n", path + " none swap sw,pri=5 0 0\n", ""} {
		if err := os.WriteFile(fstab, []byte(entry), 0o600); err != nil {
			t.Fatal(err)
		}
		cur := swapObserved{Size: "2M", Mode: "0600", Owner: "root", Fstab: []string{s.line()}}
		if err := (swapFileImpl{}).Update(c, s, cur, struct{}{}); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(fstab); string(b) != entry {
			t.Errorf("fstab %q, want %q", b, entry)
		}
	}
	if got := readLines(t, on); !reflect.DeepEqual(got, []string{path, path, path}) {
		t.Errorf("swapon ran with %q", got)
	}
}

// TestSwapFileNotMadeAnew: a file whose mode let others in, and that cannot be
// made anew, is closed and stays on, and the error says what that leaves. A
// run that was stopped leaves the mode for the next plan to find.
func TestSwapFileNotMadeAnew(t *testing.T) {
	const listed = "Filename Type Size Used Priority\n%s file 2044 0 -2\n"
	for _, tc := range []struct {
		name            string
		swapoff, mkswap string // scripts, in a directory with the file swaps
		stop            bool   // the run, once swapoff runs
		failed          string // the error's first line
		mode            string // the file's, after
		on              bool   // whether it was turned on again
	}{
		{name: "swapoff has no memory", swapoff: "echo 'swapoff: swapfile: swapoff failed: Cannot allocate memory' >&2; exit 255",
			failed: "swapoff %s: not enough free memory to take back what is swapped out", mode: "0600"},
		{name: "mkswap fails", swapoff: `: > "${0%/*}/swaps"`, mkswap: "exit 1",
			failed: "mkswap: exit status 1", mode: "0600", on: true},
		{name: "stopped in swapoff", swapoff: "sleep 60", stop: true,
			failed: "swapoff: signal: interrupt", mode: "0644"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bootedAt(t, filepath.Join(dir, "none"))
			onPath(t, dir)
			off := fakeTool(t, dir, "swapoff", tc.swapoff)
			fakeTool(t, dir, "mkswap", tc.mkswap)
			on := fakeTool(t, dir, "swapon", "")
			fstab, swaps, path := filepath.Join(dir, "fstab"), filepath.Join(dir, "swaps"), filepath.Join(dir, "swapfile")
			fstabAt(t, fstab)
			old := swapsPath
			swapsPath = swaps
			t.Cleanup(func() { swapsPath = old })
			page := make([]byte, 2<<20)
			copy(page[os.Getpagesize()-10:], "SWAPSPACE2")
			for p, content := range map[string]string{fstab: "# fstab\n", swaps: fmt.Sprintf(listed, path), path: string(page)} {
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.stop {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(off); err == nil {
							cancel()
						}
						time.Sleep(20 * time.Millisecond)
					}
				}()
			}
			s := &SwapFileSpec{Path: path, Size: "2M"}
			cur := swapObserved{Size: "2M", Mode: "0644", Owner: "root", Active: true}
			err = (swapFileImpl{}).Update(&resource.Ctx{Context: resource.WithInterrupt(ctx)}, s, cur, struct{}{})
			if err == nil {
				t.Fatal("no error")
			}
			want := strings.ReplaceAll(tc.failed, "%s", path)
			if tc.mode == "0600" {
				want += "\n" + path + " has mode 0600 now, but could not be made anew: a process that had it open can still read what is swapped out, for as long as it runs"
			}
			if got := strings.TrimSpace(err.Error()); got != want {
				t.Errorf("error %q, want %q", got, want)
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(before, after) || modeString(after.Mode()) != tc.mode {
				t.Errorf("the same file: %v, its mode %s, want %s", os.SameFile(before, after), modeString(after.Mode()), tc.mode)
			}
			if b, _ := os.ReadFile(fstab); string(b) != "# fstab\n" {
				t.Errorf("fstab: %q", b)
			}
			if _, err := os.Stat(on); (err == nil) != tc.on {
				t.Errorf("turned on again: %v, want %v", err == nil, tc.on)
			}
		})
	}
}

func TestReadSwap(t *testing.T) {
	dir := t.TempDir()
	swaps := filepath.Join(dir, "swaps")
	old := swapsPath
	swapsPath = swaps
	t.Cleanup(func() { swapsPath = old })
	path := filepath.Join(dir, "swapfile")
	page := os.Getpagesize()

	if o, err := readSwap(path); err != nil || !reflect.DeepEqual(o, swapObserved{}) {
		t.Fatalf("missing: %+v %v", o, err)
	}
	content := make([]byte, 2<<20)
	copy(content[page-10:], "SWAPSPACE2")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swaps, []byte("Filename Type Size Used Priority\n"+path+" file 2044 0 -2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := readSwap(path)
	if err != nil || o.Size != "2M" || o.Mode != "0600" || o.Owner == "" || !o.Active {
		t.Fatalf("swap file: %+v %v", o, err)
	}

	// Under a symlinked directory: /proc/swaps lists where it leads.
	if err := os.Symlink(dir, filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if o, err := readSwap(filepath.Join(dir, "linkdir", "swapfile")); err != nil || !o.Active {
		t.Fatalf("through a symlinked directory: %+v %v", o, err)
	}

	other := filepath.Join(dir, "zeros")
	if err := os.WriteFile(other, make([]byte, 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSwap(other); err == nil || err.Error() != other+" is not a swap file (no mkswap signature): tend does not format or delete it" {
		t.Fatalf("zeros: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, dir} {
		if _, err := readSwap(p); err == nil || !strings.Contains(err.Error(), "not a swap file (not a regular file)") {
			t.Fatalf("%s: %v", p, err)
		}
	}
}

func TestMakeSwap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "swapfile")
	c := &resource.Ctx{Context: context.Background()}
	leftovers := func() {
		t.Helper()
		if m, _ := filepath.Glob(filepath.Join(dir, ".swapfile.tend-*")); len(m) != 0 {
			t.Fatalf("left %q", m)
		}
	}

	// A failing mkswap leaves path as it was.
	if err := os.WriteFile(path, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := makeSwap(c, path, "2M"); err == nil || !resource.CommandMissing(err) {
		t.Fatalf("no mkswap: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "keep" {
		t.Fatalf("path changed: %q", b)
	}
	leftovers()

	mkswap, err := exec.LookPath("/usr/sbin/mkswap")
	if err != nil {
		mkswap, err = exec.LookPath("/sbin/mkswap")
	}
	if err != nil {
		t.Skip("no mkswap")
	}
	t.Setenv("PATH", filepath.Dir(mkswap))
	if err := makeSwap(c, path, "2M"); err != nil {
		t.Fatal(err)
	}
	leftovers()
	o, err := readSwap(path)
	if err != nil || o.Size != "2M" || o.Mode != "0600" {
		t.Fatalf("made: %+v %v", o, err)
	}
	fi, _ := os.Stat(path)
	if st := fi.Sys().(*syscall.Stat_t); st.Blocks*512 < fi.Size() {
		t.Fatalf("not fully allocated: %d blocks for %d bytes", st.Blocks, fi.Size())
	}
}
