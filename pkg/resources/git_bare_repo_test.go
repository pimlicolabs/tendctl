package resources

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestCheckRefName(t *testing.T) {
	// git check-ref-format --branch (2.43) accepts these.
	for _, name := range []string{"main", "master", "trunk", "feature/x", "a/b/c", "ä", "@", "a@b", "@foo", "a/@", "x.lock.y", "a{b", "a}", "a-b", "a/-b", "heads/x", "refs", "a.b", "v1.0"} {
		if err := checkRefName("default_branch", name, branchName); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	// git check-ref-format --branch refuses all but the first three, which
	// git init takes and tend refuses: none is a branch a clone checks out.
	for _, name := range []string{"HEAD", "refs/heads/x", "refs/heads/main",
		"", "-x", "a..b", "a b", ".a", "a/.b", "a.lock", "a/b.lock/c", "a/", "/a", "a//b", "a.",
		"a@{b", "@{", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`, "a\tb", "a\nb", "a\x7fb", "..", "."} {
		err := checkRefName("default_branch", name, branchName)
		if err == nil {
			t.Errorf("%q accepted", name)
			continue
		}
		if want := fmt.Sprintf(`default_branch %q must be a branch name, such as "main"`, name); err.Error() != want {
			t.Errorf("%q: %v, want %s", name, err, want)
		}
	}
	// Each part between slashes is a file name, which git writes with
	// ".lock" added first: 250 bytes fit in NAME_MAX (255), 251 do not. A
	// longer one HEAD names, git cannot read.
	part := strings.Repeat("a", 250)
	for _, name := range []string{part, part + "/" + part, strings.Repeat("ä", 125)} {
		if err := checkRefName("default_branch", name, branchName); err != nil {
			t.Errorf("%d bytes: %v", len(name), err)
		}
	}
	for _, name := range []string{part + "a", "x/" + part + "a", strings.Repeat("ä", 126), strings.Repeat("a", 300)} {
		want := fmt.Sprintf(`default_branch %q must be a branch name, such as "main", of at most 250 bytes between slashes: git keeps each part of it as a file name`, name)
		if err := checkRefName("default_branch", name, branchName); err == nil || err.Error() != want {
			t.Errorf("%d bytes: %v", len(name), err)
		}
	}
}

func decodeGitBareRepo(raw string) (*GitBareRepoSpec, error) {
	spec, err := GitBareRepo.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*GitBareRepoSpec), nil
}

func TestGitBareRepoNormalize(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want GitBareRepoSpec
	}{
		{`{"path":"/srv/git/app.git"}`, GitBareRepoSpec{Path: "/srv/git/app.git", User: "root", DefaultBranch: "main"}},
		{`{"path":"/srv/git/app.git","user":"","default_branch":""}`, GitBareRepoSpec{Path: "/srv/git/app.git", User: "root", DefaultBranch: "main"}},
		{`{"path":"/home/git/my repo; whoami.git","user":"git","default_branch":"trunk"}`, GitBareRepoSpec{Path: "/home/git/my repo; whoami.git", User: "git", DefaultBranch: "trunk"}},
		{`{"path":"/srv/app","user":"deploy.bot","default_branch":"release/1.x"}`, GitBareRepoSpec{Path: "/srv/app", User: "deploy.bot", DefaultBranch: "release/1.x"}},
	} {
		s, err := decodeGitBareRepo(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if *s != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.raw, *s, tc.want)
		}
		if id := GitBareRepo.ID(s); id != tc.want.Path {
			t.Errorf("%s: ID %q", tc.raw, id)
		}
	}
	for _, tc := range []struct{ raw, err string }{
		{`{}`, `path "" must be absolute`},
		{`{"path":"srv/app.git"}`, `path "srv/app.git" must be absolute`},
		{`{"path":"/srv/git/../app.git"}`, `path "/srv/git/../app.git" is not clean; write "/srv/app.git"`},
		{`{"path":"/srv/app.git/"}`, `is not clean`},
		{`{"path":"/srv/app.git","user":"a:b"}`, `user "a:b" must be a user or group name`},
		{`{"path":"/srv/app.git","user":"-x"}`, `user "-x" must be a user or group name`},
		{`{"path":"/srv/app.git","user":"123"}`, `user "123" must be a user or group name`},
		{`{"path":"/srv/app.git","user":"x; reboot"}`, `user "x; reboot" must be a user or group name`},
		{`{"path":"/srv/app.git","default_branch":"HEAD"}`, `default_branch "HEAD" must be a branch name, such as "main"`},
		{`{"path":"/srv/app.git","default_branch":"refs/heads/main"}`, `default_branch "refs/heads/main" must be a branch name, such as "main"`},
		{`{"path":"/srv/app.git","default_branch":"a b"}`, `default_branch "a b" must be a branch name`},
		{`{"path":"/srv/app.git","default_branch":"` + strings.Repeat("a", 300) + `"}`, `must be a branch name, such as "main", of at most 250 bytes between slashes`},
		{`{"path":"/srv/app.git","bare":true}`, `unknown field "bare"`},
	} {
		_, err := decodeGitBareRepo(tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.raw, err, tc.err)
		}
	}
}

func TestGitBareRepoDesired(t *testing.T) {
	s, err := decodeGitBareRepo(`{"path":"/srv/app.git","user":"git","default_branch":"trunk"}`)
	if err != nil {
		t.Fatal(err)
	}
	o, err := gitBareRepoImpl{}.Desired(nil, s)
	if err != nil || !reflect.DeepEqual(o, gitBareRepoObserved{DefaultBranch: "trunk", Owners: []string{"git"}}) {
		t.Fatalf("%+v, %v", o, err)
	}
}

// TestRemoveRepo: removal deletes the repository, but what a resource
// staying in the config manages in it, and follows no link.
func TestRemoveRepo(t *testing.T) {
	outside := t.TempDir()
	kept := filepath.Join(outside, "f")
	path := filepath.Join(t.TempDir(), "app")
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(kept)
	hook, old := filepath.Join(path, "hooks/post-receive"), filepath.Join(path, "hooks/update")
	c := &resource.Ctx{Managed: map[string]bool{path: true, hook: true, old: true}, Leaving: map[string]bool{path: true, old: true}}
	for _, tc := range []struct {
		c    *resource.Ctx
		want []string // what is left of path
	}{
		{c, []string{hook}},
		{&resource.Ctx{}, nil},
		{c, nil}, // gone already
	} {
		if tc.c == c && tc.want != nil {
			write(hook)
			write(old)
			write(filepath.Join(path, "HEAD"))
			if err := os.Symlink(outside, filepath.Join(path, "objects")); err != nil {
				t.Fatal(err)
			}
		}
		if err := removeRepo(tc.c, path, placed{}); err != nil {
			t.Fatal(err)
		}
		var left []string
		filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				left = append(left, p)
			}
			return nil
		})
		if !reflect.DeepEqual(left, tc.want) {
			t.Errorf("left %q, want %q", left, tc.want)
		}
		if tc.want == nil {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Errorf("%s: %v", path, err)
			}
		}
	}
	// A link in the checkout's place: it stays, and what it names.
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if err := removeRepo(&resource.Ctx{Log: func(string) {}}, path, placed{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("%s: %v", path, err)
	}
	if _, err := os.Lstat(kept); err != nil {
		t.Errorf("removal followed a link: %v", err)
	}
}

// A directory resource that stays in the config at the repository's path
// keeps the directory: only what is in it goes.
func TestRemoveRepoKeepsADirectoryResource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeRepo(&resource.Ctx{Managed: map[string]bool{path: true}, Log: func(string) {}}, path, placed{}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
		t.Errorf("left %v, %v", entries, err)
	}
}

// TestGitBareRepoReadWithoutGit: a directory is there, to be adopted, also
// while git is missing.
func TestGitBareRepoReadWithoutGit(t *testing.T) {
	bin := t.TempDir()
	if getent, err := exec.LookPath("getent"); err != nil {
		t.Skip("needs getent")
	} else if err := os.Symlink(getent, filepath.Join(bin, "getent")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	c := &resource.Ctx{Context: t.Context()}
	path := filepath.Join(t.TempDir(), "app.git")
	s := &GitBareRepoSpec{Path: path, User: "root", DefaultBranch: "main"}
	if _, exists, err := (gitBareRepoImpl{}).Read(c, s); exists || err != nil {
		t.Fatalf("nothing there: %v, %v", exists, err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	o, exists, err := gitBareRepoImpl{}.Read(c, s)
	if err != nil || !exists || o.DefaultBranch != gitUnknown || len(o.Owners) != 1 {
		t.Fatalf("%+v, %v, %v", o, exists, err)
	}
	if _, err := (gitBareRepoImpl{}).Create(c, s, &o); err == nil || !strings.Contains(err.Error(), "git is not installed") {
		t.Fatalf("create: %v", err)
	}
}
