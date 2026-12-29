package resources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// gitHome gives git a home of its own, without the host's configuration.
func gitHome(t *testing.T, config string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gitconfig"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("LC_ALL", "C")
}

// Every user of the host can read the arguments of a process: no value is in
// them, and git reads each back as it was given.
func TestSetGitConfigArguments(t *testing.T) {
	gitHome(t, "[user]\n\tname = Orig\n[http]\n\textraHeader = old\n")
	bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	for _, name := range []string{"git", "sed"} {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Skip(err)
		}
		script := "#!/bin/sh\nprintf '%s\\n' \"" + name + " $*\" >> " + ran + "\nexec " + real + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &resource.Ctx{Context: context.Background()}
	values := []string{"", "Authorization: hunter2", ` hunter2 "q" \ \n & / # ; $HOME 'x' `, "hunter2\n\tline", "hunter2\u00e9 tend-"}
	if err := setGitConfig(c, "", "http.extraHeader", values); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(ran)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(args); strings.Contains(text, "hunter2") || !strings.Contains(text, "git config") || !strings.Contains(text, "sed ") {
		t.Errorf("ran:\n%s", text)
	}
	got, err := gitAs(c, "", "config", "--global", "--null", "--get-all", "http.extraHeader")
	if want := strings.Join(values, "\x00") + "\x00"; err != nil || got != want {
		t.Errorf("got %q, want %q: %v", got, want, err)
	}
	if got, err := gitAs(c, "", "config", "--global", "user.name"); err != nil || got != "Orig\n" {
		t.Errorf("user.name: %q, %v", got, err)
	}
	if err := setGitConfig(c, "", "http.extraHeader", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := gitAs(c, "", "config", "--global", "--list"); err != nil || got != "user.name=Orig\n" {
		t.Errorf("unset: %q, %v", got, err)
	}
}

// checkoutPath is a directory that passes for a checkout, so Desired asks the
// remote.
func checkoutPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestGitRepoDesiredError: when git cannot ask the remote, the plan's error
// has git's reason, and no credentials that only the host's git config holds.
func TestGitRepoDesiredError(t *testing.T) {
	locked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", "Basic")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer locked.Close()
	host := strings.TrimPrefix(locked.URL, "http://")
	missing := filepath.Join(t.TempDir(), "missing.git")
	empty := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", empty).CombinedOutput(); err != nil {
		t.Skipf("%v: %s", err, out)
	}
	for _, tc := range []struct {
		name, config, url string
		want              []string
	}{
		{name: "no repository", url: missing, want: []string{"'" + missing + "' does not appear to be a git repository"}},
		{name: "no credentials", url: locked.URL + "/app.git", want: []string{"could not read Username for 'http://" + host + "'"}},
		{name: "a token of the git config", url: "https://git.test/app.git",
			config: "[url \"http://s3cret@" + host + "/\"]\n\tinsteadOf = https://git.test/\n",
			want:   []string{"could not read Password for 'http://****@" + host + "'"}},
		{name: "no branch", url: empty, want: []string{"no branch main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitHome(t, tc.config)
			s := &GitRepoSpec{URL: tc.url, Path: checkoutPath(t), Branch: "main"}
			_, err := gitRepoImpl{}.Desired(&resource.Ctx{Context: context.Background()}, s)
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range append(tc.want, "find the latest commit of main on "+tc.url+": ") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q, want %q in it", err, want)
				}
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the token is in the error: %s", err)
			}
		})
	}
}

