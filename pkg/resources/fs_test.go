package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// myMeta is meta for files the test's own user owns.
func myMeta(t *testing.T, mode string) meta {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(u.Gid)
	if err != nil {
		t.Fatal(err)
	}
	return meta{Mode: mode, Owner: u.Username, Group: g.Name}
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// needXattr skips the test when path's filesystem has no user xattrs, and
// sets user.tend-test on path otherwise.
func needXattr(t *testing.T, path, value string) {
	t.Helper()
	if err := setXattr(path, "user.tend-test", value); err != nil {
		t.Skipf("no user xattrs here: %v", err)
	}
}

// tempFiles lists the .tend- temp files left in dir.
func tempFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tend-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func inode(t *testing.T, path string) (uint64, time.Time) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino, fi.ModTime()
}

func TestCheckParent(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(dir, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "file"), "x", 0o644)
	for _, tc := range []struct {
		path, err string
	}{
		{filepath.Join(dir, "x"), ""},
		{filepath.Join(dir, "link", "x"), ""},
		{filepath.Join(dir, "missing", "x"), fmt.Sprintf("parent directory %s/missing does not exist: create it first, with a directory resource in depends_on", dir)},
		{filepath.Join(dir, "missing", "deeper", "x"), fmt.Sprintf("parent directory %s/missing/deeper does not exist: create it first, with a directory resource in depends_on", dir)},
		{filepath.Join(dir, "file", "x"), fmt.Sprintf("parent directory %s/file does not exist: create it first, with a directory resource in depends_on", dir)},
	} {
		err := checkParent(tc.path)
		if (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("checkParent(%s) = %v, want %q", tc.path, err, tc.err)
		}
	}
}

func TestDirMeta(t *testing.T) {
	dir := t.TempDir()
	m, err := dirMeta(filepath.Join(dir, "x"))
	if err != nil {
		t.Fatal(err)
	}
	if m.UID != os.Getuid() || m.GID != os.Getgid() || m.Mode != 0o644 {
		t.Fatalf("dirMeta = %+v", m)
	}
}

func TestReadText(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	write(t, file, "a\nb\n", 0o640)
	os.Symlink(file, filepath.Join(dir, "link"))
	os.Symlink(filepath.Join(dir, "nothing"), filepath.Join(dir, "dangling"))
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, content string
		exists        bool
		err           string
	}{
		{name: "file", content: "a\nb\n", exists: true},
		{name: "link", content: "a\nb\n", exists: true},
		{name: "missing"},
		{name: "missing/deeper"},
		{name: "dangling", err: "is a symlink to a missing file"},
		{name: ".", err: "is not a regular file"},
		{name: "fifo", err: "is not a regular file"},
	} {
		done := make(chan struct{})
		var content []byte
		var exists bool
		var err error
		go func() {
			content, exists, err = readText(filepath.Join(dir, tc.name))
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("readText(%s) blocked", tc.name)
		}
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("readText(%s) error %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || exists != tc.exists || string(content) != tc.content {
			t.Errorf("readText(%s) = %q, %v, %v", tc.name, content, exists, err)
		}
	}
}

func TestFollowLinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := func(name string) string { return filepath.Join(root, name) }
	for _, dir := range []string{"etc", "real", "etc/sub"} {
		if err := os.Mkdir(p(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"etc/file", "real/file"} {
		if err := os.WriteFile(p(f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"etc/link":     "file",
		"etc/abs":      p("real/file"),
		"etc/chain":    "sub/hop",
		"etc/sub/hop":  "../../real/file",
		"etc/dirlink":  "../real",
		"etc/dangling": "nowhere",
		"etc/loop1":    "loop2",
		"etc/loop2":    "loop1",
	} {
		if err := os.Symlink(target, p(link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"etc/file", []string{"etc/file"}},
		{"etc/link", []string{"etc/link", "etc/file"}},
		{"etc/abs", []string{"etc/abs", "real/file"}},
		{"etc/chain", []string{"etc/chain", "etc/sub/hop", "real/file"}},
		{"etc/dirlink/file", []string{"etc/dirlink/file", "real/file"}},
		{"etc/dangling", []string{"etc/dangling", "etc/nowhere"}},
		{"etc/loop1", []string{"etc/loop1", "etc/loop2"}},
		{"etc/missing/file", []string{"etc/missing/file"}},
		{"etc/missing", []string{"etc/missing"}},
	} {
		var want []string
		for _, w := range tc.want {
			want = append(want, p(w))
		}
		if got := followLinks(p(tc.path)); !slices.Equal(got, want) {
			t.Errorf("followLinks(%s) = %q, want %q", tc.path, got, want)
		}
	}
}

func TestEditFile(t *testing.T) {
	appendX := func(old []byte) ([]byte, error) { return append(old, 'x'), nil }
	same := func(old []byte) ([]byte, error) { return old, nil }

	t.Run("unchanged bytes are not written", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "f")
		write(t, path, "a\n", 0o644)
		old := time.Now().Add(-time.Hour)
		os.Chtimes(path, old, old)
		ino, mtime := inode(t, path)
		if created, err := editFile(path, nil, "", same); err != nil || created {
			t.Fatal(created, err)
		}
		if i, m := inode(t, path); i != ino || !m.Equal(mtime) {
			t.Fatalf("rewritten: inode %d → %d, mtime %v → %v", ino, i, mtime, m)
		}
	})

	t.Run("keeps mode and xattrs", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "f")
		write(t, path, "a\n", 0o640)
		needXattr(t, path, "kept")
		if _, err := editFile(path, nil, "", appendX); err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Stat(path)
		v, _ := getXattr(path, "user.tend-test")
		if read(t, path) != "a\nx" || fi.Mode().Perm() != 0o640 || v != "kept" {
			t.Fatalf("content %q, mode %v, xattr %q", read(t, path), fi.Mode(), v)
		}
		if left := tempFiles(t, dir); len(left) > 0 {
			t.Fatalf("left %v", left)
		}
	})

	t.Run("a link is followed and stays a link", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		write(t, target, "a", 0o644)
		link := filepath.Join(dir, "link")
		os.Symlink("target", link)
		if _, err := editFile(link, nil, "", appendX); err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 || read(t, target) != "ax" {
			t.Fatalf("link %v, target %q", fi.Mode(), read(t, target))
		}
	})

	t.Run("a dangling link is an error", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "link")
		os.Symlink("nothing", link)
		_, err := editFile(link, &idMeta{os.Getuid(), os.Getgid(), 0o644}, "", appendX)
		if err == nil || !strings.Contains(err.Error(), "is a symlink to a missing file") {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "nothing")); err == nil {
			t.Fatal("created the link's target")
		}
	})

	t.Run("a missing file without newMeta", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "f")
		_, err := editFile(path, nil, "", appendX)
		if err == nil || err.Error() != path+" does not exist" {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Lstat(path); err == nil {
			t.Fatal("created")
		}
	})

	t.Run("a missing file with newMeta", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "f")
		var got []byte
		created, err := editFile(path, &idMeta{UID: os.Getuid(), GID: os.Getgid(), Mode: 0o604}, "", func(old []byte) ([]byte, error) {
			got = old
			return []byte("new\n"), nil
		})
		if err != nil || !created || got != nil {
			t.Fatalf("created %v, err %v, old %q", created, err, got)
		}
		fi, _ := os.Stat(path)
		st := fi.Sys().(*syscall.Stat_t)
		if read(t, path) != "new\n" || fi.Mode().Perm() != 0o604 || int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid() {
			t.Fatalf("content %q, mode %v, ids %d:%d", read(t, path), fi.Mode(), st.Uid, st.Gid)
		}
	})

	t.Run("a file it creates is marked as tend's, for good", func(t *testing.T) {
		dir := t.TempDir()
		theirs := filepath.Join(dir, "theirs")
		write(t, theirs, "a\n", 0o644)
		needXattr(t, theirs, "x")
		path := filepath.Join(dir, "f")
		if _, err := editFile(path, &idMeta{UID: os.Getuid(), GID: os.Getgid(), Mode: 0o644}, "", appendX); err != nil {
			t.Fatal(err)
		}
		// Rewritten, emptied, and written in place, it keeps the mark.
		empty := func([]byte) ([]byte, error) { return []byte{}, nil }
		for _, edit := range []func([]byte) ([]byte, error){appendX, empty, appendX} {
			if mine, err := createdByTend(path); err != nil || !mine {
				t.Fatalf("created file: %v, %v", mine, err)
			}
			if _, err := editFile(path, nil, "", edit); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeInPlace(path, []byte("y")); err != nil {
			t.Fatal(err)
		}
		if mine, err := createdByTend(path); err != nil || !mine {
			t.Fatalf("written in place: %v, %v", mine, err)
		}
		// A file that was there is not tend's, even rewritten.
		if _, err := editFile(theirs, nil, "", appendX); err != nil {
			t.Fatal(err)
		}
		// Neither is what replaces tend's file, nor a link to it.
		if err := os.Rename(theirs, path); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		mine := filepath.Join(dir, "mine")
		if _, err := editFile(mine, &idMeta{UID: os.Getuid(), GID: os.Getgid(), Mode: 0o644}, "", appendX); err != nil {
			t.Fatal(err)
		}
		os.Symlink(mine, link)
		for _, p := range []string{path, link} {
			if mine, err := createdByTend(p); err != nil || mine {
				t.Fatalf("%s: %v, %v", p, mine, err)
			}
		}
	})

	t.Run("validate failing writes nothing", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "f")
		write(t, path, "a\n", 0o644)
		_, err := editFile(path, nil, "grep -q never %s", appendX)
		if err == nil || !strings.HasPrefix(err.Error(), "validate "+path+": ") {
			t.Fatalf("err = %v", err)
		}
		if read(t, path) != "a\n" || len(tempFiles(t, dir)) > 0 {
			t.Fatalf("content %q, left %v", read(t, path), tempFiles(t, dir))
		}
		if _, err := editFile(path, nil, "grep -q x %s", appendX); err != nil || read(t, path) != "a\nx" {
			t.Fatalf("validated write: %v, %q", err, read(t, path))
		}
	})

	t.Run("edit's error writes nothing", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "f")
		write(t, path, "a\n", 0o644)
		_, err := editFile(path, nil, "", func([]byte) ([]byte, error) { return nil, errors.New("no") })
		if err == nil || err.Error() != "no" || read(t, path) != "a\n" || len(tempFiles(t, dir)) > 0 {
			t.Fatalf("err %v, content %q", err, read(t, path))
		}
	})

	t.Run("a directory is an error", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := editFile(dir, nil, "", appendX); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestInsertIndex(t *testing.T) {
	re := func(s string) *regexp.Regexp {
		if s == "" {
			return nil
		}
		return regexp.MustCompile(s)
	}
	lines := []string{"a", "m", "b", "m", "c"}
	for _, tc := range []struct {
		lines         []string
		after, before string
		want          int
	}{
		{lines, "^m", "", 4},
		{lines, "", "^m", 1},
		{lines, "", "^", 0},
		{lines, "^m", "^a", 4},
		{lines, "^x", "^b", 2},
		{lines, "^x", "^y", 5},
		{lines, "", "", 5},
		{nil, "^m", "^", 0},
		{nil, "", "", 0},
		{[]string{""}, "^$", "", 1},
	} {
		if got := insertIndex(tc.lines, re(tc.after), re(tc.before)); got != tc.want {
			t.Errorf("insertIndex(%q, %q, %q) = %d, want %d", tc.lines, tc.after, tc.before, got, tc.want)
		}
	}
}

func TestTextPreview(t *testing.T) {
	if p := textPreview("/x", []byte("a\n"), []byte("a\n"), true); p != (resource.Preview{}) {
		t.Errorf("equal: %+v", p)
	}
	if p := textPreview("/x", nil, []byte{}, false); p != (resource.Preview{}) {
		t.Errorf("nil and empty: %+v", p)
	}
	if p := textPreview("/x", []byte("a\n"), []byte("b\n"), true); p != (resource.Preview{Sensitive: true}) {
		t.Errorf("sensitive: %+v", p)
	}
	if p := textPreview("/x", []byte("a\n"), []byte("a\x00\n"), false); p != (resource.Preview{}) {
		t.Errorf("binary: %+v", p)
	}
	if p := textPreview("/x", []byte("a\n"), []byte{0xff, 0xfe}, false); p != (resource.Preview{}) {
		t.Errorf("not UTF-8: %+v", p)
	}
	if p := textPreview("/x", []byte("a\n"), []byte(strings.Repeat("a", maxDiffSize+1)), false); p != (resource.Preview{}) {
		t.Errorf("too large: %+v", p)
	}
	p := textPreview("/x", []byte("a\n"), []byte("b\n"), false)
	if !strings.Contains(p.TextDiff, "-a\n+b\n") || p.Sensitive {
		t.Errorf("text: %+v", p)
	}
	// Three lines of context around a change.
	p = textPreview("/x", []byte("1\n2\n3\n4\n5\n"), []byte("1\n2\n3\nfour\n5\n"), false)
	if want := "--- /x\n+++ /x\n@@ -1,5 +1,5 @@\n 1\n 2\n 3\n-4\n+four\n 5\n"; p.TextDiff != want {
		t.Errorf("context:\n%s\nwant\n%s", p.TextDiff, want)
	}
}

// A part of a file shows its own lines alone: the others may be another
// resource's secret.
func TestEditPreview(t *testing.T) {
	if p := editPreview("/x", []byte("a\n"), []byte("a\n"), false); p != (resource.Preview{}) {
		t.Errorf("equal: %+v", p)
	}
	if p := editPreview("/x", []byte("a\n"), []byte("b\n"), true); p != (resource.Preview{Sensitive: true}) {
		t.Errorf("sensitive: %+v", p)
	}
	if p := editPreview("/x", []byte("a\n"), []byte("a\x00\n"), false); p != (resource.Preview{}) {
		t.Errorf("binary: %+v", p)
	}
	for _, tc := range []struct{ old, new, want string }{
		{"secret\nx\n", "secret\nx\nadded\n", "--- /x\n+++ /x\n@@ -3 +3 @@\n+added\n"},
		{"secret\nold\nsecret\n", "secret\nnew\nsecret\n", "--- /x\n+++ /x\n@@ -2 +2 @@\n-old\n+new\n"},
		{"", "a\n", "--- /x\n+++ /x\n@@ -0,0 +1 @@\n+a\n"},
	} {
		if p := editPreview("/x", []byte(tc.old), []byte(tc.new), false); p.TextDiff != tc.want || p.Sensitive {
			t.Errorf("%q -> %q:\n%s\nwant\n%s", tc.old, tc.new, p.TextDiff, tc.want)
		}
	}
}

func TestBackupPath(t *testing.T) {
	c := &resource.Ctx{BackupDir: "/var/lib/tend/backups"}
	// Whole-path types pass the path as key: the names tend used before.
	if got := backupPath(c, "/etc/hosts", "/etc/hosts"); got != "/var/lib/tend/backups/"+sha256Hex([]byte("/etc/hosts"))[:16]+"-hosts" {
		t.Errorf("backupPath = %s", got)
	}
	a := backupPath(c, "file_replace /etc/x: /a/ -> \"b\"", "/etc/x")
	b := backupPath(c, "file_replace /etc/x: /c/ -> \"d\"", "/etc/x")
	if a == b || !strings.HasSuffix(a, "-x") {
		t.Errorf("two keys: %s, %s", a, b)
	}
}

func TestBackups(t *testing.T) {
	dir := t.TempDir()
	c := &resource.Ctx{Context: context.Background(), BackupDir: filepath.Join(dir, "backups")}
	path := filepath.Join(dir, "f")
	write(t, path, "original", 0o640)

	b, err := copyToBackup(c, "key", path)
	if err != nil || b != backupPath(c, "key", path) || read(t, b) != "original" {
		t.Fatalf("copyToBackup: %s, %v", b, err)
	}
	if fi, _ := os.Stat(b); fi.Mode().Perm() != 0o640 {
		t.Fatalf("backup mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(c.BackupDir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("backup dir mode %v", fi.Mode())
	}

	m, err := moveToBackup(c, "other", path)
	if err != nil || m != backupPath(c, "other", path) || read(t, m) != "original" {
		t.Fatalf("moveToBackup: %s, %v", m, err)
	}
	if _, err := os.Lstat(path); err == nil {
		t.Fatal("moveToBackup left the path")
	}

	write(t, path, "tend's", 0o644)
	if err := restoreBackup(m, path); err != nil || read(t, path) != "original" {
		t.Fatalf("restoreBackup: %v", err)
	}
	if _, err := os.Lstat(m); err == nil {
		t.Fatal("restoreBackup left the backup")
	}
	// Restoring again: the backup is gone, so nothing happens.
	if err := restoreBackup(m, path); err != nil || read(t, path) != "original" {
		t.Fatalf("second restoreBackup: %v", err)
	}

	// A directory moves to a backup and back.
	tree := filepath.Join(dir, "tree")
	os.MkdirAll(filepath.Join(tree, "sub"), 0o755)
	write(t, filepath.Join(tree, "sub", "f"), "in a tree", 0o644)
	m, err = moveToBackup(c, tree, tree)
	if err != nil || read(t, filepath.Join(m, "sub", "f")) != "in a tree" {
		t.Fatalf("moveToBackup of a tree: %v", err)
	}
	os.Symlink("/x", tree)
	if err := restoreBackup(m, tree); err != nil || read(t, filepath.Join(tree, "sub", "f")) != "in a tree" {
		t.Fatalf("restoreBackup of a tree: %v", err)
	}

	// A link is copied as a link, not the file it points to, and comes back
	// as one once tend's file replaced it.
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	write(t, target, "the vendor's", 0o644)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	b, err = copyToBackup(c, link, link)
	if got, lerr := os.Readlink(b); err != nil || lerr != nil || got != target {
		t.Fatalf("copyToBackup of a link: %q, %v, %v", got, err, lerr)
	}
	os.Remove(link)
	write(t, link, "tend's", 0o644)
	// A copy over an older backup, a link, replaces the link and leaves
	// what it points to alone.
	if again, err := copyToBackup(c, link, link); err != nil || again != b || read(t, b) != "tend's" || read(t, target) != "the vendor's" {
		t.Fatalf("copyToBackup over a link's backup: %v; target %q", err, read(t, target))
	}
	os.Remove(b)
	os.Symlink(target, b)
	if err := restoreBackup(b, link); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(link); err != nil || got != target || read(t, target) != "the vendor's" {
		t.Fatalf("restoreBackup of a link: %q, %v", got, err)
	}
	if _, err := copyToBackup(c, tree, tree); err == nil || !strings.Contains(err.Error(), "not a regular file or a symlink") {
		t.Fatalf("copyToBackup of a directory: %v", err)
	}
}

// listing describes every entry under root: path, type, mode, owner, mtime,
// size and link target, sorted.
func listing(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		st := fi.Sys().(*syscall.Stat_t)
		e := fmt.Sprintf("%s %v %d:%d", rel, fi.Mode(), st.Uid, st.Gid)
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			e += " -> " + target + " " + fi.ModTime().String()
		case fi.Mode().IsRegular():
			e += fmt.Sprintf(" %d %s", fi.Size(), fi.ModTime())
		case rel != ".":
			e += " " + fi.ModTime().String()
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestMoveSameFilesystem(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	write(t, src, "x", 0o644)
	ino, _ := inode(t, src)
	if err := move(src, dst); err != nil {
		t.Fatal(err)
	}
	if i, _ := inode(t, dst); i != ino {
		t.Fatal("not a rename")
	}
}

// otherFilesystem returns a directory on another filesystem than dir, or
// skips the test.
func otherFilesystem(t *testing.T, dir string) string {
	t.Helper()
	other, err := os.MkdirTemp("/dev/shm", "tend-test-*")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	a, _ := os.Stat(dir)
	b, _ := os.Stat(other)
	if a.Sys().(*syscall.Stat_t).Dev == b.Sys().(*syscall.Stat_t).Dev {
		t.Skip("/dev/shm is on the same filesystem")
	}
	return other
}

func TestMoveAcrossFilesystems(t *testing.T) {
	dir := t.TempDir()
	other := otherFilesystem(t, dir)
	src := filepath.Join(dir, "tree")
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	write(t, filepath.Join(src, "file"), "content", 0o750)
	os.Chtimes(filepath.Join(src, "file"), old, old)
	os.Symlink("file", filepath.Join(src, "link"))
	linkModTime(filepath.Join(src, "link"), old.Add(time.Hour))
	write(t, filepath.Join(src, "sub", "inner"), "inner", 0o600)
	os.Chmod(filepath.Join(src, "sub"), 0o700)
	os.Chtimes(filepath.Join(src, "sub"), old, old)
	xattrs := setXattr(filepath.Join(src, "file"), "user.tend-test", "kept") == nil
	want := listing(t, src)

	dst := filepath.Join(other, "tree")
	if err := move(src, dst); err != nil {
		t.Fatal(err)
	}
	if got := listing(t, dst); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("listing:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Lstat(src); err == nil {
		t.Fatal("src left")
	}
	if xattrs {
		if v, err := getXattr(filepath.Join(dst, "file"), "user.tend-test"); err != nil || v != "kept" {
			t.Fatalf("xattr %q, %v", v, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(other, ".tree.tend-move-*")); len(left) > 0 {
		t.Fatalf("left %v", left)
	}

	// A single file and a single link move across too.
	f := filepath.Join(dir, "f")
	write(t, f, "f", 0o644)
	if err := move(f, filepath.Join(other, "f")); err != nil || read(t, filepath.Join(other, "f")) != "f" {
		t.Fatalf("file: %v", err)
	}
	l := filepath.Join(dir, "l")
	os.Symlink("/somewhere", l)
	if err := move(l, filepath.Join(other, "l")); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(other, "l")); err != nil || target != "/somewhere" {
		t.Fatalf("link: %q, %v", target, err)
	}
}

func TestMoveAcrossFilesystemsRefusesAFIFO(t *testing.T) {
	dir := t.TempDir()
	other := otherFilesystem(t, dir)
	src := filepath.Join(dir, "tree")
	os.Mkdir(src, 0o755)
	write(t, filepath.Join(src, "a"), "a", 0o644)
	if err := syscall.Mkfifo(filepath.Join(src, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := listing(t, src)
	dst := filepath.Join(other, "tree")
	err := move(src, dst)
	if err == nil || !strings.Contains(err.Error(), "cannot copy a FIFO across filesystems") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(dst); err == nil {
		t.Fatal("dst made")
	}
	if entries, _ := os.ReadDir(other); len(entries) > 0 {
		t.Fatalf("left %v", entries)
	}
	if got := listing(t, src); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("src changed: %v", got)
	}
}

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	m := myMeta(t, "0640")
	if err := writeFile(path, []byte("one"), m, nil, ""); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); read(t, path) != "one" || fi.Mode().Perm() != 0o640 {
		t.Fatalf("content %q, mode %v", read(t, path), fi.Mode())
	}
	needXattr(t, path, "kept")
	if err := writeFile(path, []byte("two"), myMeta(t, "0604"), nil, ""); err != nil {
		t.Fatal(err)
	}
	v, _ := getXattr(path, "user.tend-test")
	if fi, _ := os.Stat(path); read(t, path) != "two" || fi.Mode().Perm() != 0o604 || v != "kept" {
		t.Fatalf("content %q, mode %v, xattr %q", read(t, path), fi.Mode(), v)
	}
	if err := writeFile(path, []byte("three"), m, nil, "grep -q never %s"); err == nil || read(t, path) != "two" {
		t.Fatalf("validate: %v, %q", err, read(t, path))
	}
	if left := tempFiles(t, dir); len(left) > 0 {
		t.Fatalf("left %v", left)
	}
	// A link at the path is replaced, as rename replaces it.
	target := filepath.Join(dir, "target")
	write(t, target, "target", 0o644)
	link := filepath.Join(dir, "link")
	os.Symlink(target, link)
	if err := writeFile(link, []byte("file"), m, nil, ""); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); !fi.Mode().IsRegular() || read(t, target) != "target" {
		t.Fatalf("link %v, target %q", fi.Mode(), read(t, target))
	}
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	write(t, src, "content", 0o751)
	write(t, dst, "stale and longer", 0o644)
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dst); read(t, dst) != "content" || fi.Mode().Perm() != 0o751 {
		t.Fatalf("content %q, mode %v", read(t, dst), fi.Mode())
	}
	needXattr(t, src, "kept")
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if v, _ := getXattr(dst, "user.tend-test"); v != "kept" {
		t.Fatalf("xattr %q", v)
	}
	if err := copyFile(dir, dst); err == nil {
		t.Fatal("copied a directory")
	}
}

func TestRemoveFileAndTree(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	write(t, f, "x", 0o644)
	if err := removeFile(f); err != nil {
		t.Fatal(err)
	}
	if err := removeFile(f); err != nil {
		t.Fatalf("removing nothing: %v", err)
	}
	tree := filepath.Join(dir, "tree")
	os.MkdirAll(filepath.Join(tree, "a", "b"), 0o755)
	write(t, filepath.Join(tree, "a", "b", "c"), "x", 0o644)
	if err := removeTree(tree); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tree); err == nil {
		t.Fatal("tree left")
	}
	if err := removeTree(tree); err != nil {
		t.Fatalf("removing nothing: %v", err)
	}
}

