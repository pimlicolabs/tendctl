package resources

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
)

// Ansible's test hashes: SHA-512 with rounds, and yescrypt.
const (
	hashRounds = "$6$rounds=656000$TT4O7jz2M57npccl$33LF6FcUMSW11qrESXL1HX0BS.bsiT6aenFLLiVpsQh6hDtI9pJh5iY7x8J7ePkN4fP8hmElidHXaeD51pbGS."
	hashPlus   = "$6$rounds=656000$tgK3gYTyRLUmhyv2$lAFrYUQwn7E6VsjPOwQwoSx30lmpiU9r/E0Al7tzKrR9mkodcMEZGe9OXD0H/clOn6qdsUnaL4zefy5fG+++++"
	hashYes    = "$y$jCT$ZiF3ZV39/maUl9Lzt2Hk80$Ih6bI4OXU52OnWWqt3T1BAmVn8eH.4qlcP.8/NOjGN5"
	// openssl passwd -6 -salt tendsalt1 tend-pw-1
	hashH1 = "$6$tendsalt1$RtxHyfPP0mWzOBU/2vZhgmLcALSnpK0j43cnc16GZ4ysXvtZzmmItvyx572xPD.L0a9zC/hN4Daaj4LvXooL6."
)

func decodeUser(t *testing.T, raw string) (*UserSpec, error) {
	t.Helper()
	s, err := User.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return s.(*UserSpec), nil
}

func TestUserSpecNormalize(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string // the spec as JSON after Normalize
	}{
		{`{"name":"app"}`, `{"name":"app","groups":null}`},
		{`{"name":"app","uid":0}`, `{"name":"app","uid":0,"groups":null}`},
		{`{"name":"app","uid":4294967294}`, `{"name":"app","uid":4294967294,"groups":null}`},
		{`{"name":"app","comment":""}`, `{"name":"app","comment":"","groups":null}`},
		{`{"name":"app","comment":"Jöhn Dœ,Room 1"}`, `{"name":"app","comment":"Jöhn Dœ,Room 1","groups":null}`},
		{`{"name":"app","comment":"Full Name; rm -rf /"}`, `{"name":"app","comment":"Full Name; rm -rf /","groups":null}`},
		{`{"name":"app","groups":[]}`, `{"name":"app","groups":[]}`},
		{`{"name":"app","groups":["sys","bin","daemon","bin"]}`, `{"name":"app","groups":["bin","daemon","sys"]}`},
		{`{"name":"app","groups":["app"]}`, `{"name":"app","groups":["app"]}`},
		{`{"name":"app","password_hash":"!"}`, `{"name":"app","groups":null,"password_hash":"!"}`},
	} {
		s, err := decodeUser(t, tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		got, _ := json.Marshal(s)
		if string(got) != tc.want {
			t.Errorf("%s: %s, want %s", tc.raw, got, tc.want)
		}
		// A stored spec decodes to the same spec: [] and null stay apart.
		again, err := decodeUser(t, string(got))
		if err != nil {
			t.Errorf("%s: again: %v", got, err)
			continue
		}
		if (again.Groups == nil) != (s.Groups == nil) {
			t.Errorf("%s: groups %#v after the round trip, was %#v", got, again.Groups, s.Groups)
		}
	}
	for _, tc := range []struct{ raw, err string }{
		{`{"name":"my user"}`, `user "my user" must be a user or group name`},
		{`{"name":"some user; whoami"}`, `user "some user; whoami" must be a user or group name`},
		{`{"name":"app","uid":-1}`, `uid -1 must be from 0 to 4294967294`},
		{`{"name":"app","uid":4294967295}`, `uid 4294967295 must be from 0 to 4294967294`},
		{`{"name":"app","comment":"a:b"}`, `comment must be valid UTF-8 without ":" or control characters`},
		{`{"name":"app","comment":"a\nb"}`, `comment must be valid UTF-8 without ":"`},
		{`{"name":"app","comment":"a\tb"}`, `comment must be valid UTF-8 without ":"`},
		{`{"name":"app","comment":"a\u0085b"}`, `comment must be valid UTF-8 without ":"`},
		{`{"name":"app","comment":"a\u007fb"}`, `comment must be valid UTF-8 without ":"`},
		{`{"name":"app","groups":["group one"]}`, `groups: group "group one" must be a user or group name`},
		{`{"name":"app","groups":["ok",""]}`, `groups: group "" must be a user or group name`},
		{`{"name":"app","home":"rel"}`, `home: `},
		{`{"name":"app","shell":"sh"}`, `shell: `},
	} {
		_, err := decodeUser(t, tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: error %v, want %q", tc.raw, err, tc.err)
		}
	}
	// Invalid UTF-8 cannot pass through JSON: Normalize checks it directly.
	bad := "a\xffb"
	if err := (&UserSpec{Name: "app", Comment: &bad}).Normalize(); err == nil {
		t.Error("invalid UTF-8 in comment accepted")
	}
	// A rejected hash never shows in the error.
	for _, h := range []string{"plain-secret", hashPlus, "$1$saltsalt$secretsecretsecretsecre", "!!"} {
		err := (&UserSpec{Name: "app", PasswordHash: h}).Normalize()
		want := `password_hash must be a yescrypt, SHA-512, SHA-256 or bcrypt hash, optionally after "!", or "!" or "*"; make one with openssl passwd -6, letting it pick the salt`
		if err == nil || err.Error() != want {
			t.Errorf("%q: error %v", h, err)
		}
	}
}

