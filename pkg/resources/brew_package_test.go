package resources

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestBrewPackageNormalize(t *testing.T) {
	if err := (&BrewPackageSpec{Name: "jq", Hold: true}).Normalize(); err != nil {
		t.Error(err)
	}
	if err := (&BrewPackageSpec{Name: "jq", Hold: true, Absent: true}).Normalize(); err == nil || err.Error() != "absent excludes hold" {
		t.Errorf("absent and hold: %v", err)
	}
}

func TestFormulaNamed(t *testing.T) {
	const sqlite = `{"formulae":[{"name":"sqlite","full_name":"sqlite","tap":"homebrew/core","oldnames":[],"aliases":["sqlite3"]}],"casks":[]}`
	for _, tc := range []struct{ out, name, want string }{
		{sqlite, "sqlite", ""},
		{sqlite, "sqlite3", `sqlite3 is an alias of the formula sqlite: write name = "sqlite"`},
		{`{"formulae":[{"full_name":"new","oldnames":["old"],"aliases":[]}],"casks":[]}`, "old", `the formula old is called new now: write name = "new"`},
		{`{"formulae":[],"casks":[]}`, "x", ""},
		{`oops`, "x", "brew info: "},
	} {
		err := formulaNamed(&resource.Ctx{}, tc.out, tc.name)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestBrewRemovals(t *testing.T) {
	b := fakeBrew(t, map[string]string{
		"Cellar/tend-lib/1.0/INSTALL_RECEIPT.json":       receiptLib,
		"Cellar/tend-app/1.0/INSTALL_RECEIPT.json":       strings.Replace(receiptApp, `"installed_on_request":true`, `"installed_on_request":false`, 1),
		"Cellar/tend-top/1.0/INSTALL_RECEIPT.json":       receiptTop,
		"Cellar/sqlite/3.55.0/INSTALL_RECEIPT.json":      receiptSqlite,
		"Cellar/readline/8.3.6/INSTALL_RECEIPT.json":     `{"installed_on_request":false,"runtime_dependencies":[],"source":{"tap":"homebrew/core"}}`,
		"var/homebrew/pinned/sqlite":                     "-> ../../../Cellar/sqlite/3.55.0",
		"Caskroom/viewer/.metadata/INSTALL_RECEIPT.json": `{"installed_on_request":true,"runtime_dependencies":{"formula":[{"full_name":"sqlite"},{"full_name":"readline"}]},"source":{"tap":"homebrew/cask","version":"1"}}`,
	})
	const lib, app, top = "tend/e2e/tend-lib", "tend/e2e/tend-app", "tend/e2e/tend-top"
	for _, tc := range []struct {
		name                        string
		going                       string
		declared                    []*BrewPackageSpec
		takes, keep, byHand, absent []string
	}{
		{"by hand", lib, nil, []string{app, top}, nil, []string{top}, nil},
		{"by hand, absent in the config", lib, []*BrewPackageSpec{{Name: top, Absent: true}}, []string{app, top}, nil, nil, []string{top}},
		{"declared", lib, []*BrewPackageSpec{{Name: top}}, []string{app, top}, []string{top}, nil, nil},
		{"pinned, and a cask", "readline", nil, []string{"sqlite", "the cask viewer"}, []string{"sqlite", "the cask viewer"}, nil, nil},
		{"needed by nothing", top, nil, nil, nil, nil, nil},
	} {
		r := removalsOf(t, b, tc.declared...)
		takes, err := r.takes([]string{tc.going}, nil)
		if err != nil || !slices.Equal(takes, tc.takes) {
			t.Errorf("%s: takes %q, %v, want %q", tc.name, takes, err, tc.takes)
		}
		keep, byHand, err := r.judge(takes)
		if err != nil || !slices.Equal(keep, tc.keep) || !slices.Equal(byHand, tc.byHand) {
			t.Errorf("%s: judge %q, %q, %v, want %q, %q", tc.name, keep, byHand, err, tc.keep, tc.byHand)
		}
		if absent := r.absent(takes); !slices.Equal(absent, tc.absent) {
			t.Errorf("%s: absent %q, want %q", tc.name, absent, tc.absent)
		}
	}

	// The dependencies of a tap go with it once nothing needs them.
	for _, tc := range []struct {
		name           string
		going          []string
		declared       []*BrewPackageSpec
		stay, unneeded []string
	}{
		{"top goes", []string{top}, nil, nil, []string{app, lib}},
		{"top stays", nil, nil, []string{app, lib, top}, nil},
		{"lib is declared", []string{top}, []*BrewPackageSpec{{Name: lib}}, []string{lib}, []string{app}},
	} {
		stay, unneeded := removalsOf(t, b, tc.declared...).fromTap("tend/e2e", tc.going)
		if !slices.Equal(stay, tc.stay) || !slices.Equal(unneeded, tc.unneeded) {
			t.Errorf("%s: stay %q, unneeded %q, want %q, %q", tc.name, stay, unneeded, tc.stay, tc.unneeded)
		}
	}
}

// A dependency that was renamed since is still one of what needs it.
func TestBrewRemovalOfRenamed(t *testing.T) {
	b := fakeBrew(t, map[string]string{
		"Cellar/tend-new/1.0/INSTALL_RECEIPT.json": receiptLib,
		"Cellar/tend-lib":                          "-> tend-new",
		"Cellar/tend-app/1.0/INSTALL_RECEIPT.json": receiptApp,
	})
	const lib, app = "tend/e2e/tend-new", "tend/e2e/tend-app"
	r := removalsOf(t, b)
	if takes, err := r.takes([]string{lib}, nil); err != nil || !slices.Equal(takes, []string{app}) {
		t.Errorf("takes %q, %v", takes, err)
	}
	checks, err := checkPackageRemovals("brew_package", []string{lib}, []bool{false}, r)
	if err != nil || !strings.HasPrefix(checks[0].Problem, "removing it also removes "+app) {
		t.Errorf("checks %+v, %v", checks, err)
	}
	if stay, unneeded := r.fromTap("tend/e2e", nil); !slices.Equal(stay, []string{app, lib}) || unneeded != nil {
		t.Errorf("tap: stay %q, unneeded %q", stay, unneeded)
	}
}

// TestBrewGoTogether: what needs a package and goes in the same run goes first,
// whichever resource comes first.
func TestBrewGoTogether(t *testing.T) {
	absent := func(name string) *BrewPackageSpec { return &BrewPackageSpec{Name: name, Absent: true} }
	noCask := func(name string) *BrewCaskSpec { return &BrewCaskSpec{Name: name, Absent: true} }
	packages := func(c *resource.Ctx, s *BrewPackageSpec) error {
		if s.Absent {
			return brewPackageImpl{}.Update(c, s, brewObserved{}, struct{}{})
		}
		return brewPackageImpl{}.Delete(c, s, struct{}{})
	}
	casks := func(c *resource.Ctx, s *BrewCaskSpec) error {
		if s.Absent {
			return brewCaskImpl{}.Update(c, s, brewCaskObserved{}, struct{}{})
		}
		return brewCaskImpl{}.Delete(c, s, struct{}{})
	}
	lib, pair := formulaOf("lib"), &BrewCaskSpec{Name: "pair"}
	base, wide := &BrewCaskSpec{Name: "base"}, &BrewCaskSpec{Name: "wide"}
	const app = "uninstall --formula --force lib app\n"
	const all = "uninstall --cask wide\nuninstall --cask pair\n"
	for _, tc := range []struct {
		name               string
		declared, removing []any
		purge              bool
		first              any
		want, err          string
	}{
		{name: "both leave", removing: []any{lib, formulaOf("app"), base, pair, wide}, first: base, want: all + "uninstall --cask base\n"},
		{name: "a formula and the casks leave", removing: []any{lib, formulaOf("app"), pair, wide}, first: lib, want: all + app},
		{name: "one leaves, others are kept absent", removing: []any{lib}, declared: []any{absent("app"), noCask("pair"), noCask("wide")}, first: lib, want: all + app},
		{name: "casks kept absent", declared: []any{noCask("base"), noCask("pair"), noCask("wide")}, first: noCask("base"), want: all + "uninstall --cask base\n"},
		{name: "all kept absent", declared: []any{absent("lib"), absent("app"), noCask("pair"), noCask("wide")}, first: absent("lib"), want: all + app},
		{name: "homebrew purges the rest", declared: []any{absent("lib")}, purge: true, first: absent("lib"), want: all + app},
		{name: "homebrew purges the other casks", declared: []any{noCask("base")}, purge: true, first: noCask("base"), want: all + "uninstall --cask base\n"},
		{name: "one stays", declared: []any{absent("lib"), absent("app"), noCask("pair"), wide}, first: absent("lib"),
			err: "lib is needed by the cask wide: remove those too, or drop absent"},
		{name: "a cask stays", declared: []any{noCask("base"), noCask("pair")}, first: noCask("base"),
			err: "base is needed by the cask wide: remove those too, or drop absent"},
		{name: "one leaves and one stays", declared: []any{wide}, removing: []any{base, pair}, first: base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := brewOnHost(t, brewPrefix(map[string]pkg{"lib": {}, "app": {needs: []string{"lib"}}}, map[string]pkg{
				"base": {},
				"pair": {needs: []string{"lib"}, casks: []string{"base"}},
				"wide": {needs: []string{"lib"}, casks: []string{"pair", "base"}},
			}))
			c := declaring(t, tc.declared...)
			c.Removing = byID(tc.removing...)
			if tc.purge {
				if _, err := (homebrewImpl{}).Preview(c, &HomebrewSpec{PurgeUnmanaged: true}); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch s := tc.first.(type) {
			case *BrewPackageSpec:
				err = packages(c, s)
			case *BrewCaskSpec:
				err = casks(c, s)
			}
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || err.Error() != tc.err) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
			if got := asked(); got != tc.want {
				t.Errorf("asked brew\n%swant\n%s", got, tc.want)
			}
		})
	}
}

// A formula that the config takes by its new name does not go with what it needs.
func TestBrewRemovalsKeepRenamed(t *testing.T) {
	b := fakeBrew(t, map[string]string{
		"Cellar/lib/1.0/INSTALL_RECEIPT.json": receiptLib,
		"Cellar/new/1.0/INSTALL_RECEIPT.json": `{"installed_on_request":true,"runtime_dependencies":[{"full_name":"tend/e2e/lib"}],"source":{"tap":"homebrew/core"}}`,
		"Cellar/old":                          "-> new",
	})
	c := declaring(t, formulaOf("new"))
	c.Removing = byID(formulaOf("old"), formulaOf("tend/e2e/lib"))
	r, err := b.removals(c)
	if err != nil || !slices.Equal(r.going, []string{"tend/e2e/lib"}) {
		t.Errorf("going %q, %v", r.going, err)
	}
}

func TestBrewRemovalChecks(t *testing.T) {
	b := fakeBrew(t, map[string]string{
		"Cellar/tend-lib/1.0/INSTALL_RECEIPT.json": receiptLib,
		"Cellar/tend-app/1.0/INSTALL_RECEIPT.json": receiptApp,
	})
	got, err := checkPackageRemovals("brew_package", []string{"tend/e2e/tend-lib"}, []bool{false}, removalsOf(t, b))
	want := []resource.RemovalCheck{{OrForget: true, Problem: `removing it also removes tend/e2e/tend-app, which is marked as installed by hand. To let it go too, add
  brew_package "tend_e2e_tend-app" {
    name   = "tend/e2e/tend-app"
    absent = true
  }`}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
}
