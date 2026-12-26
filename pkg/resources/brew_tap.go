package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// BrewTapSpec is a Homebrew tap.
type BrewTapSpec struct {
	Name  string `hcl:"name" json:"name" doc:"Tap name, \"user/repo\", as brew tap prints it: in lowercase, without the \"homebrew-\" of its repository."`
	URL   string `hcl:"url,optional" json:"url,omitempty" doc:"Where git clones it from, for one that is not at https://github.com/<user>/homebrew-<repo>. It holds no credentials: plans show it. Omit it to use GitHub, and to accept the URL of a tap that is there."`
	Trust *bool  `hcl:"trust,optional" json:"trust,omitempty" doc:"Let Homebrew load every formula, cask and command of the tap (brew trust), which runs its code as Homebrew's owner. A brew_package or brew_cask named with its tap needs no trust, but one that depends on others of the tap does. Omit it to leave the trust as it is; a new tap has none."`
}

// brewTapName is a tap's name as brew writes it.
var brewTapName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*/[a-z0-9][a-z0-9_.-]*$`)

func (s *BrewTapSpec) Normalize() error {
	if !brewTapName.MatchString(s.Name) {
		return fmt.Errorf(`name %q must be a tap's name as brew tap prints it, "user/repo" in lowercase, such as "hashicorp/tap"`, s.Name)
	}
	if err := checkTapRepo("name", s.Name); err != nil {
		return err
	}
	if s.URL != "" {
		return checkTapURL(s.URL)
	}
	return nil
}

// checkTapURL checks a URL as git takes it: with a scheme, as host:path, or an
// absolute path.
func checkTapURL(u string) error {
	if strings.HasPrefix(u, "-") || strings.ContainsFunc(u, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) ||
		!strings.Contains(u, ":") && !strings.HasPrefix(u, "/") {
		return fmt.Errorf("url %q must be a URL that git clones from, such as \"https://git.example.com/tools/homebrew-tap.git\"", u)
	}
	scheme, _, ok := strings.Cut(u, "://")
	if !ok {
		return nil
	}
	p, err := url.Parse(u)
	if err != nil {
		return errors.New("url cannot be parsed as a URL")
	}
	_, password := p.User.Password()
	if password || p.User != nil && strings.HasPrefix(scheme, "http") {
		return errors.New("url must not hold credentials: plans show it. Put them in the git credentials of Homebrew's owner")
	}
	return nil
}

// brewTapObserved holds only what the spec sets.
type brewTapObserved struct {
	URL   string `json:"url,omitempty"`
	Trust *bool  `json:"trust,omitempty"`
}

type brewTapImpl struct{}

// BrewTap manages a Homebrew tap.
var BrewTap = resource.Define[BrewTapSpec, brewTapObserved, struct{}]("brew_tap",
	"A Homebrew tap on macOS: a git repository of formulae and casks beside Homebrew's own, for brew_package and brew_cask resources that refer to it. tend clones it and does not update it: brew update does, which upgrades Homebrew too. Removing it deletes the clone and takes the trust back, after the rest of the config is applied, with the formulae from it that were installed only as dependencies and that nothing needs any more; the plan fails while anything else from the tap stays installed.",
	false, brewTapImpl{})

func (brewTapImpl) Systems() []string { return []string{"darwin"} }

func (brewTapImpl) ID(s *BrewTapSpec) string { return s.Name }

// DeleteLast: brew does not remove a tap while something from it is installed,
// and a package that moves to another tap in the same apply no longer refers to
// it.
func (brewTapImpl) DeleteLast() {}

// tapInfo is what brew tap-info --json prints of a tap.
type tapInfo struct {
	Installed bool   `json:"installed"`
	Trusted   bool   `json:"trusted"`
	Remote    string `json:"remote"`
}

func parseTapInfo(out string) (tapInfo, error) {
	var infos []tapInfo
	if err := json.Unmarshal([]byte(out), &infos); err != nil {
		return tapInfo{}, fmt.Errorf("brew tap-info: %w", err)
	}
	if len(infos) != 1 {
		return tapInfo{}, fmt.Errorf("brew tap-info printed %d taps instead of one", len(infos))
	}
	return infos[0], nil
}

// tap reads the tap name. Without the setting, brew asks GitHub whether the
// repository is private.
func (b *homebrew) tap(c *resource.Ctx, name string) (tapInfo, error) {
	out, err := b.ask(c, []string{"HOMEBREW_NO_GITHUB_API=1"}, "tap-info", "--json", name)
	if err != nil {
		return tapInfo{}, err
	}
	return parseTapInfo(out)
}