// TestGitRepoDesiredSecret: a secret that only the host's git config or files
// hold is not in the plan's error, whatever git or a command it runs prints.
func TestGitRepoDesiredSecret(t *testing.T) {
	locked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", "Basic")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer locked.Close()
	broken := httptest.NewServer(http.NotFoundHandler())
	defer broken.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(locked.URL, "http://")
	// instead makes git use base for the repository's server.
	instead := func(base string) string { return "[url \"" + base + "\"]\n\tinsteadOf = https://git.test/\n" }
	const more = "run git by hand on the host"
	for _, tc := range []struct{ name, config, url, want string }{
		{"a helper prints the token alone", "[credential]\n\thelper = !cat " + token + " #\n", locked.URL + "/app.git", more},
		{"a helper with a syntax error", "[credential]\n\thelper = \"!f() { echo password=s3cret }; f\"\n", locked.URL + "/app.git", more},
		{"a helper with a missing command", "[credential]\n\thelper = \"!f() { echo password=s3cret; nosuchcmd; }; f\"\n", locked.URL + "/app.git", more},
		{"a helper with an old token", "[credential]\n\thelper = \"!f() { echo username=x; echo password=s3cret; }; f\"\n", locked.URL + "/app.git", "fatal: Authentication failed for '" + locked.URL + "/app.git/'"},
		{"a missing ssh command", "[core]\n\tsshCommand = nosshpass -p s3cret ssh\n", "git@git.test:app.git", more},
		{"a slash in the password", instead("http://bot:ab/s3cret@" + host + "/"), "https://git.test/app.git", "http://****@" + host},
		{"a quote in the password", instead("http://bot:ab's3cret@" + host + "/"), "https://git.test/app.git", "fatal: "},
		{"a hash in the password", instead("http://bot:ab#s3cret@" + host + "/"), "https://git.test/app.git", "fatal: "},
		{"a token as the user", instead("http://s3cret:@" + host + "/"), "https://git.test/app.git", "fatal: "},
		{"credentials refused", "[transfer]\n\tcredentialsInUrl = die\n" + instead("http://s3cret:x-oauth-basic@"+host+"/"), "https://git.test/app.git", "fatal: "},
		{"a query", instead(broken.URL + "/app.git?private_token=s3cret&x="), "https://git.test/app.git", "/app.git?****"},
		{"a proxy", "[http]\n\tproxy = http://bot:ab/s3cret@127.0.0.1:1\n", "http://git.test/app.git", "fatal: "},
		{"a slash in a proxy's password", "[http]\n\tproxy = http://bot:s3cret/x@127.0.0.1:1\n", "http://git.test/app.git", "fatal: "},
		{"a hash in a proxy's password", "[http]\n\tproxy = bot:s3cret#x@127.0.0.1:1\n", "http://git.test/app.git", "fatal: "},
		{"a slash in an ssh password", instead("ssh://bot:s3cret/x@git.invalid/"), "https://git.test/app.git", "ssh: Could not resolve hostname "},
		{"a git URL", instead("git://bot:s3cret@127.0.0.1:1/"), "https://git.test/app.git", "fatal: unable to look up "},
		{"no scheme", instead("bot/s3cret@git.invalid/"), "https://git.test/app.git", "fatal: "},
		{"an ssh URL", instead("ssh://bot:s3cret@127.0.0.1:1/"), "https://git.test/app.git", "ssh: "},
		{"the resource's URL", "", "http://s3cret:x-oauth-basic@" + host + "/app.git", "on http://****@" + host + "/app.git: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitHome(t, tc.config)
			s := &GitRepoSpec{URL: tc.url, Path: checkoutPath(t), Branch: "main"}
			_, err := gitRepoImpl{}.Desired(&resource.Ctx{Context: context.Background()}, s)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q in it", err, tc.want)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the secret is in the error: %s", err)
			}
		})
	}
}

// TestGitError: what a failed git printed is shown when it is a message of
// git's, of the remote's or of ssh's; for anything else tend says how to see it.
func TestGitError(t *testing.T) {
	const more = "\ngit printed more, which can hold secrets and is not shown: run git by hand on the host to see it"
	for _, tc := range []struct{ printed, want string }{
		{"", ""},
		{"fatal: not a git repository", "\nfatal: not a git repository"},
		{"warning: redirecting to https://h/\nremote: Repository not found.\nfatal: repository 'https://h/r/' not found", "\nremote: Repository not found.\nfatal: repository 'https://h/r/' not found" + more},
		{"git@h: Permission denied (publickey).\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.",
			"\ngit@h: Permission denied (publickey).\nfatal: Could not read from remote repository.\nPlease make sure you have the correct access rights\nand the repository exists."},
		{"bot:s3cret@h: Permission denied (publickey).", more},
		{"error: Your local changes to the following files would be overwritten by checkout:\n\ta.txt\n\tb.txt\nPlease commit your changes or stash them before you switch branches.\nAborting",
			"\nerror: Your local changes to the following files would be overwritten by checkout:\n\ta.txt\n\tb.txt\nPlease commit your changes or stash them before you switch branches.\nAborting"},
		{"\ts3cret", more},
		{"xcrun: error: missing DEVELOPER_DIR path: /Library/Developer/CommandLineTools", "\nxcrun: error: missing DEVELOPER_DIR path: /Library/Developer/CommandLineTools"},
		{"error: The following untracked working tree files would be overwritten by checkout:\n\tnode_modules/@types/a.d.ts\nAborting",
			"\nerror: The following untracked working tree files would be overwritten by checkout:\n\tnode_modules/@types/a.d.ts\nAborting"},
		{"Host key for [h]:22 has changed and you have requested strict checking.\nReceived disconnect from 192.0.2.1 port 22:2: Too many authentication failures\nUnable to negotiate with 192.0.2.1 port 22: no matching host key type found.",
			"\nHost key for [h]:22 has changed and you have requested strict checking.\nReceived disconnect from 192.0.2.1 port 22:2: Too many authentication failures\nUnable to negotiate with 192.0.2.1 port 22: no matching host key type found."},
	} {
		text := "git: exit status 128"
		if got := (gitError{errors.New(text + "\n" + tc.printed)}).Error(); got != text+tc.want {
			t.Errorf("%q\nis shown as %q\nwant %q", tc.printed, got, text+tc.want)
		}
	}
}

