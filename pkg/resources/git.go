package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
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
	return nil
}

type gitConfigObserved struct {
	Values []string `json:"values"`
}

type gitConfigData struct {
	// Original holds an adopted key's values.
	Original []string `json:"original,omitempty"`
}

type gitConfigImpl struct{}

// GitConfig manages a key of a user's global git config.
var GitConfig = resource.Define[GitConfigSpec, gitConfigObserved, gitConfigData]("git_config",
	"A key of a user's global git config, with one value or a list. Removing it unsets the key, or restores the values it had before tend managed it.",
	false, gitConfigImpl{})

func (gitConfigImpl) ID(s *GitConfigSpec) string { return s.User + ": " + s.Key }

func gitAs(c *resource.Ctx, user string, args ...string) (string, error) {
	return c.Run(resource.Command{Name: "git", Args: args, User: asUser(user)})
}

// asUser returns the user to switch to for running a command as name: none
// when tend already runs as name.
func asUser(name string) string {
	if cur, err := currentUser(); err == nil && cur == name {
		return ""
	}
	return name
}

func (gitConfigImpl) Read(c *resource.Ctx, s *GitConfigSpec) (gitConfigObserved, bool, error) {
	out, err := gitAs(c, s.User, "config", "--global", "--get-all", s.Key)
	var exit *exec.ExitError
	if (errors.As(err, &exit) && exit.ExitCode() == 1) || resource.UserMissing(err) {
		return gitConfigObserved{}, false, nil // not set
	}
	if err != nil {
		return gitConfigObserved{}, false, err
	}
	return gitConfigObserved{Values: strings.Split(strings.TrimSuffix(out, "\n"), "\n")}, true, nil
}

func (gitConfigImpl) Desired(c *resource.Ctx, s *GitConfigSpec) (gitConfigObserved, error) {
	return gitConfigObserved{Values: s.Values}, nil
}

func (gitConfigImpl) Create(c *resource.Ctx, s *GitConfigSpec, existing *gitConfigObserved) (gitConfigData, error) {
	var d gitConfigData
	if existing != nil {
		d.Original = existing.Values
	}
	return d, setGitConfig(c, s.User, s.Key, s.Values)
}

func (gitConfigImpl) Update(c *resource.Ctx, s *GitConfigSpec, _ gitConfigObserved, _ gitConfigData) error {
	return setGitConfig(c, s.User, s.Key, s.Values)
}

// setGitConfig replaces all values of key; no values unsets it.
func setGitConfig(c *resource.Ctx, user, key string, values []string) error {
	_, err := gitAs(c, user, "config", "--global", "--unset-all", key)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 5) { // 5: not set
		return err
	}
	for _, v := range values {
		if _, err := gitAs(c, user, "config", "--global", "--add", key, v); err != nil {
			return err
		}
	}
	return nil
}

func (gitConfigImpl) Delete(c *resource.Ctx, s *GitConfigSpec, own state.Ownership, d gitConfigData) error {
	if own == state.Adopted {
		return setGitConfig(c, s.User, s.Key, d.Original)
	}
	return setGitConfig(c, s.User, s.Key, nil)
}

// GitRepoSpec is a git checkout that tracks a branch.
type GitRepoSpec struct {
	URL    string `hcl:"url" json:"url" doc:"Repository URL."`
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the checkout. Its parent directory must exist."`
	Branch string `hcl:"branch,optional" json:"branch" doc:"Branch to track: every apply moves the checkout to the branch's latest commit. Default \"main\"."`
	User   string `hcl:"user,optional" json:"user" doc:"Clone and update as this user, who owns the checkout and whose git credentials are used. Default \"root\"."`
}

func (s *GitRepoSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.URL == "" {
		return errors.New("url must not be empty")
	}
	if s.Branch == "" {
		s.Branch = "main"
	}
	if s.User == "" {
		s.User = "root"
	}
	return checkAccountName("user", s.User)
}

type gitRepoObserved struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

type gitRepoData struct{}

type gitRepoImpl struct{}

// GitRepo manages a git checkout.
var GitRepo = resource.Define[GitRepoSpec, gitRepoObserved, gitRepoData]("git_repo",
	"A git checkout that tracks a branch: plan compares it with the branch's latest commit, and apply fetches and checks it out, refusing to overwrite local changes. Removing a checkout tend cloned deletes it; an adopted checkout is left in place. For a repository to push to, use git_bare_repo.",
	true, gitRepoImpl{})

