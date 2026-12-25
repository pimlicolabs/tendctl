package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestDatabaseNormalize(t *testing.T) {
	s := databaseSpec{Name: "appdb"}
	if err := s.Normalize(); err != nil || *s.Port != 5432 || s.Owner != nil || s.Encoding != nil || s.Locale != nil {
		t.Errorf("defaults: %+v, %v", s, err)
	}
	if got := (database{}).ID(&s); got != "appdb" {
		t.Errorf("ID %q", got)
	}
	s.Port = new(5433)
	if got := (database{}).ID(&s); got != "appdb on port 5433" {
		t.Errorf("ID %q", got)
	}
	for want, s := range map[string]databaseSpec{
		"name cannot be empty":      {},
		"at most 63 bytes":          {Name: strings.Repeat("é", 32)},
		"comes with the server":     {Name: "template1"},
		"owner cannot be empty":     {Name: "a", Owner: new("")},
		"encoding cannot be empty":  {Name: "a", Encoding: new("")},
		"cannot hold a NUL":         {Name: "a", Locale: new("C\x00")},
		"port 65536: use 1 to 6553": {Name: "a", Port: new(65536)},
	} {
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want %q", s, err, want)
		}
	}
}

func TestCreateDatabase(t *testing.T) {
	for _, tc := range []struct {
		spec    databaseSpec
		version int
		want    string
	}{
		{databaseSpec{Name: `a"b`}, 170002, `create database "a""b";`},
		{databaseSpec{Name: "a", Owner: new("app")}, 170002, `create database "a" owner "app";`},
		{databaseSpec{Name: "a", Encoding: new("UTF8")}, 170002, `create database "a" template template0 encoding E'UTF8';`},
		{databaseSpec{Name: "a", Locale: new("C")}, 149999, `create database "a" template template0 lc_collate E'C' lc_ctype E'C';`},
		{databaseSpec{Name: "a", Owner: new("app"), Encoding: new("UTF8"), Locale: new("it's")}, 150000,
			`create database "a" owner "app" template template0 encoding E'UTF8' locale_provider libc lc_collate E'it''s' lc_ctype E'it''s';`},
	} {
		if got := createDatabase(&tc.spec, tc.version); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
}

func TestLocale(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"en_US.UTF-8", "en_US.utf8", true},
		{"de_DE.ISO-8859-15@euro", "de_DE.iso885915@euro", true},
		{"C", "C", true},
		{"C", "C.UTF-8", false},
		{"en_US.UTF-8", "en_GB.UTF-8", false},
		{"en_US.UTF-8", "en_us.UTF-8", false},
		{"de_DE.UTF-8", "de_DE.UTF-8@euro", false},
	} {
		if got := sameLocale(tc.a, tc.b); got != tc.same {
			t.Errorf("%s and %s: same %v", tc.a, tc.b, got)
		}
	}
	for want, l := range map[string]liveLocale{
		"en_US.UTF-8":                      {Collate: "en_US.UTF-8", Ctype: "en_US.UTF-8"},
		"C.UTF-8":                          {Collate: "C.UTF-8", Ctype: "C.UTF-8", Provider: "c"},
		"C for LC_COLLATE, X for LC_CTYPE": {Collate: "C", Ctype: "X", Provider: "c"},
		"en-US (of ICU)":                   {Collate: "C", Ctype: "C", Provider: "i", Locale: "en-US"},
		"C.UTF-8 (built into PostgreSQL)":  {Collate: "C", Ctype: "C", Provider: "b", Locale: "C.UTF-8"},
	} {
		if got := l.name(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestUnchangeable(t *testing.T) {
	s := &databaseSpec{Name: "appdb"}
	live := databaseObserved{Owner: "a", Encoding: "UTF8", Locale: "C"}
	want := live
	want.Owner = "b"
	if err := unchangeable(s, live, want); err != nil {
		t.Errorf("another owner: %v", err)
	}
	want.Encoding = "LATIN1"
	if err := unchangeable(s, live, want); err == nil || !strings.Contains(err.Error(), "has the encoding UTF8, not LATIN1") {
		t.Errorf("another encoding: %v", err)
	}
	want.Encoding, want.Locale = "UTF8", "de_DE.UTF-8"
	if err := unchangeable(s, live, want); err == nil || !strings.Contains(err.Error(), "has the locale C, not de_DE.UTF-8") {
		t.Errorf("another locale: %v", err)
	}
}

func TestContents(t *testing.T) {
	for want, in := range map[string]contents{
		"":                             {},
		"holds 1 table (public.users)": {Tables: 1, Names: []string{"public.users"}},
		"holds 7 tables (a.a, a.b and 5 more) and 1 large object": {Tables: 7, Names: []string{"a.a", "a.b"}, LargeObjects: 1},
		"holds 2 large objects":                                   {LargeObjects: 2},
	} {
		if got := in.String(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestCheckServer(t *testing.T) {
	found := resource.RemovalCheck{Loses: "all"}
	for _, tc := range []struct {
		name    string
		err     error
		loses   string
		problem string
		fails   bool
	}{
		{name: "an answer", loses: "all"},
		{name: "a failed query", err: errors.New("permission denied"), loses: "all", fails: true},
		{name: "stopped", err: fmt.Errorf("%w: refused", errNoServer), problem: "PostgreSQL has to run to drop the database appdb, and none answers on port 5433"},
		{name: "not installed", err: fmt.Errorf("%w: %w", errNoServer, exec.ErrNotFound)},
	} {
		got, err := checkServer(found, tc.err, "database appdb", 5433)
		if got.Loses != tc.loses || !strings.HasPrefix(got.Problem, tc.problem) || (got.Problem == "") != (tc.problem == "") || (err != nil) != tc.fails {
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
	}
}