func TestRedactGitURLs(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://tok@h/r.git", "https://****@h/r.git"},
		{"'http://tok:x-oauth-basic@h/r.git'", "'http://****@h/r.git'"},
		{"http://u:a/b@c'd@h/r.git", "http://****@h/r.git"},
		{"ssh://git:pw@h/r", "ssh://****@h/r"},
		{"https://h/r.git?token=x&y='", "https://h/r.git?****"},
		{"'bot:pw/x@h/r'", "'****@h/r'"},
		{"Unsupported proxy syntax in 'bot:p'w': Port number was not a decimal number", "Unsupported proxy syntax in ****: Port number was not a decimal number"},
		{"ssh: Could not resolve hostname bot:pw: Name or service not known", "ssh: Could not resolve hostname **** Name or service not known"},
		{"fatal: unable to look up bot (port pw) (Servname not supported)", "fatal: unable to look up **** (Servname not supported)"},
		// No secret: as it is.
		{"ssh: Could not resolve hostname h: Name or service not known", "ssh: Could not resolve hostname h: Name or service not known"},
		{"git@h: Permission denied (publickey).", "git@h: Permission denied (publickey)."},
		{"'/srv/a@b/r.git'", "'/srv/a@b/r.git'"},
		{"ssh://git@h/r", "ssh://git@h/r"},
		{"git@github.com:o/r.git", "git@github.com:o/r.git"},
		{"https://github.com/o/r", "https://github.com/o/r"},
	} {
		if got := redactGitURLs(tc.in); got != tc.want {
			t.Errorf("redactGitURLs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestGitRepoDesiredOtherRef: a ref whose name ends in the branch's is not the
// branch.
func TestGitRepoDesiredOtherRef(t *testing.T) {
	gitHome(t, "[user]\n\tname = tend\n\temail = tend@tend.test\n")
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("update-ref", "refs/backup/refs/heads/main", "HEAD")
	git("update-ref", "refs/backup/refs/heads/gone", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "two")

	s := &GitRepoSpec{URL: dir, Path: checkoutPath(t), Branch: "main"}
	o, err := gitRepoImpl{}.Desired(&resource.Ctx{Context: context.Background()}, s)
	if want := git("rev-parse", "HEAD"); err != nil || o.Commit != want {
		t.Errorf("commit %q, %v; want %s", o.Commit, err, want)
	}
	s.Branch = "gone"
	if o, err := (gitRepoImpl{}).Desired(&resource.Ctx{Context: context.Background()}, s); err == nil || !strings.Contains(err.Error(), "no branch gone") {
		t.Errorf("a branch that only a backup has: commit %q, %v", o.Commit, err)
	}
}

// TestGitRepoDesiredRedirected: git's warning that the remote redirects it is
// not taken for the commit.
func TestGitRepoDesiredRedirected(t *testing.T) {
	gitHome(t, "[user]\n\tname = tend\n\temail = tend@tend.test\n")
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("update-server-info")
	mux := http.NewServeMux()
	mux.Handle("/new/", http.StripPrefix("/new/", http.FileServer(http.Dir(filepath.Join(dir, ".git")))))
	mux.HandleFunc("/old/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new/"+strings.TrimPrefix(r.URL.String(), "/old/"), http.StatusMovedPermanently)
	})
	moved := httptest.NewServer(mux)
	defer moved.Close()

	s := &GitRepoSpec{URL: moved.URL + "/old", Path: checkoutPath(t), Branch: "main"}
	o, err := gitRepoImpl{}.Desired(&resource.Ctx{Context: context.Background()}, s)
	if want := git("rev-parse", "HEAD"); err != nil || o.Commit != want {
		t.Fatalf("commit %q, %v; want %s", o.Commit, err, want)
	}
}

func TestGitRepoNormalize(t *testing.T) {
	sha := strings.Repeat("a1", 20)
	for _, tc := range []struct{ attrs, branch, err string }{
		{"", "main", ""},
		{`, "branch": "dev"`, "dev", ""},
		{`, "tag": "v1.0"`, "", ""},
		{`, "tag": "release/v1.0", "branch": ""`, "", ""},
		{`, "commit": "` + sha + `"`, "", ""},
		{`, "commit": "` + strings.Repeat("a1", 32) + `"`, "", ""},
		{`, "tag": "v1.0", "branch": "main"`, "", "set only one of branch, tag and commit"},
		{`, "commit": "` + sha + `", "branch": "main"`, "", "set only one of branch, tag and commit"},
		{`, "commit": "` + sha + `", "tag": "v1.0"`, "", "set only one of branch, tag and commit"},
		{`, "commit": "a1a1a1a"`, "", `commit "a1a1a1a" must be a commit's full ID`},
		{`, "commit": "` + strings.ToUpper(sha) + `"`, "", "must be a commit's full ID"},
		{`, "tag": "refs/tags/v1"`, "", `tag "refs/tags/v1" must be a tag name, such as "v1.2.0"`},
		{`, "tag": "*"`, "", `tag "*" must be a tag name`},
	} {
		spec, err := GitRepo.Decode([]byte(`{"url": "u", "path": "/srv/app", "user": ""` + tc.attrs + `}`))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q in it", tc.attrs, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.attrs, err)
		} else if got := spec.(*GitRepoSpec).Branch; got != tc.branch {
			t.Errorf("%s: branch %q, want %q", tc.attrs, got, tc.branch)
		}
	}
}

// gitRemote is a repository to clone, with these commits:
//
//	one -- two  main
//	  \ v1 (annotated)
//	hidden, which no branch or tag holds
type gitRemote struct {
	t                *testing.T
	dir              string
	one, two, hidden string
}

func newGitRemote(t *testing.T) *gitRemote {
	t.Helper()
	gitHome(t, "[user]\n\tname = tend\n\temail = tend@tend.test\n")
	r := &gitRemote{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.one = r.commit("one")
	r.git("tag", "-a", "-m", "v1", "v1")
	r.two = r.commit("two")
	r.hidden = r.git("commit-tree", "-m", "hidden", "HEAD^{tree}")
	return r
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *gitRemote) git(args ...string) string { r.t.Helper(); return gitIn(r.t, r.dir, args...) }

// commit makes the file "f" hold text, and commits that.
func (r *gitRemote) commit(text string) string {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, "f"), []byte(text), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.git("add", "f")
	r.git("commit", "-q", "-m", text)
	return r.git("rev-parse", "HEAD")
}