func (gitRepoImpl) ID(s *GitRepoSpec) string { return s.Path }

func (gitRepoImpl) Read(c *resource.Ctx, s *GitRepoSpec) (gitRepoObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return gitRepoObserved{}, false, err
	}
	if _, err := os.Stat(s.Path + "/.git"); err != nil {
		return gitRepoObserved{}, false, fmt.Errorf("%s exists but is not a git checkout", s.Path)
	}
	commit, err := gitAs(c, s.User, "-C", s.Path, "rev-parse", "HEAD")
	if err != nil {
		return gitRepoObserved{}, false, err
	}
	url, err := gitAs(c, s.User, "-C", s.Path, "config", "--get", "remote.origin.url")
	if err != nil {
		return gitRepoObserved{}, false, err
	}
	return gitRepoObserved{URL: strings.TrimSpace(url), Commit: strings.TrimSpace(commit)}, true, nil
}

// Desired asks the remote for the branch's latest commit. A checkout that
// does not exist yet is cloned without asking first: the credentials it
// needs may be set up earlier in the same apply.
func (gitRepoImpl) Desired(c *resource.Ctx, s *GitRepoSpec) (gitRepoObserved, error) {
	o := gitRepoObserved{URL: s.URL, Commit: "latest commit of " + s.Branch}
	if _, err := os.Stat(s.Path); err != nil {
		return o, nil
	}
	// The branch's latest commit is the desired state: without it there is
	// nothing to plan against, so the plan fails rather than plan a change.
	out, err := gitAs(c, s.User, "ls-remote", s.URL, "refs/heads/"+s.Branch)
	f := strings.Fields(out)
	if err != nil || len(f) == 0 {
		return o, fmt.Errorf("find the latest commit of %s on %s: %s", s.Branch, s.URL, errOrMissing(err, s.Branch))
	}
	o.Commit = f[0]
	return o, nil
}

func errOrMissing(err error, branch string) string {
	if err != nil {
		return strings.SplitN(err.Error(), "\n", 2)[0]
	}
	return "no branch " + branch
}

func (gitRepoImpl) Create(c *resource.Ctx, s *GitRepoSpec, existing *gitRepoObserved) (gitRepoData, error) {
	if existing != nil {
		return gitRepoData{}, updateRepo(c, s, *existing)
	}
	c.Logf("git clone %s", s.URL)
	_, err := gitAs(c, s.User, "clone", "--branch", s.Branch, s.URL, s.Path)
	return gitRepoData{}, err
}

func (gitRepoImpl) Update(c *resource.Ctx, s *GitRepoSpec, cur gitRepoObserved, _ gitRepoData) error {
	return updateRepo(c, s, cur)
}

// updateRepo points origin at the URL and checks out the branch's latest
// commit. git refuses to overwrite local changes, so the apply fails
// instead of losing work.
func updateRepo(c *resource.Ctx, s *GitRepoSpec, cur gitRepoObserved) error {
	if cur.URL != s.URL {
		if _, err := gitAs(c, s.User, "-C", s.Path, "remote", "set-url", "origin", s.URL); err != nil {
			return err
		}
	}
	remote := "refs/remotes/origin/" + s.Branch
	if _, err := gitAs(c, s.User, "-C", s.Path, "fetch", "origin", "+refs/heads/"+s.Branch+":"+remote); err != nil {
		return err
	}
	_, err := gitAs(c, s.User, "-C", s.Path, "checkout", "-B", s.Branch, remote)
	return err
}

func (gitRepoImpl) Delete(c *resource.Ctx, s *GitRepoSpec, own state.Ownership, _ gitRepoData) error {
	if own == state.Adopted {
		return nil
	}
	return removeTree(s.Path)
}

// GitBareRepoSpec is an empty bare repository that people push to.
type GitBareRepoSpec struct {
	Path          string `hcl:"path" json:"path" doc:"Absolute path of the repository, such as \"/srv/git/app.git\". Its parent directory must exist."`
	User          string `hcl:"user,optional" json:"user" doc:"Owns the repository and everything in it: people push to it as this user. An entry in its previous owner's primary group gets this user's; any other group, such as a shared repository's, stays. An entry this user may not read, in a directory others may write, could have been moved in to get it: it stays as it is, and the apply fails naming it. Default \"root\"."`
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
	return checkBranchName("default_branch", s.DefaultBranch)
}

