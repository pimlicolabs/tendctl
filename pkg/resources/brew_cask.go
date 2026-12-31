package resources

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// BrewCaskSpec is a Homebrew cask, installed or kept absent.
type BrewCaskSpec struct {
	Name   string `hcl:"name" json:"name" plural:"names" doc:"Cask name, as Homebrew writes it, such as \"firefox\"; for a cask from a tap with the tap in front, such as \"user/repo/app\". Not an old name. The tap must be there: add it with a brew_tap."`
	Absent bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the cask is not installed: uninstall it, and again if it comes back. An app that Homebrew did not install stays. Casks that need it go with it when the config keeps them absent too, or homebrew purges them; while any other needs it, it fails, removing nothing. Removing the resource leaves it uninstalled."`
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
	"A Homebrew cask on macOS: an app, a font or another thing that its vendor builds, installed, or with absent kept off the host. tend runs brew as the user who owns Homebrew. Any version is accepted, so an app that updates itself is not drift; one that was deleted by hand is installed again, as is a cask whose command was. An app that is there without Homebrew is adopted when Homebrew takes it for the cask's (brew install --cask --adopt): it updates itself, or has the cask's version; an app of another cask is not. A cask whose installer needs root runs sudo as Homebrew's owner, and fails when that asks for a password. Removing the resource uninstalls the cask with its app, and leaves the user's settings and data; the cask stays while another cask needs it.",
	false, brewCaskImpl{})

func (brewCaskImpl) Systems() []string { return []string{"darwin"} }

func (brewCaskImpl) ID(s *BrewCaskSpec) string { return s.Name }

// Setting: absent keeps a cask off the host, so there is nothing to delete.
func (brewCaskImpl) Setting(_ *resource.Ctx, s *BrewCaskSpec) bool { return s.Absent }

// DeleteBeforeReplace: two casks can have an app of the same name, such as an
// app and its beta version.
func (brewCaskImpl) DeleteBeforeReplace() {}

// Read reports a cask that is not installed as there when one of its apps is,
// and is no other cask's: someone installed it without Homebrew.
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
	all, err := b.casks()
	if err != nil {
		return brewCaskObserved{}, false, err
	}
	for _, app := range apps {
		if isThere(app) && appOwner(all, app) == "" {
			o.Problems = append(o.Problems, app+" is there, but Homebrew did not install it")
		}
	}
	return o, len(o.Problems) > 0, nil
}

// appOwner is the name of the installed cask that has the app at path, or "".
func appOwner(all []cask, path string) string {
	for _, k := range all {
		if slices.ContainsFunc(k.Apps, func(app string) bool { return resource.SameName(app, path) }) {
			return k.Name
		}
	}
	return ""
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
	return caskInfoApps(c, out, name)
}