// spec is a checkout at path. Over file://, git asks for objects as it does
// over a network; for a path it links them all.
func (r *gitRemote) spec(path, branch, tag, commit string) *GitRepoSpec {
	r.t.Helper()
	me, err := user.Current()
	if err != nil {
		r.t.Fatal(err)
	}
	s := &GitRepoSpec{URL: "file://" + r.dir, Path: path, Branch: branch, Tag: tag, Commit: commit, User: me.Username}
	if err := s.Normalize(); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func gitCtx() *resource.Ctx { return &resource.Ctx{Context: context.Background()} }

// gitConverged fails unless the checkout is as s says, at commit.
func gitConverged(t *testing.T, s *GitRepoSpec, commit string) {
	t.Helper()
	want, err := gitRepoImpl{}.Desired(gitCtx(), s)
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := gitRepoImpl{}.Read(gitCtx(), s)
	if err != nil || !ok || got != want || got.Commit != commit {
		t.Fatalf("read %+v, %v, %v; desired %+v; want commit %s", got, ok, err, want, commit)
	}
	if status := gitIn(t, s.Path, "status", "--porcelain", "-uno"); status != "" {
		t.Fatalf("changed files: %s", status)
	}
}

// TestGitRepoMoves: a checkout goes from any of a branch, a tag and a commit to
// any other by an update, which is planned also when the commit is the same.
func TestGitRepoMoves(t *testing.T) {
	r := newGitRemote(t)
	r.git("tag", "tip")
	path := filepath.Join(t.TempDir(), "app")
	if _, err := (gitRepoImpl{}).Create(gitCtx(), r.spec(path, "", "", ""), nil); err != nil {
		t.Fatal(err)
	}
	for _, to := range []struct{ branch, tag, commit, at string }{
		{"", "v1", "", r.one},
		{"main", "", "", r.two},
		{"", "", r.one, r.one},
		{"", "", r.hidden, r.hidden},
		{"", "v1", "", r.one},
		{"", "", r.two, r.two},
		{"main", "", "", r.two},
		{"", "tip", "", r.two},
		{"main", "", "", r.two},
		{"", "", r.two, r.two},
	} {
		s := r.spec(path, to.branch, to.tag, to.commit)
		cur, ok, err := gitRepoImpl{}.Read(gitCtx(), s)
		if err != nil || !ok {
			t.Fatalf("%+v: %v, %v", to, ok, err)
		}
		want, err := gitRepoImpl{}.Desired(gitCtx(), s)
		if err != nil {
			t.Fatal(err)
		}
		// Between a tag and a commit at one commit there is nothing to do.
		if cur == want {
			t.Fatalf("%+v: no change planned from %+v", to, cur)
		}
		if err := (gitRepoImpl{}).Update(gitCtx(), s, cur, gitRepoData{}); err != nil {
			t.Fatalf("%+v: %v", to, err)
		}
		gitConverged(t, s, to.at)
	}
}

// TestGitRepoLocalCommits: the plan and the apply refuse to move a checkout
// away from commits that nothing else holds, and name them.
func TestGitRepoLocalCommits(t *testing.T) {
	for _, tc := range []struct {
		name string
		// script runs in a checkout of main, which the last apply left at the
		// commit two. commit makes a commit, there or in the remote.
		script string
		// The config then says one of these. at is a commit by any name.
		branch, tag, at string
		// lost are the subjects of the commits that the error names, newest
		// first, and kept is that of the branch other, if there is one.
		lost []string
		kept string
	}{
		{"on the branch", `commit . a; commit . 'b "c"'`, "main", "", "", []string{`b "c"`, "a"}, ""},
		{"on the branch, with a newer remote", `commit . a; commit $remote three`, "main", "", "", []string{"a"}, ""},
		{"on the branch, while another is checked out", `commit . a; git checkout -q -b other v1; commit . b`, "main", "", "", []string{"a"}, "b"},
		{"on the branch, while a tag is checked out", `commit . a; git checkout -q --detach v1`, "main", "", "", []string{"a"}, ""},
		{"detached, back to the branch", `git checkout -q --detach; commit . a`, "main", "", "", []string{"a"}, ""},
		{"detached, to a tag", `git checkout -q --detach v1; commit . a`, "", "v1", "", []string{"a"}, ""},
		{"detached, to a commit", `git checkout -q --detach; commit . a`, "", "", "v1^{commit}", []string{"a"}, ""},
		{"detached, to one of them", `git checkout -q --detach; commit . a; commit . b`, "", "", "HEAD~1", []string{"b"}, ""},
		{"with the tag that the apply fetches", `git checkout -q --detach; commit . a; git tag -f v1`, "", "v1", "", []string{"a"}, ""},

		{"on the branch, to a tag", `commit . a`, "", "v1", "", nil, ""},
		{"on another branch too", `commit . a; git branch keep`, "main", "", "", nil, ""},
		{"with another tag", `commit . a; git tag keep`, "main", "", "", nil, ""},
		{"pushed to another branch", `commit . a; git push -q origin HEAD:refs/heads/topic`, "main", "", "", nil, ""},
		{"pushed from elsewhere", `commit . a; git -C $remote pull -q --ff-only $PWD main`, "main", "", "", nil, ""},
		{"rolled back", `git reset -q --hard HEAD~1`, "main", "", "", nil, ""},
		{"none, and a file is called HEAD", `touch HEAD; commit $remote three`, "main", "", "", nil, ""},
		{"with a file called HEAD", `touch HEAD; commit . a`, "main", "", "", []string{"a"}, ""},
		{"none, and the remote's history is rewritten", `git -C $remote reset -q --hard v1; commit $remote three`, "main", "", "", nil, ""},
		{"none, and the rewritten history is fetched", `git -C $remote reset -q --hard v1; commit $remote three; git fetch -q`, "main", "", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGitRemote(t)
			path := filepath.Join(t.TempDir(), "app")
			if _, err := (gitRepoImpl{}).Create(gitCtx(), r.spec(path, "main", "", ""), nil); err != nil {
				t.Fatal(err)
			}
			script := exec.Command("sh", "-ec", `commit() { git -C "$1" commit -q --allow-empty -m "$2"; }`+"\n"+tc.script)
			script.Dir, script.Env = path, append(os.Environ(), "remote="+r.dir)
			if out, err := script.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			git := func(args ...string) string { t.Helper(); return gitIn(t, path, args...) }
			if tc.at != "" {
				tc.at = git("rev-parse", tc.at)
			}
			s := r.spec(path, tc.branch, tc.tag, tc.at)
			c := gitCtx()
			c.Applied, c.Recorded = r.spec(path, "main", "", ""), map[string]any{"commit": r.two}
			refs := func() string { t.Helper(); return git("for-each-ref") + "\n" + git("rev-parse", "HEAD") }
			before := refs()
			_, planned := gitRepoImpl{}.Preview(c, s)
			if got := refs(); got != before {
				t.Fatalf("the plan changed the checkout from\n%s\nto\n%s", before, got)
			}
			// Nothing is changed when the apply fails, the URL neither.
			s.URL = strings.Replace(s.URL, "file://", "file://localhost", 1)
			cur, _, err := gitRepoImpl{}.Read(c, s)
			if err != nil {
				t.Fatal(err)
			}
			applied := gitRepoImpl{}.Update(c, s, cur, gitRepoData{})
			if len(tc.lost) == 0 {
				if planned != nil || applied != nil {
					t.Fatalf("plan: %v\napply: %v", planned, applied)
				}
				want, err := gitRepoImpl{}.Desired(c, s)
				if err != nil {
					t.Fatal(err)
				}
				gitConverged(t, s, want.Commit)
				return
			}
			var commits []string
			for _, subject := range tc.lost {
				id := git("log", "--all", "--reflog", "--format=%h", "--fixed-strings", "--grep="+subject)
				commits = append(commits, fmt.Sprintf("%s %q", id, subject))
			}
			id, _, _ := strings.Cut(commits[0], " ")
			drop := "git fetch origin && git checkout -B main origin/main"
			if s.pinned() {
				drop = "git fetch origin " + tc.at + " && git checkout --detach FETCH_HEAD"
				if tc.tag != "" {
					drop = "git fetch origin refs/tags/v1 && git checkout --detach FETCH_HEAD"
				}
			}
			want := path + " has commits that are on no other branch or tag, nor on a branch of a remote as last fetched, and the apply would drop them: " +
				strings.Join(commits, ", ") + "; push them, put them on another branch (git branch <name> " + id + "), or drop them yourself (" + drop + ")"
			if !s.pinned() { // as at the last apply
				want += `; or keep them only here, with ignore_changes = ["commit"] in its lifecycle: tend then leaves the checkout where it is until the config changes branch, tag or commit`
			}
			for _, err := range []error{planned, applied} {
				if err == nil || err.Error() != want {
					t.Errorf("error %v\nwant  %s", err, want)
				}
			}
			if got := refs(); got != before {
				t.Errorf("the checkout changed from\n%s\nto\n%s", before, got)
			}
			if got := git("config", "remote.origin.url"); got != "file://"+r.dir {
				t.Errorf("origin is now %s", got)
			}
			// What the lifecycle ignores does not move.
			c.Ignored = map[string]any{"commit": r.two}
			if _, err := (gitRepoImpl{}).Preview(c, s); err != nil {
				t.Errorf("ignored: %v", err)
			}
			if err := (gitRepoImpl{}).Update(c, s, cur, gitRepoData{}); err != nil {
				t.Errorf("ignored: %v", err)
			}
			if got := refs(); got != before {
				t.Errorf("ignored, the checkout changed from\n%s\nto\n%s", before, got)
			}
			// A subject can have the sensitive value that the resource holds.
			c.Ignored, c.HideOutput = nil, true
			if _, err := (gitRepoImpl{}).Preview(c, s); err == nil || !strings.Contains(err.Error(), id+` "(output hidden)"`) {
				t.Errorf("a resource with a sensitive value: %v", err)
			}
			// What the error says to do drops the commits, and no others.
			byHand := exec.Command("sh", "-ec", drop)
			byHand.Dir = path
			if out, err := byHand.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v: %s", drop, err, out)
			}
			if _, err := (gitRepoImpl{}).Preview(c, s); err != nil {
				t.Errorf("after %s: %v", drop, err)
			}
			if got := git("branch", "--list", "other", "--format=%(contents:subject)"); tc.kept != got {
				t.Errorf("after %s, the other branch is at %q, want %q", drop, got, tc.kept)
			}
		})
	}
}