// checkBranchName checks name against the rules of git check-ref-format
// --branch: no component that starts with "." or ends in ".lock"; no "..",
// "@{", "\", blank, control character or any of ~^:?*[; no leading,
// trailing or doubled "/"; no trailing "."; no leading "-". HEAD and names
// that start with refs/ are refused too, though git init takes them: they
// would make refs/heads/HEAD and refs/heads/refs/..., not the branch meant.
// So is a component longer than maxRefComponent, which check-ref-format
// takes but git cannot store. attr starts the error.
func checkBranchName(attr, name string) error {
	bad := name == "" || name == "HEAD" || strings.HasPrefix(name, "refs/") ||
		strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, " \\~^:?*[") ||
		strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f })
	for _, part := range strings.Split(name, "/") {
		bad = bad || part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock")
	}
	if bad {
		return fmt.Errorf("%s %q must be a branch name, such as \"main\"", attr, name)
	}
	for _, part := range strings.Split(name, "/") {
		if len(part) > maxRefComponent {
			return fmt.Errorf("%s %q must be a branch name of at most %d bytes between slashes: git keeps each part of it as a file name", attr, name, maxRefComponent)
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

type gitBareRepoData struct {
	// Head is an adopted repository's HEAD: "refs/heads/master", or a
	// commit id when detached.
	Head string `json:"head,omitempty"`
	// Owner is an adopted repository directory's "uid:gid". Set, it means
	// Create found the repository there, so removal restores it rather than
	// deletes it, whatever the plan recorded.
	Owner string `json:"owner,omitempty"`
}

type gitBareRepoImpl struct{}

// GitBareRepo manages a bare git repository to push to.
var GitBareRepo = resource.Define[GitBareRepoSpec, gitBareRepoObserved, gitBareRepoData]("git_bare_repo",
	"A bare git repository to push to, such as /srv/git/app.git: created empty with git init --bare and owned by one user, as whom people push to it, over SSH (user@host:/srv/git/app.git) or by path. tend manages its default branch and that the user owns everything in it, not what is pushed; its hooks are file resources in its hooks directory. Removing a repository tend created deletes it with everything pushed to it: use lifecycle { prevent_destroy = true } or on_remove = \"forget\" to keep it. Removing an adopted one restores its default branch and owner, and keeps its content.",
	true, gitBareRepoImpl{})

// errGitMissing is Create's error while git is not installed.
var errGitMissing = fmt.Errorf("%s is not installed: install it first, with apt_package %q (Debian family) or dnf_package %q (RHEL family) in depends_on", "git", "git", "git-core")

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
// writes (reference-transaction on update-ref, and on symbolic-ref from
// 2.46): the hooks directory's, or, in recent git (2.56, not 2.52), one the
// config names (hook.<name>.command), which core.hooksPath does not turn
// off. Whoever owns the repository controls both, so as root its owner's
// code would run as root. Its owner runs nothing it could not run itself;
// git's safe.directory trusts that same account.
func gitWrite(c *resource.Ctx, path string, args ...string) error {
	owner, err := repoOwner(path)
	if err != nil {
		return err
	}
	_, err = gitAs(c, owner, append([]string{"--git-dir=" + path}, args...)...)
	return err
}

// repoOwner is the name of the account that owns the repository's
// directory at path, not following a link.
func repoOwner(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	uid := fi.Sys().(*syscall.Stat_t).Uid
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return "", fmt.Errorf("%s belongs to uid %d, which has no account: tend runs git in a repository as the account that owns it; change its owner by hand", path, uid)
	}
	return u.Username, nil
}

// gitExit is the exit status of a git command that ran and failed, or -1.
func gitExit(err error) int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return -1
}

