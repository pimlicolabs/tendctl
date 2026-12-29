package resources

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/secret"
)

// GitConfigSpec is one key of a user's global git config.
type GitConfigSpec struct {
	User   string   `hcl:"user" json:"user" doc:"Whose global config (~/.gitconfig) to set."`
	Key    string   `hcl:"key" json:"key" doc:"Config key, such as \"user.name\" or \"credential.https://github.com.helper\"."`
	Value  string   `hcl:"value,optional" json:"value,omitempty" doc:"The value. Set value or values."`
	Values []string `hcl:"values,optional" json:"values,omitempty" doc:"All values of a multi-valued key, in order; an empty value resets a list such as credential helpers. Set value or values."`
}

func (s *GitConfigSpec) Normalize() error {
	if err := checkAccountName("user", s.User); err != nil {
		return err
	}
	if !strings.Contains(s.Key, ".") || strings.ContainsAny(s.Key, "\n") {
		return fmt.Errorf("key %q must be a git config key, such as \"user.name\"", s.Key)
	}
	if (s.Value == "") == (len(s.Values) == 0) {
		return errors.New("set exactly one of value or values")
	}
	if s.Value != "" {
		s.Values, s.Value = []string{s.Value}, ""
	}
	for _, v := range s.Values {
		if strings.ContainsRune(v, 0) {
			return errors.New("a value cannot hold a NUL character: git ends it there")
		}
	}
	return nil
}

type gitConfigObserved struct {
	Values []string `json:"values"`
}

type gitConfigImpl struct{}

// GitConfig manages a key of a user's global git config.
var GitConfig = resource.Define[GitConfigSpec, gitConfigObserved, struct{}]("git_config",
	"A key of a user's global git config, with one value or a list. Removing it unsets the key.",
	false, gitConfigImpl{})

func (gitConfigImpl) Systems() []string { return linuxAndMacOS }

func (gitConfigImpl) ID(s *GitConfigSpec) string { return s.User + ": " + s.Key }

// needGit fails, for Create and Update, while git is not installed.
func needGit() error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New(`git is not installed: install it first, with apt_package "git" (Debian family) or dnf_package "git-core" (RHEL family) in depends_on`)
	}
	return nil
}

// gitAs runs git as user, and returns its standard output: on the other, git
// and the ssh it runs write warnings also when all is well.
func gitAs(c *resource.Ctx, user string, args ...string) (string, error) {
	out, err := c.Output(resource.Command{Name: "git", Args: args, User: user})
	return out, asGitError(c, err)
}

// gitError is a failed git's error with only those lines of what git printed
// that say what failed: git's own, those of the remote and of ssh. The host's
// git config can hold secrets that nothing else shows, and the rest can have
// them: git warns with the text of a line that a credential helper got wrong,
// and the shell that runs a helper or core.sshCommand names it by its text.
type gitError struct{ err error }

func (e gitError) Error() string {
	printed := strings.Split(e.err.Error(), "\n")
	lines, shown := printed[:1], false // the first is tend's
	hidden := false
	for _, line := range printed[1:] {
		// git indents the files that a message is about, below it.
		shown = gitReason.MatchString(line) || shown && strings.HasPrefix(line, "\t")
		if shown && line[0] == '\t' {
			lines = append(lines, line)
		} else if shown {
			lines = append(lines, redactGitURLs(line))
		} else if strings.TrimSpace(line) != "" {
			hidden = true
		}
	}
	if hidden {
		lines = append(lines, "git printed more, which can hold secrets and is not shown: run git by hand on the host to see it")
	}
	return strings.Join(lines, "\n")
}

// asGitError makes the error of git, or nil, a gitError, unless the person running
// tend asked to see what is hidden.
func asGitError(c *resource.Ctx, err error) error {
	if err == nil || c.ShowOutput {
		return err
	}
	return gitError{err}
}

// gitReason matches the lines gitError shows. ssh names a login it refuses as
// git gave it, which can be user:password@host: that one is not shown.
var gitReason = regexp.MustCompile(`^(?:(?:fatal|error|remote|ssh|kex_exchange_identification|xcrun): ` +
	`|Host key verification failed|No \S+ host key is known for |Host key for |Received disconnect from |Unable to negotiate with |Connection (?:closed|reset|timed out)|Permission denied, |[^\s:@]+@[^\s@]+: Permission denied ` +
	`|Cloning into '|Please (?:make sure|commit|move) |and the repository exists|Aborting)`)

var (
	gitUserinfo = regexp.MustCompile(`(^|[\s'])(?:([A-Za-z][A-Za-z0-9+.-]*)://|[^\s'/:@]+[:/])(\S*)@`)
	gitQuery    = regexp.MustCompile(`(://[^\s?]*\?)\S+`)
	// A password with a "/" in it ends the host there for ssh, git and curl.
	gitHost = regexp.MustCompile(`(Unsupported proxy syntax in |Could not resolve hostname |unable to look up )(?:'.*'|\S+ \(port \S*\)|[^\s:]+:\S+)`)
)

// withoutLogin is text, a setting such as a URL, as redact shows it. What that
// leaves of a sensitive one is not found any more: then nothing of it is shown.
func withoutLogin(c *resource.Ctx, text string, redact func(string) string) string {
	shown := redact(text)
	if shown != text && c.HidesOutput() {
		return secret.Shown
	}
	return shown
}

