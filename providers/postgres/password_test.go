package main

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/provider"
)

// TestScram checks against RFC 7677's example, in PostgreSQL's form.
func TestScram(t *testing.T) {
	salt, _ := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	got, err := scram("pencil", salt, 4096)
	if want := "SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$WG5d8oPm3OtcPnkdi4Uo7BkeZkBFzpcXkuLmtbsT4qY=:wfPLwcE6nTWhTAmQ7tl2KeoiWGPlZqQxSrmfPwDl2dU="; got != want || err != nil {
		t.Errorf("got %s, %v, want %s", got, err, want)
	}
}

func TestMatches(t *testing.T) {
	verifier, err := newVerifier("pass")
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum([]byte("passapp"))
	old := "md5" + hex.EncodeToString(sum[:])
	// SASLprep makes these the same.
	wide, _ := newVerifier("pass\u2168")
	for _, tc := range []struct {
		stored, password string
		want             bool
	}{
		{verifier, "pass", true},
		{verifier, "Pass", false},
		{verifier, verifier, true},
		{old, "pass", true},
		{old, "other", false},
		{old, old, true},
		{wide, "passIX", true},
		{"", "pass", false},
		{"pass", "pass", false},
	} {
		if got := matches(tc.stored, "app", tc.password); got != tc.want {
			t.Errorf("matches(%q, %q) = %v", tc.stored, tc.password, got)
		}
	}
	if again, _ := newVerifier(verifier); again != verifier {
		t.Errorf("a verifier became %s", again)
	}
}

func TestNormalize(t *testing.T) {
	for want, s := range map[string]*roleSpec{
		"":                      {Name: "app", MemberOf: []string{"b", "a", "b"}},
		"at most 63 bytes":      {Name: strings.Repeat("x", 64)},
		"name cannot be empty":  {},
		"member of itself":      {Name: "app", MemberOf: []string{"app"}},
		"use 1 to 65535":        {Name: "app", Port: new(0)},
		"password cannot be":    {Name: "app", Password: new(provider.Secret(""))},
		"cannot hold a NUL cha": {Name: "a\x00"},
	} {
		err := s.Normalize()
		if want == "" && (err != nil || strings.Join(s.MemberOf, " ") != "a b") || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%+v: got %v, want %q", s, err, want)
		}
	}
}