// TestValidPasswordHash holds the rule to Fedora 45's chpasswd -e verdicts
// (shadow 4.20), checked in a fedora:45 container, narrowed to the settings
// libxcrypt refuses, checked with crypt(3) on Ubuntu 22.04, 24.04 and 26.04,
// Debian 13, Fedora 44 and 45, Rocky 8 and 9 and AlmaLinux 10.
func TestValidPasswordHash(t *testing.T) {
	sha256Hash := "$5$saltsalt$" + strings.Repeat("a", 43)
	bcrypt := "$2b$12$" + strings.Repeat("a", 53)
	for _, h := range []string{
		hashRounds, hashYes, hashH1, "!", "*", "!*", "!" + hashH1, "!" + hashYes, sha256Hash, bcrypt,
		"$6$rounds=1000$salt$" + strings.Repeat("x", 86),
		// openssl passwd -6 -salt with every character libxcrypt takes in
		// a salt besides letters and digits.
		"$6$\"#%&'()+,-./<=>?$r9PRRQvggMR0iT5lrLCnUacn54aM1QSJE./f3anNRdgew1gQypc/OFQs5L6oQSO/c5F7Nz.IxpOTlE7PZSOnp1",
		"$6$@[]^_`{|}~AZaz09$C0IwCgOINHf7qe7zcTQH80p5Q1QvETVZ80FRCVUcxm/5wQz.n02ThxJrIIiVh3yxQ7DozeI71a/lwkzqvKuHN/",
		"$5$\"#%&'()+,-./<=>?$H0UxROPO7dTz6BgZdSy16Yp4xZT9PTEIFkl9yAFQmoA",
		"$2a$04$" + strings.Repeat("a", 53), "$2x$31$" + strings.Repeat("a", 53), "$2y$10$" + strings.Repeat("a", 53),
	} {
		if !passwordHash.MatchString(h) {
			t.Errorf("%q rejected", h)
		}
	}
	for _, h := range []string{
		hashPlus, "!!", "*************", "*LK*", "$1$abc$abcdefghijklmnopqrstuv", "abcdefghijklm",
		"$gy$jCT$ZiF3ZV39/maUl9Lzt2Hk80$Ih6bI4OXU52OnWWqt3T1BAmVn8eH.4qlcP.8/NOjGN5", "plain", "**",
		"$6$rounds=999$TT4O7jz2M57npccl$" + strings.Repeat("x", 86),
		"$6$TT4O7jz2M57npccl0$" + strings.Repeat("x", 86), // a 17-character salt
		hashH1 + "\n", hashH1[:len(hashH1)-1], hashH1 + "x", "!!" + hashH1,
		// Fedora 45's chpasswd writes these, but libxcrypt 4.4.27 and later
		// refuse the salt: openssl passwd -6 -salt 'tend salt!' pw.
		"$6$tend salt!$mTTCPZsXtRQdQMP9.D45S2UNR3gHxgEh022bbmVFcONESnxbsijBj7wNiZuJgP5VKnpdGOD14JMMvp6Fb1.HT/",
		"$6$a b$" + strings.Repeat("x", 86),
		// Nine characters, 18 bytes: Fedora 45's chpasswd counts bytes.
		"$6$ééééééééé$" + strings.Repeat("x", 86),
		// libxcrypt takes bcrypt costs 04 to 31.
		"$2b$99$qLIA.a1uYcMIfUNTKqTvJ.UI6vD03eSdmG93KP5S27vkELzplexn6",
		"$2b$03$" + strings.Repeat("a", 53), "$2b$32$" + strings.Repeat("a", 53),
	} {
		if passwordHash.MatchString(h) {
			t.Errorf("%q accepted", h)
		}
	}
	// Each byte in a SHA-crypt salt: libxcrypt 4.4.27 and later refuse
	// control characters, space, !*;\, DEL and every byte from 0x80; $ ends
	// the salt and : the field.
	for b := 0; b < 256; b++ {
		want := b > 0x20 && b < 0x7f && !strings.ContainsRune("!$*:;\\", rune(b))
		for _, prefix := range []string{"$6$", "$5$"} {
			n := 86
			if prefix == "$5$" {
				n = 43
			}
			h := prefix + "ab" + string([]byte{byte(b)}) + "cd$" + strings.Repeat("x", n)
			if got := passwordHash.MatchString(h); got != want {
				t.Errorf("salt byte %#x in %s: accepted %v, want %v", b, prefix, got, want)
			}
		}
	}
}

