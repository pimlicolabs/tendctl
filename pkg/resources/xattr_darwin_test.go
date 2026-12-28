package resources

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// acls are the ACL entries of what is at path, as ls prints them.
func acls(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("/bin/ls", "-lde", path).Output()
	must(t, err)
	_, entries, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return entries
}

func TestACL(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	must(t, os.WriteFile(f, nil, 0o644))
	for _, c := range []struct {
		entries                 string
		change, inherit, denied bool
	}{
		{entries: ""},
		{entries: "everyone deny delete"},
		{entries: "nobody deny read", denied: true},
		{entries: "nobody allow list,search,readattr,readextattr,readsecurity"},
		{entries: "nobody allow list,file_inherit", inherit: true},
		{entries: "nobody allow add_file", change: true},
		{entries: "nobody allow delete_child,directory_inherit", change: true, inherit: true},
		{entries: "nobody allow add_file,file_inherit,only_inherit", inherit: true},
		{entries: "nobody deny list,file_inherit,only_inherit", inherit: true},
		{entries: "nobody allow writesecurity", change: true},
		{entries: "nobody allow chown", change: true},
		{entries: "everyone deny delete;nobody allow list;nobody allow add_subdirectory", change: true},
	} {
		d := filepath.Join(dir, "d")
		must(t, os.Mkdir(d, 0o755))
		if c.entries != "" {
			for _, e := range strings.Split(c.entries, ";") {
				allow(t, d, e)
			}
		}
		at := opened(t, d)
		change, err := aclLetsChange(at)
		must(t, err)
		inherit, err := defaultACL(at)
		must(t, err)
		denied, err := aclDeniesRead(at)
		must(t, err)
		if change != c.change || inherit != c.inherit || denied != c.denied {
			t.Errorf("%q: change %v, inherit %v, denied %v", c.entries, change, inherit, denied)
		}
		// By the path, also of a link, which has none.
		must(t, os.Symlink(d, d+".link"))
		for path, want := range map[string]bool{d: c.change, d + ".link": false, d + ".none": false} {
			if got, err := aclLetsChangeAt(path, nil); err != nil || got != want {
				t.Errorf("%q: %s: change %v, %v", c.entries, path, got, err)
			}
		}
		must(t, os.Remove(d+".link"))
		// On another file, and off again.
		to, err := os.OpenFile(f, os.O_RDWR, 0)
		must(t, err)
		must(t, copyACLs(to, at))
		if got, want := strings.Count(acls(t, f), "\n"), strings.Count(acls(t, d), "\n"); got != want || (acls(t, f) == "") != (c.entries == "") {
			t.Errorf("%q: copied as %q", c.entries, acls(t, f))
		}
		must(t, dropACLs(to))
		if got := acls(t, f); got != "" {
			t.Errorf("%q: left %q", c.entries, got)
		}
		to.Close()
		must(t, dropACLs(at)) // one of them denies its removal
		must(t, os.Remove(d))
	}
}

// An edit keeps the ACL and the attributes of the file, and what macOS refuses
// to set, such as com.apple.provenance, is no error.
func TestRewriteKeepsACLAndXattrs(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	must(t, os.WriteFile(f, []byte("a"), 0o644))
	allow(t, f, "nobody allow read")
	was := acls(t, f)
	must(t, setXattrAt(f, "com.apple.quarantine", "0081;0;tend;"))
	must(t, setXattrAt(f, "user.tend-test", "kept"))
	must(t, writeFile(f, []byte("b"), myMeta(t, "0600"), nil, ""))
	_, err := editFile(f, nil, "", func(old []byte) ([]byte, error) { return append(old, 'c'), nil })
	must(t, err)
	quarantine, err := getXattrAt(f, "com.apple.quarantine")
	must(t, err)
	own, err := getXattrAt(f, "user.tend-test")
	must(t, err)
	if acls(t, f) != was || was == "" || quarantine != "0081;0;tend;" || own != "kept" || read(t, f) != "bc" {
		t.Errorf("ACL %q, was %q; quarantine %q, own %q", acls(t, f), was, quarantine, own)
	}
	if !systemXattr("com.apple.rootless", unix.EPERM) || systemXattr("user.x", unix.EPERM) || systemXattr("com.apple.x", unix.ENOSPC) {
		t.Error("systemXattr")
	}
}