func (brewTapImpl) Read(c *resource.Ctx, s *BrewTapSpec) (brewTapObserved, bool, error) {
	b, ok, err := openBrew()
	if err != nil || !ok {
		return brewTapObserved{}, false, err
	}
	defer b.Close()
	t, err := b.tap(c, s.Name)
	if err != nil || !t.Installed {
		return brewTapObserved{}, false, err
	}
	return s.observed(t.Remote, t.Trusted), true, nil
}

// observed is what a tap with the remote and the trust shows of what s sets. A
// remote that someone gave the tap can hold credentials, which it leaves out.
func (s *BrewTapSpec) observed(remote string, trusted bool) brewTapObserved {
	var o brewTapObserved
	if s.URL != "" {
		if o.URL = remote; remote != s.URL {
			o.URL = redactGitURLs(remote)
		}
	}
	if s.Trust != nil {
		o.Trust = &trusted
	}
	return o
}

func (brewTapImpl) Desired(c *resource.Ctx, s *BrewTapSpec) (brewTapObserved, error) {
	return brewTapObserved{URL: s.URL, Trust: s.Trust}, nil
}

func (brewTapImpl) Create(c *resource.Ctx, s *BrewTapSpec, existing *brewTapObserved) (struct{}, error) {
	var none struct{}
	if existing != nil {
		return none, (brewTapImpl{}).Update(c, s, *existing, none)
	}
	b, err := needBrew()
	if err != nil {
		return none, err
	}
	defer b.Close()
	args := []string{"tap", s.Name}
	if s.URL != "" {
		args = append(args, s.URL)
	}
	if _, err := b.run(c, args...); err != nil {
		return none, err // brew deletes a clone that failed
	}
	if s.Trust != nil {
		if err := b.trust(c, s.Name, *s.Trust); err != nil {
			_, uerr := b.run(c, "untap", s.Name)
			return none, errors.Join(err, uerr)
		}
	}
	return none, nil
}

// trust has Homebrew trust the tap, or not, when it does not do so yet.
func (b *homebrew) trust(c *resource.Ctx, name string, trust bool) error {
	t, err := b.tap(c, name)
	if err != nil || t.Trusted == trust {
		return err
	}
	verb := "untrust"
	if trust {
		verb = "trust"
	}
	_, err = b.run(c, verb, "--tap", name)
	return err
}

func (brewTapImpl) Update(c *resource.Ctx, s *BrewTapSpec, current brewTapObserved, _ struct{}) error {
	b, err := needBrew()
	if err != nil {
		return err
	}
	defer b.Close()
	trusts := s.Trust != nil && !ignored(c, "trust")
	if current.URL != s.URL {
		if err := b.moveTap(c, s.Name, s.URL, trusts); err != nil {
			return err
		}
	}
	if !trusts {
		return nil
	}
	return b.trust(c, s.Name, *s.Trust)
}

// moveTap gives the tap another URL, and the old one back when brew cannot
// fetch from the new one: git's config as it was, without a command. The old URL
// can hold credentials, which the log and the list of processes would show, and
// brew would fetch from it. Homebrew trusts a tap at its URL, so one that moved
// starts without trust; the old URL loses its trust when that is the
// resource's (trusts).
func (b *homebrew) moveTap(c *resource.Ctx, name, to string, trusts bool) error {
	t, err := b.tap(c, name)
	if err != nil {
		return err
	}
	config, err := b.tapDir(name)
	if err != nil {
		return err
	}
	config += "/.git/config"
	before, ok, err := readFileIn(b.root, config)
	if err == nil && !ok {
		err = fmt.Errorf("%s does not exist: the tap is no git repository", filepath.Join(b.root.Name(), config))
	}
	if err != nil {
		return err
	}
	untrust := trusts && t.Trusted
	if untrust {
		if err := b.trust(c, name, false); err != nil {
			return err
		}
	}
	if _, err = b.run(c, "tap", "--custom-remote", name, to); err == nil {
		return nil
	}
	_, uerr := editFileIn(b.root, config, nil, func([]byte) ([]byte, error) { return before, nil })
	if uerr == nil && untrust {
		uerr = b.trust(c, name, true)
	}
	if uerr != nil {
		err = fmt.Errorf("%w; going back to %s failed: %w", err, redactGitURLs(t.Remote), uerr)
	}
	return err
}