func TestManagedPathsOfExistingTypes(t *testing.T) {
	decode := func(typ *resource.Type, spec string) any {
		s, err := typ.Decode([]byte(spec))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	key, err := json.Marshal(pgpTestdata(t, "github-cli.asc"))
	if err != nil {
		t.Fatal(err)
	}
	repo := decode(AptRepository, `{"name":"docker","url":"https://download.docker.com/linux/ubuntu","suite":"noble","key":`+string(key)+`}`)
	paths, err := AptRepository.ManagedPaths(nil, repo)
	if err != nil || strings.Join(paths, " ") != "/etc/apt/sources.list.d/docker.sources /etc/apt/keyrings/docker.asc" {
		t.Fatalf("apt_repository: %v, %v", paths, err)
	}
	paths, err = SystemdService.ManagedPaths(nil, decode(SystemdService, `{"name":"app","unit_file":"[Service]\n"}`))
	if err != nil || strings.Join(paths, " ") != "/etc/systemd/system/app.service" {
		t.Fatalf("systemd_service: %v, %v", paths, err)
	}
	paths, err = SystemdService.ManagedPaths(nil, decode(SystemdService, `{"name":"ssh"}`))
	if err != nil || paths != nil {
		t.Fatalf("systemd_service without unit_file: %v, %v", paths, err)
	}
	if paths, err := File.ManagedPaths(nil, decode(File, `{"path":"/x","content":""}`)); err != nil || paths != nil {
		t.Fatalf("file: %v, %v", paths, err)
	}
}

// TestLookupIDs takes names, and decimal ids that have no name, as chown
// does and as statMeta gives them back.
func TestLookupIDs(t *testing.T) {
	uid, gid := unnamedIDs(t)
	if u, g, err := lookupIDs(strconv.Itoa(uid), strconv.Itoa(gid)); err != nil || u != uid || g != gid {
		t.Fatalf("unnamed: %d, %d, %v", u, g, err)
	}
	if u, g, err := lookupIDs("root", "root"); err != nil || u != 0 || g != 0 {
		t.Fatalf("root: %d, %d, %v", u, g, err)
	}
	for _, c := range [][2]string{{"tend-no-such-user", "root"}, {"root", "tend-no-such-group"}, {"0" + strconv.Itoa(uid), "root"}, {"-1", "root"}, {"root", "99999999999"}} {
		if _, _, err := lookupIDs(c[0], c[1]); err == nil {
			t.Errorf("%q:%q: no error", c[0], c[1])
		}
	}
}

// ownersTree makes a repository-like tree for the tree-owner helpers, and
// a directory outside it that a link inside points to. Managed holds the
// root, as the caller's own ID, a hook and a nested repository that other
// resources manage, and a path outside the tree.
func ownersTree(t *testing.T) (root, outside string, c *resource.Ctx) {
	t.Helper()
	dir := t.TempDir()
	root, outside = filepath.Join(dir, "app.git"), filepath.Join(dir, "outside")
	for _, d := range []string{"objects/ab", "hooks", "nested.git/objects", "nested.git.bak"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(outside, 0o755)
	for _, f := range []string{"HEAD", "objects/ab/cdef", "hooks/post-receive", "hooks/post-receive.sample", "nested.git/HEAD", "nested.git/objects/x", "nested.git.bak/HEAD", "../outside/f"} {
		write(t, filepath.Join(root, f), f, 0o644)
	}
	for name, target := range map[string]string{"up": "../outside", "abs": outside, "dangling": "/nonexistent/tend"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	c = &resource.Ctx{Context: context.Background(), Managed: map[string]bool{
		root: true,
		filepath.Join(root, "hooks/post-receive"): true,
		filepath.Join(root, "nested.git"):         true,
		filepath.Join(dir, "elsewhere"):           true,
	}}
	return root, outside, c
}

// visited lists the paths walkTree visits under root, relative to it.
func visited(t *testing.T, c *resource.Ctx, root string) []string {
	t.Helper()
	var got []string
	err := walkTree(c, root, func(e treeEntry) error {
		rel, _ := filepath.Rel(root, e.path)
		got = append(got, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestWalkTree(t *testing.T) {
	root, _, c := ownersTree(t)

	// Root is walked though it is in Managed; the managed hook, and the
	// managed nested repository with everything under it, are skipped;
	// paths that only begin with a managed one's name are not; links are
	// visited, not followed.
	want := []string{".", "HEAD", "abs", "dangling", "hooks", "hooks/post-receive.sample", "nested.git.bak", "nested.git.bak/HEAD", "objects", "objects/ab", "objects/ab/cdef", "up"}
	if got := visited(t, c, root); !slices.Equal(got, want) {
		t.Errorf("visited %q,\nwant %q", got, want)
	}

	// A nil Managed skips nothing.
	all := []string{".", "HEAD", "abs", "dangling", "hooks", "hooks/post-receive", "hooks/post-receive.sample", "nested.git", "nested.git/HEAD", "nested.git/objects", "nested.git/objects/x", "nested.git.bak", "nested.git.bak/HEAD", "objects", "objects/ab", "objects/ab/cdef", "up"}
	if got := visited(t, &resource.Ctx{Context: context.Background()}, root); !slices.Equal(got, all) {
		t.Errorf("nil Managed: visited %q,\nwant %q", got, all)
	}

	// A root that is a link is visited alone.
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(root, link)
	if got := visited(t, c, link); !slices.Equal(got, []string{"."}) {
		t.Errorf("a link as root: visited %q", got)
	}

	// A missing root is an error.
	if err := walkTree(c, filepath.Join(root, "missing"), func(treeEntry) error { return nil }); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing root: %v", err)
	}
}

// TestWalkTreeSkipsVanishedEntries: entries a push or a gc removes while
// the walk runs are skipped, whether the walk or visit meets them gone.
func TestWalkTreeSkipsVanishedEntries(t *testing.T) {
	root, _, c := ownersTree(t)
	var got []string
	err := walkTree(c, root, func(e treeEntry) error {
		p := e.path
		rel, _ := filepath.Rel(root, p)
		got = append(got, rel)
		switch rel {
		case "HEAD":
			// Listed with root's entries, gone before they are visited:
			// a file, and a directory with what is under it.
			os.Remove(filepath.Join(root, "dangling"))
			os.RemoveAll(filepath.Join(root, "objects"))
		case "nested.git.bak":
			// Listed, then gone before it is read.
			os.RemoveAll(p)
		case "hooks/post-receive.sample":
			// visit itself meets it gone.
			os.Remove(p)
			return e.chown(os.Getuid(), os.Getgid())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".", "HEAD", "abs", "hooks", "hooks/post-receive.sample", "nested.git.bak", "up"}
	if !slices.Equal(got, want) {
		t.Errorf("visited %q,\nwant %q", got, want)
	}

	// Other errors, and root vanishing, are errors.
	boom := errors.New("boom")
	if err := walkTree(c, root, func(treeEntry) error { return boom }); err != boom {
		t.Errorf("visit's error: %v", err)
	}
	err = walkTree(c, root, func(treeEntry) error {
		return os.RemoveAll(root)
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("root gone: %v", err)
	}
}

// TestWalkTreeStaysInTheTree: the tree's owner swaps a directory the walk
// is in for a link to a directory outside, which holds the same names.
// What the walk visits next, and what visit's chown changes, is still in
// the tree: it reaches entries through the descriptor of their directory,
// never through their path.
func TestWalkTreeStaysInTheTree(t *testing.T) {
	root, outside, c := ownersTree(t)
	if err := os.Mkdir(filepath.Join(outside, "ab"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(outside, "ab/cdef"), "outside", 0o644)
	before := ctimes(t, outside)
	time.Sleep(10 * time.Millisecond)

	var got []string
	err := walkTree(c, root, func(e treeEntry) error {
		rel, _ := filepath.Rel(root, e.path)
		got = append(got, rel)
		if rel == "objects/ab" {
			// objects/ab/cdef now names outside/ab/cdef.
			if err := os.Rename(filepath.Join(root, "objects"), filepath.Join(root, "objects.old")); err != nil {
				return err
			}
			if err := os.Symlink(outside, filepath.Join(root, "objects")); err != nil {
				return err
			}
		}
		if rel == "objects/ab/cdef" {
			if b, err := os.ReadFile(filepath.Join(root, "objects.old/ab/cdef")); err != nil || e.stat.Size != int64(len(b)) {
				t.Errorf("objects/ab/cdef: visited %d bytes, the tree's has %d (%v)", e.stat.Size, len(b), err)
			}
		}
		// A chown to the same owner still changes the change time.
		return e.chown(os.Getuid(), os.Getgid())
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "objects/ab/cdef") {
		t.Errorf("visited %q, without objects/ab/cdef", got)
	}
	if after := ctimes(t, outside); !slices.Equal(after, before) {
		t.Errorf("chowned outside the tree:\n  %s\nwas:\n  %s", strings.Join(after, "\n  "), strings.Join(before, "\n  "))
	}
}

// TestOwnGID: an entry's group goes to the new owner's group only when it
// came with its old owner, as their primary group.
func TestOwnGID(t *testing.T) {
	for _, c := range []struct {
		old           uint32
		primary, want int
	}{
		{0, 0, 1000},       // root's file, in root's group
		{1001, 1001, 1000}, // another user's, in their own group
		{50, 0, -1},        // root's, in a shared group: kept
		{50, 1001, -1},     // a member's, in the shared group: kept
		{1001, -1, -1},     // an owner without an account: kept
	} {
		if got := ownGID(c.old, c.primary, 1000); got != c.want {
			t.Errorf("ownGID(%d, %d, 1000) = %d, want %d", c.old, c.primary, got, c.want)
		}
	}
}

// TestRefuseGive: ownTree gives an entry another account owns when only
// its owner could have put it where it is, and otherwise only when the
// new owner may read it already and nothing else reaches it.
func TestRefuseGive(t *testing.T) {
	const (
		user, group, shared = 1000, 1000, 50
		dir, reg, lnk       = unix.S_IFDIR, unix.S_IFREG, unix.S_IFLNK
	)
	st := func(uid, gid uint32, mode, nlink int) unix.Stat_t {
		s := unix.Stat_t{Uid: uid, Gid: gid}
		s.Mode, s.Nlink = as(s.Mode, mode), as(s.Nlink, nlink)
		return s
	}
	usersDir, rootsDir := st(user, group, dir|0o755, 2), st(0, 0, dir|0o755, 2)
	noRead := userName(user) + " may not read it"
	for _, c := range []struct {
		name          string
		entry, parent unix.Stat_t
		uid           int
		want          string
	}{
		{"root's file in root's directory", st(0, 0, reg|0o600, 1), rootsDir, user, ""},
		{"root's object root pushed", st(0, 0, reg|0o444, 1), usersDir, user, ""},
		{"root's directory root pushed", st(0, 0, dir|0o755, 2), usersDir, user, ""},
		{"root's secret moved in", st(0, 0, reg|0o600, 1), usersDir, user, noRead},
		{"root's directory the user may not list", st(0, 0, dir|0o711, 2), usersDir, user, noRead},
		{"group-readable, a member", st(0, shared, reg|0o640, 1), usersDir, user, ""},
		{"group-readable, not a member", st(0, 7, reg|0o640, 1), usersDir, user, noRead},
		{"other bits do not count for a member", st(0, shared, reg|0o604, 1), usersDir, user, noRead},
		{"linked in", st(0, 0, reg|0o644, 2), usersDir, user, "it has 2 hard links"},
		{"a device", st(0, 0, unix.S_IFCHR|0o666, 1), usersDir, user, "it is a device"},
		{"a link", st(0, 0, lnk|0o777, 1), usersDir, user, ""},
		{"in a directory others may write", st(0, 0, reg|0o600, 1), st(0, 0, dir|0o777, 2), user, noRead},
		{"in a directory its group may write", st(0, 0, reg|0o600, 1), st(0, shared, dir|0o2775, 2), user, noRead},
		{"to root", st(user, group, reg|0o600, 2), st(1001, 1001, dir|0o755, 2), 0, ""},
	} {
		e := treeEntry{path: "/r/x", stat: c.entry, parent: c.parent}
		if got := refuseGive(e, c.uid, []int{group, shared}); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// as converts v to the type of a field of unix.Stat_t, which differs by
// platform.
func as[T ~uint16 | ~uint32 | ~uint64](_ T, v int) T { return T(v) }

// TestOwnTreeRefusesAsRoot: what the repository's user moved in that they
// could not read stays root's, the rest goes to them, and the error names
// it. It needs root, to chown.
func TestOwnTreeRefusesAsRoot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	root, _, c := ownersTree(t)
	uid, gid := unnamedIDs(t)
	at := func(rel string) string { return filepath.Join(root, rel) }
	if err := ownTree(c, root, uid, gid); err != nil {
		t.Fatal(err)
	}
	write(t, at("objects/secret"), "s3cret", 0o600)
	write(t, at("objects/pushed"), "object", 0o444)
	err := ownTree(c, root, uid, gid)
	want := at("objects/secret") + " is root's, and " + strconv.Itoa(uid) + " may not read it: tend does not give it to " + strconv.Itoa(uid)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
	for p, owner := range map[string]uint32{at("objects/secret"): 0, at("objects/pushed"): uint32(uid)} {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Sys().(*syscall.Stat_t).Uid; got != owner {
			t.Errorf("%s: owner %d, want %d", p, got, owner)
		}
	}
}

func TestTreeOwners(t *testing.T) {
	root, _, c := ownersTree(t)
	me := userName(uint32(os.Getuid()))
	// The links point to root-owned directories: followed, they would add
	// root.
	os.Symlink("/etc", filepath.Join(root, "etc"))
	got, err := treeOwners(c, root)
	if err != nil || !slices.Equal(got, []string{me}) {
		t.Errorf("treeOwners = %q, %v; want [%s]", got, err, me)
	}
	if _, err := treeOwners(c, filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing root: %v", err)
	}
}

// ctimes lists every entry under dir with its change time, links not
// followed: a chown changes it even when the owner stays.
func ctimes(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// x/sys/unix names the change time Ctim on every system;
		// syscall's Stat_t calls it Ctimespec on macOS.
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %d.%09d %d:%d", p, st.Ctim.Sec, st.Ctim.Nsec, st.Uid, st.Gid))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOwnTree(t *testing.T) {
	root, _, c := ownersTree(t)
	parent := filepath.Dir(root)
	before := ctimes(t, parent)
	time.Sleep(10 * time.Millisecond)

	// Everything is the test's own already: nothing is chowned, so no
	// entry's group changes to the one given, which the test's user could
	// not set, and no change time moves.
	_, gid := unnamedIDs(t)
	if err := ownTree(c, root, os.Getuid(), gid); err != nil {
		t.Fatal(err)
	}
	if after := ctimes(t, parent); !slices.Equal(after, before) {
		t.Errorf("changed:\n  %s\nwas:\n  %s", strings.Join(after, "\n  "), strings.Join(before, "\n  "))
	}

	// Another uid: root comes first, and the error names it.
	if os.Getuid() != 0 {
		err := ownTree(c, root, os.Getuid()+1, os.Getgid())
		if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), root) {
			t.Errorf("chown to another uid: %v", err)
		}
	}
}

// TestOwnTreeAsRoot chowns what differs and keeps what is skipped. It
// needs root, to chown.
func TestOwnTreeAsRoot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	root, outside, c := ownersTree(t)
	uid, gid := unnamedIDs(t)
	at := func(rel string) string { return filepath.Join(root, rel) }
	// The repository's user already owns objects/ab/cdef, with another
	// group: it keeps it. root owns objects in a shared group, which is
	// not root's own: it keeps it too.
	if err := os.Lchown(at("objects/ab/cdef"), uid, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(at("objects"), 0, gid+1); err != nil {
		t.Fatal(err)
	}

	got, err := treeOwners(c, root)
	if want := []string{strconv.Itoa(uid), "root"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("treeOwners = %q, %v; want %q", got, err, want)
	}

	if err := ownTree(c, root, uid, gid); err != nil {
		t.Fatal(err)
	}
	if got, err := treeOwners(c, root); err != nil || !slices.Equal(got, []string{strconv.Itoa(uid)}) {
		t.Fatalf("after ownTree: treeOwners = %q, %v", got, err)
	}
	owner := func(p string) string {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
	}
	mine, keep, skipped := fmt.Sprintf("%d:%d", uid, gid), fmt.Sprintf("%d:0", uid), "0:0"
	shared := fmt.Sprintf("%d:%d", uid, gid+1)
	for p, want := range map[string]string{
		root:                            mine,
		at("HEAD"):                      mine,
		at("objects/ab"):                mine,
		at("abs"):                       mine, // the link itself
		at("hooks/post-receive.sample"): mine,
		at("objects/ab/cdef"):           keep,
		at("objects"):                   shared,
		at("hooks/post-receive"):        skipped,
		at("nested.git"):                skipped,
		at("nested.git/objects/x"):      skipped,
		outside:                         skipped, // not followed
		filepath.Join(outside, "f"):     skipped,
	} {
		if got := owner(p); got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}

	// ownTreeExcept leaves the entries it is given as they are.
	for _, p := range []string{at("HEAD"), at("objects/ab")} {
		if err := os.Lchown(p, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := ownTreeExcept(c, root, uid, gid, map[string]bool{at("HEAD"): true}); err != nil {
		t.Fatal(err)
	}
	if got, want := owner(at("HEAD"))+" "+owner(at("objects/ab")), skipped+" "+mine; got != want {
		t.Errorf("HEAD and objects/ab: %s, want %s", got, want)
	}

	// setTreeIDs puts back what treeIDs recorded, and leaves alone what
	// it did not record.
	ids, err := treeIDs(c, root)
	if err != nil || ids[at("HEAD")] != [2]uint32{0, 0} || ids[at("objects/ab/cdef")] != [2]uint32{uint32(uid), 0} {
		t.Fatalf("treeIDs = %v, %v", ids, err)
	}
	if err := ownTree(c, root, 0, 0); err != nil {
		t.Fatal(err)
	}
	write(t, at("objects/new"), "new", 0o644)
	if err := os.Lchown(at("objects/new"), uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := setTreeIDs(c, root, ids); err != nil {
		t.Fatal(err)
	}
	again, err := treeIDs(c, root)
	if err != nil {
		t.Fatal(err)
	}
	if again[at("objects/new")] != [2]uint32{uint32(uid), uint32(gid)} {
		t.Errorf("objects/new: %v, want it left %d:%d", again[at("objects/new")], uid, gid)
	}
	delete(again, at("objects/new"))
	if !maps.Equal(again, ids) {
		t.Errorf("after setTreeIDs: %v,\nwant %v", again, ids)
	}
}