// An ACL that a user set on what tend then replaces, takes over or makes in
// their directory grants them nothing, neither afterwards nor while validate
// runs; root's, and a file's own user's, stay. Unlike on Linux, no mode limits
// one.
func TestPlantedACLs(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	mkTree(t, dir, "home/theirs", "home/taken/", "roots/theirs", "roots/roots", "shared/theirs")
	const all = "everyone allow read,write,append,execute,readattr,readextattr,readsecurity,writesecurity,chown,file_inherit,directory_inherit"
	for _, p := range []string{"home", "home/theirs", "home/taken", "roots/theirs"} {
		must(t, os.Chown(filepath.Join(dir, p), walkUID, walkUID))
		allow(t, filepath.Join(dir, p), all)
	}
	allow(t, filepath.Join(dir, "roots/roots"), "everyone allow read")
	// Root's directory, whose ACL lets the user add files: theirs too.
	allow(t, filepath.Join(dir, "shared"), all+",add_file")
	c := &resource.Ctx{Log: func(string) {}}
	root := meta{Mode: "0640", Owner: "root", Group: "wheel"}
	for _, p := range []string{"home/theirs", "home/new", "roots/theirs", "shared/theirs", "shared/new"} {
		full := filepath.Join(dir, p)
		seen := filepath.Join(dir, "seen")
		must(t, os.WriteFile(seen, nil, 0o666))
		must(t, os.Chmod(seen, 0o666))
		spy := fmt.Sprintf("%[1]s /bin/sh -c 'ls -A %[2]s > %[3]s; cat %[2]s/.*tend-* >> %[3]s 2>/dev/null; true'", asWalkUID, filepath.Dir(full), seen)
		must(t, writeFile(full, []byte("secret"), root, nil, spy))
		if got := read(t, seen); !strings.Contains(got, ".tend-") || strings.Contains(got, "secret") {
			t.Errorf("%s: read %q while validate ran", p, got)
		}
		if got := asUser(t, "cat "+full); strings.Contains(got, "secret") || acls(t, full) != "" {
			t.Errorf("%s: read %q, ACL %q", p, got, acls(t, full))
		}
	}
	for _, name := range []string{"taken", "made", "deep/er"} {
		s := &DirectorySpec{Path: filepath.Join(home, name), Mode: "0750", Owner: "root", Group: "wheel"}
		must(t, mkdirParents(s.Path, s.meta()))
		_, err := convergeDir(c, s)
		must(t, err)
		in := filepath.Join(s.Path, "key")
		must(t, writeFile(in, []byte("secret"), root, nil, ""))
		if got := asUser(t, "ls "+s.Path+"; cat "+in); strings.Contains(got, "secret") || strings.Contains(got, "key\n") || acls(t, s.Path) != "" {
			t.Errorf("%s: read %q, ACL %q", name, got, acls(t, s.Path))
		}
	}
	// An archive's files, too, also below a directory of the archive's.
	app := userDir(t, filepath.Join(home, "app"))
	allow(t, app, all)
	as := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "d/key", body: "secret", mode: 0o600}, {name: "key", body: "secret", mode: 0o600}}), 0)
	as.Path, as.Owner, as.Group = app, "root", "wheel"
	_, err := archiveImpl{}.Create(archiveCtx(t), as, &archiveObserved{})
	must(t, err)
	for _, p := range []string{"key", "d/key"} {
		if got := asUser(t, "cat "+filepath.Join(app, p)); strings.Contains(got, "secret") || acls(t, filepath.Join(app, p)) != "" {
			t.Errorf("app/%s: read %q, ACL %q", p, got, acls(t, filepath.Join(app, p)))
		}
	}
	// Root's own ACL, in root's directory.
	must(t, writeFile(filepath.Join(dir, "roots/roots"), []byte("shared"), root, nil, ""))
	if got := asUser(t, "cat "+filepath.Join(dir, "roots/roots")); got != "shared" {
		t.Errorf("root's ACL is gone: %q", got)
	}
	if got := tempFiles(t, home); len(got) > 0 {
		t.Errorf("left %v", got)
	}
}

