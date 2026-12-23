package resources

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPasswdAccount(t *testing.T) {
	a, err := passwdAccount([]string{"tester", "x", "1001", "1002", "Full Name", "/home/tester", "/bin/bash"})
	if err != nil || a != (account{Name: "tester", Home: "/home/tester", UID: 1001, GID: 1002}) {
		t.Fatalf("%+v, %v", a, err)
	}
	for _, f := range [][]string{
		{"tester", "x", "", "1002", "", "/home/tester", "/bin/sh"},
		{"tester", "x", "1001", "-1", "", "/home/tester", "/bin/sh"},
		{"tester", "x", "nobody", "1002", "", "/home/tester", "/bin/sh"},
	} {
		if _, err := passwdAccount(f); err == nil || !strings.Contains(err.Error(), "passwd entry of tester: uid or gid") {
			t.Errorf("%q: error %v", f, err)
		}
	}
}

// testHome is a home directory for the helpers, opened as openHome opens
// it. Its account is the test's user, or as root another uid and gid, so
// what the helpers create is seen to get the account's owner.
func testHome(t *testing.T) (string, *os.Root, account) {
	t.Helper()
	home := t.TempDir()
	a := account{Name: "tester", Home: home, UID: os.Getuid(), GID: os.Getgid()}
	if a.UID == 0 {
		a.UID, a.GID = 4242, 4243
	}
	r, ok, err := openHome(a)
	if err != nil || !ok {
		t.Fatalf("openHome: %v, %v", ok, err)
	}
	t.Cleanup(func() { r.Close() })
	return home, r, a
}

func mustWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func mustLink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// promptly fails the test when fn has not returned within 5 s, as when an
// open blocks on a FIFO.
func promptly(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked")
	}
}

func TestOpenHome(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "file"), "", 0o644)
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{"", "home/tester", filepath.Join(dir, "missing"), filepath.Join(dir, "file"),
		filepath.Join(dir, "file", "below"), filepath.Join(dir, "fifo")} {
		promptly(t, func() {
			r, ok, err := openHome(account{Home: home})
			if r != nil || ok || err != nil {
				t.Errorf("%q: %v, %v, %v", home, r, ok, err)
			}
		})
	}
	r, ok, err := openHome(account{Home: dir + "/"})
	if err != nil || !ok {
		t.Fatalf("%v, %v", ok, err)
	}
	defer r.Close()
	if r.Name() != dir {
		t.Errorf("name %q, want %q", r.Name(), dir)
	}
}

