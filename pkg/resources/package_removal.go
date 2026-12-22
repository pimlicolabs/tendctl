package resources

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// packageRemovals is what a package type knows about its removals, for
// checkPackageRemovals. Packages go by the names the type's tools print.
type packageRemovals interface {
	// takes returns the installed packages, other than those going, that
	// removing these together takes along. leaving are all the packages the
	// plan removes.
	takes(going, leaving []string) ([]string, error)
	// judge says which of others, packages a removal would take along, keep
	// what they need on the host, and which are marked as installed by hand
	// and not kept absent by the config: the config has to decide about
	// those.
	judge(others []string) (keep, byHand []string, err error)
	// absent returns those of others that the config keeps absent.
	absent(others []string) []string
}

// checkPackageRemovals checks the removals of packages of the type typ that
// a plan makes together, in the order they run; an empty name is one that
// has nothing to remove. One that others keep on the host takes nothing
// along. One set in later runs once the apply has installed packages the
// host lacks (removedAfterInstalls), which may serve what depends on it, as
// the replacement of a mail server does: only the type's Delete can tell.
func checkPackageRemovals(typ string, names []string, later []bool, r packageRemovals) ([]resource.RemovalCheck, error) {
	checks := make([]resource.RemovalCheck, len(names))
	leaving := without(names, []string{""})
	if len(leaving) == 0 {
		return checks, nil
	}
	// Mostly nothing goes along: one question for all of them.
	if others, err := r.takes(leaving, leaving); err == nil && len(without(others, leaving)) == 0 {
		return checks, nil
	}
	var going, taken []string
	for i, name := range names {
		if name == "" || later[i] {
			continue
		}
		others, err := r.takes(append(slices.Clone(going), name), leaving)
		if err != nil {
			checks[i] = resource.RemovalCheck{Problem: fmt.Sprintf("it cannot be removed: %v", err), OrForget: true}
			continue
		}
		others = without(without(others, leaving), taken)
		keep, byHand, err := r.judge(others)
		switch {
		case err != nil:
			return nil, err
		case len(keep) > 0:
			continue
		case len(byHand) > 0:
			checks[i] = resource.RemovalCheck{Problem: takesByHand(typ, byHand), OrForget: true}
			continue
		}
		if with := without(others, r.absent(others)); len(with) > 0 {
			checks[i].Takes = with
		}
		going, taken = append(going, name), append(taken, others...)
	}
	return checks, nil
}

// removedAfterInstalls says of the removals of packages of the type typ, by
// the IDs of their resources, which run once the apply has installed packages:
// those the plan runs last, when any of wanted, the packages the config keeps
// installed, is not installed yet.
func removedAfterInstalls(c *resource.Ctx, typ string, ids, wanted []string, installed func(name string) (bool, error)) ([]bool, error) {
	later := make([]bool, len(ids))
	last := func(id string) bool { return c.RemovedLast[typ+" "+id] }
	if !slices.ContainsFunc(ids, last) {
		return later, nil
	}
	for _, name := range wanted {
		ok, err := installed(name)
		if err != nil {
			return nil, err
		}
		if !ok {
			for i, id := range ids {
				later[i] = last(id)
			}
			break
		}
	}
	return later, nil
}

// notLabel matches what a resource's name in the config cannot hold.
var notLabel = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// packageLabel is a name for the resource of a package: the package's, as far
// as a name in the config can hold it, which starts with no digit.
func packageLabel(pkg string) string {
	label := notLabel.ReplaceAllString(pkg, "_")
	if label[0] >= '0' && label[0] <= '9' {
		label = "_" + label
	}
	return label
}

// takesByHand says that the removal of a package of the type typ would take
// along others that a person installed, and how the config lets them go.
func takesByHand(typ string, others []string) string {
	is, it := "is", "it"
	if len(others) > 1 {
		is, it = "are", "them"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "removing it also removes %s, which %s marked as installed by hand. To let %s go too, add", strings.Join(others, ", "), is, it)
	for _, name := range others {
		fmt.Fprintf(&b, "\n  %s %q {\n    name   = %q\n    absent = true\n  }", typ, packageLabel(name), name)
	}
	return b.String()
}

// without returns the strings of list that are not in drop.
func without(list, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return slices.Contains(drop, s) })
}
