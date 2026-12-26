package resources

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// These run as any user, in a temporary directory: nodump and noatime need
// no capability. The locks need CAP_LINUX_IMMUTABLE: the e2e tests on
// droplets cover them.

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

func TestFileAttributesLifecycle(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	c := attrCtx()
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
	if err := setAttributesAt(path, []string{"nodump"}); err != nil {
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
	if err := impl.Delete(c, s, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("not deleted: %v", err)
	}
	// Again: nothing there is no error.
	if err := impl.Delete(c, s, d); err != nil {
		t.Fatal(err)
	}
}

func TestFileFailedCreateChangesNothing(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	c := attrCtx()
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
	if left := tempFiles(t, dir); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}

func TestDirectoryAttributesLifecycle(t *testing.T) {
	root := t.TempDir()
	needFlags(t, root)
	c := attrCtx()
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
	cur, _, err := impl.Read(c, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := impl.Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	converged(t, Directory, c, s)
	write(t, filepath.Join(path, "inside"), "x", 0o644)
	if err := impl.Delete(c, s, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("not deleted: %v", err)
	}

	// One that is there takes the spec's mode and flags, and goes with what
	// it held.
	mkTree(t, root, "d/held/x")
	if err := setAttributesAt(path, []string{"nodump"}); err != nil {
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
	converged(t, Directory, c, s)
	// Again: nothing there is no error.
	for range 2 {
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		gone(t, path)
	}
}

func TestDirectoryFailedCreateLeavesNothing(t *testing.T) {
	root := t.TempDir()
	c := attrCtx()
	path := filepath.Join(root, "parent", "d")
	s := &DirectorySpec{Path: path, Mode: "0755", Owner: "tend-no-such-user", Group: "root", Attributes: []string{"nodump"}}
	if _, err := (dirImpl{}).Create(c, s, nil); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("left: %v", err)
	}
}

func TestReplacementFlags(t *testing.T) {
	const (
		A, d, S, e = FS_NOATIME_FL, FS_NODUMP_FL, 0x8, 0x80000
		i, a, C    = FS_IMMUTABLE_FL, FS_APPEND_FL, FS_NOCOW_FL
	)
	for _, tc := range []struct {
		name                   string
		tmp, replaced, managed uint32
		empty                  bool
		want                   uint32
	}{
		{"an inherited A is dropped when the replaced file lacks it", A | e, e, 0, true, e},
		{"the replaced file's d and S are kept", e, d | S | e, 0, true, d | S | e},
		{"lock bits are never taken", 0, i | a | d, 0, true, d},
		{"managed bits are left as tmp has them", A, d, A | d, true, A},
		{"C is taken on an empty file", 0, C, 0, true, C},
		{"C is not taken on a file with content", 0, C, 0, false, 0},
		{"e is untouched", e, 0, 0, true, e},
	} {
		if got := replacementFlags(tc.tmp, tc.replaced, tc.managed, tc.empty); got != tc.want {
			t.Errorf("%s: %#x, want %#x", tc.name, got, tc.want)
		}
	}
}

func TestLockedError(t *testing.T) {
	if err := lockedError("/x", FS_NODUMP_FL|FS_NOATIME_FL); err != nil {
		t.Fatalf("unlocked: %v", err)
	}
	tail := ": clear the flag, or manage it with attributes on its file or directory resource"
	for flags, want := range map[uint32]string{
		FS_IMMUTABLE_FL:                "/x is immutable (chattr +i)" + tail,
		FS_APPEND_FL | FS_NODUMP_FL:    "/x is append-only (chattr +a)" + tail,
		FS_IMMUTABLE_FL | FS_APPEND_FL: "/x is immutable and append-only (chattr +ia)" + tail,
	} {
		if err := lockedError("/x", flags); err == nil || err.Error() != want {
			t.Errorf("lockedError(%#x) = %v", flags, err)
		}
	}
}
