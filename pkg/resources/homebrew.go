package resources

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// HomebrewSpec is what happens to the packages that no resource declares.
type HomebrewSpec struct {
	PurgeUnmanaged bool     `hcl:"purge_unmanaged,optional" json:"purge_unmanaged,omitempty" doc:"Uninstall every formula and cask, and remove every tap, that no resource declares, as the plan lists them. What was installed only as a dependency is not among them, and what something else needs stays, as does a pinned formula. Default false: the plan notes them, and nothing is removed."`
	PurgeExclude   []string `hcl:"purge_exclude,optional" json:"purge_exclude,omitempty" doc:"Formulae, casks and taps to leave out, which are then neither noted nor removed: names as Homebrew writes them, or patterns over them (*, ?, [abc], {a,b}). A * stands for no slash: \"*\" is everything of Homebrew's own, \"user/repo\" a tap, \"user/repo/*\" the packages from it."`
}

func (s *HomebrewSpec) Normalize() error {
	for _, p := range s.PurgeExclude {
		switch {
		case p == "":
			return errors.New("purge_exclude has an empty pattern")
		case !doublestar.ValidatePattern(p):
			return fmt.Errorf("purge_exclude pattern %q is not valid", p)
		}
	}
	return nil
}

// homebrewObserved holds the names of what a purge removes, and nothing
// without purge_unmanaged.
type homebrewObserved struct {
	Formulae []string `json:"formulae,omitempty"`
	Casks    []string `json:"casks,omitempty"`
	Taps     []string `json:"taps,omitempty"`
}

type homebrewImpl struct{}

// Homebrew compares what Homebrew has installed with what the config declares.
var Homebrew = resource.Define[HomebrewSpec, homebrewObserved, struct{}]("homebrew",
	"What someone installed with Homebrew by hand on macOS: the formulae installed on request, the casks and the taps that no brew_package, brew_cask or brew_tap in the config declares. The plan notes them, or removes them with purge_unmanaged. An apply removes only what its plan listed. A formula or cask stays while anything that is not removed needs it, a pinned formula stays, and a tap stays while something is installed from it or the config names a package of it: the plan notes why. Dependencies are left to brew autoremove, and Homebrew itself is never removed. A cask goes with its app, but not with the user's settings and data. Removing the resource changes nothing on the host.",
	false, homebrewImpl{})

func (homebrewImpl) Systems() []string { return []string{"darwin"} }

func (homebrewImpl) ID(*HomebrewSpec) string { return "homebrew" }

func (homebrewImpl) Setting(*resource.Ctx, *HomebrewSpec) bool { return true }

// brewed is an installed package, as a purge sees it.
type brewed struct {
	// at is its directory, relative to the prefix, by which others need it: a
	// formula has one place, whichever tap it is from.
	at string
	// name is its name as Homebrew writes it, shown the same with what it is.
	name, shown string
	cask        bool
	needs       []string // at of others
	// byHand: installed on request, and no resource declares it. stays is why
	// it stays all the same, or "".
	byHand bool
	stays  string
}

// goes reports whether a purge removes it.
func (p *brewed) goes() bool { return p.byHand && p.stays == "" }

// byHand is what no resource declares.
type byHand struct {
	purge homebrewObserved
	// goes is what is in purge, stays the rest with the reason, both as a
	// person reads them.
	goes, stays []string
}

// theTap is how a tap goes among the names of packages, as caskNeeds is for a
// cask.
const theTap = "the tap "

