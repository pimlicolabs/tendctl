package resources

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// needFlags skips the test when dir's filesystem does not let the test set
// nodump and noatime, which an owner may set without root.
func needFlags(t *testing.T, dir string) {
	t.Helper()
	f, err := os.CreateTemp(dir, "probe")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := setFlags(f, FS_NODUMP_FL|FS_NOATIME_FL, 0); err != nil {
		t.Skipf("no inode flags here: %v", err)
	}
}

func flagsOf(t *testing.T, path string) uint32 {
	t.Helper()
	flags, ok, err := readFlags(path)
	if err != nil || !ok {
		t.Fatalf("readFlags(%s): %v, %v", path, ok, err)
	}
	return flags
}

func TestSetFlags(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	path := filepath.Join(dir, "f")
	write(t, path, "x", 0o644)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := setFlags(f, FS_NODUMP_FL|FS_NOATIME_FL, 0); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, path) & attrFlags; got != FS_NODUMP_FL|FS_NOATIME_FL {
		t.Fatalf("set: %#x", got)
	}
	if err := setFlags(f, 0, FS_NOATIME_FL); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, path) & attrFlags; got != FS_NODUMP_FL {
		t.Fatalf("clear: %#x", got)
	}
	// Unchanged: no SETFLAGS needed, and no error.
	if err := setFlags(f, FS_NODUMP_FL, FS_NOATIME_FL); err != nil {
		t.Fatal(err)
	}
}

func TestReadAndSetAttributes(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	for _, path := range []string{filepath.Join(dir, "f"), filepath.Join(dir, "d")} {
		if strings.HasSuffix(path, "f") {
			write(t, path, "x", 0o644)
		} else {
			os.Mkdir(path, 0o755)
		}
		if err := setAttributes(path, []string{"noatime", "nodump"}); err != nil {
			t.Fatal(err)
		}
		if got, err := readAttributes(path); err != nil || !reflect.DeepEqual(got, []string{"nodump", "noatime"}) {
			t.Fatalf("%s: %v, %v", path, got, err)
		}
		if err := setAttributes(path, []string{}); err != nil {
			t.Fatal(err)
		}
		if got, err := readAttributes(path); err != nil || len(got) != 0 {
			t.Fatalf("%s cleared: %v, %v", path, got, err)
		}
	}
}

func TestKeepInode(t *testing.T) {
	dir := t.TempDir()
	needFlags(t, dir)
	replaced := filepath.Join(dir, "replaced")
	write(t, replaced, "old", 0o644)
	xattrs := setXattr(replaced, "user.tend", "kept") == nil
	if err := setAttributes(replaced, []string{"nodump"}); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(dir, "tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	if err := keepInode(tmp, replaced, 0); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, tmp.Name()) & attrFlags; got != FS_NODUMP_FL {
		t.Fatalf("flags %#x", got)
	}
	if v, _ := getXattr(tmp.Name(), "user.tend"); xattrs && v != "kept" {
		t.Fatalf("xattr %q", v)
	}

	// Managed bits are left as tmp has them.
	tmp2, _ := os.CreateTemp(dir, "tmp")
	defer tmp2.Close()
	if err := keepInode(tmp2, replaced, FS_NODUMP_FL); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, tmp2.Name()) & attrFlags; got != 0 {
		t.Fatalf("managed: %#x", got)
	}

	// Nothing to replace: tmp keeps what it has.
	tmp3, _ := os.CreateTemp(dir, "tmp")
	defer tmp3.Close()
	setFlags(tmp3, FS_NOATIME_FL, 0)
	if err := keepInode(tmp3, filepath.Join(dir, "missing"), 0); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, tmp3.Name()) & attrFlags; got != FS_NOATIME_FL {
		t.Fatalf("missing replaced: %#x", got)
	}
}