func TestParseGroupFile(t *testing.T) {
	// Lines of fewer than four fields name no member: blank lines, comments,
	// other text, and NIS lines. A "#" line of four fields is a group, as
	// glibc and usermod -G read it.
	g := parseGroupFile("root:x:0:\n# a comment\n#\nmyapp:x:1001:app2,xapp\napp2:x:1002:app\n\n+nis\n-other::\n+:::app\nsys:x:3:bin,app\nshort:x:5\nplain\n# old:x:9:app\nsys2:x:4:app\n")
	if got := memberOf(g, "app"); !slices.Equal(got, []string{"# old", "app2", "sys", "sys2"}) {
		t.Errorf("app is in %q", got)
	}
	if got := memberOf(g, "nobody"); got != nil {
		t.Errorf("nobody is in %q", got)
	}
	if err := checkGroupLines(g, "app", []string{"sys"}); err != nil {
		t.Error(err)
	}
	// glibc reads the members of a line of more than four fields from
	// everything after the third ":"; usermod -G cannot change the line.
	g = parseGroupFile("root:x:0:\nodd:x:1:app,b:c\nodd2:x:2:b:c\nsys:x:3:app\n")
	if got := memberOf(g, "app"); !slices.Equal(got, []string{"odd", "sys"}) {
		t.Errorf("app is in %q", got)
	}
	if g[1].odd == nil || g[1].odd.Error() != `/etc/group line 2 is not name:password:gid:members: "odd:x:1:app,b:c"` {
		t.Errorf("odd line: %v", g[1].odd)
	}
	for _, tc := range []struct {
		user string
		want []string
		err  string
	}{
		// Listed in an odd line, or wanting its group: the plan fails.
		{"app", nil, "line 2"},
		{"other", []string{"odd2"}, "line 3"},
		// Odd lines of other groups do not concern the user.
		{"other", []string{"sys"}, ""},
		{"other", []string{}, ""},
	} {
		err := checkGroupLines(g, tc.user, tc.want)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s %q: %v, want %q", tc.user, tc.want, err, tc.err)
		}
	}
}

func TestManagedUser(t *testing.T) {
	a := userAccount{UID: 1001, Comment: "Full", Home: "/home/app", Shell: "/bin/bash", Groups: []string{"bin"}}
	uid, comment := 1, ""
	for _, tc := range []struct {
		s    UserSpec
		want string
	}{
		{UserSpec{Name: "app"}, `{}`},
		{UserSpec{Name: "app", Home: "/x", Shell: "/bin/sh"}, `{"home":"/home/app","shell":"/bin/bash"}`},
		{UserSpec{Name: "app", UID: &uid, Comment: &comment}, `{"comment":"Full","uid":1001}`},
		{UserSpec{Name: "app", Groups: []string{}}, `{"groups":["bin"]}`},
		{UserSpec{Name: "app", PasswordHash: hashH1}, `{"password_hash":"sha256:` + sha256Hex([]byte("!")) + `"}`},
	} {
		got, _ := json.Marshal(managedUser(&tc.s, a, "!"))
		if string(got) != tc.want {
			t.Errorf("%+v: %s, want %s", tc.s, got, tc.want)
		}
	}
	// No groups and [] observe alike.
	o := managedUser(&UserSpec{Name: "app", Groups: []string{}}, userAccount{}, "")
	got, _ := json.Marshal(o)
	want, _ := json.Marshal(userObserved{Groups: []string{}})
	if string(got) != string(want) {
		t.Errorf("no groups: %s, want %s", got, want)
	}
}