// redactGitURLs is text with the user information and the query of its URLs
// replaced by "****", but for the user of an ssh URL without a password. A
// password can hold any character that git takes, "/" too, so all up to the
// last "@" goes: rather a part of a path that holds one than of a password.
// The same goes for a user:password@host without a scheme.
func redactGitURLs(text string) string {
	text = gitUserinfo.ReplaceAllStringFunc(text, func(m string) string {
		sub := gitUserinfo.FindStringSubmatch(m)
		before, scheme, info := sub[1], sub[2], sub[3]
		switch {
		case scheme == "":
			return before + "****@"
		case !strings.HasPrefix(strings.ToLower(scheme), "http") && !strings.ContainsAny(info, ":/"):
			return m
		}
		return before + scheme + "://****@"
	})
	text = gitQuery.ReplaceAllString(text, "${1}****")
	return gitHost.ReplaceAllString(text, "${1}****")
}

func (e gitError) Unwrap() error { return e.err }

func (gitConfigImpl) Read(c *resource.Ctx, s *GitConfigSpec) (gitConfigObserved, bool, error) {
	out, err := gitAs(c, s.User, "config", "--global", "--get-all", s.Key)
	var exit *exec.ExitError
	if (errors.As(err, &exit) && exit.ExitCode() == 1) || resource.UserMissing(err) {
		return gitConfigObserved{}, false, nil // not set
	}
	if resource.CommandMissing(err) {
		// The key may be set, and must not pass for tend's own then. The
		// apply looks again once git is there: a key not set is created.
		has, err := hasGlobalConfig(s.User)
		return gitConfigObserved{Values: []string{gitUnknown}}, has, err
	}
	if err != nil {
		return gitConfigObserved{}, false, err
	}
	return gitConfigObserved{Values: strings.Split(strings.TrimSuffix(out, "\n"), "\n")}, true, nil
}

// gitUnknown is what is observed of a repository or key that is there while
// git, which the same apply may install, is not.
const gitUnknown = "unknown: git is not installed"

// hasGlobalConfig reports whether user has a file git keeps global config in.
func hasGlobalConfig(user string) (bool, error) {
	for _, file := range []string{"~/.gitconfig", "~/.config/git/config"} {
		path, err := expandHome(file, user)
		if err != nil {
			return false, err
		}
		if fi, err := lstat(path); err != nil || fi != nil {
			return err == nil, err
		}
	}
	return false, nil
}

func (gitConfigImpl) Desired(c *resource.Ctx, s *GitConfigSpec) (gitConfigObserved, error) {
	return gitConfigObserved{Values: s.Values}, nil
}

func (gitConfigImpl) Create(c *resource.Ctx, s *GitConfigSpec, _ *gitConfigObserved) (struct{}, error) {
	return struct{}{}, convergeGitConfig(c, s)
}

func (gitConfigImpl) Update(c *resource.Ctx, s *GitConfigSpec, _ gitConfigObserved, _ struct{}) error {
	return convergeGitConfig(c, s)
}

func convergeGitConfig(c *resource.Ctx, s *GitConfigSpec) error {
	if err := needGit(); err != nil {
		return err
	}
	return setGitConfig(c, s.User, s.Key, s.Values)
}

// setGitConfig replaces all values of key; no values unsets it.
func setGitConfig(c *resource.Ctx, user, key string, values []string) error {
	_, err := gitAs(c, user, "config", "--global", "--unset-all", key)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 5) { // 5: not set
		return err
	}
	if len(values) == 0 {
		return nil
	}
	// git takes a value only as an argument, which every user of the host can
	// read while it runs. So it gets a word for each, and then sed, as its
	// editor, the values: through its standard input.
	var script strings.Builder
	for _, v := range values {
		word := "tend-" + rand.Text()
		if _, err := gitAs(c, user, "config", "--global", "--add", key, word); err != nil {
			return err
		}
		fmt.Fprintf(&script, "s/%s/%s/\n", word, sedText.Replace(gitQuote(v)))
	}
	editor := "sed -i --follow-symlinks -f -"
	if runtime.GOOS == "darwin" {
		// It follows links, and keeps a copy of the file under a name that ends
		// in what comes after -i: no copy when that is empty.
		editor = "sed -i '' -f -"
	}
	_, err = c.Output(resource.Command{
		Name: "git", Args: []string{"config", "--global", "--edit"}, User: user,
		Env:   []string{"GIT_EDITOR=" + editor},
		Stdin: script.String(),
	})
	return asGitError(c, err)
}

// gitQuote returns v as git's config files have a value.
func gitQuote(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(v) + `"`
}

// sedText escapes what sed puts in the place of something.
var sedText = strings.NewReplacer(`\`, `\\`, `/`, `\/`, `&`, `\&`)

func (gitConfigImpl) Delete(c *resource.Ctx, s *GitConfigSpec, _ struct{}) error {
	err := setGitConfig(c, s.User, s.Key, nil)
	switch {
	case resource.UserMissing(err):
		return nil
	case resource.CommandMissing(err):
		// Without git the key can only be left where it is, or be gone
		// with the files that hold a user's global config.
		has, err := hasGlobalConfig(s.User)
		if has {
			err = fmt.Errorf("git is needed to remove git_config %q: remove it before the git or git-core package (depends_on), or forget it with a removed block (on_remove = \"forget\")", gitConfigImpl{}.ID(s))
		}
		return err
	}
	return err
}

// GitRepoSpec is a git checkout that tracks a branch, or is pinned to a tag or
// a commit.
type GitRepoSpec struct {
	URL    string `hcl:"url" json:"url" doc:"Repository URL. A password or token in it is not recommended: plans and logs show it, unless the URL comes from a sensitive variable, and every user of the host can read it in .git/config of the checkout. Give git a credential helper instead, with git_config."`
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the checkout. Its parent directory must exist. The checkout's directory is made for user, also where they could not make it themselves, with permissions 0755. For others, manage it with a directory resource and refer to its path: an empty directory that belongs to user is cloned into."`
	Branch string `hcl:"branch,optional" json:"branch" doc:"Branch to track: every apply moves the checkout to the branch's latest commit. With commit in ignore_changes, only a change of branch, tag or commit moves it. Default \"main\", unless tag or commit is set."`
	Tag    string `hcl:"tag,optional" json:"tag,omitempty" doc:"Check out this tag's commit, detached, instead of a branch. When the tag is moved in the repository, the next apply follows it. Set only one of branch, tag and commit."`
	Commit string `hcl:"commit,optional" json:"commit,omitempty" doc:"Check out this commit, detached, instead of a branch: its full ID, 40 (or, in a SHA-256 repository, 64) lowercase hexadecimal digits. Plans do not contact the repository for it. Set only one of branch, tag and commit."`
	User   string `hcl:"user,optional" json:"user" doc:"Clone and update as this user, who owns the checkout and whose git credentials are used. Root needs a directory that no other user can change. Default \"root\"."`
}

