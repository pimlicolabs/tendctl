package resources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// chflags sets the flags of what is at path for the test.
func chflags(t *testing.T, path string, flags int) {
	t.Helper()
	must(t, unix.Chflags(path, flags))
	t.Cleanup(func() { unix.Chflags(path, 0) })
}

func flagsAt(t *testing.T, path string) uint32 {
	t.Helper()
	var st unix.Stat_t
	must(t, unix.Lstat(path, &st))
	return st.Flags
}

// Everything that would change a locked file, or what is in a locked directory,
// says how it is locked.
func TestLockedPaths(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "f", "d/f")
	f, d := filepath.Join(dir, "f"), filepath.Join(dir, "d")
	chflags(t, f, unix.UF_IMMUTABLE)
	chflags(t, d, unix.UF_APPEND)
	m := myMeta(t, "0644")
	edit := func(path string) error {
		_, err := editFile(path, nil, "", func([]byte) ([]byte, error) { return []byte("x"), nil })
		return err
	}
	const file, directory = "f is locked (chflags uchg): unlock it first, with chflags nouchg", "d is locked (chflags uappnd): unlock it first, with chflags nouappnd"
	for _, c := range []struct {
		what string
		err  error
		want string
	}{
		{"writeFile", writeFile(f, []byte("x"), m, nil, ""), file},
		{"editFile", edit(f), file},
		{"removeFile", removeFile(f), file},
		{"link", link(f, "x"), file},
		{"writeFile in", writeFile(filepath.Join(d, "f"), []byte("x"), m, nil, ""), directory},
		{"editFile in", edit(filepath.Join(d, "f")), directory},
		{"removeFile in", removeFile(filepath.Join(d, "f")), directory},
		{"mkdirParents in", mkdirParents(filepath.Join(d, "a/b"), m), directory},
		{"removeTree", removeTree(d), directory},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), dir+"/"+c.want) {
			t.Errorf("%s: %v, want %s", c.what, c.err, c.want)
		}
	}
	if got := read(t, f); got != "f" || listTree(t, dir) != "d/ d/f f" {
		t.Errorf("f holds %q, dir %s", got, listTree(t, dir))
	}
	if err := lockedError("/x", unix.SF_IMMUTABLE|unix.UF_IMMUTABLE|unix.UF_HIDDEN); err == nil || err.Error() != "/x is locked (chflags uchg,schg): unlock it first, with chflags nouchg,noschg" {
		t.Errorf("both locks: %v", err)
	}
}

// A rewrite keeps the flags that are not locks nor the system's, and the
// attributes argument, Linux's flags, is refused.
func TestFlags(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	must(t, os.WriteFile(f, []byte("a"), 0o644))
	chflags(t, f, unix.UF_NODUMP|unix.UF_HIDDEN)
	must(t, writeFile(f, []byte("b"), myMeta(t, "0644"), nil, ""))
	if got := flagsAt(t, f); got&keptFlags != keptFlags || read(t, f) != "b" {
		t.Errorf("flags %#x", got)
	}
	const want = "leave attributes out on macOS"
	if _, _, err := (fileImpl{}).Read(attrCtx(), &FileSpec{Path: f, Attributes: []string{}}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("file: %v", err)
	}
	if _, _, err := (dirImpl{}).Read(attrCtx(), &DirectorySpec{Path: "/opt", Attributes: []string{"nodump"}}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("directory: %v", err)
	}
}

// What macOS refuses says which of its protections it is.
func TestRefusals(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root: macOS refuses others for the usual reasons")
	}
	m := meta{Mode: "0644", Owner: "root", Group: "wheel"}
	for path, want := range map[string]string{
		"/tend-x":       "system volume is sealed",
		"/usr/tend-x":   "macOS protects /usr from everybody, root too (System Integrity Protection)",
		"/usr/bin/true": "(System Integrity Protection)",
	} {
		if err := writeFile(path, []byte("x"), m, nil, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", path, err, want)
		}
	}
	// Only what macOS may keep private says so.
	for path, private := range map[string]bool{
		"/Users/x/Documents/f": true, "/Users/x/Downloads/a/b": true, "/Users/x/Library/Mail/f": true,
		"/Users/x/src/f": false, "/Users/x/Documents": true, "/Users/Shared/f": false, "/opt/Documents/f": false,
	} {
		if err := explained(unix.EPERM, path); strings.Contains(err.Error(), "Full Disk Access") != private {
			t.Errorf("%s: %v", path, err)
		}
	}
}