func TestUseraddArgs(t *testing.T) {
	uid, comment := 4801, "Full Name; rm -rf /"
	for _, tc := range []struct {
		s    UserSpec
		want string
	}{
		{UserSpec{Name: "app"}, "--no-create-home"},
		{UserSpec{Name: "app", Groups: []string{}}, "--no-create-home"},
		{UserSpec{Name: "app", System: true, UID: &uid, Comment: &comment, Home: "/srv/app", Shell: "/bin/sh", Groups: []string{"bin", "daemon"}},
			"--no-create-home|--system|--uid|4801|--comment|Full Name; rm -rf /|--home-dir|/srv/app|--shell|/bin/sh|--groups|bin,daemon"},
	} {
		if got := strings.Join(useraddArgs(&tc.s), "|"); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.s, got, tc.want)
		}
	}
}

func TestUsermodArgs(t *testing.T) {
	uid, comment, empty := 4802, "New", ""
	have := userAccount{UID: 4801, Comment: "Old", Home: "/home/app", Shell: "/bin/bash", Groups: []string{"bin"}}
	for _, tc := range []struct {
		s    UserSpec
		want string
	}{
		{UserSpec{Name: "app"}, ""},
		{UserSpec{Name: "app", Home: "/home/app", Shell: "/bin/bash", Groups: []string{"bin"}}, ""},
		{UserSpec{Name: "app", UID: &uid, Comment: &comment, Home: "/srv/app", Shell: "/bin/sh", Groups: []string{"bin", "sys"}},
			"--uid|4802|--comment|New|--home|/srv/app|--shell|/bin/sh|--groups|bin,sys"},
		{UserSpec{Name: "app", Comment: &empty, Groups: []string{}}, "--comment||--groups|"},
		{UserSpec{Name: "app", Shell: "/bin/sh"}, "--shell|/bin/sh"},
	} {
		if got := strings.Join(usermodArgs(&tc.s, managedUser(&tc.s, have, "")), "|"); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.s, got, tc.want)
		}
	}
	// No groups and [] are equal.
	if got := usermodArgs(&UserSpec{Name: "app", Groups: []string{}}, userObserved{}); got != nil {
		t.Errorf("no groups: %q", got)
	}
}

func TestSetPasswordKeepsHashOutOfArgs(t *testing.T) {
	if cmd := passwordCommand("app", hashH1); cmd.Name != "chpasswd" || !slices.Equal(cmd.Args, []string{"-e"}) || cmd.Stdin != "app:"+hashH1+"\n" {
		t.Errorf("%+v", cmd)
	}
}

func TestDesiredRejectsYescryptOnEL8(t *testing.T) {
	el8 := []facts.OS{
		{ID: "rocky", VersionID: "8.10", Family: "rhel"},
		{ID: "almalinux", VersionID: "8.9", Family: "rhel"},
		{ID: "centos", VersionID: "8", Family: "rhel"},
	}
	others := []facts.OS{
		{ID: "rocky", VersionID: "9.6", Family: "rhel"},
		{ID: "almalinux", VersionID: "10.0", Family: "rhel"},
		{ID: "fedora", VersionID: "8", Family: "rhel"},
		{ID: "fedora", VersionID: "45", Family: "rhel"},
		{ID: "ubuntu", VersionID: "22.04", Family: "debian"},
		{ID: "debian", VersionID: "13", Family: "debian"},
	}
	for _, host := range el8 {
		for _, h := range []string{hashYes, "!" + hashYes} {
			if err := checkYescrypt(host, h); err == nil || err.Error() != "yescrypt hashes cannot be checked on EL8 (libxcrypt 4.1): use a SHA-512 hash, made by openssl passwd -6" {
				t.Errorf("%+v %q: %v", host, h, err)
			}
		}
		if err := checkYescrypt(host, hashH1); err != nil {
			t.Errorf("%+v SHA-512: %v", host, err)
		}
	}
	for _, host := range others {
		if err := checkYescrypt(host, hashYes); err != nil {
			t.Errorf("%+v: %v", host, err)
		}
	}
	// The digest stands in for the hash, in full.
	o, err := userImpl{}.Desired(nil, &UserSpec{Name: "app", PasswordHash: hashH1})
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(o.PasswordHash) || o.PasswordHash != passwordDigest(hashH1) {
		t.Errorf("digest %q", o.PasswordHash)
	}
}