// gitCommitID is the full ID of a commit.
var gitCommitID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func (s *GitRepoSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.URL == "" {
		return errors.New("url must not be empty")
	}
	set := 0
	for _, v := range []string{s.Branch, s.Tag, s.Commit} {
		if v != "" {
			set++
		}
	}
	switch {
	case set > 1:
		return errors.New("set only one of branch, tag and commit")
	case set == 0:
		s.Branch = "main"
	case s.Tag != "":
		if err := checkRefName("tag", s.Tag, `a tag name, such as "v1.2.0"`); err != nil {
			return err
		}
	case s.Commit != "" && !gitCommitID.MatchString(s.Commit):
		return fmt.Errorf("commit %q must be a commit's full ID, 40 or 64 lowercase hexadecimal digits: git rev-parse prints it", s.Commit)
	}
	if s.User == "" {
		s.User = "root"
	}
	return checkAccountName("user", s.User)
}

// pinned reports whether the checkout stays at a tag or a commit, detached,
// instead of on a branch.
func (s *GitRepoSpec) pinned() bool { return s.Tag != "" || s.Commit != "" }

type gitRepoObserved struct {
	URL string `json:"url"`
	// Commit is the commit checked out. A HEAD that is on a branch where the
	// spec pins the checkout, or detached where it tracks a branch, is part
	// of it: "<commit> (detached)". So a move between the two is an update
	// also when the commit stays, and ignore_changes = ["commit"] covers it.
	Commit string `json:"commit"`
}

// gitRepoData is what removing a checkout needs.
type gitRepoData struct {
	placed
	// InDir says that the checkout was cloned into an empty directory that
	// was there: removal empties it, and leaves it to who made it.
	InDir bool `json:"in_dir,omitempty"`
}

type gitRepoImpl struct{}

// GitRepo manages a git checkout.
var GitRepo = resource.Define[GitRepoSpec, gitRepoObserved, gitRepoData]("git_repo",
	"A git checkout that tracks a branch, or is pinned to a tag or a commit: plan compares it with the branch's latest commit, or the pinned one, and apply fetches and checks it out, refusing to overwrite local changes. A plan that would drop commits made in the checkout fails: push them, or put them on another branch, first. Where people commit in the checkout on purpose, list commit in ignore_changes: tend then leaves it where it is, also when the branch gets new commits, until the config changes branch, tag or commit. For a repository to push to, use git_bare_repo. Removing it deletes the checkout, local changes and commits included, but keeps what other resources manage in it, and the directory itself when that was there, empty, before the clone.",
	true, gitRepoImpl{})

func (gitRepoImpl) Systems() []string { return linuxAndMacOS }

// DeleteUnused: as a directory.
func (gitRepoImpl) DeleteUnused() {}

func (gitRepoImpl) ID(s *GitRepoSpec) string { return s.Path }

// hasCheckout reports whether a checkout is at path. Nothing there and an
// empty directory, which is cloned into, are none; anything else is an error.
func hasCheckout(path string) (bool, error) {
	fi, err := lstat(path)
	if err != nil || fi == nil {
		return false, err
	}
	if _, err := os.Stat(path + "/.git"); err == nil {
		return true, nil
	}
	if fi.IsDir() {
		d, err := os.Open(path)
		if err != nil {
			return false, err
		}
		defer d.Close()
		if empty, err := isEmpty(d); err != nil || empty {
			return false, err
		}
	}
	return false, fmt.Errorf("%s exists but is not a git checkout, nor an empty directory to clone into", path)
}

// Read works before the same apply has installed git or created the user:
// the checkout at the path is there, to be adopted, though git cannot tell
// its URL and commit yet. Whom an empty directory belongs to is for Create to
// check: the same apply may give it to the user.
func (gitRepoImpl) Read(c *resource.Ctx, s *GitRepoSpec) (gitRepoObserved, bool, error) {
	if there, err := hasCheckout(s.Path); err != nil || !there {
		return gitRepoObserved{}, false, err
	}
	// The commit, then the branch's full name, or HEAD when it is detached.
	out, err := gitAs(c, s.User, "-C", s.Path, "rev-parse", "HEAD", "--symbolic-full-name", "HEAD")
	if what := cannotAsk(err, s.User); what != "" {
		return gitRepoObserved{URL: what, Commit: what}, true, nil
	}
	if err != nil {
		return gitRepoObserved{}, false, err
	}
	commit, head, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if detached := head == "HEAD"; detached && !s.pinned() {
		commit += " (detached)"
	} else if !detached && s.pinned() {
		commit += " (on branch " + strings.TrimPrefix(head, "refs/heads/") + ")"
	}
	url, err := gitAs(c, s.User, "-C", s.Path, "config", "--get", "remote.origin.url")
	if err != nil {
		return gitRepoObserved{}, false, err
	}
	return gitRepoObserved{URL: strings.TrimSpace(url), Commit: commit}, true, nil
}