func TestKeepInodeDropsInheritedFlags(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	os.Mkdir(dir, 0o755)
	needFlags(t, dir)
	replaced := filepath.Join(dir, "replaced")
	write(t, replaced, "old", 0o644)
	if err := setAttributes(replaced, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := setAttributes(dir, []string{"noatime"}); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(dir, "tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	if flagsOf(t, tmp.Name())&FS_NOATIME_FL == 0 {
		t.Skip("this filesystem does not pass noatime on to new files")
	}
	if err := keepInode(tmp, replaced, 0); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, tmp.Name()) & attrFlags; got != 0 {
		t.Fatalf("flags %#x", got)
	}
	// An unmanaged rewrite keeps the replaced file's flags, not the
	// directory's.
	if err := writeFile(replaced, []byte("new"), myMeta(t, "0644"), nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, replaced) & attrFlags; got != 0 {
		t.Fatalf("rewritten: %#x", got)
	}
	// A managed rewrite sets exactly the flags given.
	if err := writeFile(replaced, []byte("newer"), myMeta(t, "0644"), []string{"nodump"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, replaced) & attrFlags; got != FS_NODUMP_FL {
		t.Fatalf("managed rewrite: %#x", got)
	}
	if err := writeFile(replaced, []byte("newest"), myMeta(t, "0644"), nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, replaced) & attrFlags; got != FS_NODUMP_FL {
		t.Fatalf("unmanaged rewrite after: %#x", got)
	}
}

func TestUnlockedPathsPass(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	write(t, file, "x", 0o644)
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)
	paths := []string{dir, file, fifo, link, filepath.Join(dir, "missing")}
	if err := refuseLocked(paths...); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		l, err := liftLock(p)
		if err != nil || l.f != nil {
			t.Fatalf("liftLock(%s): %v, held %v", p, err, l.f)
		}
		if err := l.restore(); err != nil {
			t.Fatalf("restore(%s): %v", p, err)
		}
	}
	if _, ok, err := readFlags(fifo); ok || err != nil {
		t.Fatalf("readFlags(fifo): %v, %v", ok, err)
	}
	if _, ok, err := readFlags(link); ok || err != nil {
		t.Fatalf("readFlags(link): %v, %v", ok, err)
	}
}

func TestReadAttributesWithoutFlags(t *testing.T) {
	// /proc has no inode flags.
	if _, err := readAttributes("/proc/self/status"); err == nil || !strings.Contains(err.Error(), "the filesystem does not support attributes") {
		t.Fatalf("err = %v", err)
	}
}

// needLocks skips the test unless it may set immutable and append_only:
// root with CAP_LINUX_IMMUTABLE, as on a VM, not in a container.
func needLocks(t *testing.T, dir string) {
	t.Helper()
	f, err := os.CreateTemp(dir, "probe")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := setFlags(f, FS_IMMUTABLE_FL, 0); err != nil {
		t.Skipf("cannot set immutable here: %v", err)
	}
	setFlags(f, 0, FS_IMMUTABLE_FL)
}

// lock sets bits on path and clears them when the test ends.
func lock(t *testing.T, path string, bits uint32) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := setFlags(f, bits, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f, err := openInode(path); err == nil && f != nil {
			setFlags(f, 0, lockFlags)
			f.Close()
		}
	})
}

func TestLockedPaths(t *testing.T) {
	dir := t.TempDir()
	needLocks(t, dir)
	m := myMeta(t, "0644")
	f := filepath.Join(dir, "f")
	write(t, f, "locked", 0o644)
	lock(t, f, FS_IMMUTABLE_FL)
	immutable := f + " is immutable (chattr +i)"
	check := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	check("refuseLocked", refuseLocked(dir, f), immutable)
	check("removeFile", removeFile(f), immutable)
	check("writeFile", writeFile(f, []byte("x"), m, nil, ""), immutable)
	_, err := editFile(f, nil, "", func(old []byte) ([]byte, error) { return []byte("x"), nil })
	check("editFile", err, immutable)
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, err = editFileIn(r, "f", nil, func(old []byte) ([]byte, error) { return []byte("x"), nil })
	check("editFileIn", err, immutable)
	// An edit that changes nothing writes nothing, and a lock refuses only
	// writes: adopting what a locked file already holds succeeds.
	same := func(old []byte) ([]byte, error) { return old, nil }
	if _, err := editFile(f, nil, "", same); err != nil {
		t.Errorf("editFile, nothing changed: %v", err)
	}
	if _, err := editFileIn(r, "f", nil, same); err != nil {
		t.Errorf("editFileIn, nothing changed: %v", err)
	}
	src := filepath.Join(dir, "src")
	write(t, src, "src", 0o644)
	check("copyFile", copyFile(src, f), immutable)
	check("applyMeta", applyMeta(f, m), immutable)
	if read(t, f) != "locked" || len(tempFiles(t, dir)) > 0 {
		t.Fatalf("content %q, left %v", read(t, f), tempFiles(t, dir))
	}

	// liftLock and restore.
	l, err := liftLock(f)
	if err != nil || flagsOf(t, f)&lockFlags != 0 {
		t.Fatalf("liftLock: %v, %#x", err, flagsOf(t, f))
	}
	if err := l.restore(); err != nil || flagsOf(t, f)&lockFlags != FS_IMMUTABLE_FL {
		t.Fatalf("restore: %v, %#x", err, flagsOf(t, f))
	}

	// A managed rewrite lifts the lock, writes and locks again.
	if err := writeFile(f, []byte("new"), m, []string{"immutable", "nodump"}, ""); err != nil {
		t.Fatal(err)
	}
	if read(t, f) != "new" || flagsOf(t, f)&attrFlags != FS_IMMUTABLE_FL|FS_NODUMP_FL {
		t.Fatalf("content %q, flags %#x", read(t, f), flagsOf(t, f))
	}
	// A failed validate changes nothing, the lock included.
	check("validate", writeFile(f, []byte("bad"), m, []string{"immutable"}, "false %s"), "validate "+f)
	if read(t, f) != "new" || flagsOf(t, f)&lockFlags != FS_IMMUTABLE_FL || len(tempFiles(t, dir)) > 0 {
		t.Fatalf("after a failed validate: %q, %#x", read(t, f), flagsOf(t, f))
	}
	if err := writeFile(f, []byte("open"), m, []string{}, ""); err != nil {
		t.Fatal(err)
	}
	if read(t, f) != "open" || flagsOf(t, f)&attrFlags != 0 {
		t.Fatalf("unlocked: %q, %#x", read(t, f), flagsOf(t, f))
	}

	// Append-only.
	a := filepath.Join(dir, "a")
	write(t, a, "a", 0o644)
	lock(t, a, FS_APPEND_FL)
	check("append-only", refuseLocked(a), a+" is append-only (chattr +a)")
}

