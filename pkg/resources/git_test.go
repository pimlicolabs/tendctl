package resources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
			s := &GitRepoSpec{URL: tc.url, Path: t.TempDir(), Branch: "main"}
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
			s := &GitRepoSpec{URL: tc.url, Path: t.TempDir(), Branch: "main"}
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

	s := &GitRepoSpec{URL: dir, Path: t.TempDir(), Branch: "main"}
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

	s := &GitRepoSpec{URL: moved.URL + "/old", Path: t.TempDir(), Branch: "main"}
	o, err := gitRepoImpl{}.Desired(&resource.Ctx{Context: context.Background()}, s)
	if want := git("rev-parse", "HEAD"); err != nil || o.Commit != want {
		t.Fatalf("commit %q, %v; want %s", o.Commit, err, want)
	}
}
