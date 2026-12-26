package resources

import (
	"slices"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestCaskInfoApps(t *testing.T) {
	const itsycal = `{"formulae":[],"casks":[{"token":"itsycal","full_token":"itsycal","old_tokens":[],"tap":"homebrew/cask","installed":null,"artifacts":[
{"uninstall":[{"quit":"com.mowglii.ItsycalApp"}]},
{"app":["Itsycal.app"],"target":"/Applications/Itsycal.app"},
{"zap":[{"trash":["~/Library/Preferences/com.mowglii.ItsycalApp.plist"]}]}]}]}`
	for _, tc := range []struct {
		out, name string
		apps      []string
		err       string
	}{
		{itsycal, "itsycal", []string{"/Applications/Itsycal.app"}, ""},
		{itsycal, "itsycal-old", nil, `the cask itsycal-old is called itsycal now: write name = "itsycal"`},
		{`{"formulae":[],"casks":[{"full_token":"font-x","artifacts":[{"font":["X.ttf"],"target":"/Users/ann/Library/Fonts/X.ttf"}]}]}`, "font-x", nil, ""},
		{`{"formulae":[],"casks":[]}`, "x", nil, ""},
	} {
		apps, err := caskInfoApps(&resource.Ctx{}, tc.out, tc.name)
		if !slices.Equal(apps, tc.apps) || (err == nil) != (tc.err == "") || err != nil && err.Error() != tc.err {
			t.Errorf("%s: %q, %v, want %q, %q", tc.name, apps, err, tc.apps, tc.err)
		}
	}
	if _, err := caskInfoApps(&resource.Ctx{}, "oops", "x"); err == nil {
		t.Error("no JSON: no error")
	}
}
