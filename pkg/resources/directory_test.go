package resources

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	got, err := unmanaged(c, opened(t, dir), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "forgotten stray straydir" {
		t.Fatalf("got %v", got)
	}
	// Names that purge_exclude matches are kept.
	mkTree(t, dir, "__pycache__/x.pyc", "app.log", ".hidden.log", "log")
	got, err = unmanaged(c, opened(t, dir), dir, []string{"__pycache__", "*.log", "stray{,dir}"})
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
	if err := removeTreeKeeping(c, entryAt(t, old), old); err != nil {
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
		if err := removeTreeKeeping(&resource.Ctx{}, entryAt(t, old), old); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(old); !os.IsNotExist(err) {
			t.Fatalf("old: %v", err)
		}
	}
}

func TestDirectoryNeverDeletesRoot(t *testing.T) {
	if err := (dirImpl{}).Delete(&resource.Ctx{}, &DirectorySpec{Path: "/"}, placed{}); err == nil {
		t.Fatal("no error")
	}
}

// TestDeleteKeepsWhatTookItsPlace deletes a resource of each type whose path
// holds something else by now: that is someone else's, and stays.
func TestDeleteKeepsWhatTookItsPlace(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "file", "dir/x", "link>dir")
	c := archiveCtx(t)
	p := func(rel string) string { return filepath.Join(dir, rel) }
	for name, del := range map[string]func(path string) error{
		"file":      func(path string) error { return fileImpl{}.Delete(c, &FileSpec{Path: path}, placed{}) },
		"download":  func(path string) error { return downloadImpl{}.Delete(c, &DownloadSpec{Path: path}, placed{}) },
		"symlink":   func(path string) error { return linkImpl{}.Delete(c, &SymlinkSpec{Path: path}, placed{}) },
		"directory": func(path string) error { return dirImpl{}.Delete(c, &DirectorySpec{Path: path}, placed{}) },
		"archive": func(path string) error {
			return archiveImpl{}.Delete(c, &ArchiveSpec{Path: path}, archiveData{Made: true})
		},
	} {
		for kind, own := range map[string][]string{"file": {"file", "download"}, "link": {"symlink"}, "dir": {"directory", "archive"}} {
			if slices.Contains(own, name) {
				continue
			}
			if err := del(p(kind)); err != nil {
				t.Fatalf("%s at a %s: %v", name, kind, err)
			}
		}
	}
	if got := listTree(t, dir); got != "dir/ dir/x file link" {
		t.Fatalf("left %s", got)
	}
}