// byHand compares what is installed with what the config declares. What leaves
// the config in this run is left to its own removal, and as long as it is there
// it keeps what it needs.
func (b *homebrew) byHand(c *resource.Ctx, exclude []string) (h byHand, err error) {
	installed, err := b.brewed()
	if err != nil {
		return h, err
	}
	taps, err := b.taps()
	if err != nil {
		return h, err
	}
	declared, wanted, err := b.declared(c)
	if err != nil {
		return h, err
	}
	at := map[string]*brewed{}
	for _, p := range installed {
		at[p.at] = p
		p.byHand = p.byHand && !declared[p.at] && !excluded(p.name, exclude)
	}
	for again := true; again; {
		again = false
		for _, p := range installed {
			if p.goes() {
				continue
			}
			for _, need := range p.needs {
				if n := at[need]; n != nil && n.goes() {
					n.stays, again = p.shown+" needs it", true
				}
			}
		}
	}
	for _, p := range installed {
		switch {
		case !p.byHand:
		case !p.goes():
			h.stays = append(h.stays, fmt.Sprintf("%s (%s)", p.shown, p.stays))
		case p.cask:
			h.purge.Casks, h.goes = append(h.purge.Casks, p.name), append(h.goes, p.shown)
		default:
			h.purge.Formulae, h.goes = append(h.purge.Formulae, p.name), append(h.goes, p.shown)
		}
	}
	for _, tap := range taps {
		if declared[theTap+tap] || excluded(tap, exclude) {
			continue
		}
		why := wanted[tap]
		for _, p := range installed {
			if !p.goes() && tapOf(p.name) == tap {
				why = p.shown + " is from it"
			}
		}
		if why != "" {
			h.stays = append(h.stays, fmt.Sprintf("%s%s (%s)", theTap, tap, why))
			continue
		}
		h.purge.Taps, h.goes = append(h.purge.Taps, tap), append(h.goes, theTap+tap)
	}
	return h, nil
}

// brewed lists the installed formulae, then the casks.
func (b *homebrew) brewed() ([]*brewed, error) {
	// What a receipt names can have been renamed since, or moved to another tap.
	places := func(dir string, names []string) ([]string, error) {
		var out []string
		for _, name := range names {
			now, err := b.renamed(dir, path.Base(name))
			if err != nil {
				return nil, err
			}
			out = append(out, dir+"/"+now)
		}
		return out, nil
	}
	formulae, err := b.formulae()
	if err != nil {
		return nil, err
	}
	casks, err := b.casks()
	if err != nil {
		return nil, err
	}
	var all []*brewed
	for _, f := range formulae {
		needs, err := places("Cellar", f.Deps)
		if err != nil {
			return nil, err
		}
		p := &brewed{at: "Cellar/" + f.Rack, name: f.Name, shown: f.Name, needs: needs, byHand: f.OnRequest}
		if f.Pinned {
			p.stays = "pinned"
		}
		all = append(all, p)
	}
	for _, k := range casks {
		needs, err := places("Cellar", k.Formulae)
		if err != nil {
			return nil, err
		}
		others, err := places("Caskroom", k.Casks)
		if err != nil {
			return nil, err
		}
		all = append(all, &brewed{at: "Caskroom/" + path.Base(k.Name), name: k.Name, shown: caskNeeds + k.Name, cask: true,
			needs: append(needs, others...), byHand: k.OnRequest})
	}
	return all, nil
}

// tapDirs are where the taps can be: Homebrew's repository is the prefix on Apple
// silicon, and in it on Intel.
var tapDirs = []string{"Library/Taps", "Homebrew/Library/Taps"}

// taps lists the taps on the host, but for Homebrew's own formulae and casks.
func (b *homebrew) taps() ([]string, error) {
	var taps []string
	for _, dir := range tapDirs {
		users, err := b.readDir(dir)
		if err != nil {
			return nil, err
		}
		for _, user := range users {
			repos, err := b.readDir(dir + "/" + user)
			if err != nil {
				return nil, err
			}
			for _, repo := range repos {
				name, ok := strings.CutPrefix(repo, "homebrew-")
				if tap := user + "/" + name; ok && tap != brewCore && tap != brewCask {
					taps = append(taps, tap)
				}
			}
		}
	}
	return taps, nil
}

// declared returns what is the business of a resource, a package by its place
// and a tap as theTap and its name, also of one that leaves the config and is
// still to be removed; and wanted, the taps of the packages that the config is
// to install, with the reason to keep each.
func (b *homebrew) declared(c *resource.Ctx) (declared map[string]bool, wanted map[string]string, err error) {
	declared, wanted = map[string]bool{}, map[string]string{}
	add := func(spec any, stays bool) error {
		var name string
		switch s := spec.(type) {
		case *BrewTapSpec:
			declared[theTap+s.Name] = true
			return nil
		case *BrewPackageSpec:
			f, ok, err := b.formula(s.Name)
			if err != nil {
				return err
			}
			if ok {
				declared["Cellar/"+f.Rack] = true
			}
			name, stays = s.Name, stays && !s.Absent
		case *BrewCaskSpec:
			k, ok, err := b.cask(s.Name)
			if err != nil {
				return err
			}
			if ok {
				declared["Caskroom/"+path.Base(k.Name)] = true
			}
			name, stays = s.Name, stays && !s.Absent
		}
		if tap := tapOf(name); tap != "" && stays {
			wanted[tap] = max(wanted[tap], name+" is declared") // always the same one
		}
		return nil
	}
	for key, spec := range c.Declared {
		if c.Forgotten[key] {
			continue // nobody's from now on
		}
		if err := add(spec, true); err != nil {
			return nil, nil, err
		}
	}
	for _, spec := range c.Removing {
		if err := add(spec, false); err != nil {
			return nil, nil, err
		}
	}
	return declared, wanted, nil
}

