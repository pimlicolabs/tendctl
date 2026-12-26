package resources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// A file that a user made has what they chose, also where the lifecycle
// ignores it and an update for the rest gives the file to root.
func TestKeepOfAUsersFile(t *testing.T) {
	dir := strict(t)
	home := userDir(t, filepath.Join(dir, "home"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("wanted")) }))
	defer srv.Close()
	c := &resource.Ctx{Context: context.Background(), Log: func(string) {}}
	root := meta{Mode: "0600", Owner: "root", Group: groupName(0)}
	sum := sha256Hex([]byte("wanted"))
	user := userName(walkUID)
	// update converges p for root, whose current state has mode and, with
	// content, content as wanted.
	updates := map[string]func(p string, mode, content bool) error{
		"file": func(p string, mode, content bool) error {
			s := &FileSpec{Path: p, Content: "wanted", Mode: root.Mode, Owner: root.Owner, Group: root.Group, Validate: "grep -q wanted %s"}
			cur, _, err := fileImpl{}.Read(c, s)
			if err != nil {
				return err
			}
			if mode {
				cur.Mode = s.Mode
			}
			if content {
				cur.SHA256 = sum
			}
			return fileImpl{}.Update(c, s, cur, placed{})
		},
		"download": func(p string, mode, content bool) error {
			s := &DownloadSpec{Path: p, URL: srv.URL, SHA256: sum, Mode: root.Mode, Owner: root.Owner, Group: root.Group}
			cur, _, err := downloadImpl{}.Read(c, s)
			if err != nil {
				return err
			}
			if mode {
				cur.Mode = s.Mode
			}
			if content {
				cur.SHA256 = sum
			}
			return downloadImpl{}.Update(c, s, cur, placed{})
		},
	}
	for typ, update := range updates {
		for _, tc := range []struct {
			name          string
			dir           string
			has           string
			perm          os.FileMode
			mode, content bool
			raced         bool   // not ignored: changed since it was read
			want          string // the content and mode after, or
			err           string // the error
		}{
			{name: "nothing ignored", dir: home, has: "theirs", perm: 0o666, want: "wanted 0600"},
			{name: "changed since", dir: dir, has: "theirs", perm: 0o666, mode: true, content: true, raced: true, want: "wanted 0600"},
			{name: "changed since, in a home", dir: home, has: "theirs", perm: 0o666, mode: true, content: true, raced: true, want: "wanted 0600"},
			{name: "equal", dir: home, has: "wanted", perm: 0o600, mode: true, content: true, want: "wanted 0600"},
			{name: "mode in a home", dir: home, has: "theirs", perm: 0o644, mode: true, err: " by hand"},
			{name: "content in a home", dir: home, has: "theirs", perm: 0o600, content: true, err: " by hand"},
			{name: "mode", dir: dir, has: "theirs", perm: 0o644, mode: true, want: "wanted 0644"},
			{name: "setuid", dir: dir, has: "theirs", perm: 0o777 | os.ModeSetuid | os.ModeSetgid, mode: true, want: "wanted 0777"},
			{name: "content", dir: dir, has: "theirs", perm: 0o644, content: true, want: "theirs 0600"},
			{name: "both", dir: dir, has: "theirs", perm: 0o604, mode: true, content: true, want: "theirs 0604"},
		} {
			p := filepath.Join(tc.dir, "f")
			write(t, p, tc.has, 0o600)
			must(t, os.Chown(p, walkUID, walkUID))
			must(t, os.Chmod(p, tc.perm))
			before, err := os.Stat(p)
			must(t, err)
			c.Ignored = map[string]any{}
			if tc.mode && !tc.raced {
				c.Ignored["mode"] = root.Mode
			}
			if tc.content && !tc.raced {
				c.Ignored["sha256"] = sum
			}
			err = update(p, tc.mode, tc.content)
			after, serr := os.Stat(p)
			must(t, serr)
			if tc.err != "" {
				if err == nil || !strings.HasSuffix(err.Error(), tc.err) || !strings.Contains(err.Error(), user) {
					t.Errorf("%s, %s: %v", typ, tc.name, err)
				}
				if !os.SameFile(before, after) || statOf(after).Uid != walkUID || read(t, p) != tc.has {
					t.Errorf("%s, %s: changed", typ, tc.name)
				}
			} else {
				if err != nil {
					t.Errorf("%s, %s: %v", typ, tc.name, err)
				}
				if got := read(t, p) + " " + modeString(after.Mode()); got != tc.want || statOf(after).Uid != 0 || os.SameFile(before, after) {
					t.Errorf("%s, %s: %s, uid %d, same file %v; want %s", typ, tc.name, got, statOf(after).Uid, os.SameFile(before, after), tc.want)
				}
			}
			must(t, os.Remove(p))
		}
	}
}

