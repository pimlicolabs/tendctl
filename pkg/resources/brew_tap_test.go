package resources

import (
	"os"
	"path/filepath"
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
	const login = "url holds a password or token, which plans and logs would show: put it in the git credentials of Homebrew's owner"
	for _, tc := range []struct{ name, url, want string }{
		{"tap", "", `name "tap" must be a tap's name as brew tap prints it`},
		{"HashiCorp/tap", "", "in lowercase"},
		{"hashicorp/homebrew-tap", "", "name: write the tap hashicorp/homebrew-tap as Homebrew does, hashicorp/tap"},
		{"a/b", "-x:y", "must be a URL that git clones from"},
		{"a/b", "tools/tap", "must be a URL that git clones from"},
		{"a/b", "https://e.com/a b", "must be a URL that git clones from"},
		{"a/b", "https://token@e.com/x", login},
		{"a/b", "https://u:p@e.com/x", login},
		{"a/b", "ssh://u:p@e.com/x", login},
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
"formula_names":["tend/e2e/tend-app"],"cask_tokens":["tend/e2e/tend-test"],"remote":"/Users/alice/tend-e2e/brew/tapsrc","custom_remote":true,"private":true}]`)
	if want := (tapInfo{Installed: true, Remote: "/Users/alice/tend-e2e/brew/tapsrc"}); err != nil || got != want {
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
		{BrewTapSpec{URL: url}, brewTapObserved{URL: url}},
	} {
		if got := tc.spec.observed(url, true); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v: got %+v, want %+v", tc.spec, got, tc.want)
		}
	}
}

// A token in the URL of a tap on the host is in no plan, and not in what tells
// that the tap could not move; the URL stays as it was.
func TestBrewTapCredentials(t *testing.T) {
	const remote, to = "https://bot:s3cret@e.com/x", "https://e.com/x"
	s := &BrewTapSpec{Name: "a/b", URL: to}
	if got := s.observed(remote, false).URL; got != "https://****@e.com/x" {
		t.Errorf("observed %s", got)
	}
	if got := (&BrewTapSpec{URL: "https://e.com/x?ref=1"}).observed("https://e.com/x?ref=1", false).URL; got != "https://e.com/x?ref=1" {
		t.Errorf("the config's own URL: %s", got)
	}

	config := "[remote \"origin\"]\n\turl = " + remote + "\n"
	asked := brewOnHost(t, map[string]string{"Library/Taps/a/homebrew-b/.git/config": config})
	prefix := brewPrefixes[0]
	script := `#!/bin/sh
cd "$(dirname "$0")/.." || exit 1
case $1 in tap-info) printf '[{"installed":true,"trusted":false,"remote":"` + remote + `"}]'; exit ;; esac
echo "$*" >>log
echo moved >Library/Taps/a/homebrew-b/.git/config
echo "==> a/b: changed remote from ` + remote + ` to $4" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(prefix, "bin/brew"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := declaring(t, s)
	var logged []string
	c.Log = func(msg string) { logged = append(logged, msg) }
	err := brewTapImpl{}.Update(c, s, brewTapObserved{URL: "x"}, struct{}{})
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "changed remote from https://****@e.com/x") {
		t.Errorf("err = %v", err)
	}
	if all := asked() + strings.Join(logged, "\n"); strings.Contains(all, "s3cret") {
		t.Errorf("shown: %s", all)
	}
	if got, err := os.ReadFile(filepath.Join(prefix, "Library/Taps/a/homebrew-b/.git/config")); err != nil || string(got) != config {
		t.Errorf("git's config: %q, %v", got, err)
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