// TestGitRepoAdoptedCommits: without a last apply that says what came from the
// remote, a checkout has no local commits when it is a clone of the tag alone,
// nor when the remote's history was rewritten since.
func TestGitRepoAdoptedCommits(t *testing.T) {
	r := newGitRemote(t)
	path := filepath.Join(t.TempDir(), "app")
	for _, at := range []struct{ branch, tag string }{{"", "v1"}, {"main", ""}} {
		s := r.spec(path+at.tag, at.branch, at.tag, "")
		want := r.one
		gitIn(t, r.dir, "clone", "-q", "--depth=1", "--branch="+at.branch+at.tag, s.URL, s.Path)
		if at.branch != "" {
			r.git("reset", "-q", "--hard", r.one)
			want = r.commit("three")
		}
		cur, ok, err := gitRepoImpl{}.Read(gitCtx(), s)
		if err != nil || !ok {
			t.Fatalf("%+v: %v, %v", at, ok, err)
		}
		if _, err := (gitRepoImpl{}).Preview(gitCtx(), s); err != nil {
			t.Fatalf("%+v: %v", at, err)
		}
		if _, err := (gitRepoImpl{}).Create(gitCtx(), s, &cur); err != nil {
			t.Fatalf("%+v: %v", at, err)
		}
		gitConverged(t, s, want)
	}
}

