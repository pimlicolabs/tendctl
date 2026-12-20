package resources

import (
	"fmt"
	"strings"
	"testing"
)

func TestCheckAccountName(t *testing.T) {
	for _, name := range []string{
		"docker", "Docker", "my.group", "1abc", "a-b", "_x", "x$", ".x", "a..b", "x.$",
		strings.Repeat("a", 32), strings.Repeat("a", 31) + "$",
	} {
		if err := checkAccountName("group", name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{
		"", "123", "0", "-lead", "+plus", "~t", "my group", "my group; whoami", "a,b", "a:b",
		"a/b", "é", ".", "..", "a\nb", "a\n", "a$b", "$", "a\tb", "a@b", "a*b",
		strings.Repeat("a", 33), strings.Repeat("a", 32) + "$",
	} {
		for _, attr := range []string{"user", "group"} {
			err := checkAccountName(attr, name)
			if err == nil {
				t.Errorf("%s %q accepted", attr, name)
				continue
			}
			want := fmt.Sprintf("%s %q", attr, name) + ` must be a user or group name: letters, digits, ".", "_" and "-", not starting with "-", not only digits, at most 32 characters`
			if err.Error() != want {
				t.Errorf("%s %q: error %q, want %q", attr, name, err, want)
			}
		}
	}
}

func TestParseEntry(t *testing.T) {
	for _, tc := range []struct {
		db, key, out string
		fields       int
		want         []string
	}{
		{"group", "docker", "docker:x:999:alice,bob\n", 4, []string{"docker", "x", "999", "alice,bob"}},
		{"group", "g", "g::1000:\n", 4, []string{"g", "", "1000", ""}},
		{"group", "g", "g:x:1000:", 4, []string{"g", "x", "1000", ""}},
		{"passwd", "tester", "tester:x:1001:1001:Full Name, Room 1:/home/tester:/bin/bash\n", 7,
			[]string{"tester", "x", "1001", "1001", "Full Name, Room 1", "/home/tester", "/bin/bash"}},
		{"shadow", "tester", "tester:!:20000:0:99999:7:::\n", 9, []string{"tester", "!", "20000", "0", "99999", "7", "", "", ""}},
	} {
		got, err := parseEntry(tc.db, tc.key, tc.out, tc.fields)
		if err != nil {
			t.Errorf("%q: %v", tc.out, err)
			continue
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || len(got) != len(tc.want) {
			t.Errorf("%q: %q, want %q", tc.out, got, tc.want)
		}
	}
	for _, tc := range []struct {
		db, key, out string
		fields       int
	}{
		{"group", "docker", "docker:x:999\n", 4},
		{"group", "docker", "docker:x:999:a:b\n", 4},
		{"group", "docker", "dockerx:x:999:\n", 4},
		{"group", "docker", "docker:x:999:\ndocker:x:998:\n", 4},
		{"group", "docker", "", 4},
		{"passwd", "1000", "tester:x:1000:1000::/home/tester:/bin/sh\n", 7},
	} {
		_, err := parseEntry(tc.db, tc.key, tc.out, tc.fields)
		want := "unexpected " + tc.db + " entry for " + tc.key + ": "
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: error %v, want %q...", tc.out, err, want)
		}
	}
}

func TestParseID(t *testing.T) {
	for s, want := range map[string]int{"0": 0, "999": 999, "4294967295": 4294967295} {
		if got, err := parseID(s); err != nil || got != want {
			t.Errorf("%q: %d, %v", s, got, err)
		}
	}
	for _, s := range []string{"-1", "x", "4294967296", "", " 1", "1.0", "+1"} {
		_, err := parseID(s)
		if err == nil || err.Error() != fmt.Sprintf("uid or gid %q", s)+" is not a number from 0 to 4294967295" {
			t.Errorf("%q: error %v", s, err)
		}
	}
}

// TestAccountNameAttributes: every attribute that names an account takes
// shadow's rule, with checkAccountName's error.
func TestAccountNameAttributes(t *testing.T) {
	specs := map[string]func(user string) interface{ Normalize() error }{
		"user name": func(u string) interface{ Normalize() error } { return &UserSpec{Name: u} },
		"git_config user": func(u string) interface{ Normalize() error } {
			return &GitConfigSpec{User: u, Key: "user.name", Value: "x"}
		},
		"git_repo user": func(u string) interface{ Normalize() error } {
			return &GitRepoSpec{URL: "https://example.com/x.git", Path: "/srv/x", User: u}
		},
		"exec user": func(u string) interface{ Normalize() error } {
			return &ExecSpec{Command: "true", Creates: "/x", Irreversible: true, User: u}
		},
		"systemd_service user": func(u string) interface{ Normalize() error } {
			return &SystemdServiceSpec{Name: "x", User: u}
		},
	}
	for name, spec := range specs {
		if err := spec("tester").Normalize(); err != nil {
			t.Errorf("%s tester: %v", name, err)
		}
		err := spec("my user").Normalize()
		if want := `user "my user" must be a user or group name`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s \"my user\": error %v, want %q", name, err, want)
		}
	}
	if err := (&GitConfigSpec{Key: "user.name", Value: "x"}).Normalize(); err == nil || !strings.Contains(err.Error(), `user "" must be a user or group name`) {
		t.Errorf("git_config without user: %v", err)
	}
	if err := (&UserSpec{}).Normalize(); err == nil || !strings.Contains(err.Error(), `user "" must be`) {
		t.Errorf("user without name: %v", err)
	}
	e := &ExecSpec{Command: "true", Creates: "/x", Irreversible: true}
	if err := e.Normalize(); err != nil || e.User != "root" {
		t.Errorf("exec without user: %q, %v", e.User, err)
	}
	g := &GitRepoSpec{URL: "https://example.com/x.git", Path: "/srv/x"}
	if err := g.Normalize(); err != nil || g.User != "root" {
		t.Errorf("git_repo without user: %q, %v", g.User, err)
	}
	if err := (&SystemdServiceSpec{Name: "x"}).Normalize(); err != nil {
		t.Errorf("systemd_service without user: %v", err)
	}
}