// An entry of an archive that was edited keeps its content through a change
// of owner, but gives the user who had it nothing: no setuid program, and no
// file of root's that they linked there.
func TestArchiveKeepsAUsersEdit(t *testing.T) {
	dir := strict(t)
	c := archiveCtx(t)
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "conf", mode: 0o644, body: "archive"}, // as long as the edit
		{name: "opened", mode: 0o755, body: "opened"},
		{name: "tool", mode: 0o4755, body: "tool"},
	}), 0)
	s.Owner, s.Group = "daemon", "daemon"
	d, err := createArchive(c, s)
	must(t, err)
	uid, gid, err := lookupIDs("daemon", "daemon")
	must(t, err)
	p := func(rel string) string { return filepath.Join(s.Path, rel) }
	edit := func(rel string, mode os.FileMode) {
		t.Helper()
		write(t, p(rel), "by hand", 0o600)
		must(t, os.Chown(p(rel), uid, gid))
		must(t, os.Chmod(p(rel), mode))
	}
	edit("conf", 0o644)
	edit("tool", 0o755|os.ModeSetuid)
	must(t, os.Chmod(p("opened"), 0o777|os.ModeSetuid))
	toRoot := *s
	toRoot.Owner, toRoot.Group = "root", groupName(0)
	c.Ignored = map[string]any{"changed": nil}
	update := func() error {
		return archiveImpl{}.Update(c, &toRoot, archiveObserved{SHA256: s.SHA256, Owner: "daemon", Group: "daemon"}, d)
	}

	// A file that only root may read, linked in place of an entry.
	secret := filepath.Join(dir, "secret")
	write(t, secret, "secret", 0o600)
	must(t, os.Chown(secret, walkUID, walkUID))
	must(t, os.Rename(p("conf"), filepath.Join(dir, "conf")))
	must(t, os.Link(secret, p("conf")))
	other := *s
	other.Owner, other.Group = "nobody", groupName(0)
	// Its owner is not the archive's: left as it is.
	must(t, archiveImpl{}.Update(c, &other, archiveObserved{SHA256: s.SHA256, Owner: "daemon", Group: "daemon"}, d))
	if fi, err := os.Stat(secret); err != nil || statOf(fi).Uid != walkUID || fi.Mode() != 0o600 {
		t.Fatalf("secret: %+v, %v", fi, err)
	}
	must(t, archiveImpl{}.Update(c, s, archiveObserved{SHA256: s.SHA256, Owner: "nobody", Group: groupName(0)}, d))
	must(t, os.Rename(filepath.Join(dir, "conf"), p("conf")))
	if fi, err := os.Stat(p("tool")); err != nil || int(statOf(fi).Uid) != uid || fi.Mode() != 0o755 {
		t.Fatalf("tool: %+v, %v", fi, err)
	}
	must(t, os.Chmod(p("tool"), 0o755|os.ModeSetuid))
	must(t, os.Chmod(p("opened"), 0o777|os.ModeSetuid))

	must(t, update())
	for rel, want := range map[string]string{"conf": "by hand 0644", "tool": "by hand 0755", "opened": "opened 0777"} {
		fi, err := os.Stat(p(rel))
		must(t, err)
		if got := read(t, p(rel)) + " " + modeString(fi.Mode()); got != want || statOf(fi).Uid != 0 {
			t.Errorf("%s: %s, uid %d; want %s of root's", rel, got, statOf(fi).Uid, want)
		}
	}
	o, _, err := archiveImpl{}.Read(c, &toRoot)
	must(t, err)
	if got := strings.Join(o.Changed, "; "); got != "conf: content; opened: mode; tool: mode, content" {
		t.Errorf("changed: %s", got)
	}
}