// TestDeleteLeavesAnothersFile deletes a resource of each type that writes a
// whole file, once with its path managed by a resource that stays in the
// config, whose file it is by now, and once with only the record holding it.
func TestDeleteLeavesAnothersFile(t *testing.T) {
	modulesAt(t)
	home := t.TempDir()
	path := filepath.Join(home, "file")
	module := &KernelModuleSpec{Name: "tendmod"}
	for name, tc := range map[string]struct {
		paths []string
		link  bool
		del   func(c *resource.Ctx) error
	}{
		"file":     {paths: []string{path}, del: func(c *resource.Ctx) error { return fileImpl{}.Delete(c, &FileSpec{Path: path}, placed{}) }},
		"download": {paths: []string{path}, del: func(c *resource.Ctx) error { return downloadImpl{}.Delete(c, &DownloadSpec{Path: path}, placed{}) }},
		"symlink":  {paths: []string{path}, link: true, del: func(c *resource.Ctx) error { return linkImpl{}.Delete(c, &SymlinkSpec{Path: path}, placed{}) }},
		"kernel_module": {paths: modulePaths(module.Name), del: func(c *resource.Ctx) error {
			return kernelModuleImpl{}.Delete(c, module, struct{}{})
		}},
	} {
		c := &resource.Ctx{Context: context.Background(), DataDir: t.TempDir(), Managed: map[string]bool{}}
		for _, p := range tc.paths {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			var err error
			if tc.link {
				err = os.Symlink("target", p)
			} else {
				err = os.WriteFile(p, []byte("x"), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			c.Managed[p] = true
		}
		if err := tc.del(c); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, p := range tc.paths {
			if _, err := os.Lstat(p); err != nil {
				t.Errorf("%s deleted another resource's file: %v", name, err)
			}
		}
		c.Leaving = c.Managed
		if err := tc.del(c); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, p := range tc.paths {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s left its own file: %v", name, err)
			}
		}
	}
}

// TestDirectoryDeletesNoMount refuses to delete a directory with a file
// system mounted in it, or on it, before it deletes anything; one that a
// resource in the config mounts stays with its mount point.
func TestDirectoryDeletesNoMount(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(root, "d/disk")
	mkTree(t, root, "d/a", "d/disk/precious", "d2/x", "ln>d")
	t.Cleanup(func() { listMounts = hostMounts })
	listMounts = func() ([]mounted, error) { return []mounted{{"/dev/vda1", "/"}, {"/dev/vdb1", disk}}, nil }
	want := " while /dev/vdb1 is mounted at " + disk + ": unmount it first"
	for _, path := range []string{"d", "d/disk", "ln/disk"} {
		made, err := placeOf(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		err = dirImpl{}.Delete(&resource.Ctx{}, &DirectorySpec{Path: filepath.Join(root, path)}, made)
		if err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %q", path, err, want)
		}
	}
	if got := listTree(t, root); got != "d/ d/a d/disk/ d/disk/precious d2/ d2/x ln" {
		t.Fatalf("left %s", got)
	}
	for path, c := range map[string]*resource.Ctx{"d": {Managed: map[string]bool{disk: true}}, "d2": {}} {
		if err := (dirImpl{}).Delete(c, &DirectorySpec{Path: filepath.Join(root, path)}, placed{}); err != nil {
			t.Fatal(err)
		}
	}
	if got := listTree(t, root); got != "d/ d/disk/ d/disk/precious ln" {
		t.Fatalf("left %s", got)
	}
}

// TestDirectorySharedWithAnArchive removes one of a directory and an archive
// that have the same path: what the other has there stays.
func TestDirectorySharedWithAnArchive(t *testing.T) {
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), buildTar(t, []tarEntry{{name: "a", mode: 0o644, body: "a"}}), 0)
	d, err := createArchive(c, s)
	if err != nil || !d.Made {
		t.Fatalf("%+v, %v", d, err)
	}
	write(t, filepath.Join(s.Path, "mine"), "mine", 0o644)
	c.Managed[s.Path] = true
	if err := (dirImpl{}).Delete(c, &DirectorySpec{Path: s.Path}, placed{}); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, s)
	if err := (archiveImpl{}).Delete(c, s, d); err != nil {
		t.Fatal(err)
	}
	if got := listTree(t, s.Path); got != "mine" {
		t.Fatalf("left %s", got)
	}
}

// A link to a missing directory is refused, whatever the target's name.
func TestMkdirParentsDanglingLink(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "data/", "opt/app>../data/app", "opt/other>../data/app")
	for _, link := range []string{"opt/app", "opt/other"} {
		err := mkdirParents(filepath.Join(dir, link, "conf"), myMeta(t, "0755"))
		if want := filepath.Join(dir, link) + " is a symlink to a missing directory"; err == nil || err.Error() != want {
			t.Errorf("err = %v, want %s", err, want)
		}
	}
	if got := listTree(t, filepath.Join(dir, "data")); got != "" {
		t.Errorf("made %s", got)
	}
}

// A directory tend may not list, as root may not on NFS with root_squash, is
// read as long as nothing in it matters.
func TestDirectoryReadWithoutListing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may list any directory")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if o, ok, err := (dirImpl{}).Read(nil, &DirectorySpec{Path: dir}); err != nil || !ok || o.Mode != "0300" {
		t.Errorf("%+v, %v, %v", o, ok, err)
	}
	if _, _, err := (dirImpl{}).Read(&resource.Ctx{}, &DirectorySpec{Path: dir, PurgeUnmanaged: true}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("purging: %v", err)
	}
}