// cannotAsk is what is observed of a checkout when err says that git, or the
// user to run it as, does not exist; "" for another err.
func cannotAsk(err error, user string) string {
	switch {
	case resource.CommandMissing(err):
		return gitUnknown
	case resource.UserMissing(err):
		return "unknown: user " + user + " does not exist"
	}
	return ""
}

// Follows: the commit is the latest one of the branch or tag. A new url alone moves
// no checkout that ignore_changes keeps where it is.
func (gitRepoImpl) Follows() map[string][]string {
	return map[string][]string{"commit": {"branch", "tag", "commit"}}
}

// Desired asks the remote for the commit of the branch or tag; a pinned commit
// needs no asking. A checkout that does not exist yet is cloned without asking
// first: the credentials it needs may be set up earlier in the same apply, as
// may git and the user.
func (gitRepoImpl) Desired(c *resource.Ctx, s *GitRepoSpec) (gitRepoObserved, error) {
	// Such a directory would delete the checkout on every apply.
	key := Directory.Name + " " + s.Path
	if d, ok := c.Declared[key].(*DirectorySpec); ok && d.PurgeUnmanaged && !c.Forgotten[key] {
		return gitRepoObserved{}, fmt.Errorf("the directory resource at %s has purge_unmanaged, which would delete the checkout: remove purge_unmanaged", s.Path)
	}
	if s.Commit != "" {
		return gitRepoObserved{URL: s.URL, Commit: s.Commit}, nil
	}
	ref, kind, name, what := "refs/heads/"+s.Branch, "branch", s.Branch, "latest commit of "+s.Branch
	if s.Tag != "" {
		ref, kind, name, what = "refs/tags/"+s.Tag, "tag", s.Tag, "commit of tag "+s.Tag
	}
	o := gitRepoObserved{URL: s.URL, Commit: what}
	if there, err := hasCheckout(s.Path); err != nil || !there {
		return o, nil // an error is Read's, or of what makes way for the clone
	}
	// The remote's commit is the desired state: without it there is nothing
	// to plan against, so the plan fails rather than plan a change.
	peeled := ref + "^{}" // the commit an annotated tag leads to
	out, err := gitAs(c, s.User, "ls-remote", s.URL, ref, peeled)
	if cannotAsk(err, s.User) != "" {
		return o, nil
	}
	if err == nil {
		// git also lists the refs whose names end in "/" and this one.
		commits := map[string]string{}
		for line := range strings.Lines(out) {
			commit, name, _ := strings.Cut(strings.TrimSpace(line), "\t")
			commits[name] = commit
		}
		if commit := cmp.Or(commits[peeled], commits[ref]); commit != "" {
			o.Commit = commit
			return o, nil
		}
		err = fmt.Errorf("no %s %s", kind, name)
	}
	return o, fmt.Errorf("find the %s on %s: %w", what, withoutLogin(c, s.URL, redactGitURLs), err)
}

func (gitRepoImpl) Create(c *resource.Ctx, s *GitRepoSpec, existing *gitRepoObserved) (gitRepoData, error) {
	if err := needGit(); err != nil {
		return gitRepoData{}, err
	}
	var d gitRepoData
	var err error
	d.placed, err = madeAt(s.Path, func() (err error) {
		if existing != nil {
			return updateRepo(c, s, *existing, *existing)
		}
		d.InDir, err = cloneRepo(c, s)
		return err
	})
	if err != nil {
		return gitRepoData{}, err
	}
	return d, nil
}

// cloneRepo clones the repository where Read found nothing, or an empty
// directory: inDir says which. When it fails, that is what it leaves. tend
// makes a missing directory: the user may not write its parent, such as /srv.
func cloneRepo(c *resource.Ctx, s *GitRepoSpec) (inDir bool, err error) {
	if err := checkParent(s.Path); err != nil {
		return false, err
	}
	if err := s.refuseRootWork(c); err != nil {
		return false, err
	}
	fi, err := lstat(s.Path)
	if err != nil {
		return false, err
	}
	a, err := needAccount(c, s.User)
	if err != nil {
		return false, err
	}
	c.Logf("git clone %s", s.URL)
	if fi == nil {
		return false, inNewDir(s.Path, a, func() error { return cloneInto(c, s) })
	}
	// git works only in a directory of the user it runs as.
	if uid := statOf(fi).Uid; int(uid) != a.UID {
		return true, fmt.Errorf("%s is empty, but belongs to %s, and %s clones into it: give it to %s, with a directory resource in depends_on", s.Path, userName(uid), s.User, s.User)
	}
	return true, cloneInto(c, s)
}

// cloneInto clones the repository into the empty directory at the path, and
// leaves that empty when it fails.
func cloneInto(c *resource.Ctx, s *GitRepoSpec) error {
	if !s.pinned() {
		// git removes what a failed clone made.
		_, err := gitAs(c, s.User, "clone", "--branch", s.Branch, s.URL, s.Path)
		return err
	}
	if _, err := gitAs(c, s.User, "clone", "--no-checkout", s.URL, s.Path); err != nil {
		return err
	}
	err := checkOut(c, s, "origin")
	if err == nil && s.Commit != "" {
		err = keepPinned(c, s) // all that a new clone has came from the remote
	}
	if err != nil {
		// The next plan must not adopt half a checkout.
		return errors.Join(err, clearDir(s.Path))
	}
	return nil
}

// clearDir removes everything in the directory at path.
func clearDir(path string) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.clear(func(e *entry, _ string) error { return e.removeAll() })
}

// refuseRootWork is refuseRootWork for git, which runs as the spec's user.
func (s *GitRepoSpec) refuseRootWork(c *resource.Ctx) error {
	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok {
		return err // no such user: git says so
	}
	return refuseRootWork(s.Path, a.UID)
}

