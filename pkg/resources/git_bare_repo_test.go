package resources

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestCheckBranchName(t *testing.T) {
	// git check-ref-format --branch (2.43) accepts these.
	for _, name := range []string{"main", "master", "trunk", "feature/x", "a/b/c", "ä", "@", "a@b", "@foo", "a/@", "x.lock.y", "a{b", "a}", "a-b", "a/-b", "heads/x", "refs", "a.b", "v1.0"} {
		if err := checkBranchName("default_branch", name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	// git check-ref-format --branch refuses all but the first three, which
	// git init takes and tend refuses: none is a branch a clone checks out.
	for _, name := range []string{"HEAD", "refs/heads/x", "refs/heads/main",
		"", "-x", "a..b", "a b", ".a", "a/.b", "a.lock", "a/b.lock/c", "a/", "/a", "a//b", "a.",
		"a@{b", "@{", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`, "a\tb", "a\nb", "a\x7fb", "..", "."} {
		err := checkBranchName("default_branch", name)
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
		if err := checkBranchName("default_branch", name); err != nil {
			t.Errorf("%d bytes: %v", len(name), err)
		}
	}
	for _, name := range []string{part + "a", "x/" + part + "a", strings.Repeat("ä", 126), strings.Repeat("a", 300)} {
		want := fmt.Sprintf(`default_branch %q must be a branch name of at most 250 bytes between slashes: git keeps each part of it as a file name`, name)
		if err := checkBranchName("default_branch", name); err == nil || err.Error() != want {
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
		{`{"path":"/srv/app.git","default_branch":"` + strings.Repeat("a", 300) + `"}`, `must be a branch name of at most 250 bytes between slashes`},
		{`{"path":"/srv/app.git","bare":true}`, `unknown field "bare"`},
	} {
		_, err := decodeGitBareRepo(tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.raw, err, tc.err)
		}
	}
}

func TestGitBareRepoHead(t *testing.T) {
	const id = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	for _, tc := range []struct {
		head, branch string
		set          []string
	}{
		{"refs/heads/main", "main", []string{"symbolic-ref", "HEAD", "refs/heads/main"}},
		{"refs/heads/master", "master", []string{"symbolic-ref", "HEAD", "refs/heads/master"}},
		{"refs/heads/feature/x", "feature/x", []string{"symbolic-ref", "HEAD", "refs/heads/feature/x"}},
		// HEAD naming no branch shows as is, and is put back as is.
		{"refs/tags/v1", "refs/tags/v1", []string{"symbolic-ref", "HEAD", "refs/tags/v1"}},
		{id, id, []string{"update-ref", "--no-deref", "HEAD", id}},
	} {
		if got := headBranch(tc.head); got != tc.branch {
			t.Errorf("headBranch(%q) = %q, want %q", tc.head, got, tc.branch)
		}
		if got := setHeadArgs(tc.head); !reflect.DeepEqual(got, tc.set) {
			t.Errorf("setHeadArgs(%q) = %q, want %q", tc.head, got, tc.set)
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

func TestGitBareRepoDeleteChoice(t *testing.T) {
	adopted := gitBareRepoData{Head: "refs/heads/master", Owner: "0:0"}
	for _, tc := range []struct {
		own    state.Ownership
		d      gitBareRepoData
		delete bool
	}{
		{state.Owned, gitBareRepoData{}, true},
		{state.Adopted, adopted, false},
		// Found by the apply while the plan, made without git, said create.
		{state.Owned, adopted, false},
		// An adopted record always has an owner; without one, it is still
		// adopted.
		{state.Adopted, gitBareRepoData{}, false},
	} {
		if got := deletesRepo(tc.own, tc.d); got != tc.delete {
			t.Errorf("%s %+v: deletes %v, want %v", tc.own, tc.d, got, tc.delete)
		}
	}
}