// caskInfoApps reads the apps' paths from what brew info --json=v2 prints for
// the cask name, and refuses a name that the cask had before.
func caskInfoApps(c *resource.Ctx, out, name string) ([]string, error) {
	var info struct {
		Casks []struct {
			FullToken string                       `json:"full_token"`
			Artifacts []map[string]json.RawMessage `json:"artifacts"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return nil, c.Misread("brew", fmt.Errorf("brew info: %w", err))
	}
	if len(info.Casks) == 0 {
		return nil, nil
	}
	k := info.Casks[0]
	if k.FullToken != name {
		is := c.Shown(k.FullToken)
		return nil, fmt.Errorf("the cask %s is called %s now: write name = %q", name, is, is)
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
	return none, b.installCask(c, s.Name, false)
}

// installCask installs a cask that is not installed. brew would adopt the app of
// another cask too, and removing either would then delete it for both.
func (b *homebrew) installCask(c *resource.Ctx, name string, adopt bool) error {
	if err := b.needTap(c, name); err != nil {
		return err
	}
	apps, err := b.appsOf(c, name)
	if err != nil {
		return err
	}
	all, err := b.casks()
	if err != nil {
		return err
	}
	for _, app := range apps {
		if owner := appOwner(all, app); owner != "" && isThere(app) {
			return fmt.Errorf("%s belongs to the cask %s: remove that one first, or drop %s", app, owner, name)
		}
	}
	options := []string{"--cask"}
	if adopt {
		options = append(options, "--adopt")
	}
	out, err := b.install(c, name, options...)
	switch {
	case err == nil:
		return b.checkCask(c, name, true, out)
	case adopt:
		return err // an app that was there before is not tend's to delete
	}
	return b.dropHalf(c, name, err)
}

// dropHalf uninstalls the cask that an install, which failed with err, left
// without a receipt: brew takes back what it did when an install fails, but not
// when it is interrupted. Then it leaves the app, and the cask, which a next plan
// would take for installed.
func (b *homebrew) dropHalf(c *resource.Ctx, name string, err error) error {
	k, ok, rerr := b.cask(name)
	if rerr == nil && ok && k.Bare {
		rerr = b.uninstallCask(c, k)
	}
	if rerr != nil {
		err = fmt.Errorf("%w; undoing it failed: %w", err, rerr)
	}
	return err
}

// checkCask is an error unless the cask is installed, or is not, after a brew
// command that said it was done and printed out.
func (b *homebrew) checkCask(c *resource.Ctx, name string, want bool, out string) error {
	_, ok, err := b.cask(name)
	switch {
	case err != nil || ok == want:
		return err
	case want:
		return fmt.Errorf("brew did not install %s:\n%s", name, c.Shown(strings.TrimSpace(out)))
	}
	return fmt.Errorf("brew uninstall left %s:\n%s", name, c.Shown(strings.TrimSpace(out)))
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
		return b.keepOffCask(c, k)
	case s.Absent:
		return nil
	case !ok:
		err := b.installCask(c, s.Name, true)
		if err != nil && strings.Contains(resource.Printed(err), "is different from the one being installed") {
			err = fmt.Errorf("%w\nUpdate the app that is there to the cask's version, or remove it, and apply again", err)
		}
		return err
	case len(k.Missing) == 0:
		return nil
	}
	out, err := b.run(c, "reinstall", "--cask", k.Name)
	if err != nil && !k.Bare {
		return b.dropHalf(c, s.Name, err)
	}
	if err != nil {
		return err
	}
	if err := b.checkCask(c, s.Name, true, out); err != nil {
		return err
	}
	if k, _, err = b.cask(s.Name); err == nil && len(k.Missing) > 0 {
		err = fmt.Errorf("brew reinstall did not bring back %s:\n%s", strings.Join(k.Missing, ", "), c.Shown(strings.TrimSpace(out)))
	}
	return err
}

// keepOffCask uninstalls the cask for absent, with the casks that need it and go
// in this run too.
func (b *homebrew) keepOffCask(c *resource.Ctx, k cask) error {
	r, err := b.removals(c)
	if err != nil {
		return err
	}
	going, staying := r.needCask(k.Name)
	if len(staying) > 0 {
		return fmt.Errorf("%s is needed by the cask %s: remove those too, or drop absent", k.Name, strings.Join(staying, ", "))
	}
	return b.uninstallCasks(c, append(going, k.Name))
}

// uninstallCask uninstalls the cask. brew refuses while another cask needs it.
func (b *homebrew) uninstallCask(c *resource.Ctx, k cask) error {
	out, err := b.run(c, "uninstall", "--cask", k.Name)
	if err != nil {
		return err
	}
	return b.checkCask(c, k.Name, false, out)
}

// uninstallCasks uninstalls the casks that are installed, each before those that
// it needs.
func (b *homebrew) uninstallCasks(c *resource.Ctx, names []string) error {
	for len(names) > 0 {
		all, err := b.casks()
		if err != nil {
			return err
		}
		i := max(0, slices.IndexFunc(names, func(name string) bool { return len(needCask(all, name)) == 0 }))
		if k, ok, err := b.cask(names[i]); err != nil {
			return err
		} else if ok {
			if err := b.uninstallCask(c, k); err != nil {
				return err
			}
		}
		names = slices.Delete(names, i, i+1)
	}
	return nil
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
	// The config has it by the name that Homebrew gave it since.
	if to, ok := c.Replacement.(*BrewCaskSpec); ok && !to.Absent && to.Name == k.Name {
		c.Logf("keeping %s: it is called %s now", s.Name, k.Name)
		c.Left = true
		return nil
	}
	r, err := b.removals(c)
	if err != nil {
		return err
	}
	going, staying := r.needCask(k.Name)
	if len(staying) > 0 {
		c.Logf("keeping %s: %s needs it", s.Name, strings.Join(staying, ", "))
		return nil
	}
	return b.uninstallCasks(c, append(going, k.Name))
}

// needCask returns the names of the casks that need the cask name.
func needCask(all []cask, name string) []string {
	var by []string
	for _, k := range all {
		if k.Name != name && slices.Contains(k.Casks, path.Base(name)) {
			by = append(by, k.Name)
		}
	}
	return by
}