func (gitRepoImpl) Update(c *resource.Ctx, s *GitRepoSpec, cur gitRepoObserved, _ gitRepoData) error {
	if err := needGit(); err != nil {
		return err
	}
	live, _, err := gitRepoImpl{}.Read(c, s)
	if err != nil {
		return err
	}
	return updateRepo(c, s, cur, live)
}

// Preview shows nothing. It fails the plan of an update that would drop
// commits, which updateRepo refuses too.
func (gitRepoImpl) Preview(c *resource.Ctx, s *GitRepoSpec) (resource.Preview, error) {
	if there, err := hasCheckout(s.Path); err != nil || !there || c.Cleared || ignored(c, "commit") {
		return resource.Preview{}, nil // an error is of what makes way for the clone
	}
	err := refuseLocalCommits(c, s)
	if cannotAsk(err, s.User) != "" {
		err = nil // the same apply may install git or create the user
	}
	return resource.Preview{}, err
}

// refuseLocalCommits fails when moving the checkout to what the spec names
// would drop commits: those of HEAD, which moves, and of the spec's branch,
// which is reset, that nothing else holds. Local changes that are not committed
// are for git to refuse.
//
// What the remote had is no local commit, also after its history was
// rewritten. So this goes by the remote's branches as they were last fetched,
// and comes before a fetch. A fetch since the last apply can leave the commit
// of that without a ref. It came from the remote too, unless the config pinned
// it by its ID: then pinnedRefs tells.
func refuseLocalCommits(c *resource.Ctx, s *GitRepoSpec) error {
	args := []string{"-C", s.Path, "rev-list", "--oneline", "--ignore-missing", "HEAD"}
	if !s.pinned() {
		args = append(args, "refs/heads/"+s.Branch)
	}
	// The apply also resets the spec's tag, when it has one.
	args = append(args, "--not", "--exclude="+s.Branch, "--branches", "--exclude="+s.Tag, "--tags", "--remotes", "--glob="+pinnedRefs)
	last, _ := c.Recorded["commit"].(string)
	was, _ := c.Applied.(*GitRepoSpec)
	if was != nil && was.Commit == "" && gitCommitID.MatchString(last) {
		args = append(args, last)
	}
	// After "--" nothing is taken for a file, such as one called HEAD.
	out, err := gitAs(c, s.User, append(args, "--")...)
	if err != nil || out == "" {
		return err
	}
	// The checkout moves to the remote's commit, which can have them: that of
	// the tag, or one that was pushed from elsewhere.
	to, err := gitRepoImpl{}.Desired(c, s)
	if err != nil {
		return err
	}
	out, err = gitAs(c, s.User, append(args, to.Commit, "--")...)
	if err != nil || out == "" {
		return err
	}
	var commits []string
	for line := range strings.Lines(out) {
		id, subject, _ := strings.Cut(strings.TrimSpace(line), " ")
		commits = append(commits, fmt.Sprintf("%s %q", id, c.Shown(subject)))
	}
	newest, _, _ := strings.Cut(commits[0], " ")
	drop := "git fetch origin && git checkout -B " + s.Branch + " origin/" + s.Branch
	if s.pinned() {
		drop = "git fetch origin " + cmp.Or(s.Commit, "refs/tags/"+s.Tag) + " && git checkout --detach FETCH_HEAD"
	}
	ways := fmt.Sprintf("push them, put them on another branch (git branch <name> %s), or drop them yourself (%s)", newest, drop)
	// Of a config that names something else now, the lifecycle ignores no commit.
	if was != nil && was.Branch == s.Branch && was.Tag == s.Tag && was.Commit == s.Commit {
		ways += `; or keep them only here, with ignore_changes = ["commit"] in its lifecycle: tend then leaves the checkout where it is until the config changes branch, tag or commit`
	}
	return fmt.Errorf("%s has commits that are on no other branch or tag, nor on a branch of a remote as last fetched, and the apply would drop them: %s; %s",
		s.Path, strings.Join(atMost(commits), ", "), ways)
}

// pinnedRefs holds refs of tend's own, each called by the ID of its commit: those
// that the config pinned and the remote had. No branch or tag may hold such a
// commit, and one made in the checkout can be pinned too: only that is lost when
// the checkout moves on.
const pinnedRefs = "refs/tend/"

// keepPinned gives the pinned commit, which the remote had, its ref in
// pinnedRefs. That holds the commits before it too, so the refs of those go.
func keepPinned(c *resource.Ctx, s *GitRepoSpec) error {
	ref := pinnedRefs + s.Commit
	if _, err := gitAs(c, s.User, "-C", s.Path, "update-ref", ref, s.Commit); err != nil {
		return err
	}
	refs, err := gitAs(c, s.User, "-C", s.Path, "for-each-ref", "--format=%(refname)", "--merged="+s.Commit, pinnedRefs)
	if err != nil {
		return err
	}
	for _, old := range strings.Fields(refs) {
		if old == ref {
			continue
		}
		if _, err := gitAs(c, s.User, "-C", s.Path, "update-ref", "-d", old); err != nil {
			return err
		}
	}
	return nil
}

// updateRepo points origin at the URL and checks out what the spec names,
// each where cur differs from the config: live, what is there, is something
// else than cur only where the lifecycle ignores it.
func updateRepo(c *resource.Ctx, s *GitRepoSpec, cur, live gitRepoObserved) error {
	if err := s.refuseRootWork(c); err != nil {
		return err
	}
	if !ignored(c, "commit") {
		if err := refuseLocalCommits(c, s); err != nil {
			return err
		}
	}
	from := "origin"
	if cur.URL != s.URL {
		if _, err := gitAs(c, s.User, "-C", s.Path, "remote", "set-url", "origin", s.URL); err != nil {
			return err
		}
	} else if live.URL != s.URL {
		from = s.URL // origin leads elsewhere, and stays so
	}
	if ignored(c, "commit") {
		return nil
	}
	return checkOut(c, s, from)
}

