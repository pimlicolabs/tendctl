package resources

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// These run as any user, in a temporary directory: nodump and noatime need
// no capability. The locks need CAP_LINUX_IMMUTABLE: the e2e tests on
// droplets cover them.

func attrCtx(t *testing.T) *resource.Ctx {
	return &resource.Ctx{Context: context.Background(), BackupDir: filepath.Join(t.TempDir(), "backups")}
}

// attrsOf returns the names of path's flags among the four.
func attrsOf(t *testing.T, path string) []string {
	t.Helper()
	return attrNames(flagsOf(t, path))
}

func mySpec(t *testing.T, path, content, mode string, attrs []string) *FileSpec {
	t.Helper()
	m := myMeta(t, mode)
	return &FileSpec{Path: path, Content: content, Mode: m.Mode, Owner: m.Owner, Group: m.Group, Attributes: attrs}
}

// converged checks that Read equals Desired, as the plan compares them.
func converged(t *testing.T, typ *resource.Type, c *resource.Ctx, spec any) {
	t.Helper()
	live, ok, err := typ.Read(c, spec)
	if err != nil || !ok {
		t.Fatalf("read: %v, %v", ok, err)
	}
	want, err := typ.Desired(c, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(live, want) {
		t.Fatalf("not converged: %v, want %v", live, want)
	}
}

func TestFileAttributesLifecycle(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	c := attrCtx(t)
	path := filepath.Join(dir, "f")
	impl := fileImpl{}

	s := mySpec(t, path, "one", "0640", []string{"nodump"})
	d, err := impl.Create(c, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := attrsOf(t, path); !reflect.DeepEqual(got, []string{"nodump"}) {
		t.Fatalf("created: %v", got)
	}
	converged(t, File, c, s)

	// Flags alone.
	s.Attributes = []string{"nodump", "noatime"}
	cur, _, _ := impl.Read(c, s)
	if err := impl.Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	converged(t, File, c, s)

	// Content and flags.
	s.Content, s.Attributes = "two", []string{"noatime"}
	cur, _, _ = impl.Read(c, s)
	if err := impl.Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	converged(t, File, c, s)
	if read(t, path) != "two" {
		t.Fatalf("content %q", read(t, path))
	}

	// [] clears them.
	s.Attributes = []string{}
	cur, _, _ = impl.Read(c, s)
	if err := impl.Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if got := attrsOf(t, path); len(got) != 0 {
		t.Fatalf("cleared: %v", got)
	}
	converged(t, File, c, s)

	// Unmanaged: a content change keeps what is set, by hand too.
	if err := setAttributes(path, []string{"nodump"}); err != nil {
		t.Fatal(err)
	}
	s.Content, s.Attributes = "three", nil
	cur, _, _ = impl.Read(c, s)
	if cur.Attributes != nil {
		t.Fatalf("unmanaged attributes observed: %v", cur.Attributes)
	}
	if err := impl.Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if got := attrsOf(t, path); !reflect.DeepEqual(got, []string{"nodump"}) {
		t.Fatalf("kept: %v", got)
	}

	s.Attributes = []string{"noatime"}
	if err := impl.Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("not deleted: %v", err)
	}
	// Again: nothing there is no error.
	if err := impl.Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
}

func TestFileAttributesAdoptedAreRestored(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	c := attrCtx(t)
	impl := fileImpl{}
	adopt := func(name string, attrs []string) (*FileSpec, fileData) {
		t.Helper()
		path := filepath.Join(dir, name)
		write(t, path, "original", 0o604)
		if err := setAttributes(path, []string{"noatime"}); err != nil {
			t.Fatal(err)
		}
		s := mySpec(t, path, "managed", "0640", attrs)
		existing, ok, err := impl.Read(c, s)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		d, err := impl.Create(c, s, &existing)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(d.Attributes, []string{"noatime"}) {
			t.Fatalf("recorded %v", d.Attributes)
		}
		converged(t, File, c, s)
		return s, d
	}
	restored := func(s *FileSpec, attrs ...string) {
		t.Helper()
		fi, err := os.Stat(s.Path)
		if err != nil {
			t.Fatal(err)
		}
		if read(t, s.Path) != "original" || fi.Mode().Perm() != 0o604 {
			t.Fatalf("not restored: %q %o", read(t, s.Path), fi.Mode().Perm())
		}
		if got := attrsOf(t, s.Path); !reflect.DeepEqual(got, attrs) && !(len(got) == 0 && len(attrs) == 0) {
			t.Fatalf("flags %v, want %v", got, attrs)
		}
	}

	// Managed: the content, mode and flags come back.
	s, d := adopt("managed", []string{"nodump"})
	if got := attrsOf(t, s.Path); !reflect.DeepEqual(got, []string{"nodump"}) {
		t.Fatalf("adopted: %v", got)
	}
	if err := impl.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	restored(s, "noatime")
	if _, err := os.Stat(d.Backup); !os.IsNotExist(err) {
		t.Fatalf("backup left: %v", err)
	}

	// Managed, with the content and mode put back by hand: only the flags
	// differ, and only they are restored.
	s, d = adopt("flags-only", []string{"nodump"})
	write(t, s.Path, "original", 0o604)
	ino, _ := inode(t, s.Path)
	if err := impl.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	restored(s, "noatime")
	if again, _ := inode(t, s.Path); again != ino {
		t.Fatal("the file was rewritten")
	}

	// Unmanaged: the flags are left as they are now.
	s, d = adopt("unmanaged", nil)
	if err := setAttributes(s.Path, []string{"nodump"}); err != nil {
		t.Fatal(err)
	}
	if err := impl.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	restored(s, "nodump")

	// Started managing after the adoption: the flags found then come back.
	s, d = adopt("later", nil)
	s.Attributes = []string{"nodump"}
	if err := setAttributes(s.Path, s.Attributes); err != nil {
		t.Fatal(err)
	}
	if err := impl.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	restored(s, "noatime")
}

func TestFileAttributesFailedCreateLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	c := attrCtx(t)
	path := filepath.Join(dir, "f")
	write(t, path, "original", 0o644)
	s := mySpec(t, path, "rejected", "0644", []string{"nodump"})
	s.Validate = "false %s"
	existing, _, err := fileImpl{}.Read(c, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (fileImpl{}).Create(c, s, &existing); err == nil || !strings.HasPrefix(err.Error(), "validate ") {
		t.Fatalf("err = %v", err)
	}
	if read(t, path) != "original" || len(attrsOf(t, path)) != 0 {
		t.Fatalf("changed: %q %v", read(t, path), attrsOf(t, path))
	}
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 || len(tempFiles(t, dir)) != 0 {
		t.Fatalf("left: %v %v", entries, tempFiles(t, dir))
	}
}

func TestDirectoryAttributesLifecycle(t *testing.T) {
	root := t.TempDir()
	needFlags(t, root)
	c := attrCtx(t)
	impl := dirImpl{}
	m := myMeta(t, "0750")
	path := filepath.Join(root, "d")
	s := &DirectorySpec{Path: path, Mode: m.Mode, Owner: m.Owner, Group: m.Group, Attributes: []string{"noatime"}}
	d, err := impl.Create(c, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	converged(t, Directory, c, s)

	s.Attributes = []string{}
	if err := impl.Update(c, s, dirObserved{}, d); err != nil {
		t.Fatal(err)
	}
	converged(t, Directory, c, s)
	write(t, filepath.Join(path, "inside"), "x", 0o644)
	if err := impl.Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("not deleted: %v", err)
	}

	// Adopted: the mode and flags come back.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, 0o700)
	if err := setAttributes(path, []string{"nodump"}); err != nil {
		t.Fatal(err)
	}
	s.Attributes = []string{"noatime"}
	existing, _, err := impl.Read(c, s)
	if err != nil {
		t.Fatal(err)
	}
	if d, err = impl.Create(c, s, &existing); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Attributes, []string{"nodump"}) {
		t.Fatalf("recorded %v", d.Attributes)
	}
	converged(t, Directory, c, s)
	if err := impl.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o700 || !reflect.DeepEqual(attrsOf(t, path), []string{"nodump"}) {
		t.Fatalf("not restored: %v %v", fi.Mode(), attrsOf(t, path))
	}
	// Nothing differs: nothing runs.
	if err := impl.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryFailedCreateLeavesNothing(t *testing.T) {
	root := t.TempDir()
	c := attrCtx(t)
	path := filepath.Join(root, "parent", "d")
	s := &DirectorySpec{Path: path, Mode: "0755", Owner: "tend-no-such-user", Group: "root", Attributes: []string{"nodump"}}
	if _, err := (dirImpl{}).Create(c, s, nil); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("left: %v", err)
	}
}
