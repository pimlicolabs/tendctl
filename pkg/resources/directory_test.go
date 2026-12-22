package resources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// mkTree makes entries under root: a name ending in / is a directory,
// "name>target" a symbolic link, anything else a file.
func mkTree(t *testing.T, root string, entries ...string) {
	t.Helper()
	for _, e := range entries {
		name, target, isLink := strings.Cut(e, ">")
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		switch {
		case isLink:
			err = os.Symlink(target, p)
		case strings.HasSuffix(name, "/"):
			err = os.MkdirAll(p, 0o755)
		default:
			err = os.WriteFile(p, []byte(name), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// listTree lists what is under root, directories with a trailing /.
func listTree(t *testing.T, root string) string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			rel += "/"
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}

// paths makes a set of paths under root.
func paths(root string, rels ...string) map[string]bool {
	m := map[string]bool{}
	for _, r := range rels {
		m[filepath.Join(root, r)] = true
	}
	return m
}

func TestUnmanaged(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "forgotten/created", "holds/kept", "kept", "leaving", "stray", "straydir/")
	c := &resource.Ctx{
		// forgotten/ leaves the config and stays on the host, so it is not
		// managed; the file in it leaves too, and its removal deletes it.
		Managed: paths(dir, "forgotten/created", "holds/kept", "kept", "leaving"),
		Leaving: paths(dir, "forgotten/created", "leaving"),
	}
	got, err := unmanaged(c, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "forgotten stray straydir" {
		t.Fatalf("got %v", got)
	}
	// Names that purge_exclude matches are kept.
	mkTree(t, dir, "__pycache__/x.pyc", "app.log", ".hidden.log", "log")
	got, err = unmanaged(c, dir, []string{"__pycache__", "*.log", "stray{,dir}"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "forgotten log" {
		t.Fatalf("got %v", got)
	}
}

func TestDirectorySpecPurgeExclude(t *testing.T) {
	for _, c := range []struct {
		exclude []string
		purge   bool
		err     string
	}{
		{[]string{"__pycache__", "*.py[co]", "{a,b}"}, true, ""},
		{nil, false, ""},
		{[]string{"x"}, false, "purge_exclude needs purge_unmanaged = true"},
		{[]string{""}, true, "purge_exclude has an empty pattern"},
		{[]string{"a/b"}, true, `purge_exclude pattern "a/b" has a /: patterns match the names of the directory's own entries`},
		{[]string{"**/__pycache__"}, true, `purge_exclude pattern "**/__pycache__" has a /`},
		{[]string{"["}, true, `purge_exclude pattern "[" is not valid`},
	} {
		s := DirectorySpec{Path: "/opt/x", PurgeUnmanaged: c.purge, PurgeExclude: c.exclude}
		err := s.Normalize()
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.HasPrefix(err.Error(), c.err)) {
			t.Errorf("%q, purge %v: err = %v, want %q", c.exclude, c.purge, err, c.err)
		}
	}
}

func TestRemoveTreeKeeping(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "old")
	target := filepath.Join(root, "target")
	mkTree(t, root, "target/x")
	mkTree(t, old, "a.conf", "sub/b.conf", "v2/a.conf", "v2/sub/", "v2/stray", "deep/v3/c.conf", "deep/other",
		"leaving/", "ln>"+target)
	c := &resource.Ctx{
		// A mirror moved into its old path, and a file in a directory of
		// it; what is under ln is reached through a link.
		Managed: paths(old, "v2", "v2/a.conf", "v2/sub", "deep/v3/c.conf", "ln/x", "leaving"),
		Leaving: paths(old, "leaving"),
	}
	if err := removeTreeKeeping(c, old); err != nil {
		t.Fatal(err)
	}
	// What is kept stays as it is, stray included: it is v2's to purge.
	if got := listTree(t, old); got != "deep/ deep/v3/ deep/v3/c.conf v2/ v2/a.conf v2/stray v2/sub/" {
		t.Fatalf("left %s", got)
	}
	// The link was removed, not followed.
	if got := listTree(t, target); got != "x" {
		t.Fatalf("target: %s", got)
	}
	// Nothing kept: all of it goes; again, nothing to do.
	for range 2 {
		if err := removeTreeKeeping(&resource.Ctx{}, old); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(old); !os.IsNotExist(err) {
			t.Fatalf("old: %v", err)
		}
	}
}

func TestDirectoryNeverDeletesRoot(t *testing.T) {
	if err := (dirImpl{}).Delete(&resource.Ctx{}, &DirectorySpec{Path: "/"}, struct{}{}); err == nil {
		t.Fatal("no error")
	}
}