// Read reports the repository absent while git is missing: the same apply
// may install it. Anything at the path that is not a bare repository is an
// error, never adopted.
func (gitBareRepoImpl) Read(c *resource.Ctx, s *GitBareRepoSpec) (gitBareRepoObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return gitBareRepoObserved{}, false, err
	}
	if !fi.IsDir() {
		return gitBareRepoObserved{}, false, fmt.Errorf("%s exists but is not a bare git repository", s.Path)
	}
	out, err := gitDir(c, s.Path, "rev-parse", "--is-bare-repository")
	switch {
	case resource.CommandMissing(err):
		return gitBareRepoObserved{}, false, nil
	case gitExit(err) == 128 && strings.Contains(err.Error(), "fatal: not a git repository"):
		return gitBareRepoObserved{}, false, fmt.Errorf("%s exists but is not a git repository: remove it, or choose another path", s.Path)
	case err != nil:
		// A repository git cannot open, as one whose config is broken or
		// that a later git made (an unknown extension): git says why.
		return gitBareRepoObserved{}, false, err
	case strings.TrimSpace(out) != "true":
		return gitBareRepoObserved{}, false, fmt.Errorf("%s is a work tree's git directory, not a bare repository", s.Path)
	}
	head, err := readHead(c, s.Path)
	if err != nil {
		return gitBareRepoObserved{}, false, err
	}
	owners, err := treeOwners(c, s.Path)
	if err != nil {
		return gitBareRepoObserved{}, false, err
	}
	return gitBareRepoObserved{DefaultBranch: headBranch(head), Owners: owners}, true, nil
}

// readHead returns what the repository's HEAD holds: the ref it names, such
// as "refs/heads/main", or the commit id when it is detached. git reads it,
// so a reftable repository reads right.
func readHead(c *resource.Ctx, path string) (string, error) {
	out, err := gitDir(c, path, "symbolic-ref", "-q", "HEAD")
	if gitExit(err) == 1 { // detached
		out, err = gitDir(c, path, "rev-parse", "-q", "--verify", "HEAD")
	}
	return strings.TrimSpace(out), err
}

// headBranch is the default branch a HEAD names: the branch, or what HEAD
// holds when it names no branch.
func headBranch(head string) string {
	if b, ok := strings.CutPrefix(head, "refs/heads/"); ok {
		return b
	}
	return head
}

// setHeadArgs are the git arguments that put head back into HEAD: a ref
// through symbolic-ref, a commit id through update-ref.
func setHeadArgs(head string) []string {
	if strings.HasPrefix(head, "refs/") {
		return []string{"symbolic-ref", "HEAD", head}
	}
	return []string{"update-ref", "--no-deref", "HEAD", head}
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

func (gitBareRepoImpl) Create(c *resource.Ctx, s *GitBareRepoSpec, existing *gitBareRepoObserved) (gitBareRepoData, error) {
	if existing != nil {
		return adoptBareRepo(c, s, *existing)
	}
	if err := checkParent(s.Path); err != nil {
		return gitBareRepoData{}, err
	}
	a, err := needAccount(c, s.User)
	if err != nil {
		return gitBareRepoData{}, err
	}
	if _, err := exec.LookPath("git"); err != nil {
		// What is at the path, which Read could not inspect, stays as it was.
		return gitBareRepoData{}, errGitMissing
	}
	// tend makes the directory and gives it to the user, and git init runs
	// as the user in it (gitWrite): what it finds at the path, should
	// someone who may write the parent put a repository there since Read,
	// runs nothing as root. --initial-branch overrides init.defaultBranch.
	c.Logf("git init --bare %s", s.Path)
	if err := os.Mkdir(s.Path, 0o777); err != nil {
		return gitBareRepoData{}, err
	}
	err = giveNewDir(s.Path, a)
	if err == nil {
		err = gitWrite(c, s.Path, "init", "--quiet", "--bare", "--initial-branch="+s.DefaultBranch)
	}
	if err != nil {
		// Everything at the path is what Create made: the next plan must
		// not adopt half a repository.
		return gitBareRepoData{}, errors.Join(err, removeTree(s.Path))
	}
	return gitBareRepoData{}, nil
}

// giveNewDir gives a the directory tend just made at path, not following a
// link: its group too, unless it took its parent's group (setgid), as
// ownTree gives groups.
func giveNewDir(path string, a account) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	gid := ownGID(fi.Sys().(*syscall.Stat_t).Gid, primaryGID(uint32(os.Getuid())), a.GID)
	return os.Lchown(path, a.UID, gid)
}