// checkOut fetches what the spec names from the remote, a name or a URL, and
// checks it out: the branch, or, detached, the commit of the tag or the commit.
// git refuses to overwrite local changes, so the apply fails instead of losing
// work.
func checkOut(c *resource.Ctx, s *GitRepoSpec, from string) error {
	git := func(args ...string) error {
		_, err := gitAs(c, s.User, append([]string{"-C", s.Path}, args...)...)
		return err
	}
	switch {
	case s.Commit != "":
		if err := fetchCommit(c, s, from); err != nil {
			return err
		}
		return git("checkout", "--detach", s.Commit)
	case s.Tag != "":
		// Forced: the tag may have been moved.
		tag := "refs/tags/" + s.Tag
		if err := git("fetch", from, "+"+tag+":"+tag); err != nil {
			return err
		}
		return git("checkout", "--detach", tag)
	}
	remote := "refs/remotes/origin/" + s.Branch
	if err := git("fetch", from, "+refs/heads/"+s.Branch+":"+remote); err != nil {
		return err
	}
	return git("checkout", "-B", s.Branch, remote)
}

// fetchCommit makes sure that the checkout's repository has the pinned commit,
// and notes in pinnedRefs one that the remote had.
// Asked for by its ID, a server gives also one that no branch or tag holds, but
// not every server does that: then everything its branches and tags hold is
// fetched.
func fetchCommit(c *resource.Ctx, s *GitRepoSpec, from string) error {
	has := func() (bool, error) {
		out, err := gitAs(c, s.User, "-C", s.Path, "rev-parse", "--quiet", "--verify", s.Commit+"^{commit}")
		if gitExit(err) == 1 {
			return false, nil
		}
		if commit := strings.TrimSpace(out); err == nil && commit != s.Commit {
			return false, fmt.Errorf("%s is the ID of a tag, not of a commit: set commit to %s, which it leads to", s.Commit, commit)
		}
		return err == nil, err
	}
	if ok, err := has(); err != nil {
		return err
	} else if ok {
		// It can be one that was made here, unless a branch of the remote has it.
		local, err := gitAs(c, s.User, "-C", s.Path, "rev-list", "--max-count=1", s.Commit, "--not", "--remotes", "--")
		if err != nil || local != "" {
			return err
		}
		return keepPinned(c, s)
	}
	_, byID := gitAs(c, s.User, "-C", s.Path, "fetch", from, s.Commit)
	if resource.Interrupted(byID) {
		return byID
	}
	if byID != nil {
		if _, err := gitAs(c, s.User, "-C", s.Path, "fetch", "--prune", "--tags", "--force", from, "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return err
		}
	}
	ok, err := has()
	switch {
	case err != nil:
	case ok:
		return keepPinned(c, s)
	case byID == nil:
		err = fmt.Errorf("%s is the ID of something else than a commit on %s", s.Commit, withoutLogin(c, s.URL, redactGitURLs))
	default:
		err = fmt.Errorf("commit %s is on no branch or tag of %s, and asking for it by its ID failed: %w", s.Commit, withoutLogin(c, s.URL, redactGitURLs), byID)
	}
	return err
}

// Deletes: the directory goes when tend made it. One that the checkout was
// cloned into stays, empty.
func (gitRepoImpl) Deletes(_ *resource.Ctx, _ *GitRepoSpec, d gitRepoData) (bool, error) {
	return !d.InDir, nil
}

func (gitRepoImpl) Delete(c *resource.Ctx, s *GitRepoSpec, d gitRepoData) error {
	if !d.InDir {
		return removeRepo(c, s.Path, d.placed)
	}
	e, err := d.reach(c, s.Path, "directory", fs.FileMode.IsDir)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	return clearKeeping(c, e, d.name(s.Path))
}

// removeRepo removes the repository or checkout made at path, as
// removeOwnDir does.
func removeRepo(c *resource.Ctx, path string, d placed) error {
	if path == "/" {
		return errors.New(`tend does not delete /: forget it (on_remove = "forget")`)
	}
	e, err := d.reach(c, path, "directory", fs.FileMode.IsDir)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	return removeOwnDir(c, e, d.name(path))
}

// GitBareRepoSpec is an empty bare repository that people push to.
type GitBareRepoSpec struct {
	Path          string `hcl:"path" json:"path" doc:"Absolute path of the repository, such as \"/srv/git/app.git\". Its parent directory must exist."`
	User          string `hcl:"user,optional" json:"user" doc:"Owns the repository and everything in it: people push to it as this user. An entry in its previous owner's primary group gets this user's; any other group, such as a shared repository's, stays. An entry this user may not read, in a directory others may write, could have been moved in to get it: it stays as it is, and the apply fails naming it. tend runs the git commands that write, and with them the repository's hooks, as the account that owns its directory: let nobody else write its hooks or its config. Root needs a directory that no other user can change. Default \"root\"."`
	DefaultBranch string `hcl:"default_branch,optional" json:"default_branch" doc:"The branch HEAD names: the one a clone checks out. Default \"main\"."`
}

func (s *GitBareRepoSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.User == "" {
		s.User = "root"
	}
	if err := checkAccountName("user", s.User); err != nil {
		return err
	}
	if s.DefaultBranch == "" {
		s.DefaultBranch = "main"
	}
	return checkRefName("default_branch", s.DefaultBranch, branchName)
}

// branchName is what checkRefName calls a branch.
const branchName = `a branch name, such as "main"`

