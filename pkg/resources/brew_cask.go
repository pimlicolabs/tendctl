package resources

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// BrewCaskSpec is a Homebrew cask, installed or kept absent.
type BrewCaskSpec struct {
	Name   string `hcl:"name" json:"name" doc:"Cask name, as Homebrew writes it, such as \"firefox\"; for a cask from a tap with the tap in front, such as \"user/repo/app\". Not an old name. The tap must be there: add it with a brew_tap."`
	Absent bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the cask is not installed: uninstall it, and again if it comes back. An app that Homebrew did not install stays. Removing the resource leaves it uninstalled."`
}

func (s *BrewCaskSpec) Normalize() error {
	return checkBrewName(s.Name, "cask", brewCask, "firefox")
}

// brewCaskObserved holds what keeps the cask from being installed as Homebrew
// installs it; with absent, only whether it is gone. Not its version: an app
// that updates itself is not drift.
type brewCaskObserved struct {
	Absent bool `json:"absent,omitempty"`
	// Problems are sentences about its apps.
	Problems []string `json:"problems,omitempty"`
}

type brewCaskImpl struct{}

// BrewCask manages a Homebrew cask.
var BrewCask = resource.Define[BrewCaskSpec, brewCaskObserved, struct{}]("brew_cask",
	"A Homebrew cask on macOS: an app, a font or another thing that its vendor builds, installed, or with absent kept off the host. tend runs brew as the user who owns Homebrew. Any version is accepted, so an app that updates itself is not drift; one that was deleted by hand is installed again. An app that is there without Homebrew is adopted when Homebrew takes it for the cask's (brew install --cask --adopt): it updates itself, or has the cask's version. A cask whose installer needs root runs sudo as Homebrew's owner, and fails when that asks for a password. Removing the resource uninstalls the cask with its app, and leaves the user's settings and data; the cask stays while another cask needs it.",
	false, brewCaskImpl{})

func (brewCaskImpl) Systems() []string { return []string{"darwin"} }

func (brewCaskImpl) ID(s *BrewCaskSpec) string { return s.Name }

// Setting: absent keeps a cask off the host, so there is nothing to delete.
func (brewCaskImpl) Setting(_ *resource.Ctx, s *BrewCaskSpec) bool { return s.Absent }

// DeleteBeforeReplace: two casks can have an app of the same name, such as an
// app and its beta version.
func (brewCaskImpl) DeleteBeforeReplace() {}

// Read reports a cask that is not installed as there when one of its apps is:
// someone installed it without Homebrew.
func (brewCaskImpl) Read(c *resource.Ctx, s *BrewCaskSpec) (brewCaskObserved, bool, error) {
	b, there, err := openBrew()
	if err != nil {
		return brewCaskObserved{}, false, err
	}
	if !there {
		return brewCaskObserved{Absent: s.Absent}, s.Absent, nil
	}
	defer b.Close()
	k, ok, err := b.cask(s.Name)
	switch {
	case err != nil:
		return brewCaskObserved{}, false, err
	case s.Absent:
		// The resource is the absence: it always exists.
		return brewCaskObserved{Absent: !ok}, true, nil
	}
	var o brewCaskObserved
	if ok {
		for _, app := range k.Missing {
			o.Problems = append(o.Problems, app+" is missing")
		}
		return o, true, nil
	}
	apps, err := b.appsOf(c, s.Name)
	if err != nil {
		return brewCaskObserved{}, false, err
	}
	for _, app := range apps {
		if isThere(app) {
			o.Problems = append(o.Problems, app+" is there, but Homebrew did not install it")
		}
	}
	return o, len(o.Problems) > 0, nil
}