func (homebrewImpl) Read(c *resource.Ctx, s *HomebrewSpec) (homebrewObserved, bool, error) {
	if !s.PurgeUnmanaged {
		return homebrewObserved{}, true, nil
	}
	h, err := readByHand(c, s)
	return h.purge, err == nil, err
}

// readByHand is byHand on this host: nothing without Homebrew.
func readByHand(c *resource.Ctx, s *HomebrewSpec) (byHand, error) {
	b, ok, err := openBrew()
	if err != nil || !ok {
		return byHand{}, err
	}
	defer b.Close()
	return b.byHand(c, s.PurgeExclude)
}

func (homebrewImpl) Desired(*resource.Ctx, *HomebrewSpec) (homebrewObserved, error) {
	return homebrewObserved{}, nil
}

// Survey notes what stays although no resource declares it.
func (homebrewImpl) Survey(c *resource.Ctx, s *HomebrewSpec) ([]string, error) {
	h, err := readByHand(c, s)
	if err != nil {
		return nil, err
	}
	var notes []string
	if !s.PurgeUnmanaged && len(h.goes) > 0 {
		notes = append(notes, "no resource declares "+strings.Join(h.goes, ", ")+"; purge_unmanaged = true would remove what is listed here")
	}
	if len(h.stays) > 0 {
		notes = append(notes, "no resource declares these, but a purge leaves them: "+strings.Join(h.stays, ", "))
	}
	return notes, nil
}

// homebrewPlanned is the key of the run's value that holds what the plan lists
// for the purge.
const homebrewPlanned = "homebrew planned purge"

// Preview has nothing to show beyond the lists that are observed. It notes
// them, for Update and for brew_tap's removals.
func (i homebrewImpl) Preview(c *resource.Ctx, s *HomebrewSpec) (resource.Preview, error) {
	o, _, err := i.Read(c, s)
	*resource.RunValue[homebrewObserved](c, homebrewPlanned) = o
	return resource.Preview{}, err
}

func (i homebrewImpl) Create(c *resource.Ctx, s *HomebrewSpec, existing *homebrewObserved) (struct{}, error) {
	return struct{}{}, i.Update(c, s, *existing, struct{}{})
}

// Update removes what is in current, which was just read, and in the plan:
// something that came since, or that nothing needs any more, waits for the next
// plan, so that a person has seen everything that goes.
func (homebrewImpl) Update(c *resource.Ctx, _ *HomebrewSpec, current homebrewObserved, _ struct{}) error {
	planned := *resource.RunValue[homebrewObserved](c, homebrewPlanned)
	inPlan := func(now, planned []string) []string {
		later := without(now, planned)
		if len(later) > 0 {
			c.Logf("leaving %s: the plan did not list it, the next one does", strings.Join(later, ", "))
		}
		return without(now, later)
	}
	casks, formulae, taps := inPlan(current.Casks, planned.Casks), inPlan(current.Formulae, planned.Formulae), inPlan(current.Taps, planned.Taps)
	if len(casks)+len(formulae)+len(taps) == 0 {
		return nil
	}
	b, err := needBrew()
	if err != nil {
		return err
	}
	defer b.Close()
	if err := b.purgeCasks(c, casks); err != nil {
		return err
	}
	if len(formulae) > 0 {
		// Together, as they can need each other.
		if err := b.uninstall(c, formulae); err != nil {
			return err
		}
	}
	for _, tap := range taps {
		if err := (brewTapImpl{}).Delete(c, &BrewTapSpec{Name: tap}, struct{}{}); err != nil {
			return err
		}
	}
	return nil
}

// purgeCasks uninstalls the casks, each before those that it needs.
func (b *homebrew) purgeCasks(c *resource.Ctx, names []string) error {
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

// Delete leaves everything as it is.
func (homebrewImpl) Delete(*resource.Ctx, *HomebrewSpec, struct{}) error { return nil }