// checkRefName checks name, of a branch or tag, against the rules of git
// check-ref-format --branch: no component that starts with "." or ends in ".lock"; no "..",
// "@{", "\", blank, control character or any of ~^:?*[; no leading,
// trailing or doubled "/"; no trailing "."; no leading "-". HEAD and names
// that start with refs/ are refused too, though git init takes them: they
// would make refs/heads/HEAD and refs/heads/refs/..., not the branch meant.
// So is a component longer than maxRefComponent, which check-ref-format
// takes but git cannot store. attr starts the error, and kind says in it what
// the name must be.
func checkRefName(attr, name, kind string) error {
	bad := name == "" || name == "HEAD" || strings.HasPrefix(name, "refs/") ||
		strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, " \\~^:?*[") ||
		strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f })
	for _, part := range strings.Split(name, "/") {
		bad = bad || part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock")
	}
	if bad {
		return fmt.Errorf("%s %q must be %s", attr, name, kind)
	}
	for _, part := range strings.Split(name, "/") {
		if len(part) > maxRefComponent {
			return fmt.Errorf("%s %q must be %s, of at most %d bytes between slashes: git keeps each part of it as a file name", attr, name, kind, maxRefComponent)
		}
	}
	return nil
}

// maxRefComponent is the longest part of a ref name between slashes that
// git can keep: each part is a file name of at most 255 bytes (NAME_MAX),
// and git writes "<part>.lock" first. HEAD may name a longer one, which git
// then cannot read.
const maxRefComponent = 255 - len(".lock")

type gitBareRepoObserved struct {
	DefaultBranch string `json:"default_branch"`
	// Owners are the distinct owners of the repository and everything in
	// it, sorted.
	Owners []string `json:"owners"`
}

type gitBareRepoImpl struct{}

// GitBareRepo manages a bare git repository to push to.
var GitBareRepo = resource.Define[GitBareRepoSpec, gitBareRepoObserved, placed]("git_bare_repo",
	"A bare git repository to push to, such as /srv/git/app.git: created empty with git init --bare and owned by one user, as whom people push to it, over SSH (user@host:/srv/git/app.git) or by path. tend manages its default branch and that the user owns everything in it, not what is pushed; its hooks are file resources in its hooks directory. Removing it deletes the repository with everything pushed to it, but keeps what other resources manage in it: use lifecycle { prevent_destroy = true } or on_remove = \"forget\" to keep it all.",
	true, gitBareRepoImpl{})

func (gitBareRepoImpl) Systems() []string { return linuxAndMacOS }

// DeleteUnused: as a directory.
func (gitBareRepoImpl) DeleteUnused() {}

func (gitBareRepoImpl) ID(s *GitBareRepoSpec) string { return s.Path }

// gitDir runs a git command that only reads, as root, on the repository at
// path, and returns its standard output. An explicit --git-dir is exempt
// from safe.directory, which refuses git -C on a repository another user
// owns, and from safe.bareRepository. Such a command runs nothing the
// repository holds: git runs hooks, its own or those its config names,
// only when it writes. Commands that write go through gitWrite.
func gitDir(c *resource.Ctx, path string, args ...string) (string, error) {
	return c.Output(resource.Command{Name: "git", Args: append([]string{"--git-dir=" + path}, args...)})
}

// gitWrite runs a git command that writes in the repository at path, as the
// account that owns the repository's directory. git runs hooks when it
// writes (reference-transaction, on symbolic-ref from 2.46): the hooks
// directory's, or, in recent git (2.56, not 2.52), one the config names
// (hook.<name>.command), which core.hooksPath does not turn off. Whoever
// owns the repository controls both, so as root its owner's code would run
// as root. Its owner runs nothing it could not run itself; git's
// safe.directory trusts that same account.
func gitWrite(c *resource.Ctx, path string, args ...string) error {
	owner, uid, err := repoOwner(path)
	if err != nil {
		return err
	}
	if err := refuseRootWork(path, uid); err != nil {
		return err
	}
	_, err = gitAs(c, owner, append([]string{"--git-dir=" + path}, args...)...)
	return err
}

// repoOwner is the name and uid of the account that owns the repository's
// directory at path, not following a link.
func repoOwner(path string) (string, int, error) {
	fi, err := lstat(path)
	if err == nil && fi == nil {
		err = &fs.PathError{Op: "lstat", Path: path, Err: fs.ErrNotExist}
	}
	if err != nil {
		return "", 0, err
	}
	uid := int(statOf(fi).Uid)
	u, err := nss.LookupID(uid)
	if errors.As(err, new(user.UnknownUserIdError)) {
		return "", 0, fmt.Errorf("%s belongs to uid %d, which has no account: tend runs git in a repository as the account that owns it; change its owner by hand", path, uid)
	}
	if err != nil {
		return "", 0, err
	}
	return u.Username, uid, nil
}

// gitExit is the exit status of a git command that ran and failed, or -1.
func gitExit(err error) int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return -1
}

// Read works without git, which the same apply may install: what is at the
// path is then there, to be adopted, not made by tend, though only git can
// tell its branch, or whether it is a repository at all, which Create and
// Update find out. Anything at the path that is not a bare repository is an
// error.
func (gitBareRepoImpl) Read(c *resource.Ctx, s *GitBareRepoSpec) (gitBareRepoObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return gitBareRepoObserved{}, false, err
	}
	if !fi.IsDir() {
		return gitBareRepoObserved{}, false, fmt.Errorf("%s exists but is not a bare git repository", s.Path)
	}
	branch := gitUnknown
	out, err := gitDir(c, s.Path, "rev-parse", "--is-bare-repository")
	switch {
	case resource.CommandMissing(err):
	case gitExit(err) == 128 && strings.Contains(resource.Printed(err), "fatal: not a git repository"):
		return gitBareRepoObserved{}, false, fmt.Errorf("%s exists but is not a git repository: remove it, or choose another path", s.Path)
	case err != nil:
		// A repository git cannot open, as one whose config is broken or
		// that a later git made (an unknown extension): git says why.
		return gitBareRepoObserved{}, false, err
	case strings.TrimSpace(out) != "true":
		return gitBareRepoObserved{}, false, fmt.Errorf("%s is a work tree's git directory, not a bare repository", s.Path)
	default:
		if branch, err = readDefaultBranch(c, s.Path); err != nil {
			return gitBareRepoObserved{}, false, err
		}
	}
	owners, err := treeOwners(c, s.Path)
	if err != nil {
		return gitBareRepoObserved{}, false, err
	}
	return gitBareRepoObserved{DefaultBranch: branch, Owners: owners}, true, nil
}