// adoptBareRepo records the HEAD and owner of the repository found at the
// path, then converges it. A failure puts back what converging changed:
// HEAD, and the owner and group of every entry that was there.
func adoptBareRepo(c *resource.Ctx, s *GitBareRepoSpec, cur gitBareRepoObserved) (gitBareRepoData, error) {
	a, err := needAccount(c, s.User)
	if err != nil {
		return gitBareRepoData{}, err
	}
	head, err := readHead(c, s.Path)
	if err != nil {
		return gitBareRepoData{}, err
	}
	ids, err := treeIDs(c, s.Path)
	if err != nil {
		return gitBareRepoData{}, err
	}
	dir := ids[s.Path]
	d := gitBareRepoData{Head: head, Owner: fmt.Sprintf("%d:%d", dir[0], dir[1])}
	if err := convergeBareRepo(c, s, cur, a); err != nil {
		return gitBareRepoData{}, errors.Join(err, restoreHead(c, s.Path, head), setTreeIDs(c, s.Path, ids))
	}
	return d, nil
}

func (gitBareRepoImpl) Update(c *resource.Ctx, s *GitBareRepoSpec, cur gitBareRepoObserved, _ gitBareRepoData) error {
	a, err := needAccount(c, s.User)
	if err != nil {
		return err
	}
	return convergeBareRepo(c, s, cur, a)
}

// convergeBareRepo points HEAD at the default branch, as the account that
// owns the repository now (gitWrite), then gives the user what tend
// manages of the owners. When cur's owners are other than the user alone,
// that is every entry someone else owns, such as objects root pushed or
// packed. Otherwise, as when ignore_changes keeps them, an entry another
// account owns stays theirs, and only what the HEAD change wrote goes to
// the user.
func convergeBareRepo(c *resource.Ctx, s *GitBareRepoSpec, cur gitBareRepoObserved, a account) error {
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
		if err := gitWrite(c, s.Path, "symbolic-ref", "HEAD", "refs/heads/"+s.DefaultBranch); err != nil {
			return err
		}
	}
	return ownTreeExcept(c, s.Path, a.UID, a.GID, keep)
}

func (gitBareRepoImpl) Delete(c *resource.Ctx, s *GitBareRepoSpec, own state.Ownership, d gitBareRepoData) error {
	if deletesRepo(own, d) {
		return removeTree(s.Path)
	}
	return restoreBareRepo(c, s.Path, d)
}

// deletesRepo reports whether removal deletes the repository: tend made
// it. A recorded owner means Create found it there, also when the plan,
// made while git was missing, could not see it and recorded it as owned.
func deletesRepo(own state.Ownership, d gitBareRepoData) bool {
	return own != state.Adopted && d.Owner == ""
}

// restoreBareRepo puts back the HEAD and owner d recorded, each only when
// it differs now; the content stays. A repository already gone is left so.
func restoreBareRepo(c *resource.Ctx, path string, d gitBareRepoData) error {
	if fi, err := lstat(path); err != nil || fi == nil {
		return err
	}
	if d.Head != "" {
		if err := restoreHead(c, path, d.Head); err != nil {
			return err
		}
	}
	if d.Owner == "" {
		return nil
	}
	uid, gid, ok := strings.Cut(d.Owner, ":")
	u, uerr := strconv.Atoi(uid)
	g, gerr := strconv.Atoi(gid)
	if !ok || uerr != nil || gerr != nil {
		return fmt.Errorf("recorded owner %q of %s is not uid:gid", d.Owner, path)
	}
	// Everything, also what was pushed since and the HEAD just written.
	return ownTree(c, path, u, g)
}

// restoreHead puts head, a ref or a commit id, back into the repository's
// HEAD when HEAD holds something else now. A commit HEAD alone held is
// pruned by gc once HEAD left it: that cannot be restored.
func restoreHead(c *resource.Ctx, path, head string) error {
	now, err := readHead(c, path)
	if resource.CommandMissing(err) {
		// The repository stays, and only git can read and restore its HEAD.
		return fmt.Errorf("%s is needed to remove %s: remove it before %s (depends_on), or set lifecycle { on_remove = \"forget\" }",
			"git", fmt.Sprintf("git_bare_repo %q", path), "the git or git-core package")
	}
	if err != nil || now == head {
		return err
	}
	if !strings.HasPrefix(head, "refs/") {
		_, err := gitDir(c, path, "rev-parse", "-q", "--verify", head+"^{commit}")
		if gitExit(err) == 1 {
			return fmt.Errorf("cannot restore %s: %s; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it",
				fmt.Sprintf("the HEAD of git_bare_repo %q", path), "commit "+head+", at which it was detached, is no longer in the repository")
		}
		if err != nil {
			return err
		}
	}
	return gitWrite(c, path, setHeadArgs(head)...)
}
