package resources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Most tests run as a user who is not root, in /tmp, where a walk would
// refuse every link and hard link they make: there everyone is root. The
// tests of the rule itself use strictRootsAlone.
var strictRootsAlone = rootsAlone

func init() { rootsAlone = func(*unix.Stat_t) bool { return true } }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// entryAt is walkTo's entry, closed when the test ends.
func entryAt(t *testing.T, path string) *entry {
	t.Helper()
	e, err := walkTo(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// opened opens the regular file or directory at path; nil when there is
// none.
func opened(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := entryAt(t, path).open()
	if err != nil {
		t.Fatal(err)
	}
	if f != nil {
		t.Cleanup(func() { f.Close() })
	}
	return f
}

func with(path string, do func(f *os.File) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return do(f)
}

func setXattrAt(path, name, value string) error {
	return with(path, func(f *os.File) error { return setXattr(f, name, value) })
}

func getXattrAt(path, name string) (value string, err error) {
	err = with(path, func(f *os.File) (err error) { value, err = getXattr(f, name); return err })
	return value, err
}

func setAttributesAt(path string, names []string) error {
	return with(path, func(f *os.File) error { return setAttributes(f, names) })
}

func readAttributesAt(path string) (names []string, err error) {
	err = with(path, func(f *os.File) (err error) { names, err = readAttributes(f); return err })
	return names, err
}

func refuseLockedAt(path string) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.refuseLocked()
}

// The config can write the path of what was made by one that leads there
// through a link: what is removed is still what was made.
func TestPlacedByAnotherPath(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "a/", "current>a")
	real, linked := filepath.Join(dir, "a", "x"), filepath.Join(dir, "current", "x")
	m, dm := myMeta(t, "0644"), myMeta(t, "0755")
	c := &resource.Ctx{Context: context.Background()}
	file := func(path string) *FileSpec {
		return &FileSpec{Path: path, Content: "x", Mode: m.Mode, Owner: m.Owner, Group: m.Group}
	}
	symlink := func(path string) *SymlinkSpec { return &SymlinkSpec{Path: path, Target: "y"} }
	directory := func(path string) *DirectorySpec {
		return &DirectorySpec{Path: path, Mode: dm.Mode, Owner: dm.Owner, Group: dm.Group}
	}
	for name, k := range map[string]struct {
		create func(path string) (placed, error)
		remove func(path string, d placed) error
	}{
		"file": {
			func(path string) (placed, error) { return fileImpl{}.Create(c, file(path), nil) },
			func(path string, d placed) error { return fileImpl{}.Delete(c, file(path), d) },
		},
		"symlink": {
			func(path string) (placed, error) { return linkImpl{}.Create(c, symlink(path), nil) },
			func(path string, d placed) error { return linkImpl{}.Delete(c, symlink(path), d) },
		},
		"directory": {
			func(path string) (placed, error) { return dirImpl{}.Create(c, directory(path), nil) },
			func(path string, d placed) error { return dirImpl{}.Delete(c, directory(path), d) },
		},
	} {
		for _, paths := range [][2]string{{real, linked}, {linked, real}} {
			d, err := k.create(paths[0])
			if err != nil || d.At != real {
				t.Errorf("%s at %s: recorded %+v, %v; want %s", name, paths[0], d, err, real)
			}
			if err := k.remove(paths[1], d); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if got := listTree(t, filepath.Join(dir, "a")); got != "" {
				t.Errorf("%s made at %s, removed at %s: left %s", name, paths[0], paths[1], got)
				os.RemoveAll(real)
			}
		}
	}
}

// A link on the way that moves while Create works, such as a release's
// current, does not change what is recorded, and later removed: what Create
// made, or, where a command made it, an error.
func TestPlacedWhereItWasMade(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "current")
	path := filepath.Join(current, "f")
	owner, group := userName(uint32(os.Getuid())), groupName(uint32(os.Getgid()))
	c := &resource.Ctx{Context: context.Background(), Log: func(string) {}}
	move := func() error {
		if err := os.Remove(current); err != nil {
			return err
		}
		return os.Symlink("b", current)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		// The body comes once tend is at the path, writing.
		for range 100 {
			if tmp, _ := filepath.Glob(filepath.Join(dir, "a", ".f.tend-*")); len(tmp) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := move(); err != nil {
			t.Error(err)
		}
		w.Write([]byte("x"))
	}))
	defer srv.Close()
	file := &FileSpec{Path: path, Content: "x", Mode: "0644", Owner: owner, Group: group, Validate: "ln -sfn b " + current}
	download := &DownloadSpec{Path: path, URL: srv.URL, SHA256: sha256Hex([]byte("x")), Mode: "0644", Owner: owner, Group: group}
	for name, k := range map[string]struct {
		create func() (placed, error)
		remove func(placed) error
	}{
		"file": {
			func() (placed, error) { return fileImpl{}.Create(c, file, nil) },
			func(d placed) error { return fileImpl{}.Delete(c, file, d) },
		},
		"download": {
			func() (placed, error) { return downloadImpl{}.Create(c, download, nil) },
			func(d placed) error { return downloadImpl{}.Delete(c, download, d) },
		},
	} {
		os.RemoveAll(filepath.Join(dir, "a"))
		os.Remove(current)
		mkTree(t, dir, "a/", "b/f", "current>a")
		d, err := k.create()
		if want := filepath.Join(dir, "a", "f"); err != nil || d.At != want {
			t.Errorf("%s: recorded %+v, %v; want %s", name, d, err, want)
		}
		if err := k.remove(d); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := listTree(t, filepath.Join(dir, "a")); got != "" {
			t.Errorf("%s: left %s", name, got)
		}
		if got := read(t, filepath.Join(dir, "b", "f")); got != "b/f" {
			t.Errorf("%s: b/f holds %q", name, got)
		}
	}

	os.Remove(current)
	mkTree(t, dir, "current>a")
	want := "a link on the way to " + path + " was moved while tend worked there, from " + filepath.Join(dir, "a", "f") + " to " + filepath.Join(dir, "b", "f")
	if _, err := madeAt(path, move); err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("madeAt: %v", err)
	}
	if d, err := madeAt(path, func() error { return nil }); err != nil || d.At != filepath.Join(dir, "b", "f") {
		t.Errorf("madeAt: %+v, %v", d, err)
	}
}