// readDefaultBranch returns the branch the repository's HEAD names, or what
// HEAD holds when it names no branch: another ref, or the commit id it is
// detached at. git reads it, so a reftable repository reads right.
func readDefaultBranch(c *resource.Ctx, path string) (string, error) {
	out, err := gitDir(c, path, "symbolic-ref", "-q", "HEAD")
	if gitExit(err) == 1 { // detached
		out, err = gitDir(c, path, "rev-parse", "-q", "--verify", "HEAD")
	}
	return strings.TrimPrefix(strings.TrimSpace(out), "refs/heads/"), err
}

// Desired runs nothing: it needs neither git nor the user.
func (gitBareRepoImpl) Desired(c *resource.Ctx, s *GitBareRepoSpec) (gitBareRepoObserved, error) {
	return gitBareRepoObserved{DefaultBranch: s.DefaultBranch, Owners: []string{s.User}}, nil
}

// needAccount is the account of user, which must exist.
func needAccount(c *resource.Ctx, user string) (account, error) {
	a, ok, err := lookupAccount(c, user)
	if err == nil && !ok {
		err = fmt.Errorf("user %s does not exist", user)
	}
	return a, err
}

func (gitBareRepoImpl) Create(c *resource.Ctx, s *GitBareRepoSpec, existing *gitBareRepoObserved) (placed, error) {
	return madeAt(s.Path, func() error {
		if existing != nil {
			return convergeBareRepo(c, s, *existing)
		}
		return initBareRepo(c, s)
	})
}

// initBareRepo makes the repository, where Read found nothing.
func initBareRepo(c *resource.Ctx, s *GitBareRepoSpec) error {
	if err := checkParent(s.Path); err != nil {
		return err
	}
	a, err := needAccount(c, s.User)
	if err != nil {
		return err
	}
	if err := needGit(); err != nil {
		return err
	}
	// tend makes the directory and gives it to the user, and git init runs
	// as the user in it (gitWrite): what it finds at the path, should
	// someone who may write the parent put a repository there since Read,
	// runs nothing as root. --initial-branch overrides init.defaultBranch.
	c.Logf("git init --bare %s", s.Path)
	return inNewDir(s.Path, a, func() error {
		return gitWrite(c, s.Path, "init", "--quiet", "--bare", "--initial-branch="+s.DefaultBranch)
	})
}

// inNewDir makes the directory at path, gives it to a, and runs fill, which
// makes a repository in it. When that fails, the directory goes with everything
// in it: the next plan must not adopt half a repository.
func inNewDir(path string, a account, fill func() error) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	d, err := e.mkdir(0o777)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = giveNewDir(d, a); err == nil {
		err = fill()
	}
	if err != nil {
		return errors.Join(err, e.removeAll())
	}
	return nil
}

// giveNewDir gives a the directory d tend just made: its group too, unless
// it took its parent's group (setgid), as ownTree gives groups.
func giveNewDir(d *os.File, a account) error {
	fi, err := d.Stat()
	if err != nil {
		return err
	}
	primary, err := primaryGID(uint32(os.Getuid()))
	if err != nil {
		return err
	}
	return d.Chown(a.UID, ownGID(statOf(fi).Gid, primary, a.GID))
}

func (gitBareRepoImpl) Update(c *resource.Ctx, s *GitBareRepoSpec, cur gitBareRepoObserved, _ placed) error {
	return convergeBareRepo(c, s, cur)
}

// convergeBareRepo points HEAD at the default branch, as the account that
// owns the repository now (gitWrite), then gives the user what tend
// manages of the owners: first, when the owner is root, who does not work
// where the repository is. When cur's owners are other than the user alone,
// that is every entry someone else owns, such as objects root pushed or
// packed. Otherwise, as when ignore_changes keeps them, an entry another
// account owns stays theirs, and only what the HEAD change wrote goes to
// the user.
func convergeBareRepo(c *resource.Ctx, s *GitBareRepoSpec, cur gitBareRepoObserved) error {
	a, err := needAccount(c, s.User)
	if err != nil {
		return err
	}
	if err := needGit(); err != nil {
		return err
	}
	var keep map[string]bool
	if slices.Equal(cur.Owners, []string{s.User}) {
		keep = map[string]bool{}
		err := walkTree(c, s.Path, func(e treeEntry) error {
			if int(e.stat.Uid) != a.UID {
				keep[e.path] = true
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if cur.DefaultBranch != s.DefaultBranch {
		_, uid, err := repoOwner(s.Path)
		if err != nil {
			return err
		}
		if a.UID != 0 && refuseRootWork(s.Path, uid) != nil {
			if err := ownTreeExcept(c, s.Path, a.UID, a.GID, keep); err != nil {
				return err
			}
		}
		if err := gitWrite(c, s.Path, "symbolic-ref", "HEAD", "refs/heads/"+s.DefaultBranch); err != nil {
			return err
		}
	}
	return ownTreeExcept(c, s.Path, a.UID, a.GID, keep)
}

func (gitBareRepoImpl) Delete(c *resource.Ctx, s *GitBareRepoSpec, d placed) error {
	return removeRepo(c, s.Path, d)
}
