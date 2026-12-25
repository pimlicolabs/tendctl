package resources

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
		{entries: "everyone deny read", denied: true},
		{entries: "nobody allow list,search,readattr,readextattr,readsecurity"},
		{entries: "nobody allow list,file_inherit", inherit: true},
		{entries: "nobody allow add_file", change: true},
		{entries: "nobody allow delete_child,directory_inherit", change: true, inherit: true},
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
		denied, err := aclDeniesRead(int(entryAt(t, d).dir.Fd()), "d")
		must(t, err)
		if change != c.change || inherit != c.inherit || denied != c.denied {
			t.Errorf("%q: change %v, inherit %v, denied %v", c.entries, change, inherit, denied)
		}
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