// TestGitRepoTagMoved: a tag moved in the repository is followed.
func TestGitRepoTagMoved(t *testing.T) {
	r := newGitRemote(t)
	s := r.spec(filepath.Join(t.TempDir(), "app"), "", "v1", "")
	if _, err := (gitRepoImpl{}).Create(gitCtx(), s, nil); err != nil {
		t.Fatal(err)
	}
	gitConverged(t, s, r.one)
	three := r.commit("three")
	r.git("tag", "-f", "-a", "-m", "moved", "v1")
	cur, _, err := gitRepoImpl{}.Read(gitCtx(), s)
	if err != nil {
		t.Fatal(err)
	}
	if err := (gitRepoImpl{}).Update(gitCtx(), s, cur, gitRepoData{}); err != nil {
		t.Fatal(err)
	}
	gitConverged(t, s, three)
}

// TestGitRepoServerWithoutIDs: a server that gives no commit by its ID still
// gives one that a branch holds, also a branch that took the place of a
// directory of branches; for another, the error says why.
func TestGitRepoServerWithoutIDs(t *testing.T) {
	r := newGitRemote(t)
	r.git("branch", "topic/old")
	path := filepath.Join(t.TempDir(), "app")
	if _, err := (gitRepoImpl{}).Create(gitCtx(), r.spec(path, "", "", ""), nil); err != nil {
		t.Fatal(err)
	}
	// Protocol 0 refuses what is not at a branch or tag.
	gitIn(t, path, "config", "protocol.version", "0")
	r.git("branch", "-D", "topic/old")
	r.git("checkout", "-q", "-b", "topic")
	three := r.commit("three")
	r.commit("four")
	move := func(commit string) error {
		s := r.spec(path, "", "", commit)
		cur, _, err := gitRepoImpl{}.Read(gitCtx(), s)
		if err != nil {
			t.Fatal(err)
		}
		return gitRepoImpl{}.Update(gitCtx(), s, cur, gitRepoData{})
	}
	if err := move(three); err != nil {
		t.Fatal(err)
	}
	gitConverged(t, r.spec(path, "", "", three), three)
	err := move(r.hidden)
	if want := "commit " + r.hidden + " is on no branch or tag of file://" + r.dir + ", and asking for it by its ID failed: "; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want %q in it", err, want)
	}
	gitConverged(t, r.spec(path, "", "", three), three)
	if err := move(r.git("rev-parse", "v1")); err == nil || !strings.Contains(err.Error(), "is the ID of a tag, not of a commit: set commit to "+r.one) {
		t.Fatalf("a tag's ID: %v", err)
	}
}

// TestGitRepoCommitOfAnotherKind: an ID that the server has, but not of a
// commit, is an error that says so.
func TestGitRepoCommitOfAnotherKind(t *testing.T) {
	r := newGitRemote(t)
	path := filepath.Join(t.TempDir(), "app")
	tree := r.git("rev-parse", "HEAD^{tree}")
	_, err := gitRepoImpl{}.Create(gitCtx(), r.spec(path, "", "", tree), nil)
	if want := tree + " is the ID of something else than a commit on file://" + r.dir; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %s", err, want)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the clone is left: %v", err)
	}
}

