package resources

import (
	"reflect"
	"strings"
	"testing"
)

func TestBrewTapNormalize(t *testing.T) {
	for _, s := range []BrewTapSpec{
		{Name: "hashicorp/tap"},
		{Name: "tend/e2e", URL: "https://git.example.com/tools/homebrew-tap.git"},
		{Name: "tend/e2e", URL: "ssh://git@git.example.com/tools"},
		{Name: "tend/e2e", URL: "git@github.com:acme/homebrew-tools.git"},
		{Name: "tend/e2e", URL: "/srv/taps/tools"},
	} {
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	const credentials = "url must not hold credentials"
	for _, tc := range []struct{ name, url, want string }{
		{"tap", "", `name "tap" must be a tap's name as brew tap prints it`},
		{"HashiCorp/tap", "", "in lowercase"},
		{"hashicorp/homebrew-tap", "", "name: write the tap hashicorp/homebrew-tap as Homebrew does, hashicorp/tap"},
		{"a/b", "-x:y", "must be a URL that git clones from"},
		{"a/b", "tools/tap", "must be a URL that git clones from"},
		{"a/b", "https://e.com/a b", "must be a URL that git clones from"},
		{"a/b", "https://token@e.com/x", credentials},
		{"a/b", "https://u:p@e.com/x", credentials},
		{"a/b", "ssh://u:p@e.com/x", credentials},
		{"a/b", "https://u:secret@e.com:x/", "url cannot be parsed as a URL"},
	} {
		err := (&BrewTapSpec{Name: tc.name, URL: tc.url}).Normalize()
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s %s: %v, want %q", tc.name, tc.url, err, tc.want)
		}
	}
}

func TestParseTapInfo(t *testing.T) {
	got, err := parseTapInfo(`[{"name":"tend/e2e","user":"tend","repo":"e2e","path":"/opt/homebrew/Library/Taps/tend/homebrew-e2e","installed":true,"official":false,"trusted":false,
"formula_names":["tend/e2e/tend-app"],"cask_tokens":["tend/e2e/tend-test"],"remote":"/Users/customer/tend-e2e/brew/tapsrc","custom_remote":true,"private":true}]`)
	if want := (tapInfo{Installed: true, Remote: "/Users/customer/tend-e2e/brew/tapsrc"}); err != nil || got != want {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	for _, out := range []string{"", "[]", "Error"} {
		if _, err := parseTapInfo(out); err == nil {
			t.Errorf("%q: no error", out)
		}
	}
}

func TestBrewTapObserved(t *testing.T) {
	yes, no := true, false
	const url = "https://github.com/a/homebrew-b"
	for _, tc := range []struct {
		spec BrewTapSpec
		want brewTapObserved
	}{
		{BrewTapSpec{}, brewTapObserved{}},
		{BrewTapSpec{URL: "https://e.com/x"}, brewTapObserved{URL: url}},
		{BrewTapSpec{Trust: &no}, brewTapObserved{Trust: &yes}},
	} {
		if got := tc.spec.observed(url, true); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v: got %+v, want %+v", tc.spec, got, tc.want)
		}
	}
}

func TestTapInUse(t *testing.T) {
	for want, from := range map[string][]string{
		"the tap cannot be removed: a/b/x is installed from it":         {"a/b/x"},
		"the tap cannot be removed: a/b/x, a/b/y are installed from it": {"a/b/x", "a/b/y"},
	} {
		if got := tapInUse(from); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