// tapDir is the directory of the tap name, relative to the prefix.
func (b *homebrew) tapDir(name string) (string, error) {
	user, repo, _ := strings.Cut(name, "/")
	for _, dir := range tapDirs {
		dir += "/" + user + "/homebrew-" + repo
		if _, err := b.root.Lstat(dir); err == nil {
			return dir, nil
		} else if !isGone(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("the tap %s has no directory in %s", name, b.root.Name())
}

func (brewTapImpl) Delete(c *resource.Ctx, s *BrewTapSpec, _ struct{}) error {
	b, ok, err := openBrew()
	if err != nil || !ok {
		return err
	}
	defer b.Close()
	t, err := b.tap(c, s.Name)
	if err != nil || !t.Installed {
		return err
	}
	r, err := b.removals(c)
	if err != nil {
		return err
	}
	stay, unneeded := r.fromTap(s.Name, nil)
	if len(stay) > 0 {
		return errors.New(tapInUse(stay))
	}
	if len(unneeded) > 0 {
		if err := b.uninstall(c, unneeded); err != nil {
			return err
		}
	}
	// Homebrew keeps the trust of a tap that is removed, for when it comes
	// back, and knows it by the tap's URL.
	if err := b.trust(c, s.Name, false); err != nil {
		return err
	}
	if _, err := b.run(c, "untap", s.Name); err != nil {
		return errors.Join(err, b.trust(c, s.Name, t.Trusted))
	}
	return nil
}

// fromTap returns the names of what is installed from the tap once the
// packages going are gone: what stays, and the formulae that came as the
// dependencies of others and that nothing needs any more, which go with the tap.
func (r brewRemovals) fromTap(tap string, going []string) (stay, unneeded []string) {
	gone := slices.Clone(going)
	for again := true; again; {
		again = false
		for _, f := range r.formulae {
			if slices.Contains(gone, f.Name) || tapOf(f.Name) != tap || f.OnRequest || f.Pinned || slices.Contains(r.declared, f.Name) {
				continue
			}
			if needed, _ := r.takes([]string{f.Name}, nil); len(without(needed, gone)) == 0 {
				gone, unneeded, again = append(gone, f.Name), append(unneeded, f.Name), true
			}
		}
	}
	for _, f := range r.formulae {
		if tapOf(f.Name) == tap && !slices.Contains(gone, f.Name) {
			stay = append(stay, f.Name)
		}
	}
	for _, k := range r.casks {
		if tapOf(k.Name) == tap && !slices.Contains(gone, k.Name) {
			stay = append(stay, k.Name)
		}
	}
	return stay, unneeded
}

// tapInUse says that what is installed from a tap keeps it.
func tapInUse(from []string) string {
	is := "is"
	if len(from) > 1 {
		is = "are"
	}
	return fmt.Sprintf("the tap cannot be removed: %s %s installed from it", strings.Join(from, ", "), is)
}

// CheckRemovals finds what stays installed from the taps that the plan
// removes. brew_cask and brew_package are asked before it.
func (brewTapImpl) CheckRemovals(c *resource.Ctx, specs []*BrewTapSpec) ([]resource.RemovalCheck, error) {
	checks := make([]resource.RemovalCheck, len(specs))
	b, ok, err := openBrew()
	if err != nil || !ok {
		return checks, err
	}
	defer b.Close()
	r, err := b.removals(c)
	if err != nil {
		return nil, err
	}
	// What the config keeps absent is gone by the time the tap goes.
	going := slices.Concat(*resource.RunValue[[]string](c, brewPlanned), r.keptOff)
	casks := slices.Clone(*resource.RunValue[[]string](c, brewCasksPlanned))
	for _, spec := range c.Declared {
		s, ok := spec.(*BrewCaskSpec)
		if !ok || !s.Absent {
			continue
		}
		k, ok, err := b.cask(s.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			casks = append(casks, k.Name)
		}
	}
	for _, k := range casks {
		going = append(going, k, caskNeeds+k)
	}
	// So is what homebrew purges.
	purged := *resource.RunValue[homebrewObserved](c, homebrewPlanned)
	going = slices.Concat(going, purged.Formulae, purged.Casks)
	for _, k := range purged.Casks {
		going = append(going, caskNeeds+k)
	}
	for i, s := range specs {
		stay, unneeded := r.fromTap(s.Name, going)
		if len(stay) > 0 {
			checks[i] = resource.RemovalCheck{Problem: tapInUse(stay), OrForget: true}
			continue
		}
		checks[i].Takes = unneeded
	}
	return checks, nil
}