// What tend makes in a user's directory never has the ACL that it would inherit
// there, however fast the user sets and drops it: neither a file nor a directory.
func TestInheritsNoACLInARace(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	allow(t, home, "everyone allow list,search,add_file,read,write,writesecurity,chown,file_inherit,directory_inherit")
	at, err := os.Open(home)
	must(t, err)
	defer at.Close()
	planted, err := aclOf(at)
	must(t, err)
	racing(t, func() { setACL(at, nil); setACL(at, planted) })
	root := &idMeta{Mode: 0o600}
	for start, i := time.Now(), 0; time.Since(start) < 3*time.Second && !t.Failed(); i++ {
		f, d := filepath.Join(home, fmt.Sprint("f", i)), filepath.Join(home, fmt.Sprint("d", i))
		_, err := editFile(f, root, "", func([]byte) ([]byte, error) { return []byte("secret"), nil })
		must(t, err)
		made, err := entryAt(t, d).mkdir(0o700)
		must(t, err)
		made.Close()
		for _, p := range []string{f, d} {
			if got := acls(t, p); got != "" {
				t.Errorf("%s, made as number %d, has the ACL %q", p, i, got)
			}
			must(t, os.Remove(p))
		}
	}
	if got := tempFiles(t, home); len(got) > 0 {
		t.Errorf("left %v", got)
	}
}

// A user whom the ACL of their directory lets do everything with what is made in
// it has no moment to use that on what tend makes there: not to change its mode,
// and not to open a directory, which they could then list for as long as they
// hold it.
func TestMadeOutOfReach(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	allow(t, home, "everyone allow list,search,add_file,read,write,writeattr,writesecurity,chown,file_inherit,directory_inherit")
	const user = `$( = 12345; $) = "12345 12345"; $< = $> = 12345; $| = 1;
my ($home, @held) = @ARGV;
print "ready\n";
until (-e "$home/stop") {
	opendir(my $h, $home) or die; my @n = grep { !/^\.\.?$/ } readdir $h; closedir $h;
	for (@n) { chmod 0777, "$home/$_"; my $d; push @held, $d if opendir($d, "$home/$_"); }
}
for my $d (@held) { rewinddir $d; print join(" ", grep { !/^\.\.?$/ } readdir $d), "\n"; }`
	cmd := exec.Command("/usr/bin/perl", "-e", user, home)
	cmd.Dir = "/"
	var seen strings.Builder
	cmd.Stdout, cmd.Stderr = &seen, &seen
	must(t, cmd.Start())
	for start, i := time.Now(), 0; time.Since(start) < 4*time.Second && !t.Failed(); i++ {
		for _, mode := range []os.FileMode{0o700, 0o711} {
			p := filepath.Join(home, fmt.Sprintf("d%d-%o", i, mode))
			d, err := entryAt(t, p).mkdir(mode)
			must(t, err)
			fi, err := d.Stat()
			must(t, err)
			d.Close()
			if fi.Mode().Perm() != mode || statOf(fi).Uid != 0 {
				t.Errorf("%s, made with mode %o, has %v and is uid %d's", p, mode, fi.Mode(), statOf(fi).Uid)
			}
			must(t, os.WriteFile(filepath.Join(p, "secret"), nil, 0o600))
		}
		time.Sleep(time.Millisecond)
	}
	must(t, os.WriteFile(filepath.Join(home, "stop"), nil, 0o644))
	must(t, cmd.Wait())
	if got := seen.String(); !strings.HasPrefix(got, "ready\n") || strings.Contains(got, "secret") {
		t.Errorf("the user sees %q", got[:min(len(got), 200)])
	}
}

// Who can change a directory of an archive decides on the ACL of what is made in
// it, also where the archive itself is root's.
func TestArchiveInheritsNoACLBelow(t *testing.T) {
	dir := strict(t)
	app := filepath.Join(dir, "app")
	allow(t, userDir(t, filepath.Join(app, "d")), "everyone allow read,file_inherit")
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "d/key", body: "secret", mode: 0o600}}), 0)
	s.Path, s.Owner, s.Group = app, "root", "wheel"
	_, err := archiveImpl{}.Create(archiveCtx(t), s, &archiveObserved{})
	must(t, err)
	key := filepath.Join(app, "d/key")
	if got := asUser(t, "cat "+key); strings.Contains(got, "secret") || acls(t, key) != "" {
		t.Errorf("read %q, ACL %q", got, acls(t, key))
	}
}
