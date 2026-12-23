package resources

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// fakeRemovals is a host whose packages need others: needs maps a package
// to the alternatives it needs one of.
type fakeRemovals struct {
	needs                   map[string][]string
	kept, byHand, setAbsent []string
}

func (f fakeRemovals) takes(going, _ []string) ([]string, error) {
	gone := slices.Clone(going)
	for again := true; again; {
		again = false
		for pkg, alternatives := range f.needs {
			if !slices.Contains(gone, pkg) && len(without(alternatives, gone)) == 0 {
				gone, again = append(gone, pkg), true
			}
		}
	}
	others := without(gone, going)
	slices.Sort(others)
	return others, nil
}

func among(list, of []string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return !slices.Contains(of, s) })
}

func (f fakeRemovals) judge(others []string) (keep, byHand []string, err error) {
	return among(others, f.kept), without(among(others, f.byHand), f.setAbsent), nil
}

func (f fakeRemovals) absent(others []string) []string { return among(others, f.setAbsent) }

func TestCheckPackageRemovals(t *testing.T) {
	refused := func(others ...string) resource.RemovalCheck {
		return resource.RemovalCheck{Problem: takesByHand("apt_package", others), OrForget: true}
	}
	for _, tc := range []struct {
		name    string
		host    fakeRemovals
		leaving []string // a "+" marks one that waits for the apply's installs
		want    []resource.RemovalCheck
	}{
		{"nothing to remove", fakeRemovals{}, []string{"", ""}, []resource.RemovalCheck{{}, {}}},
		{"dependents", fakeRemovals{needs: map[string][]string{"b": {"a"}, "c": {"b"}}}, []string{"", "a"},
			[]resource.RemovalCheck{{}, {Takes: []string{"b", "c"}}}},
		{"by hand", fakeRemovals{needs: map[string][]string{"b": {"a"}, "c": {"b"}, "d": {"c"}}, byHand: []string{"b", "d"}}, []string{"a"},
			[]resource.RemovalCheck{refused("b", "d")}},
		{"by hand, absent in the config", fakeRemovals{needs: map[string][]string{"b": {"a"}}, byHand: []string{"b"}, setAbsent: []string{"b"}}, []string{"a"},
			[]resource.RemovalCheck{{}}},
		// Each removal that takes it needs a decision, whichever goes first.
		{"by hand, needing two that leave", fakeRemovals{needs: map[string][]string{"b": {"a"}, "x": {"b"}}, byHand: []string{"b", "x"}}, []string{"a", "b"},
			[]resource.RemovalCheck{refused("x"), refused("x")}},
		// One of the two would do: the second removal takes it.
		{"by hand, needing either of two that leave", fakeRemovals{needs: map[string][]string{"x": {"a", "b"}}, byHand: []string{"x"}}, []string{"a", "b"},
			[]resource.RemovalCheck{{}, refused("x")}},
		{"kept by the config", fakeRemovals{needs: map[string][]string{"b": {"a"}, "x": {"a"}}, kept: []string{"b"}, byHand: []string{"x"}}, []string{"a"},
			[]resource.RemovalCheck{{}}},
		{"waiting for installs", fakeRemovals{needs: map[string][]string{"b": {"a"}, "x": {"a"}}, byHand: []string{"x"}}, []string{"a+"},
			[]resource.RemovalCheck{{}}},
		// The first takes it and all that needs it before any install.
		{"needed by one waiting for installs", fakeRemovals{needs: map[string][]string{"a": {"lib"}, "x": {"a"}}, byHand: []string{"a", "x"}}, []string{"lib", "a+"},
			[]resource.RemovalCheck{refused("x"), {}}},
	} {
		names, later := make([]string, len(tc.leaving)), make([]bool, len(tc.leaving))
		for i, name := range tc.leaving {
			names[i], later[i] = strings.CutSuffix(name, "+")
		}
		got, err := checkPackageRemovals("apt_package", names, later, tc.host)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A removal that the plan runs last waits for installs only when a package the
// config keeps installed is missing.
func TestRemovedAfterInstalls(t *testing.T) {
	installed := func(name string) (bool, error) { return name != "new", nil }
	c := &resource.Ctx{RemovedLast: map[string]bool{"apt_package old": true, "dnf_package other": true}}
	for _, tc := range []struct {
		wanted []string
		want   []bool
	}{
		{[]string{"there", "new"}, []bool{false, true}},
		{[]string{"there"}, []bool{false, false}},
		{nil, []bool{false, false}},
	} {
		got, err := removedAfterInstalls(c, "apt_package", []string{"other", "old"}, tc.wanted, installed)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("wanted %q: got %v, %v, want %v", tc.wanted, got, err, tc.want)
		}
	}
}

func TestPackageLabel(t *testing.T) {
	for pkg, want := range map[string]string{"nginx": "nginx", "g++": "g__", "libc6:i386": "libc6_i386", "7zip-rar": "_7zip-rar", "389-ds-base": "_389-ds-base"} {
		if got := packageLabel(pkg); got != want || !hclsyntax.ValidIdentifier(got) {
			t.Errorf("%s: got %q, want %q", pkg, got, want)
		}
	}
}

func TestTakesByHand(t *testing.T) {
	want := `removing it also removes g++, libnginx-mod, which are marked as installed by hand. To let them go too, add
  apt_package "g__" {
    name   = "g++"
    absent = true
  }
  apt_package "libnginx-mod" {
    name   = "libnginx-mod"
    absent = true
  }`
	if got := takesByHand("apt_package", []string{"g++", "libnginx-mod"}); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
