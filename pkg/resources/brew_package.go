package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// BrewPackageSpec is a Homebrew formula, installed, pinned or kept absent.
type BrewPackageSpec struct {
	Name   string `hcl:"name" json:"name" plural:"names" doc:"Formula name, as Homebrew writes it, such as \"ripgrep\" or \"node@24\"; for a formula from a tap with the tap in front, such as \"hashicorp/tap/terraform\". Not an alias or an old name. The tap must be there: add it with a brew_tap."`
	Hold   bool   `hcl:"hold,optional" json:"hold,omitempty" doc:"Pin the formula (brew pin): brew upgrade leaves it at its version. Default false, which releases a pin made by hand."`
	Absent bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the formula is not installed: uninstall it, and again if it comes back. What needs it goes with it when the config keeps that absent too, or homebrew purges it; while anything else that is installed needs it, it fails, removing nothing. Removing the resource leaves it uninstalled. Excludes hold."`
}

func (s *BrewPackageSpec) Normalize() error {
	if err := checkBrewName(s.Name, "formula", brewCore, "ripgrep"); err != nil {
		return err
	}
	if s.Absent && s.Hold {
		return errors.New("absent excludes hold")
	}
	return nil
}

// brewObserved is whether the formula is pinned; with absent, only whether it
// is gone. Not its version: an upgrade is not drift.
type brewObserved struct {
	Hold   bool `json:"hold"`
	Absent bool `json:"absent,omitempty"`
	// Problems are sentences on what keeps it from working.
	Problems []string `json:"problems,omitempty"`
}

type brewPackageImpl struct{}

// BrewPackage manages a Homebrew formula.
var BrewPackage = resource.Define[BrewPackageSpec, brewObserved, struct{}]("brew_package",
	"A Homebrew formula on macOS, installed, pinned or not, or with absent kept off the host. tend runs brew as the user who owns Homebrew. Any version is accepted, so upgrades are not drift. A formula that brew unlink took off the PATH is linked again. When an install fails, the dependencies that brew installed first stay, and the error names them. Removing it uninstalls every version of the formula, pinned or not, and leaves configuration files and the dependencies it brought, which brew autoremove removes. The formulae that need it go too when they were installed only as dependencies, and the plan lists them; when one of them was installed on request, the plan fails until the config forgets this formula or keeps that one absent. The formula stays when a brew_package in the config, a pinned formula or a cask needs it; with absent, it stays uninstalled.",
	false, brewPackageImpl{})

func (brewPackageImpl) Systems() []string { return []string{"darwin"} }

func (brewPackageImpl) ID(s *BrewPackageSpec) string { return s.Name }

// Setting: absent keeps a formula off the host, so there is nothing to
// delete.
func (brewPackageImpl) Setting(_ *resource.Ctx, s *BrewPackageSpec) bool { return s.Absent }

// DeleteBeforeReplace: Homebrew has one place for a formula's name, whichever
// tap it is from, and does not install a formula beside one it conflicts with.
func (brewPackageImpl) DeleteBeforeReplace() {}

func (brewPackageImpl) Read(c *resource.Ctx, s *BrewPackageSpec) (brewObserved, bool, error) {
	f, ok, err := readFormula(s.Name)
	switch {
	case err != nil:
		return brewObserved{}, false, err
	case s.Absent:
		// The resource is the absence: it always exists.
		return brewObserved{Absent: !ok}, true, nil
	case !ok:
		return brewObserved{}, false, nil
	}
	o := brewObserved{Hold: f.Pinned}
	if f.Unlinked {
		o.Problems = []string{"brew has not linked it: its commands are not on the PATH"}
	}
	return o, true, nil
}

// readFormula reads the installed formula name; ok is false when it is not
// installed, also because Homebrew is not.
func readFormula(name string) (f formula, ok bool, err error) {
	b, ok, err := openBrew()
	if err != nil || !ok {
		return formula{}, false, err
	}
	defer b.Close()
	return b.formula(name)
}

func (brewPackageImpl) Desired(c *resource.Ctx, s *BrewPackageSpec) (brewObserved, error) {
	return brewObserved{Hold: s.Hold, Absent: s.Absent}, nil
}

func (brewPackageImpl) Create(c *resource.Ctx, s *BrewPackageSpec, existing *brewObserved) (struct{}, error) {
	var none struct{}
	if existing != nil {
		if err := (brewPackageImpl{}).Update(c, s, *existing, none); err != nil || s.Absent {
			return none, err
		}
		return none, brewKeep(c, s.Name)
	}
	b, err := needBrew()
	if err != nil {
		return none, err
	}
	defer b.Close()
	if err := b.needTap(c, s.Name); err != nil {
		return none, err
	}
	if err := b.checkFormula(c, s.Name); err != nil {
		return none, err
	}
	return none, b.installFormula(c, s)
}