// TestLockedHardLinkKeepsItsLock: tend lifts a lock only for the change at
// its own path. The inode it renames over, or removes, keeps its lock at a
// hard link elsewhere.
func TestLockedHardLinkKeepsItsLock(t *testing.T) {
	dir := t.TempDir()
	needLocks(t, dir)
	m := myMeta(t, "0644")
	f, twin := filepath.Join(dir, "f"), filepath.Join(dir, "twin")
	write(t, f, "original", 0o644)
	if err := os.Link(f, twin); err != nil {
		t.Fatal(err)
	}
	lock(t, f, FS_IMMUTABLE_FL)
	lock(t, twin, FS_IMMUTABLE_FL) // the same inode; the cleanup lifts it
	if err := writeFile(f, []byte("managed"), m, []string{"immutable"}, ""); err != nil {
		t.Fatal(err)
	}
	if read(t, twin) != "original" || flagsOf(t, twin)&lockFlags != FS_IMMUTABLE_FL {
		t.Fatalf("after the rewrite, twin: %q, %#x", read(t, twin), flagsOf(t, twin))
	}
	if read(t, f) != "managed" || flagsOf(t, f)&lockFlags != FS_IMMUTABLE_FL {
		t.Fatalf("after the rewrite: %q, %#x", read(t, f), flagsOf(t, f))
	}

	// Removing the managed path: the twin of the inode removed keeps it.
	g, gTwin := filepath.Join(dir, "g"), filepath.Join(dir, "g-twin")
	write(t, g, "g", 0o644)
	if err := os.Link(g, gTwin); err != nil {
		t.Fatal(err)
	}
	lock(t, gTwin, FS_APPEND_FL)
	if err := removeUnlocked(g, true, removeFile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(g); !os.IsNotExist(err) || flagsOf(t, gTwin)&lockFlags != FS_APPEND_FL {
		t.Fatalf("after the removal: %v, twin %#x", err, flagsOf(t, gTwin))
	}
}

func TestLockedDirectory(t *testing.T) {
	root := t.TempDir()
	needLocks(t, root)
	m := myMeta(t, "0644")
	d := filepath.Join(root, "d")
	os.Mkdir(d, 0o755)
	inner := filepath.Join(d, "f")
	write(t, inner, "inner", 0o644)
	lock(t, d, FS_IMMUTABLE_FL)
	locked := d + " is immutable (chattr +i)"
	check := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), locked) {
			t.Errorf("%s: %v, want %q", what, err, locked)
		}
	}
	check("writeFile", writeFile(filepath.Join(d, "new"), []byte("x"), m, nil, ""))
	_, err := editFile(inner, nil, "", func(old []byte) ([]byte, error) { return []byte("x"), nil })
	check("editFile", err)
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, err = editFileIn(r, "d/f", nil, func(old []byte) ([]byte, error) { return []byte("x"), nil })
	check("editFileIn", err)
	// Nothing to write, nothing refused.
	same := func(old []byte) ([]byte, error) { return old, nil }
	if _, err := editFile(inner, nil, "", same); err != nil {
		t.Errorf("editFile, nothing changed: %v", err)
	}
	if _, err := editFileIn(r, "d/f", nil, same); err != nil {
		t.Errorf("editFileIn, nothing changed: %v", err)
	}
	check("removeFile", removeFile(inner))
	check("link", link(filepath.Join(d, "l"), "/x"))
	check("mkdirParents", mkdirParents(filepath.Join(d, "sub", "dir"), m))
	if entries, _ := os.ReadDir(d); len(entries) != 1 {
		t.Fatalf("entries: %v", entries)
	}
	// Removing a tree with a locked directory inside names it; what could
	// go stays gone.
	write(t, filepath.Join(root, "other"), "x", 0o644)
	check("removeTree", removeTree(root))
	if _, err := os.Lstat(filepath.Join(root, "other")); err == nil {
		t.Fatal("other left")
	}
}