// TestGitRepoLocalChanges: a pinned checkout keeps local changes that the move
// would overwrite, and fails.
func TestGitRepoLocalChanges(t *testing.T) {
	r := newGitRemote(t)
	path := filepath.Join(t.TempDir(), "app")
	if _, err := (gitRepoImpl{}).Create(gitCtx(), r.spec(path, "", "", r.two), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "f"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*GitRepoSpec{r.spec(path, "", "", r.one), r.spec(path, "", "v1", "")} {
		cur, _, err := gitRepoImpl{}.Read(gitCtx(), s)
		if err != nil {
			t.Fatal(err)
		}
		if err := (gitRepoImpl{}).Update(gitCtx(), s, cur, gitRepoData{}); err == nil || !strings.Contains(err.Error(), "Your local changes to the following files would be overwritten") {
			t.Fatalf("error %v", err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(path, "f")); err != nil || string(got) != "mine" {
		t.Fatalf("%q, %v", got, err)
	}
}

// TestGitRepoEmptyDirectory: an empty directory is no checkout yet and is
// cloned into; a clone that fails leaves it, and one that fails without it
// leaves nothing. Removal empties it.
func TestGitRepoEmptyDirectory(t *testing.T) {
	r := newGitRemote(t)
	missing := strings.Repeat("0", 40)
	for _, tc := range []struct{ name, branch, tag, commit string }{
		{"branch", "main", "", ""}, {"tag", "", "v1", ""}, {"commit", "", "", r.one},
	} {
		for _, inDir := range []bool{true, false} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "app")
				if inDir {
					if err := os.Mkdir(path, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				before := func() {
					t.Helper()
					entries, err := os.ReadDir(path)
					if inDir && (err != nil || len(entries) > 0) || !inDir && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("left %v, %v", entries, err)
					}
				}
				for _, bad := range []*GitRepoSpec{r.spec(path, "nope", "", ""), r.spec(path, "", "nope", ""), r.spec(path, "", "", missing)} {
					if _, ok, err := (gitRepoImpl{}).Read(gitCtx(), bad); ok || err != nil {
						t.Fatalf("read: %v, %v", ok, err)
					}
					if _, err := (gitRepoImpl{}).Create(gitCtx(), bad, nil); err == nil {
						t.Fatal("no error")
					}
					before()
				}
				s := r.spec(path, tc.branch, tc.tag, tc.commit)
				d, err := gitRepoImpl{}.Create(gitCtx(), s, nil)
				if err != nil || d.InDir != inDir || d.At == "" {
					t.Fatalf("%+v, %v", d, err)
				}
				at := r.one
				if tc.branch != "" {
					at = r.two
				}
				gitConverged(t, s, at)
				if err := (gitRepoImpl{}).Delete(gitCtx(), s, d); err != nil {
					t.Fatal(err)
				}
				before()
			})
		}
	}

	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (gitRepoImpl{}).Read(gitCtx(), r.spec(path, "", "", "")); err == nil || err.Error() != path+" exists but is not a git checkout, nor an empty directory to clone into" {
		t.Fatalf("error %v", err)
	}
}

// TestGitRepoPurgingDirectory: a directory at the same path that purges would
// delete the checkout.
func TestGitRepoPurgingDirectory(t *testing.T) {
	c := gitCtx()
	s := &GitRepoSpec{URL: "u", Path: "/srv/app", Branch: "main", User: "root"}
	c.Declared = map[string]any{"directory /srv/app": &DirectorySpec{Path: "/srv/app"}}
	if _, err := (gitRepoImpl{}).Desired(c, s); err != nil {
		t.Fatal(err)
	}
	c.Declared = map[string]any{"directory /srv/app": &DirectorySpec{Path: "/srv/app", PurgeUnmanaged: true}}
	if _, err := (gitRepoImpl{}).Desired(c, s); err == nil || !strings.Contains(err.Error(), "purge_unmanaged, which would delete the checkout") {
		t.Fatalf("error %v", err)
	}
}

// gitCheckoutHost runs the types through the engine, with a checkout of r at $/app.
type gitCheckoutHost struct {
	*absentHost
	r    *gitRemote
	path string
}

func newGitCheckoutHost(t *testing.T) *gitCheckoutHost {
	h := &gitCheckoutHost{absentHost: newAbsentHost(t), r: newGitRemote(t)}
	h.engine.Registry, h.path = Registry(), filepath.Join(h.dir, "app")
	return h
}

// repo is the checkout of a branch, a tag or a commit.
func (h *gitCheckoutHost) repo(attr, value string) graph.Resource {
	return h.res("git_repo", "app", fmt.Sprintf(`{"path":"$/app","url":%q,"user":%q,%q:%q}`, "file://"+h.r.dir, h.r.spec("/x", "", "", "").User, attr, value))
}

func (h *gitCheckoutHost) git(args ...string) string {
	h.t.Helper()
	return gitIn(h.t, h.path, args...)
}

// commit makes a commit in the checkout.
func (h *gitCheckoutHost) commit(subject string) string {
	h.t.Helper()
	h.git("commit", "-q", "--allow-empty", "-m", subject)
	return h.git("rev-parse", "HEAD")
}

// at fails the test unless the checkout is at commit.
func (h *gitCheckoutHost) at(commit string) {
	h.t.Helper()
	if got := h.git("rev-parse", "HEAD"); got != commit {
		h.t.Fatalf("the checkout is at %s, want %s", got, commit)
	}
}