func TestReadFileIn(t *testing.T) {
	home, r, _ := testHome(t)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret"), "root's\n", 0o600)
	mustWrite(t, filepath.Join(home, "ak"), "key\n", 0o600)
	mustWrite(t, filepath.Join(home, "notdir"), "", 0o644)
	mustLink(t, "../ak", filepath.Join(home, "sub", "rel"))
	mustLink(t, filepath.Join(home, "ak"), filepath.Join(home, "abs-inside"))
	mustLink(t, filepath.Join(outside, "secret"), filepath.Join(home, "abs-outside"))
	mustLink(t, "../"+filepath.Base(outside)+"/secret", filepath.Join(home, "escape"))
	mustLink(t, outside, filepath.Join(home, "linked-dir"))
	mustLink(t, "missing", filepath.Join(home, "dangling"))
	if err := os.Mkdir(filepath.Join(home, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(home, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	big, err := os.Create(filepath.Join(home, "big"))
	if err != nil {
		t.Fatal(err)
	}
	if err := big.Truncate(16<<20 + 1); err != nil {
		t.Fatal(err)
	}
	big.Close()

	for name, want := range map[string]string{"ak": "key\n", "sub/rel": "key\n"} {
		got, ok, err := readFileIn(r, name)
		if err != nil || !ok || string(got) != want {
			t.Errorf("%s: %q, %v, %v", name, got, ok, err)
		}
	}
	for _, name := range []string{"missing", "missing-dir/x", "notdir/authorized_keys", "dangling"} {
		got, ok, err := readFileIn(r, name)
		if err != nil || ok || got != nil {
			t.Errorf("%s: %q, %v, %v", name, got, ok, err)
		}
	}
	for name, want := range map[string]string{
		"abs-inside":        home + "/abs-inside leads outside " + home + ": tend follows only relative links inside the home",
		"abs-outside":       home + "/abs-outside leads outside " + home,
		"escape":            home + "/escape leads outside " + home,
		"linked-dir/secret": home + "/linked-dir/secret leads outside " + home,
		"../x":              filepath.Dir(home) + "/x leads outside " + home,
		"dir":               home + "/dir is not a regular file",
		"fifo":              home + "/fifo is not a regular file",
		"big":               home + "/big is larger than 16 MiB",
	} {
		promptly(t, func() {
			_, ok, err := readFileIn(r, name)
			if ok || err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%s: %v, error %v, want %q", name, ok, err, want)
			}
		})
	}
}

func TestOpenNoFollowIn(t *testing.T) {
	home, r, _ := testHome(t)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(home, "dir", "file"), "x\n", 0o644)
	mustLink(t, "dir", filepath.Join(home, "linked-dir"))
	mustLink(t, "dir/file", filepath.Join(home, "linked-file"))
	mustLink(t, outside, filepath.Join(home, "out"))
	mustLink(t, "..", filepath.Join(home, "up"))
	mustLink(t, ".", filepath.Join(home, "self"))
	// The directories on the way resolve inside the home, links followed,
	// as editFileIn resolves them; only the last component is not followed.
	for _, name := range []string{"dir", "dir/file", "dir/../dir/file", "linked-dir/file", "self/dir/file", "dir/."} {
		f, err := openNoFollowIn(r, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if want := filepath.Join(home, name); f.Name() != want {
			t.Errorf("%s: name %q, want %q", name, f.Name(), want)
		}
		f.Close()
	}
	for name, want := range map[string]error{
		"missing":         fs.ErrNotExist,
		"dir/missing":     fs.ErrNotExist,
		"linked-file":     syscall.ELOOP,
		"linked-dir":      syscall.ELOOP,
		"self/linked-dir": syscall.ELOOP,
		"dir/file/x":      syscall.ENOTDIR,
		"linked-file/x":   syscall.ENOTDIR,
		"out/x":           nil,
		"up/x":            nil,
		"self/..":         nil,
		"dir/..":          nil,
		"../x":            nil,
		"/etc/passwd":     nil,
		"":                nil,
	} {
		f, err := openNoFollowIn(r, name)
		if f != nil {
			f.Close()
		}
		if err == nil || want != nil && !errors.Is(err, want) || want == nil && !escapes(err) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
}

func TestEditFileIn(t *testing.T) {
	appendLine := func(old []byte) ([]byte, error) { return append(old, "new\n"...), nil }
	own := func(a account, mode os.FileMode) *idMeta { return &idMeta{UID: a.UID, GID: a.GID, Mode: mode} }

	t.Run("create", func(t *testing.T) {
		home, r, a := testHome(t)
		if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		var got []byte
		created, err := editFileIn(r, ".ssh/authorized_keys", own(a, 0o600), func(old []byte) ([]byte, error) {
			got = old
			return []byte("key\n"), nil
		})
		if err != nil || !created || got != nil {
			t.Fatalf("%v, %v, old %q", created, err, got)
		}
		path := filepath.Join(home, ".ssh", "authorized_keys")
		fi, err := os.Stat(path)
		if err != nil || fi.Mode() != 0o600 || mustRead(t, path) != "key\n" {
			t.Fatalf("%v, %v", fi, err)
		}
		if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != a.UID || int(st.Gid) != a.GID {
			t.Errorf("owner %d:%d", st.Uid, st.Gid)
		}
		if marked, _ := createdByTend(path); !marked {
			if err := setXattrAt(path, "user.tend.probe", "1"); err == nil {
				t.Error("not marked as created by tend")
			}
		}
		onlyFiles(t, filepath.Join(home, ".ssh"), "authorized_keys")
	})

	t.Run("missing without create", func(t *testing.T) {
		home, r, _ := testHome(t)
		_, err := editFileIn(r, "known_hosts", nil, appendLine)
		if err == nil || err.Error() != home+"/known_hosts does not exist" {
			t.Fatalf("error %v", err)
		}
		onlyFiles(t, home)
	})

	t.Run("replace keeps owner, mode and xattrs", func(t *testing.T) {
		home, r, a := testHome(t)
		path := filepath.Join(home, "known_hosts")
		mustWrite(t, path, "old\n", 0o640)
		if err := os.Chown(path, a.UID, a.GID); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Stat(path)
		xattr := setXattrAt(path, "user.tend.test", "kept") == nil
		created, err := editFileIn(r, "known_hosts", own(a, 0o600), appendLine)
		if err != nil || created {
			t.Fatalf("%v, %v", created, err)
		}
		if got := mustRead(t, path); got != "old\nnew\n" {
			t.Fatalf("content %q", got)
		}
		fi, _ := os.Stat(path)
		if fi.Mode() != 0o640 {
			t.Errorf("mode %v", fi.Mode())
		}
		if os.SameFile(before, fi) {
			t.Error("written in place, not replaced")
		}
		if was, is := before.Sys().(*syscall.Stat_t), fi.Sys().(*syscall.Stat_t); was.Uid != is.Uid || was.Gid != is.Gid {
			t.Errorf("owner %d:%d, was %d:%d", is.Uid, is.Gid, was.Uid, was.Gid)
		}
		if v, _ := getXattrAt(path, "user.tend.test"); xattr && v != "kept" {
			t.Errorf("xattr %q", v)
		}
		if marked, _ := createdByTend(path); marked {
			t.Error("a replaced file is marked as created by tend")
		}
		onlyFiles(t, home, "known_hosts")
	})

	t.Run("unchanged is not written", func(t *testing.T) {
		home, r, a := testHome(t)
		path := filepath.Join(home, "known_hosts")
		mustWrite(t, path, "same\n", 0o644)
		before, _ := os.Stat(path)
		created, err := editFileIn(r, "known_hosts", own(a, 0o600), func(old []byte) ([]byte, error) {
			return []byte(string(old)), nil
		})
		after, _ := os.Stat(path)
		if err != nil || created || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
			t.Fatalf("%v, %v; rewritten", created, err)
		}
	})

	t.Run("edit error writes nothing", func(t *testing.T) {
		home, r, a := testHome(t)
		path := filepath.Join(home, "known_hosts")
		mustWrite(t, path, "old\n", 0o644)
		boom := errors.New("boom")
		if _, err := editFileIn(r, "known_hosts", own(a, 0o600), func([]byte) ([]byte, error) { return nil, boom }); !errors.Is(err, boom) {
			t.Fatalf("error %v", err)
		}
		if _, err := editFileIn(r, "new", own(a, 0o600), func([]byte) ([]byte, error) { return nil, boom }); !errors.Is(err, boom) {
			t.Fatalf("error %v", err)
		}
		if got := mustRead(t, path); got != "old\n" {
			t.Fatalf("content %q", got)
		}
		onlyFiles(t, home, "known_hosts")
	})

	t.Run("relative links followed and kept", func(t *testing.T) {
		// ~/.ssh -> dotfiles/ssh, and authorized_keys -> ../ak in it: the
		// kernel resolves .ssh before "..", so the file is dotfiles/ak,
		// not ak.
		home, r, a := testHome(t)
		mustWrite(t, filepath.Join(home, "dotfiles", "ak"), "old\n", 0o600)
		mustWrite(t, filepath.Join(home, "ak"), "decoy\n", 0o600)
		mustLink(t, "dotfiles/ssh", filepath.Join(home, ".ssh"))
		mustLink(t, "../ak", filepath.Join(home, "dotfiles", "ssh", "authorized_keys"))
		got, ok, err := readFileIn(r, ".ssh/authorized_keys")
		if err != nil || !ok || string(got) != "old\n" {
			t.Fatalf("read: %q, %v, %v", got, ok, err)
		}
		created, err := editFileIn(r, ".ssh/authorized_keys", own(a, 0o600), appendLine)
		if err != nil || created {
			t.Fatalf("%v, %v", created, err)
		}
		if got := mustRead(t, filepath.Join(home, "dotfiles", "ak")); got != "old\nnew\n" {
			t.Errorf("dotfiles/ak: %q", got)
		}
		if got := mustRead(t, filepath.Join(home, "ak")); got != "decoy\n" {
			t.Errorf("ak: %q", got)
		}
		for _, link := range []string{".ssh", "dotfiles/ssh/authorized_keys"} {
			if fi, err := os.Lstat(filepath.Join(home, link)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s is no longer a link: %v", link, err)
			}
		}
		onlyFiles(t, filepath.Join(home, "dotfiles"), "ak", "ssh")
	})

	t.Run("dangling link inside the home", func(t *testing.T) {
		home, r, a := testHome(t)
		mustLink(t, "real/known_hosts", filepath.Join(home, "known_hosts"))
		if err := os.Mkdir(filepath.Join(home, "real"), 0o755); err != nil {
			t.Fatal(err)
		}
		created, err := editFileIn(r, "known_hosts", own(a, 0o644), appendLine)
		if err != nil || !created || mustRead(t, filepath.Join(home, "real", "known_hosts")) != "new\n" {
			t.Fatalf("%v, %v", created, err)
		}
	})

	t.Run("links out of the home refused", func(t *testing.T) {
		home, r, a := testHome(t)
		outside := t.TempDir()
		target := filepath.Join(outside, "target")
		mustWrite(t, target, "root's\n", 0o600)
		mustWrite(t, filepath.Join(home, "inside"), "inside\n", 0o600)
		mustLink(t, target, filepath.Join(home, "abs"))
		mustLink(t, filepath.Join(home, "inside"), filepath.Join(home, "abs-inside"))
		mustLink(t, "../"+filepath.Base(outside)+"/target", filepath.Join(home, "escape"))
		mustLink(t, "escape", filepath.Join(home, "via"))
		mustLink(t, outside, filepath.Join(home, ".ssh"))
		for _, name := range []string{"abs", "abs-inside", "escape", "via", ".ssh/target", ".ssh/new", "../x"} {
			for _, create := range []*idMeta{nil, own(a, 0o600)} {
				_, err := editFileIn(r, name, create, appendLine)
				if err == nil || !strings.Contains(err.Error(), " leads outside "+home+": tend follows only relative links inside the home") {
					t.Errorf("%s: error %v", name, err)
				}
			}
		}
		if got := mustRead(t, target); got != "root's\n" {
			t.Errorf("target: %q", got)
		}
		if got := mustRead(t, filepath.Join(home, "inside")); got != "inside\n" {
			t.Errorf("inside: %q", got)
		}
		onlyFiles(t, outside, "target")
	})

	t.Run("fifo, directory, loop", func(t *testing.T) {
		home, r, a := testHome(t)
		if err := syscall.Mkfifo(filepath.Join(home, "fifo"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(home, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		mustLink(t, "loop-b", filepath.Join(home, "loop-a"))
		mustLink(t, "loop-a", filepath.Join(home, "loop-b"))
		for name, want := range map[string]string{
			"fifo":   home + "/fifo is not a regular file",
			"dir":    home + "/dir is not a regular file",
			"loop-a": "too many levels of symbolic links",
		} {
			promptly(t, func() {
				_, err := editFileIn(r, name, own(a, 0o600), appendLine)
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: error %v, want %q", name, err, want)
				}
			})
		}
	})
}

// onlyFiles fails the test unless dir holds exactly names: no temp file
// stayed behind.
func onlyFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != strings.Join(names, " ") {
		t.Errorf("%s holds %q, want %q", dir, got, names)
	}
}

func TestEnsureSSHDir(t *testing.T) {
	t.Run("created once, 0700, the user's", func(t *testing.T) {
		home, r, a := testHome(t)
		// A setgid home passes setgid to a new directory: ensureSSHDir
		// drops it.
		if err := os.Chmod(home, 0o2755); err != nil {
			t.Fatal(err)
		}
		created, err := ensureSSHDir(r, a)
		if err != nil || !created {
			t.Fatalf("%v, %v", created, err)
		}
		fi, err := os.Stat(filepath.Join(home, ".ssh"))
		if err != nil || !fi.IsDir() || fi.Mode()&(os.ModePerm|os.ModeSetgid) != 0o700 {
			t.Fatalf("%v, %v", fi.Mode(), err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != a.UID || int(st.Gid) != a.GID {
			t.Errorf("owner %d:%d", st.Uid, st.Gid)
		}
		if created, err := ensureSSHDir(r, a); err != nil || created {
			t.Fatalf("again: %v, %v", created, err)
		}
	})

	t.Run("marked as tend's", func(t *testing.T) {
		home, r, a := testHome(t)
		needXattr(t, home, "x")
		if _, err := ensureSSHDir(r, a); err != nil {
			t.Fatal(err)
		}
		if mine, err := createdByTend(filepath.Join(home, ".ssh")); err != nil || !mine {
			t.Fatalf("created .ssh: %v, %v", mine, err)
		}
		existing, r, a := testHome(t)
		if err := os.Mkdir(filepath.Join(existing, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureSSHDir(r, a); err != nil {
			t.Fatal(err)
		}
		if mine, err := createdByTend(filepath.Join(existing, ".ssh")); err != nil || mine {
			t.Fatalf("existing .ssh: %v, %v", mine, err)
		}
	})

	t.Run("existing left alone", func(t *testing.T) {
		home, r, a := testHome(t)
		if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o755); err != nil {
			t.Fatal(err)
		}
		if created, err := ensureSSHDir(r, a); err != nil || created {
			t.Fatalf("%v, %v", created, err)
		}
		if fi, _ := os.Stat(filepath.Join(home, ".ssh")); fi.Mode().Perm() != 0o755 {
			t.Errorf("mode %v", fi.Mode())
		}
	})

	t.Run("link to a directory inside", func(t *testing.T) {
		home, r, a := testHome(t)
		if err := os.MkdirAll(filepath.Join(home, "dotfiles", "ssh"), 0o755); err != nil {
			t.Fatal(err)
		}
		mustLink(t, "dotfiles/ssh", filepath.Join(home, ".ssh"))
		if created, err := ensureSSHDir(r, a); err != nil || created {
			t.Fatalf("%v, %v", created, err)
		}
	})

	t.Run("refused", func(t *testing.T) {
		outside := t.TempDir()
		for name, prepare := range map[string]func(home string){
			"file":     func(home string) { mustWrite(t, filepath.Join(home, ".ssh"), "", 0o644) },
			"dangling": func(home string) { mustLink(t, "missing", filepath.Join(home, ".ssh")) },
			"to file": func(home string) {
				mustWrite(t, filepath.Join(home, "f"), "", 0o644)
				mustLink(t, "f", filepath.Join(home, ".ssh"))
			},
			"outside": func(home string) { mustLink(t, outside, filepath.Join(home, ".ssh")) },
		} {
			home, r, a := testHome(t)
			prepare(home)
			want := home + "/.ssh is not a directory"
			if name == "outside" {
				want = home + "/.ssh leads outside " + home
			}
			created, err := ensureSSHDir(r, a)
			if created || err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%s: %v, error %v, want %q", name, created, err, want)
			}
		}
	})
}
