package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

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
	"A git checkout that tracks a branch: plan compares it with the branch's latest commit, and apply fetches and checks it out, refusing to overwrite local changes. Removing a checkout tend cloned deletes it; an adopted checkout is left in place.",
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
