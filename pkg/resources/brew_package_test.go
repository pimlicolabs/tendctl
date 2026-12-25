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
		err := formulaNamed(tc.out, tc.name)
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