// TestGitRepoPinnedToLocalCommit: a commit made in the checkout stays one when
// the config pins it, which works without the remote: the plan that then leaves
// it fails.
func TestGitRepoPinnedToLocalCommit(t *testing.T) {
	for _, tc := range []struct{ attr, value string }{{"branch", "main"}, {"tag", "v1"}, {"commit", ""}} {
		t.Run(tc.attr, func(t *testing.T) {
			h := newGitCheckoutHost(t)
			if tc.attr == "commit" {
				tc.value = h.r.hidden
			}
			from := h.repo(tc.attr, tc.value)
			h.apply("git_repo.app:create", from)
			mine := h.commit("hotfix")
			lost := "$/app has commits that are on no other branch or tag, nor on a branch of a remote as last fetched, and the apply would drop them: " + mine[:7] + ` "hotfix"; push them`
			h.fails(lost, from)
			pinned := h.repo("commit", mine)
			if _, err := h.engine.Apply(t.Context(), &graph.Graph{Resources: []graph.Resource{pinned}}, nil); err != nil {
				t.Fatal(err)
			}
			h.converged(pinned)
			h.fails(lost, from)
			if tc.attr != "branch" { // the branch still has it
				h.fails(lost, h.repo("commit", h.r.one))
			}
			h.at(mine)
			h.git("branch", "keep", mine)
			h.apply("git_repo.app:update", from)
			h.converged(from)
		})
	}
}

// TestGitRepoKeepsLocalCommits: the error names ignore_changes where that keeps
// the commits and lets the plan pass, and not where the config names something
// else than at the last apply: the checkout moves then all the same.
func TestGitRepoKeepsLocalCommits(t *testing.T) {
	const hint = `ignore_changes = ["commit"]`
	ignoring := func(r graph.Resource) graph.Resource {
		r.Lifecycle.IgnoreChanges = []string{"commit"}
		return r
	}
	for _, tc := range []struct{ attr, value string }{{"branch", "main"}, {"tag", "v1"}, {"commit", ""}} {
		t.Run(tc.attr, func(t *testing.T) {
			h := newGitCheckoutHost(t)
			if tc.attr == "commit" {
				tc.value = h.r.hidden
			}
			r := h.repo(tc.attr, tc.value)
			h.apply("git_repo.app:create", r)
			mine := h.commit("mine")
			h.fails(hint, r)
			if tc.attr != "branch" { // the branch still has it
				for _, other := range []graph.Resource{h.repo("commit", h.r.one), ignoring(h.repo("commit", h.r.one))} {
					if _, err := h.plan(other); err == nil || !strings.Contains(err.Error(), "the apply would drop them") || strings.Contains(err.Error(), hint) {
						t.Errorf("pinned to another commit: %v", err)
					}
				}
			}
			h.apply("", ignoring(r)) // which records that it is ignored
			h.r.commit("three")
			h.converged(ignoring(r))
			h.at(mine)
		})
	}
}

// TestGitRepoPinnedCommits: a commit that the remote gave is no local one, though
// no branch or tag holds it: pinned by its ID, again after another, and when
// the remote's history was rewritten and fetched since.
func TestGitRepoPinnedCommits(t *testing.T) {
	h := newGitCheckoutHost(t)
	other := h.r.git("commit-tree", "-m", "other", "HEAD^{tree}")
	step := func(attr, value, commit string) {
		t.Helper()
		h.apply("git_repo.app:update", h.repo(attr, value))
		h.at(commit)
	}
	h.apply("git_repo.app:create", h.repo("commit", h.r.two))
	h.r.git("reset", "-q", "--hard", h.r.one)
	three := h.r.commit("three")
	h.git("fetch", "-q")
	// No branch has any of these now, and none of them holds another.
	step("commit", h.r.hidden, h.r.hidden)
	step("commit", other, other)
	step("commit", h.r.hidden, h.r.hidden)
	step("commit", h.r.two, h.r.two)
	step("branch", "main", three)
	four := h.r.commit("four")
	step("commit", four, four)
	five := h.r.commit("five")
	step("commit", five, five)
	step("commit", four, four)
	step("tag", "v1", h.r.one)
}

// TestGitRepoPinnedCommitOfTag: all that a new clone has came from the remote,
// also a pinned commit that only a tag held, once that tag has moved.
func TestGitRepoPinnedCommitOfTag(t *testing.T) {
	h := newGitCheckoutHost(t)
	h.r.git("tag", "nightly", h.r.hidden)
	h.apply("git_repo.app:create", h.repo("commit", h.r.hidden))
	h.r.git("tag", "-f", "nightly", h.r.one)
	h.apply("git_repo.app:update", h.repo("tag", "nightly"))
	h.at(h.r.one)
}

// TestGitRepoInPlaceOfDirectory: the checkout in a directory that leaves the
// config goes with that, before the clone: the plan does not ask git about it.
func TestGitRepoInPlaceOfDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   func(h *gitCheckoutHost)
	}{
		{"with a local commit", func(h *gitCheckoutHost) {
			gitIn(t, h.r.dir, "clone", "-q", "file://"+h.r.dir, h.path)
			h.commit("mine")
		}},
		{"that git cannot open", func(h *gitCheckoutHost) { mkTree(t, h.path, ".git/") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGitCheckoutHost(t)
			h.apply("directory.app:create", h.directory("app", "app", ""))
			tc.in(h)
			h.apply("directory.app:delete git_repo.app:create", h.repo("branch", "main"))
			h.at(h.r.two)
		})
	}
}
