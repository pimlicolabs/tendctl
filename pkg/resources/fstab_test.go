package resources

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// fstabAt points fstabPath at path for one test.
func fstabAt(t *testing.T, path string) {
	old := fstabPath
	fstabPath = path
	t.Cleanup(func() { fstabPath = old })
}

func TestFstabEscape(t *testing.T) {
	for in, want := range map[string]string{
		"/mnt/data":            "/mnt/data",
		"/mnt/tend dir;x":      `/mnt/tend\040dir;x`,
		"a\tb\nc\\d":           `a\011b\012c\134d`,
		`context="a:s0:c1,c2"`: `context="a:s0:c1,c2"`,
	} {
		if got := fstabEscape(in); got != want {
			t.Errorf("fstabEscape(%q) = %q, want %q", in, got, want)
		}
		if back := fstabUnescape(fstabEscape(in)); back != in {
			t.Errorf("round trip of %q: %q", in, back)
		}
	}
	for in, want := range map[string]string{
		`/mnt/overlay/overlay,dir\040with\040spaces\040and\040\134backslashes`: `/mnt/overlay/overlay,dir with spaces and \backslashes`,
		`lowerdir=lower\054dir`: "lowerdir=lower,dir",
		`a\04`:                  `a\04`,   // too short
		`a\400b`:                `a\400b`, // more than a byte
		`a\9xyz`:                `a\9xyz`,
		`a\`:                    `a\`,
	} {
		if got := fstabUnescape(in); got != want {
			t.Errorf("fstabUnescape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFstabFields(t *testing.T) {
	for in, want := range map[string][]string{
		"/dev/vdb1 /data ext4 defaults 0 2":            {"/dev/vdb1", "/data", "ext4", "defaults", "0", "2"},
		"/dev/vdb1\t/data\text4\tdefaults":             {"/dev/vdb1", "/data", "ext4", "defaults"},
		"  /dev/vdb1   /data  ext4 defaults 0":         {"/dev/vdb1", "/data", "ext4", "defaults", "0"},
		"tmpfs\t/mnt/tend-x  tmpfs\tdefaults # c":      {"tmpfs", "/mnt/tend-x", "tmpfs", "defaults"},
		"tmpfs /mnt/tend-x tmpfs defaults 0 0 #c 1 2":  {"tmpfs", "/mnt/tend-x", "tmpfs", "defaults", "0", "0"},
		"# /dev/vdb1 /data ext4 defaults 0 2":          nil,
		"   # indented comment":                        nil,
		"":                                             nil,
		"/dev/vdb1 /data ext4":                         nil,
		"/dev/vdb1 /data ext4 #defaults 0 0":           nil,
		"LABEL=x /data ext4 defaults 0 0 extra fields": {"LABEL=x", "/data", "ext4", "defaults", "0", "0", "extra", "fields"},
		// libmount splits at ASCII blanks only: a no-break space or an
		// ideographic space belongs to its field.
		"tmpfs /mnt/tend-nb\u00a0sp tmpfs defaults\v0\f0\r": {"tmpfs", "/mnt/tend-nb\u00a0sp", "tmpfs", "defaults", "0", "0"},
		"tmpfs\u3000/mnt/x tmpfs defaults":                  nil,
	} {
		if got := fstabFields(in); !reflect.DeepEqual(got, want) {
			t.Errorf("fstabFields(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFstabEntries(t *testing.T) {
	content := []byte("# /etc/fstab\n" +
		"UUID=0a1b / ext4 defaults 0 1\n" +
		"/dev/vdb1\t/data/\text4\tnoatime  0\t2\n" +
		"/dev/vdc1 /data xfs defaults\n" +
		"/dev/vdd1 /data2 xfs defaults 0 0\n" +
		"/dev/vde1 //data xfs defaults 0 0 # a comment\n" +
		"/data /dev/vdf1 xfs defaults 0 0\n" +
		"/swap.img none swap sw 0 0\n" +
		"/swap.img/ none swap defaults\n" +
		`tmpfs /mnt/tend\040dir;x tmpfs size=16m 0 0` + "\n" +
		"/dev/vdg1 /data ext4 defaults 0 0") // no final newline
	got := fstabEntries(content, fstabMountKey, "/data")
	want := []string{
		"/dev/vdb1 /data ext4 noatime 0 2",
		"/dev/vdc1 /data xfs defaults 0 0",
		"/dev/vde1 /data xfs defaults 0 0",
		"/dev/vdg1 /data ext4 defaults 0 0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mount entries:\n%q\nwant\n%q", got, want)
	}
	if got := fstabEntries(content, fstabMountKey, "/mnt/tend dir;x"); !reflect.DeepEqual(got, []string{`tmpfs /mnt/tend\040dir;x tmpfs size=16m 0 0`}) {
		t.Errorf("escaped mount point: %q", got)
	}
	if got := fstabEntries(content, fstabSwapKey, "/swap.img"); !reflect.DeepEqual(got, []string{"/swap.img none swap sw 0 0", "/swap.img none swap defaults 0 0"}) {
		t.Errorf("swap entries: %q", got)
	}
	if got := fstabEntries(nil, fstabMountKey, "/data"); got == nil || len(got) != 0 {
		t.Errorf("no file: %#v", got)
	}
	if got := fstabOptions(content, "/data"); !reflect.DeepEqual(got, []string{"noatime"}) {
		t.Errorf("options: %q", got)
	}
	if got := fstabOptions(content, "/nope"); got != nil {
		t.Errorf("options of no entry: %q", got)
	}
}

func TestFstabRedact(t *testing.T) {
	sum := func(v string) string { return "sha256:" + sha256Hex([]byte(v)) }
	for in, want := range map[string]string{
		"username=bob,password=hunter2,uid=0":        "username=bob,password=" + sum("hunter2") + ",uid=0",
		"pass=a,PASSWORD2=b":                         "pass=" + sum("a") + ",PASSWORD2=" + sum("b"),
		"user=bob%hunter2,vers=3.0":                  "user=bob%" + sum("hunter2") + ",vers=3.0",
		"Username=WG/bob%hunter2":                    "Username=WG/bob%" + sum("hunter2"),
		`password="a,b",uid=0`:                       "password=" + sum(`"a,b"`) + ",uid=0",
		"password=a,,b,uid=0":                        "password=" + sum("a,,b") + ",uid=0",
		"//nas/x /mnt/x cifs password=hunter2 0 0\n": "//nas/x /mnt/x cifs password=" + sum("hunter2") + " 0 0\n",
		"# password=hunter2":                         "# password=" + sum("hunter2"),
		// Neither a password nor an option that holds one.
		"username=WG/bob,user,nopass=x,passno=2,password=": "username=WG/bob,user,nopass=x,passno=2,password=",
		"credentials=/etc/c,uid=0":                         "credentials=/etc/c,uid=0",
	} {
		if got := fstabRedact(in); got != want {
			t.Errorf("fstabRedact(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestFstabPasswordHidden: an entry written by hand with a password, which
// tend replaces or shows beside its own, shows the password as its
// SHA-256 in what plans and state hold (conventions 3.8).
func TestFstabPasswordHidden(t *testing.T) {
	fstab := filepath.Join(t.TempDir(), "fstab")
	fstabAt(t, fstab)
	content := "//nas/other /mnt/other cifs username=al,password=neighbour1 0 0\n" +
		"//nas/tend /mnt/tend-cifs cifs username=bob,password=hunter2secret,uid=0 0 0\n"
	if err := os.WriteFile(fstab, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + sha256Hex([]byte("hunter2secret"))
	if got := fstabEntries([]byte(content), fstabMountKey, "/mnt/tend-cifs"); !reflect.DeepEqual(got, []string{"//nas/tend /mnt/tend-cifs cifs username=bob,password=" + digest + ",uid=0 0 0"}) {
		t.Errorf("entries: %q", got)
	}
	line := "//nas/tend /mnt/tend-cifs cifs credentials=/etc/tend.creds,uid=0 0 0"
	p, err := fstabPreview(&resource.Ctx{Context: context.Background()}, fstabRule(fstabMountKey, "/mnt/tend-cifs", &line))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p.TextDiff, "hunter2secret") || strings.Contains(p.TextDiff, "neighbour1") || !strings.Contains(p.TextDiff, "-//nas/tend /mnt/tend-cifs cifs username=bob,password="+digest+",uid=0 0 0") || !strings.Contains(p.TextDiff, "+"+line) {
		t.Errorf("preview:\n%s", p.TextDiff)
	}
}

// TestFstabConverge converges and restores entries through lines.go, as
// mount does: duplicates go, one line is kept, all come back.
func TestFstabConverge(t *testing.T) {
	orig := "# fstab\n/dev/vdb1 /data/ ext4 defaults 0 2\nUUID=x / ext4 defaults 0 1\n/dev/vdb1\t/data\text4 defaults\n"
	line := "/dev/vdb1 /data ext4 noatime 0 2"
	r := fstabRule(fstabMountKey, "/data", &line)
	out, origLines := convergeLines([]byte(orig), r)
	if want := "# fstab\n" + line + "\nUUID=x / ext4 defaults 0 1\n"; string(out) != want {
		t.Fatalf("converged: %q, want %q", out, want)
	}
	if len(origLines) != 2 {
		t.Fatalf("originals: %+v", origLines)
	}
	if back := restoreLines(out, r, origLines); string(back) != orig {
		t.Fatalf("restored: %q, want %q", back, orig)
	}
	// A new entry goes at the end, after a missing final newline.
	out, origLines = convergeLines([]byte("UUID=x / ext4 defaults 0 1"), r)
	if string(out) != "UUID=x / ext4 defaults 0 1\n"+line+"\n" || len(origLines) != 0 {
		t.Fatalf("added: %q %+v", out, origLines)
	}
	// Absent: every entry goes.
	out, _ = convergeLines([]byte(orig), fstabRule(fstabMountKey, "/data", nil))
	if string(out) != "# fstab\nUUID=x / ext4 defaults 0 1\n" {
		t.Fatalf("deleted: %q", out)
	}
}

func TestEditFstab(t *testing.T) {
	bootedAt(t, filepath.Join(t.TempDir(), "none"))
	dir := t.TempDir()
	path := filepath.Join(dir, "fstab")
	fstabAt(t, path)
	c := &resource.Ctx{Context: context.Background(), Managed: map[string]bool{}}
	line := "tmpfs /mnt/x tmpfs defaults 0 0"
	r := fstabRule(fstabMountKey, "/mnt/x", &line)
	add := func(b []byte) []byte { out, _ := convergeLines(b, r); return out }
	drop := func(b []byte) []byte { return restoreLines(b, r, nil) }

	// A removal leaves a missing file missing; so does an edit that
	// writes nothing.
	if err := editFstab(c, drop, true); err != nil {
		t.Fatal(err)
	}
	if err := editFstab(c, func([]byte) []byte { return nil }, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a file was made: %v", err)
	}

	// An existing file keeps its mode; one emptied by a removal stays when
	// tend did not create it.
	if err := os.WriteFile(path, []byte("# fstab\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := editFstab(c, add, false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "# fstab\n"+line+"\n" {
		t.Fatalf("added: %q", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode: %v", fi.Mode())
	}
	if err := os.WriteFile(path, []byte(line+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := editFstab(c, drop, true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatalf("emptied: %q %v", b, err)
	}

	// putFstab puts back the bytes, or the absence.
	if err := putFstab(c, []byte("# was\n"), true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "# was\n" {
		t.Fatalf("put back: %q", b)
	}
	if err := putFstab(c, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("not removed: %v", err)
	}
}