// An ignored attribute that does not identify a download's content, as its URL
// where a hash does, keeps no content its user put there since the update read
// it.
func TestDownloadKeepsOnlyIgnoredContent(t *testing.T) {
	dir := strict(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("wanted")) }))
	defer srv.Close()
	for _, tc := range []struct {
		sum, ignored, want string
	}{
		{sha256Hex([]byte("wanted")), "url", "wanted"},
		{sha256Hex([]byte("wanted")), "sha256", "theirs"},
		{"", "sha256", "wanted"},
		{"", "url", "theirs"},
	} {
		p := filepath.Join(dir, "f")
		write(t, p, "theirs", 0o600)
		must(t, os.Chown(p, walkUID, walkUID))
		c := &resource.Ctx{Context: context.Background(), Log: func(string) {}, Ignored: map[string]any{tc.ignored: nil}}
		s := &DownloadSpec{Path: p, URL: srv.URL, SHA256: tc.sum, Mode: "0600", Owner: "root", Group: groupName(0)}
		cur, err := downloadImpl{}.Desired(c, s)
		must(t, err)
		must(t, downloadImpl{}.Update(c, s, cur, placed{}))
		if got := read(t, p); got != tc.want {
			t.Errorf("sha256 %q, %s ignored: %q, want %q", tc.sum, tc.ignored, got, tc.want)
		}
		must(t, os.Remove(p))
	}
}

// What the owner of an archive's entries or of a directory does to them while
// tend takes them away is no change by hand to keep: nothing is ignored.
func TestUpdateKeepsNothingChangedSinceItRead(t *testing.T) {
	dir := strict(t)
	c := archiveCtx(t)
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "deleted", mode: 0o644, body: "deleted"},
		{name: "opened", mode: 0o755, body: "opened"},
		{name: "tool", mode: 0o755, body: "tool"},
	}), 0)
	s.Owner, s.Group = "daemon", "daemon"
	d, err := createArchive(c, s)
	must(t, err)
	toRoot := *s
	toRoot.Owner, toRoot.Group = "root", groupName(0)
	cur, _, err := archiveImpl{}.Read(c, &toRoot)
	must(t, err)
	must(t, os.Remove(filepath.Join(s.Path, "deleted")))
	must(t, os.Chmod(filepath.Join(s.Path, "opened"), 0o777))
	must(t, os.WriteFile(filepath.Join(s.Path, "tool"), []byte("theirs"), 0))
	must(t, archiveImpl{}.Update(c, &toRoot, cur, d))
	archiveConverged(t, c, &toRoot)

	ds := &DirectorySpec{Path: filepath.Join(dir, "d"), Mode: "0755", Owner: "daemon", Group: "daemon"}
	at, err := dirImpl{}.Create(c, ds, nil)
	must(t, err)
	ds.Owner, ds.Group = "root", groupName(0)
	dcur, _, err := dirImpl{}.Read(c, ds)
	must(t, err)
	must(t, os.Chmod(ds.Path, 0o777))
	must(t, dirImpl{}.Update(c, ds, dcur, at))
	converged(t, Directory, c, ds)
}

// A failure puts back an edited entry that was to get another owner, and one
// that is a hard link where its owner did not make it is not given away.
func TestArchiveEditedEntryPutBack(t *testing.T) {
	dir := strict(t)
	c := archiveCtx(t)
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "sub/a", mode: 0o644, body: "a"},
		{name: "sub/b", mode: 0o644, body: "b"},
	}), 0)
	d, err := createArchive(c, s)
	must(t, err)
	a := filepath.Join(s.Path, "sub/a")
	must(t, os.WriteFile(a, []byte("by hand"), 0o644))
	to := *s
	to.Owner, to.Group = "daemon", "daemon"
	cur := archiveObserved{SHA256: s.SHA256, Owner: s.Owner, Group: s.Group}
	c.Ignored = map[string]any{"changed": nil}
	placeHook = func(rel string) error {
		if rel == "sub/b" {
			return errors.New("injected failure")
		}
		return nil
	}
	defer func() { placeHook = nil }()
	if err := (archiveImpl{}).Update(c, &to, cur, d); err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("err = %v", err)
	}
	if fi, err := os.Stat(a); err != nil || statOf(fi).Uid != 0 || read(t, a) != "by hand" {
		t.Fatalf("%+v, %v", fi, err)
	}
	placeHook = nil

	must(t, os.Chown(filepath.Dir(a), walkUID, walkUID))
	must(t, os.Link(a, filepath.Join(dir, "other")))
	if err := (archiveImpl{}).Update(c, &to, cur, d); err == nil || !strings.Contains(err.Error(), "it has 2 hard links") {
		t.Fatalf("err = %v", err)
	}
	var st syscall.Stat_t
	must(t, syscall.Stat(a, &st))
	if st.Uid != 0 {
		t.Fatalf("given to %d", st.Uid)
	}
}
