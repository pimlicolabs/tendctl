package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestUserNormalize(t *testing.T) {
	s := userSpec{Name: "app", Keys: []string{"b", "a", "b"}, Commands: []string{"set", "get"}}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !*s.Enabled || !slices.Equal(s.Keys, []string{"a", "b"}) || !slices.Equal(s.Commands, []string{"get", "set"}) {
		t.Errorf("got %+v", s)
	}
	for want, s := range map[string]userSpec{
		"cannot be empty or hold a space": {Name: "my app"},
		"comes with the server":           {Name: "default"},
		"password cannot be empty":        {Name: "app", Password: new(provider.Secret(""))},
		`"*" has all keys`:                {Name: "app", Keys: []string{"*", "app:*"}},
		`commands "@read"`:                {Name: "app", Commands: []string{"@read"}},
	} {
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want %q", s, err, want)
		}
	}
}

func TestLibraryNormalize(t *testing.T) {
	for want, s := range map[string]librarySpec{
		`name "a-b"`:     {Name: "a-b", File: "/etc/redis/a.lua"},
		`file "a.lua"`:   {Name: "a", File: "a.lua"},
		`file "/a/../b"`: {Name: "a", File: "/a/../b"},
	} {
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want %q", s, err, want)
		}
	}
}

func TestRules(t *testing.T) {
	for text, want := range map[string][]string{
		"":                {},
		"+set +get":       {"get", "set"},
		"+@all -flushall": {"-flushall", "@all"},
	} {
		if got := rules(text, "+"); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestChanges(t *testing.T) {
	want := userObserved{Enabled: true, Keys: []string{"app:*"}, Commands: []string{"get", "set"}}
	other := want
	other.Commands = []string{"get"}
	for args, current := range map[string]userObserved{
		"on resetkeys ~app:* nocommands +get +set": {},
		"nocommands +get +set":                     other,
		"":                                         want,
	} {
		if got := strings.Join(changes(current, want), " "); got != args {
			t.Errorf("from %+v: got %q, want %q", current, got, args)
		}
	}
}

func TestObservePassword(t *testing.T) {
	c := &resource.Ctx{DataDir: t.TempDir()} // where the key for digests is
	want, err := provider.Digest(c, "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		password provider.Secret
		stored   string
		same     bool
	}{
		{"the password", "secret", hash("secret"), true},
		{"another one", "secret", hash("other"), false},
		{"two", "secret", hash("secret") + " " + hash("other"), false},
		{"none", "secret", "", false},
		{"a digest from the state", provider.Secret(want), hash("other"), true},
	} {
		got, err := observePassword(c, tc.password, tc.stored)
		if err != nil || (got == want) != tc.same {
			t.Errorf("%s: got %q, %v, and the digest of the password is %q", tc.name, got, err, want)
		}
	}
}

func TestNameIn(t *testing.T) {
	for code, want := range map[string]string{
		"#!lua name=limits\nredis.call()": "limits",
		"-- #!lua name=limits":            "",
		"":                                "",
	} {
		if got := nameIn([]byte(code)); got != want {
			t.Errorf("%q: got %q, want %q", code, got, want)
		}
	}
}