// installFormula installs the formula, which is not there, and pins it. brew
// can leave one that it could not link, or whose post-install step failed: it
// is uninstalled, so that the next plan does not take it for a good one.
func (b *homebrew) installFormula(c *resource.Ctx, s *BrewPackageSpec) error {
	out, err := b.install(c, s.Name, "--formula")
	f, ok, rerr := b.formula(s.Name)
	switch {
	case rerr != nil:
		return errors.Join(err, rerr)
	case !ok && err == nil:
		return fmt.Errorf("brew install did not install %s:\n%s", s.Name, c.Shown(strings.TrimSpace(out)))
	case !ok:
		return err
	}
	if err == nil && s.Hold {
		err = b.pin(c, f, true)
	}
	if err != nil {
		if uerr := b.uninstall(c, []string{f.Name}); uerr != nil {
			err = fmt.Errorf("%w; undoing it failed: %w", err, uerr)
		}
	}
	return err
}

// checkFormula refuses a name that Homebrew has for another formula: an alias
// or an old name. brew would install that one, which Read does not find by
// this name. What brew cannot say here, such as of a formula that its copy of
// the index does not have yet, is left to brew install.
func (b *homebrew) checkFormula(c *resource.Ctx, name string) error {
	out, err := b.ask(c, nil, "info", "--json=v2", "--formula", name)
	if refused(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return formulaNamed(c, out, name)
}

// formulaNamed is checkFormula's decision, from what brew info --json=v2
// prints.
func formulaNamed(c *resource.Ctx, out, name string) error {
	var info struct {
		Formulae []struct {
			FullName string   `json:"full_name"`
			Aliases  []string `json:"aliases"`
		} `json:"formulae"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return c.Misread("brew", fmt.Errorf("brew info: %w", err))
	}
	if len(info.Formulae) == 0 || info.Formulae[0].FullName == name {
		return nil
	}
	f := info.Formulae[0]
	is := c.Shown(f.FullName)
	if slices.Contains(f.Aliases, path.Base(name)) {
		return fmt.Errorf("%s is an alias of the formula %s: write name = %q", name, is, is)
	}
	return fmt.Errorf("the formula %s is called %s now: write name = %q", name, is, is)
}

func (brewPackageImpl) Update(c *resource.Ctx, s *BrewPackageSpec, current brewObserved, _ struct{}) error {
	if current.Hold == s.Hold && current.Absent == s.Absent && len(current.Problems) == 0 {
		return nil
	}
	b, err := needBrew()
	if err != nil {
		return err
	}
	defer b.Close()
	f, ok, err := b.formula(s.Name)
	if err != nil || !ok {
		return err
	}
	if s.Absent {
		return b.keepOff(c, f)
	}
	if len(current.Problems) > 0 && f.Unlinked {
		if err := b.link(c, f); err != nil {
			return err
		}
	}
	if current.Hold == s.Hold {
		return nil
	}
	return b.pin(c, f, s.Hold)
}

// link links the installed formula into the prefix. brew links nothing of it
// when another formula has one of its files there.
func (b *homebrew) link(c *resource.Ctx, f formula) error {
	out, err := b.run(c, "link", "--formula", f.Name)
	if err != nil {
		return err
	}
	now, ok, err := b.formula(f.Name)
	if err == nil && (!ok || now.Unlinked) {
		err = fmt.Errorf("brew link had no effect on %s:\n%s", f.Name, c.Shown(strings.TrimSpace(out)))
	}
	return err
}

// pin pins the installed formula, or releases it.
func (b *homebrew) pin(c *resource.Ctx, f formula, pin bool) error {
	verb := "unpin"
	if pin {
		verb = "pin"
	}
	out, err := b.run(c, verb, "--formula", f.Name)
	if err != nil {
		return err
	}
	now, ok, err := b.formula(f.Name)
	if err == nil && (!ok || now.Pinned != pin) {
		err = fmt.Errorf("brew %s had no effect on %s:\n%s", verb, f.Name, c.Shown(strings.TrimSpace(out)))
	}
	return err
}

// brewKeep marks a formula that was installed as a dependency as installed on
// request: brew uninstall and brew cleanup, run by hand, remove a dependency
// that nothing needs any more, also one the config wants.
func brewKeep(c *resource.Ctx, name string) error {
	b, err := needBrew()
	if err != nil {
		return err
	}
	defer b.Close()
	f, ok, err := b.formula(name)
	if err != nil || !ok || f.OnRequest {
		return err
	}
	_, err = b.run(c, "tab", "--formula", "--installed-on-request", f.Name)
	return err
}

// uninstall uninstalls the formulae, every version of each, pinned or not
// (--force). Those that need one of them must be among them: brew refuses
// otherwise, but overlooks what is from a tap that is gone or not trusted.
func (b *homebrew) uninstall(c *resource.Ctx, names []string) error {
	racks := make([]string, len(names))
	for i, name := range names {
		racks[i] = path.Base(name)
	}
	out, err := b.run(c, append([]string{"uninstall", "--formula", "--force"}, racks...)...)
	if err != nil {
		return err
	}
	for _, name := range names {
		_, ok, err := b.formula(name)
		if err != nil {
			return err
		}
		if ok {
			return fmt.Errorf("brew uninstall left %s:\n%s", name, c.Shown(strings.TrimSpace(out)))
		}
	}
	return nil
}

// uninstallAll uninstalls formulae, and casks named after caskNeeds, that go
// together: the casks first, as brew keeps what they need.
func (b *homebrew) uninstallAll(c *resource.Ctx, names []string) error {
	var formulae, casks []string
	for _, name := range names {
		if k, ok := strings.CutPrefix(name, caskNeeds); ok {
			casks = append(casks, k)
		} else {
			formulae = append(formulae, name)
		}
	}
	if err := b.uninstallCasks(c, casks); err != nil {
		return err
	}
	return b.uninstall(c, formulae)
}

// keepOff uninstalls the formula for absent, with what needs it and goes in this
// run too.
func (b *homebrew) keepOff(c *resource.Ctx, f formula) error {
	r, err := b.removals(c)
	if err != nil {
		return err
	}
	others, err := r.takes([]string{f.Name}, nil)
	if err != nil {
		return err
	}
	if staying := without(others, r.going); len(staying) > 0 {
		return fmt.Errorf("%s is needed by %s: remove those too, or drop absent", f.Name, strings.Join(staying, ", "))
	}
	return b.uninstallAll(c, append([]string{f.Name}, others...))
}

func (brewPackageImpl) Delete(c *resource.Ctx, s *BrewPackageSpec, _ struct{}) error {
	if s.Absent {
		return nil
	}
	b, ok, err := openBrew()
	if err != nil || !ok {
		return err
	}
	defer b.Close()
	f, ok, err := b.formula(s.Name)
	if err != nil || !ok {
		return err
	}
	// The config has it by the name that Homebrew gave it since.
	if to, ok := c.Replacement.(*BrewPackageSpec); ok && !to.Absent && to.Name == f.Name {
		c.Logf("keeping %s: it is called %s now", s.Name, f.Name)
		c.Left = true
		return nil
	}
	r, err := b.removals(c)
	if err != nil {
		return err
	}
	others, err := r.takes([]string{f.Name}, nil)
	if err != nil {
		return err
	}
	// The plan checked this, but for a removal that waits for the apply's
	// installs; and the apply can have installed more since.
	more := without(others, r.going)
	keep, byHand, err := r.judge(more)
	switch {
	case err != nil:
		return err
	case len(keep) > 0:
		c.Logf("keeping %s: %s needs it", s.Name, strings.Join(keep, ", "))
		return b.leave(c, s, f)
	case len(byHand) > 0:
		return errors.New(takesByHand("brew_package", byHand))
	case len(more) > 0:
		c.Logf("removing %s takes along %s", s.Name, strings.Join(more, ", "))
	}
	return b.uninstallAll(c, append([]string{f.Name}, others...))
}

// leave leaves a formula that no resource manages any more to what needs it:
// as a dependency, which brew removes with the last of those, and without
// the pin that was the resource's.
func (b *homebrew) leave(c *resource.Ctx, s *BrewPackageSpec, f formula) error {
	if s.Hold && f.Pinned {
		if err := b.pin(c, f, false); err != nil {
			return err
		}
	}
	if !f.OnRequest {
		return nil
	}
	_, err := b.run(c, "tab", "--formula", "--no-installed-on-request", f.Name)
	return err
}

// CheckRemovals finds what needs the formulae that the plan removes, together.
func (brewPackageImpl) CheckRemovals(c *resource.Ctx, specs []*BrewPackageSpec) ([]resource.RemovalCheck, error) {
	b, ok, err := openBrew()
	if err != nil || !ok {
		return make([]resource.RemovalCheck, len(specs)), err
	}
	defer b.Close()
	names, ids := make([]string, len(specs)), make([]string, len(specs))
	for i, s := range specs {
		ids[i] = s.Name
		if s.Absent {
			continue
		}
		f, ok, err := b.formula(s.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			names[i] = f.Name
		}
	}
	r, err := b.removals(c)
	if err != nil {
		return nil, err
	}
	later, err := removedAfterInstalls(c, "brew_package", ids, r.declared, func(name string) (bool, error) {
		_, ok, err := b.formula(name)
		return ok, err
	})
	if err != nil {
		return nil, err
	}
	return checkPackageRemovals("brew_package", names, later, r)
}

// brewRemovals is what the removal of a formula or a cask depends on.
type brewRemovals struct {
	formulae []formula
	casks    []cask
	// declared are the names of the formulae that the config keeps installed.
	declared []string
	// going are the names of what this run removes for a resource of its own, a
	// cask's after caskNeeds: what leaves the config, what the config keeps
	// absent, and what the plan lists for homebrew's purge. It keeps nothing that
	// it needs on the host. When what it needs is removed first, it goes then,
	// and its own resource finds it gone.
	going []string
}

func (b *homebrew) removals(c *resource.Ctx) (r brewRemovals, err error) {
	if r.formulae, err = b.formulae(); err != nil {
		return r, err
	}
	if r.casks, err = b.casks(); err != nil {
		return r, err
	}
	// The config can have a package by the name it had before.
	name := func(spec any) (name string, absent bool, err error) {
		switch s := spec.(type) {
		case *BrewPackageSpec:
			if f, ok, err := b.formula(s.Name); err != nil || ok {
				return f.Name, s.Absent, err
			}
			return s.Name, s.Absent, nil
		case *BrewCaskSpec:
			if k, ok, err := b.cask(s.Name); err != nil || ok {
				return caskNeeds + k.Name, s.Absent, err
			}
			return caskNeeds + s.Name, s.Absent, nil
		}
		return "", false, nil
	}
	var stay []string
	for _, spec := range c.Declared {
		n, absent, err := name(spec)
		switch {
		case err != nil:
			return r, err
		case n == "":
		case absent:
			r.going = append(r.going, n)
		default:
			stay = append(stay, n)
			if !strings.HasPrefix(n, caskNeeds) {
				r.declared = append(r.declared, n)
			}
		}
	}
	for _, spec := range c.Removing {
		n, _, err := name(spec)
		if err != nil {
			return r, err
		}
		// One that the config has by its new name stays.
		if n != "" && !slices.Contains(stay, n) {
			r.going = append(r.going, n)
		}
	}
	purged := *resource.RunValue[homebrewObserved](c, homebrewPlanned)
	r.going = append(r.going, purged.Formulae...)
	for _, k := range purged.Casks {
		r.going = append(r.going, caskNeeds+k)
	}
	return r, nil
}

// caskNeeds is how a cask that needs a formula goes among the names of
// formulae: no formula's name has a space.
const caskNeeds = "the cask "

// takes returns the installed formulae that need one of those going, directly
// or not, and the casks that do. brew uninstalls none of them by itself: they
// have to go in the same command.
func (r brewRemovals) takes(going, _ []string) ([]string, error) {
	needs := func(deps []string) bool {
		return slices.ContainsFunc(going, func(g string) bool { return slices.Contains(deps, path.Base(g)) })
	}
	var others []string
	for _, f := range r.formulae {
		if !slices.Contains(going, f.Name) && needs(f.Deps) {
			others = append(others, f.Name)
		}
	}
	for _, k := range r.casks {
		if needs(k.Formulae) {
			others = append(others, caskNeeds+k.Name)
		}
	}
	return others, nil
}

func (r brewRemovals) judge(others []string) (keep, byHand []string, err error) {
	for _, name := range others {
		i := slices.IndexFunc(r.formulae, func(f formula) bool { return f.Name == name })
		switch {
		case slices.Contains(r.going, name):
		case i < 0, slices.Contains(r.declared, name):
			keep = append(keep, name)
		case r.formulae[i].Pinned:
			keep = append(keep, name)
		case r.formulae[i].OnRequest:
			byHand = append(byHand, name)
		}
	}
	return keep, byHand, nil
}

// absent returns those of others that go for a resource of their own, which the
// plan lists there.
func (r brewRemovals) absent(others []string) []string {
	return slices.DeleteFunc(slices.Clone(others), func(n string) bool { return !slices.Contains(r.going, n) })
}

// needCask returns the names of the casks that need the cask name: those that go
// in this run too, and those that stay.
func (r brewRemovals) needCask(name string) (going, staying []string) {
	for _, by := range needCask(r.casks, name) {
		if slices.Contains(r.going, caskNeeds+by) {
			going = append(going, by)
		} else {
			staying = append(staying, by)
		}
	}
	return going, staying
}