// appsOf returns the paths that the apps of the cask name go to, from brew's
// copy of its index. None for a cask that brew does not know there, or of a
// tap it does not trust: brew install says so.
func (b *homebrew) appsOf(c *resource.Ctx, name string) ([]string, error) {
	out, err := b.ask(c, nil, "info", "--json=v2", "--cask", name)
	if refused(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return caskInfoApps(out, name)
}

// caskInfoApps reads the apps' paths from what brew info --json=v2 prints for
// the cask name, and refuses a name that the cask had before.
func caskInfoApps(out, name string) ([]string, error) {
	var info struct {
		Casks []struct {
			FullToken string                       `json:"full_token"`
			Artifacts []map[string]json.RawMessage `json:"artifacts"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return nil, fmt.Errorf("brew info: %w", err)
	}
	if len(info.Casks) == 0 {
		return nil, nil
	}
	k := info.Casks[0]
	if k.FullToken != name {
		return nil, fmt.Errorf("the cask %s is called %s now: write name = %q", name, k.FullToken, k.FullToken)
	}
	var apps []string
	for _, a := range k.Artifacts {
		var target string
		if a["app"] != nil && json.Unmarshal(a["target"], &target) == nil && filepath.IsAbs(target) {
			apps = append(apps, target)
		}
	}
	return apps, nil
}

func (brewCaskImpl) Desired(c *resource.Ctx, s *BrewCaskSpec) (brewCaskObserved, error) {
	return brewCaskObserved{Absent: s.Absent}, nil
}

func (brewCaskImpl) Create(c *resource.Ctx, s *BrewCaskSpec, existing *brewCaskObserved) (struct{}, error) {
	var none struct{}
	if existing != nil {
		return none, (brewCaskImpl{}).Update(c, s, *existing, none)
	}
	b, err := needBrew()
	if err != nil {
		return none, err
	}
	defer b.Close()
	return none, b.installCask(c, s.Name)
}

// installCask installs a cask that is not installed. brew takes back what it
// did when that fails.
func (b *homebrew) installCask(c *resource.Ctx, name string, flags ...string) error {
	if err := b.needTap(c, name); err != nil {
		return err
	}
	out, err := b.install(c, append(append([]string{"--cask"}, flags...), name)...)
	if err != nil {
		return err
	}
	return b.checkCask(name, true, out)
}

// checkCask is an error unless the cask is installed, or is not, after a brew
// command that said it was done and printed out.
func (b *homebrew) checkCask(name string, want bool, out string) error {
	_, ok, err := b.cask(name)
	switch {
	case err != nil || ok == want:
		return err
	case want:
		return fmt.Errorf("brew did not install %s:\n%s", name, strings.TrimSpace(out))
	}
	return fmt.Errorf("brew uninstall left %s:\n%s", name, strings.TrimSpace(out))
}

func (brewCaskImpl) Update(c *resource.Ctx, s *BrewCaskSpec, current brewCaskObserved, _ struct{}) error {
	if current.Absent == s.Absent && len(current.Problems) == 0 {
		return nil
	}
	b, err := needBrew()
	if err != nil {
		return err
	}
	defer b.Close()
	k, ok, err := b.cask(s.Name)
	switch {
	case err != nil:
		return err
	case s.Absent && ok:
		return b.uninstallCask(c, k)
	case s.Absent:
		return nil
	case !ok:
		err := b.installCask(c, s.Name, "--adopt")
		if err != nil && strings.Contains(err.Error(), "is different from the one being installed") {
			err = fmt.Errorf("%w\nUpdate the app that is there to the cask's version, or remove it, and apply again", err)
		}
		return err
	case len(k.Missing) == 0:
		return nil
	}
	out, err := b.run(c, "reinstall", "--cask", k.Name)
	if err != nil {
		return err
	}
	return b.checkCask(s.Name, true, out)
}

// uninstallCask uninstalls the cask. brew refuses while another cask needs it.
func (b *homebrew) uninstallCask(c *resource.Ctx, k cask) error {
	out, err := b.run(c, "uninstall", "--cask", k.Name)
	if err != nil {
		return err
	}
	return b.checkCask(k.Name, false, out)
}

func (brewCaskImpl) Delete(c *resource.Ctx, s *BrewCaskSpec, _ struct{}) error {
	if s.Absent {
		return nil
	}
	b, ok, err := openBrew()
	if err != nil || !ok {
		return err
	}
	defer b.Close()
	k, ok, err := b.cask(s.Name)
	if err != nil || !ok {
		return err
	}
	all, err := b.casks()
	if err != nil {
		return err
	}
	if by := needCask(all, k.Name); len(by) > 0 {
		c.Logf("keeping %s: %s needs it", s.Name, strings.Join(by, ", "))
		return nil
	}
	return b.uninstallCask(c, k)
}

// needCask returns the names of the casks that need the cask name.
func needCask(all []cask, name string) []string {
	var by []string
	for _, k := range all {
		if k.Name != name && len(without([]string{name}, k.Casks)) == 0 {
			by = append(by, k.Name)
		}
	}
	return by
}

// brewCasksPlanned is the key of the run's value that holds the names of the
// casks that the plan removes.
const brewCasksPlanned = "brew_cask planned removals"

// CheckRemovals finds the casks that stay for another one, and notes the
// others for brew_tap.
func (brewCaskImpl) CheckRemovals(c *resource.Ctx, specs []*BrewCaskSpec) ([]resource.RemovalCheck, error) {
	planned := resource.RunValue[[]string](c, brewCasksPlanned)
	*planned = nil
	for _, s := range specs {
		if !s.Absent {
			*planned = append(*planned, s.Name)
		}
	}
	return make([]resource.RemovalCheck, len(specs)), nil
}
