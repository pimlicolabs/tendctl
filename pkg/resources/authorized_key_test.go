package resources

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestAuthorizedKeyNormalize(t *testing.T) {
	_, edBlob, _ := strings.Cut(testEd25519, " ")
	allOptions := []string{
		"restrict", "cert-authority",
		"agent-forwarding", "port-forwarding", "x11-forwarding", "pty", "user-rc", "touch-required", "verify-required",
		"no-agent-forwarding", "no-port-forwarding", "no-X11-forwarding", "no-pty", "no-user-rc", "no-touch-required", "no-verify-required",
		"NO-PTY", "Restrict",
		`command="echo \"hi\" 'bar baz'"`, `environment="A=b c"`, `expiry-time="20300101"`, `from="10.0.0.0/8,!10.0.0.1"`,
		`permitlisten="localhost:8080"`, `permitopen="a:1"`, `permitopen="b:2"`, `principals="alice,bob"`, `tunnel="1"`,
	}
	for _, tc := range []struct {
		name string
		in   AuthorizedKeySpec
		// key, comment and id of the normalized spec.
		key, comment, id string
		options          []string
	}{
		{"comment and newline", AuthorizedKeySpec{User: "tester", Key: testEd25519 + " alice@example\n"},
			testEd25519 + " alice@example", "alice@example", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", nil},
		{"no comment", AuthorizedKeySpec{User: "tester", Key: testEd25519},
			testEd25519, "", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", nil},
		{"blanks", AuthorizedKeySpec{User: "tester", Key: " \tssh-ed25519\t " + edBlob + "  two  words \t\n"},
			testEd25519 + " two  words", "two  words", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", nil},
		{"rsa", AuthorizedKeySpec{User: "root", Key: testRSA + " rsa key"},
			testRSA + " rsa key", "rsa key", "root: SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM", nil},
		{"ecdsa", AuthorizedKeySpec{User: "a.b-c_d", Key: testECDSA256},
			testECDSA256, "", "a.b-c_d: SHA256:mWiWzfAkSUKYPbSZfcgnHQgDx5WOrFEjQU4Q152MKP0", nil},
		{"sk", AuthorizedKeySpec{User: "tester", Key: testSKEd25519 + " user@host"},
			testSKEd25519 + " user@host", "user@host", "tester: SHA256:DHjX6VrEP/o3SrJoKklwB2G3WlCxTaPABrpKBH6ZmQw", nil},
		{"every option", AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: allOptions},
			testEd25519, "", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", allOptions},
		{"no options", AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{}},
			testEd25519, "", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", nil},
		// principals with cert-authority, in any order and case.
		{"principals of a CA", AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`principals="deploy"`, "Cert-Authority"}},
			testEd25519, "", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", []string{`principals="deploy"`, "Cert-Authority"}},
		{"rsa 1024 bits", AuthorizedKeySpec{User: "tester", Key: testRSA1024},
			testRSA1024, "", "tester: SHA256:TmSdNd3srqMNoW9o0wUlDDpp95ZqXdroNK3QuD6eWjI", nil},
		// absent keeps the comment in the spec; the ID has none.
		{"absent", AuthorizedKeySpec{User: "tester", Key: testEd25519 + " old", Absent: true},
			testEd25519 + " old", "old", "tester: SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis", nil},
	} {
		s := tc.in
		if err := s.Normalize(); err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if s.Key != tc.key || s.comment != tc.comment || !reflect.DeepEqual(s.Options, tc.options) {
			t.Errorf("%s: key %q, comment %q, options %q", tc.name, s.Key, s.comment, s.Options)
		}
		if id := AuthorizedKey.ID(&s); id != tc.id {
			t.Errorf("%s: id %q, want %q", tc.name, id, tc.id)
		}
		// Normalizing again changes nothing: state keeps the normalized
		// spec.
		again := s
		if err := again.Normalize(); err != nil || !reflect.DeepEqual(again, s) {
			t.Errorf("%s: again: %v, %+v", tc.name, err, again)
		}
	}

	_, rsaBlob, _ := strings.Cut(testRSA, " ")
	for _, tc := range []struct {
		in   AuthorizedKeySpec
		want string
	}{
		{AuthorizedKeySpec{Key: testEd25519}, `user "" must be a user or group name`},
		{AuthorizedKeySpec{User: "my user", Key: testEd25519}, `user "my user" must be a user or group name`},
		{AuthorizedKeySpec{User: "tester"}, "key: empty"},
		{AuthorizedKeySpec{User: "tester", Key: " \n"}, "key: empty"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519 + " a\n" + testRSA + " b\n"}, "key: one key per resource: use for_each"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519 + " a\rb"}, "key: one key per resource: use for_each"},
		{AuthorizedKeySpec{User: "tester", Key: "no-pty " + testEd25519 + " a"}, "key: put options in options"},
		{AuthorizedKeySpec{User: "tester", Key: `from="10.0.0.0/8",command="echo hi" ` + testEd25519}, "key: put options in options"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519Cert + " alice"}, `key: authorize a certificate's CA with options = ["cert-authority"]`},
		{AuthorizedKeySpec{User: "tester", Key: "ssh-dss AAAAB3NzaC1kc3MAAAACAAEAAAACAAEAAAACAAEAAAACAAE= old"}, "key: ssh-dss (DSA) keys are not supported"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519[:60]}, "key: invalid ssh-ed25519 key: ssh: short read"},
		{AuthorizedKeySpec{User: "tester", Key: "rsa-sha2-512 " + rsaBlob}, "key: the key data is a ssh-rsa key, not rsa-sha2-512"},
		{AuthorizedKeySpec{User: "tester", Key: "ssh-ed25519"}, `key: a public key is written "<type> <base64> [comment]"`},
		{AuthorizedKeySpec{User: "tester", Key: "ssh-ed25519 not*base64"}, "key: the key data is not base64"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Absent: true, Options: []string{"no-pty"}}, "absent excludes options"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{""}}, "options: an option is empty"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"idle-timeout=5m"}}, `options: unknown option "idle-timeout=5m"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"no-restrict"}}, `options: unknown option "no-restrict"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"no-cert-authority"}}, `options: unknown option "no-cert-authority"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"ptyx"}}, `options: unknown option "ptyx"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"no-pty "}}, `options: unknown option "no-pty "`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"no-pty,no-x11-forwarding"}}, `options: "no-pty,no-x11-forwarding" holds several options: write one per element`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`restrict="x"`}}, "options: restrict takes no value"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"command"}}, `options: command needs a value: command="..."`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"from=10.0.0.0/8"}}, `options: the value of from must be in double quotes: from="..."`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`command="echo`}}, `options: "command=\"echo" has no closing quote`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`command="echo \"`}}, `has no closing quote`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`command="a"b"`}}, `text after the closing quote; write a " inside the value as \"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`command="a", no-pty`}}, `text after the closing quote`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"command=\"a\nb\""}}, "must be one line, without NUL"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"command=\"a\x00\""}}, "must be one line, without NUL"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`command="a"`, `command="b"`}}, "options: command is set twice: sshd refuses the key"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`from="a"`, `FROM="b"`}}, "options: from is set twice"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`principals="a"`, `principals="b"`}}, "options: principals is set twice"},
		// Values sshd refuses: it skips the line.
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`expiry-time="2030-01-01"`}}, `options: "expiry-time=\"2030-01-01\"": the value must be a date and time from 1970 on, in the host's time zone, written YYYYMMDD, YYYYMMDDHHMM or YYYYMMDDHHMMSS`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`tunnel="tun0"`}}, `options: "tunnel=\"tun0\"": the value must be a tun device number from 0 to 2147483645, or "any"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`permitopen="db.internal"`}}, `options: "permitopen=\"db.internal\"": the value must be host:port, the port a number from 1 to 65535 or *, an IPv6 address in brackets, such as "[::1]:5432"`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`environment="DEBUG"`}}, `options: "environment=\"DEBUG\"": the value must be NAME=value, the name made of letters, digits and _`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`from="10.0.0.1/8"`}}, `options: "from=\"10.0.0.1/8\"": 10.0.0.1/8 has host bits set: write 10.0.0.0/8`},
		// Lines sshd reads, but that log nobody in.
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`principals="deploy"`}}, "options: principals needs cert-authority: sshd refuses principals on a key that is not a CA"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{"no-pty", `PRINCIPALS="deploy"`, "restrict"}}, "options: principals needs cert-authority"},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`from="127.1/8"`}}, `options: "from=\"127.1/8\"": 127.1/8 has host bits set: write 127.0.0.0/8`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`from="10.1/16,192.168.0.0/16"`}}, `options: "from=\"10.1/16,192.168.0.0/16\"": 10.1/16 has host bits set: write 10.0.0.0/16`},
		{AuthorizedKeySpec{User: "tester", Key: testEd25519, Options: []string{`from="010.0.0.1/8"`}}, `options: "from=\"010.0.0.1/8\"": 010.0.0.1/8 has host bits set: write 8.0.0.0/8`},
		{AuthorizedKeySpec{User: "tester", Key: testRSA768 + " small"}, "key: invalid ssh-rsa key: its modulus has 768 bits: OpenSSH reads RSA keys of 1024 bits or more"},
	} {
		s := tc.in
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.in, err, tc.want)
		}
	}
}

func TestParseKeyLine(t *testing.T) {
	_, ed, _ := strings.Cut(testEd25519, " ")
	_, rsa, _ := strings.Cut(testRSA, " ")
	_, ecdsa, _ := strings.Cut(testECDSA256, " ")
	_, sk, _ := strings.Cut(testSKECDSA, " ")
	for _, tc := range []struct {
		// key is the key looked for; the lines checked with sshd on
		// OpenSSH 8.0 to 10.6 say what it reads.
		text, key string
		want      *keyLine
	}{
		{"ssh-ed25519 " + ed, testEd25519, &keyLine{[]string{}, ""}},
		{"ssh-ed25519 " + ed + " alice@example", testEd25519, &keyLine{[]string{}, "alice@example"}},
		{" \tssh-ed25519\t" + ed + "  root@testing foo  bar baz \t", testEd25519, &keyLine{[]string{}, "root@testing foo  bar baz"}},
		{"no-pty ssh-ed25519 " + ed + " c", testEd25519, &keyLine{[]string{"no-pty"}, "c"}},
		{"no-pty \t ssh-ed25519 \t" + ed, testEd25519, &keyLine{[]string{"no-pty"}, ""}},
		{`command="echo foo 'bar baz'" ssh-ed25519 ` + ed, testEd25519, &keyLine{[]string{`command="echo foo 'bar baz'"`}, ""}},
		{`no-port-forwarding,command="/bin/true" ssh-ed25519 ` + ed + " x", testEd25519, &keyLine{[]string{"no-port-forwarding", `command="/bin/true"`}, "x"}},
		{`permitopen="a:1",permitopen="b:2" ssh-ed25519 ` + ed, testEd25519, &keyLine{[]string{`permitopen="a:1"`, `permitopen="b:2"`}, ""}},
		{`command="a,b \"c\" d",no-pty ssh-ed25519 ` + ed, testEd25519, &keyLine{[]string{`command="a,b \"c\" d"`, "no-pty"}, ""}},
		// sshd takes a signature algorithm of the key's type before it.
		{"rsa-sha2-512 " + rsa + " r", testRSA, &keyLine{[]string{}, "r"}},
		{"no-pty rsa-sha2-256 " + rsa, testRSA, &keyLine{[]string{"no-pty"}, ""}},
		{"webauthn-sk-ecdsa-sha2-nistp256@openssh.com " + sk, testSKECDSA, &keyLine{[]string{}, ""}},
		// A type name before the type is an option for sshd, which it
		// refuses; the line is the key's all the same.
		{"ssh-ed25519 ssh-ed25519 " + ed, testEd25519, &keyLine{[]string{"ssh-ed25519"}, ""}},
		{"", testEd25519, nil},
		{" \t ", testEd25519, nil},
		{"# ssh-ed25519 " + ed, testEd25519, nil},
		{"  #ssh-ed25519 " + ed, testEd25519, nil},
		{"ssh-ed25519 " + rsa, testEd25519, nil},
		{"ssh-ed25519 " + ed + "x", testEd25519, nil},
		{"ssh-ed25519 " + ed, testRSA, nil},
		{`command="unclosed ssh-ed25519 ` + ed, testEd25519, nil},
		{"garbage", testEd25519, nil},
		{"a key: ssh-ed25519 " + ed, testEd25519, nil},
		// The blob in an option belongs to the key after the options.
		{`command="/usr/local/bin/audit ` + ed + ` --strict" ` + testRSA + " rsa-owner", testEd25519, nil},
		{`command="/usr/local/bin/audit ` + ed + ` --strict" ` + testRSA + " rsa-owner", testRSA, &keyLine{[]string{`command="/usr/local/bin/audit ` + ed + ` --strict"`}, "rsa-owner"}},
		// Without its type, or with another type's, the blob is no key.
		{"no-pty " + ed + " alice", testEd25519, nil},
		{"restrict " + ed, testEd25519, nil},
		{"ssh-rsa " + ed, testEd25519, nil},
		{"ED25519 " + ed, testEd25519, nil},
		{"RSA " + rsa, testRSA, nil},
		{"rsa-sha2-512 " + ed, testEd25519, nil},
		{"ecdsa-sha2-nistp384 " + ecdsa, testECDSA256, nil},
		{"ecdsa-sha2-nistp256 " + sk, testSKECDSA, nil},
	} {
		typ, blob, _ := strings.Cut(tc.key, " ")
		k, ok := parseKeyLine(tc.text, typ, blob)
		if ok != (tc.want != nil) || ok && !reflect.DeepEqual(k, *tc.want) {
			t.Errorf("%q: %+v, %v", tc.text, k, ok)
		}
		// A line written from what was read reads the same.
		if ok {
			again, ok := parseKeyLine(keyText(k.options, typ, blob, k.comment), typ, blob)
			if !ok || !reflect.DeepEqual(again, k) {
				t.Errorf("%q: rendered, %+v, %v", tc.text, again, ok)
			}
		}
	}
}

// akSpec is a normalized spec for the test keys.
func akSpec(t *testing.T, key string, absent bool, options ...string) *AuthorizedKeySpec {
	t.Helper()
	s := &AuthorizedKeySpec{User: "tester", Key: key, Options: options, Absent: absent}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAuthorizedKeyObserve(t *testing.T) {
	present := akSpec(t, testEd25519+" new", false, "no-pty")
	absent := akSpec(t, testEd25519+" new", true)
	content := []byte("# keys\n" + testRSA + " other\nrestrict " + testEd25519 + " old\r\n" + testEd25519 + "\n")
	if o := observeKey(content, present); !reflect.DeepEqual(o, authorizedKeyObserved{Options: []string{"restrict"}, Comment: "old", Lines: 2}) {
		t.Errorf("observed %+v", o)
	}
	if o := observeKey(nil, present); !reflect.DeepEqual(o, authorizedKeyObserved{Options: []string{}}) {
		t.Errorf("nothing: %+v", o)
	}
	for _, s := range []*AuthorizedKeySpec{present, absent} {
		d, _ := authorizedKeyImpl{}.Desired(nil, s)
		var want authorizedKeyObserved
		if s.Absent {
			want = authorizedKeyObserved{Options: []string{}}
		} else {
			want = authorizedKeyObserved{Options: []string{"no-pty"}, Comment: "new", Lines: 1}
		}
		if !reflect.DeepEqual(d, want) {
			t.Errorf("absent %v: desired %+v", s.Absent, d)
		}
		// Desired is what Read finds once converged.
		out := s.converge(content, nil)
		if o := observeKey(out, s); !reflect.DeepEqual(o, want) {
			t.Errorf("absent %v: converged %+v, want %+v", s.Absent, o, want)
		}
	}
	if d, _ := (authorizedKeyImpl{}).Desired(nil, akSpec(t, testEd25519, false)); d.Options == nil {
		t.Error("desired options are null")
	}
}

func TestAuthorizedKeyConverge(t *testing.T) {
	ed := testEd25519
	other := testRSA + " other"
	_, edBlob, _ := strings.Cut(ed, " ")
	_, rsaBlob, _ := strings.Cut(testRSA, " ")
	// The RSA key's line, whose forced command holds the ed25519 data.
	rsaLine := `command="/usr/local/bin/audit ` + edBlob + ` --strict" ` + testRSA + " rsa-owner\n"
	for _, tc := range []struct {
		name, in string
		spec     *AuthorizedKeySpec
		want     string
		// removed is the content after removal.
		removed string
	}{
		{"append", "# keys\n" + other + "\n", akSpec(t, ed+" c", false, "no-pty"),
			"# keys\n" + other + "\nno-pty " + ed + " c\n", "# keys\n" + other + "\n"},
		{"append to empty", "", akSpec(t, ed, false),
			ed + "\n", ""},
		// A missing final newline is added first.
		{"append without final newline", other, akSpec(t, ed, false),
			other + "\n" + ed + "\n", other + "\n"},
		{"replace in place", "a\nno-pty " + ed + " old\nb\n", akSpec(t, ed+" new", false, "restrict", `command="echo hi"`),
			"a\nrestrict,command=\"echo hi\" " + ed + " new\nb\n", "a\nb\n"},
		{"copies", ed + " first\n" + other + "\n" + `from="10.9.9.9" ` + ed + "\n" + ed + " third", akSpec(t, ed+" first", false, `from="10.0.0.0/8"`),
			`from="10.0.0.0/8" ` + ed + " first\n" + other + "\n", other + "\n"},
		{"replace without final newline", other + "\n" + ed + " old", akSpec(t, ed+" new", false),
			other + "\n" + ed + " new", other + "\n"},
		{"crlf", other + "\r\n" + ed + " old\r\n", akSpec(t, ed+" new", false),
			other + "\r\n" + ed + " new\r\n", other + "\r\n"},
		// The line already as wanted keeps its spacing.
		{"kept as written", "no-pty  " + ed + "\t c \n", akSpec(t, ed+" c", false, "no-pty"),
			"no-pty  " + ed + "\t c \n", ""},
		{"spacing kept, tabbed neighbours", "\t" + other + "\n" + ed + "  c\n\t# x\n", akSpec(t, ed+" c", false),
			"\t" + other + "\n" + ed + "  c\n\t# x\n", "\t" + other + "\n\t# x\n"},
		{"absent", "no-pty " + ed + " a\n" + other + "\n# " + ed + "\n" + ed + " b\n", akSpec(t, ed, true),
			other + "\n# " + ed + "\n", other + "\n# " + ed + "\n"},
		{"absent, no final newline", other + "\n" + ed, akSpec(t, ed, true),
			other + "\n", other + "\n"},
		{"absent crlf", ed + "\r\n" + other + "\r\n", akSpec(t, ed, true),
			other + "\r\n", other + "\r\n"},
		{"absent, none", other + "\n", akSpec(t, ed, true),
			other + "\n", other + "\n"},
		// Lines sshd reads as another key's, or as none, are left alone.
		{"another key's line", rsaLine + "no-pty " + edBlob + " alice\nrestrict " + edBlob + "\n", akSpec(t, ed+" added", false),
			rsaLine + "no-pty " + edBlob + " alice\nrestrict " + edBlob + "\n" + ed + " added\n",
			rsaLine + "no-pty " + edBlob + " alice\nrestrict " + edBlob + "\n"},
		{"absent, another key's line", rsaLine + "ssh-rsa " + edBlob + "\n", akSpec(t, ed, true),
			rsaLine + "ssh-rsa " + edBlob + "\n", rsaLine + "ssh-rsa " + edBlob + "\n"},
		// A signature algorithm as the type is kept when nothing else
		// changes.
		{"type alias kept", "rsa-sha2-512 " + rsaBlob + " c\n", akSpec(t, testRSA+" c", false),
			"rsa-sha2-512 " + rsaBlob + " c\n", ""},
	} {
		s := tc.spec
		out := s.converge([]byte(tc.in), nil)
		if string(out) != tc.want {
			t.Errorf("%s: converged %q, want %q", tc.name, out, tc.want)
			continue
		}
		if again := s.converge(out, nil); string(again) != tc.want {
			t.Errorf("%s: converged twice %q", tc.name, again)
		}
		if got := s.remove(out); string(got) != tc.removed {
			t.Errorf("%s: removed %q, want %q", tc.name, got, tc.removed)
		}
	}
}

func TestAuthorizedKeyLogins(t *testing.T) {
	_, rsaBlob, _ := strings.Cut(testRSA, " ")
	_, edBlob, _ := strings.Cut(testEd25519, " ")
	rsa := keyLogin{blob: rsaBlob}
	for content, want := range map[string][]keyLogin{
		"":                                      nil,
		"# " + testRSA + "\n\n":                 nil,
		"ssh-rsa somekeydata alias\n":           nil,
		"\"unclosed " + testRSA + "\n":          nil,
		"# x\n \t" + testRSA + " c\r\n":         {rsa},
		"rsa-sha2-512 " + rsaBlob:               {rsa},
		"ssh-ed25519 " + rsaBlob:                nil,
		`no-pty,from="command=" ` + testRSA:     {rsa},
		`no-pty,Command="echo a b" ` + testRSA:  nil,
		`from="cert-authority" ` + testRSA:      {rsa},
		`cert-authority,command="x" ` + testRSA: nil,
		testRSA + "\nno-pty " + testEd25519:     {rsa, {blob: edBlob}},
		`command="echo a b" ` + testRSA + "\nno-pty,Cert-Authority " + testEd25519 + " ca\n": {{blob: edBlob, ca: true}},
	} {
		if got := logins([]byte(content)); !slices.Equal(got, want) {
			t.Errorf("%q: %v", content, got)
		}
	}
}

// akCtx is a context for removals, with paths resources in the config
// keep.
func akCtx(managed ...string) *resource.Ctx {
	c := &resource.Ctx{Managed: map[string]bool{}, Leaving: map[string]bool{}}
	for _, p := range managed {
		c.Managed[p] = true
	}
	return c
}

func TestAuthorizedKeyInHome(t *testing.T) {
	t.Run("created, then removed", func(t *testing.T) {
		home, r, a := testHome(t)
		needXattr(t, home, "x")
		s := akSpec(t, testEd25519+" c", false, "no-pty")
		if err := convergeKeyIn(r, a, s, nil); err != nil {
			t.Fatal(err)
		}
		dir, file := filepath.Join(home, ".ssh"), filepath.Join(home, ".ssh", "authorized_keys")
		if got := mustRead(t, file); got != "no-pty "+testEd25519+" c\n" {
			t.Fatalf("file %q", got)
		}
		for path, mode := range map[string]os.FileMode{dir: 0o700 | os.ModeDir, file: 0o600} {
			fi, err := os.Stat(path)
			if err != nil || fi.Mode() != mode {
				t.Fatalf("%s: %v, %v", path, fi.Mode(), err)
			}
			if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != a.UID || int(st.Gid) != a.GID {
				t.Errorf("%s: owner %d:%d", path, st.Uid, st.Gid)
			}
		}
		// Kept while a resource in the config keeps them, though empty.
		if err := deleteKeyIn(akCtx(dir, file), r, s, "root"); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, file); got != "" {
			t.Fatalf("file %q", got)
		}
		for range 2 { // idempotent
			if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf(".ssh: %v", err)
			}
		}
	})

	t.Run("others' files stay", func(t *testing.T) {
		home, r, a := testHome(t)
		needXattr(t, home, "x")
		ed, ecdsa := akSpec(t, testEd25519, false), akSpec(t, testECDSA256, false)
		for _, s := range []*AuthorizedKeySpec{ed, ecdsa} {
			if err := convergeKeyIn(r, a, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		mustWrite(t, filepath.Join(home, ".ssh", "config"), "Host x\n", 0o600)
		// The file the first key created stays while the second key is in
		// it, then goes with the second key; ~/.ssh holds the user's file.
		for _, s := range []*AuthorizedKeySpec{ed, ecdsa} {
			if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Lstat(filepath.Join(home, ".ssh", "authorized_keys")); !os.IsNotExist(err) {
			t.Fatalf("authorized_keys: %v", err)
		}
		if got := mustRead(t, filepath.Join(home, ".ssh", "config")); got != "Host x\n" {
			t.Fatalf("config %q", got)
		}
	})

	t.Run("adopted, then deleted", func(t *testing.T) {
		home, r, a := testHome(t)
		file := filepath.Join(home, ".ssh", "authorized_keys")
		mustWrite(t, file, "# keys\n"+testRSA+" other\nno-pty "+testEd25519+" old\n"+testEd25519, 0o644)
		if err := os.Chmod(filepath.Join(home, ".ssh"), 0o755); err != nil {
			t.Fatal(err)
		}
		s := akSpec(t, testEd25519+" new", false, `from="10.0.0.0/8"`)
		if err := convergeKeyIn(r, a, s, nil); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, file); got != "# keys\n"+testRSA+" other\nfrom=\"10.0.0.0/8\" "+testEd25519+" new\n" {
			t.Fatalf("file %q", got)
		}
		if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, file); got != "# keys\n"+testRSA+" other\n" {
			t.Fatalf("file %q", got)
		}
		for path, mode := range map[string]os.FileMode{filepath.Dir(file): 0o755 | os.ModeDir, file: 0o644} {
			if fi, err := os.Stat(path); err != nil || fi.Mode() != mode {
				t.Fatalf("%s: %v, %v", path, fi.Mode(), err)
			}
		}
	})

	t.Run("the last key of the login user stays", func(t *testing.T) {
		home, r, _ := testHome(t)
		file := filepath.Join(home, ".ssh", "authorized_keys")
		s := akSpec(t, testEd25519, false)
		for _, tc := range []struct {
			user, content, login, want string // want empty: refused
		}{
			{"tester", "# x\n" + testEd25519 + "\n", "tester", ""},
			{"root", "# x\n" + testEd25519 + "\n", "tester", ""},
			{"tester", "# x\n" + testEd25519 + "\n", "root", "# x\n"},
			{"tester", testRSA + "\n" + testEd25519 + "\n", "tester", testRSA + "\n"},
			// A key with a forced command is no way in, and no loss.
			{"tester", `command="x" ` + testRSA + "\n" + testEd25519 + "\n", "tester", ""},
			{"root", "# x\ncommand=\"x\" " + testEd25519 + "\n", "tester", "# x\n"},
			// Gone already: there is nothing to refuse.
			{"tester", "# x\n", "tester", "# x\n"},
		} {
			mustWrite(t, file, tc.content, 0o600)
			s.User = tc.user
			err := deleteKeyIn(akCtx(), r, s, tc.login)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "deleting the last key that logs in") {
					t.Errorf("%+v: err = %v", tc, err)
				}
				tc.want = tc.content
			} else if err != nil {
				t.Errorf("%+v: %v", tc, err)
			}
			if got := mustRead(t, file); got != tc.want {
				t.Errorf("%+v: file %q", tc, got)
			}
		}
	})

	t.Run("the last key stays under absent and options that end its login", func(t *testing.T) {
		home, r, a := testHome(t)
		file := filepath.Join(home, ".ssh", "authorized_keys")
		t.Setenv("SUDO_USER", "tester")
		absent, forced := akSpec(t, testEd25519, true), akSpec(t, testEd25519, false, "no-pty", `Command="x"`)
		plain, ca := akSpec(t, testEd25519, false), akSpec(t, testEd25519, false, "Cert-authority")
		asWanted := authorizedKeyObserved{Options: []string{"no-pty", `Command="x"`}, Lines: 1}
		twoLines := authorizedKeyObserved{Options: []string{}, Lines: 2}
		for _, tc := range []struct {
			user    string
			spec    *AuthorizedKeySpec
			current *authorizedKeyObserved
			content string
			want    string // or the start of the error
			refused bool
		}{
			{"tester", absent, nil, "# x\n" + testEd25519 + "\n", "deleting the last key that logs in from " + file + " could lock tester out", true},
			{"root", absent, nil, testEd25519 + "\n", "deleting the last key that logs in from " + file + " could lock root out", true},
			{"tester", forced, nil, testEd25519 + "\n", "setting command on the last key that logs in from " + file + " could lock tester out", true},
			// Another key that only runs a command is no way in.
			{"root", absent, nil, `command="x" ` + testRSA + "\n" + testEd25519 + "\n", "deleting the last key", true},
			{"root", absent, nil, testRSA + "\n" + testEd25519 + "\n", testRSA + "\n", false},
			{"app", absent, nil, testEd25519 + "\n", "", false},
			{"app", forced, nil, testEd25519 + "\n", `no-pty,Command="x" ` + testEd25519 + "\n", false},
			// It logged nobody in before either.
			{"root", absent, nil, `command="x" ` + testEd25519 + "\n", "", false},
			{"root", forced, nil, "# x\n", "# x\n" + `no-pty,Command="x" ` + testEd25519 + "\n", false},
			// With cert-authority sshd takes only certificates that the key signed,
			// and without it only the key.
			{"root", ca, nil, testEd25519 + "\n", "changing cert-authority on the last key that logs in from " + file + " could lock root out", true},
			{"tester", plain, nil, "cert-authority " + testEd25519 + "\n", "changing cert-authority on the last key", true},
			{"root", ca, nil, "no-pty,cert-authority " + testEd25519 + "\n", "Cert-authority " + testEd25519 + "\n", false},
			{"root", ca, nil, testEd25519 + "\n" + testRSA + "\n", "Cert-authority " + testEd25519 + "\n" + testRSA + "\n", false},
			{"root", absent, nil, "cert-authority " + testRSA + "\n" + testEd25519 + "\n", "cert-authority " + testRSA + "\n", false},
			{"root", absent, nil, "cert-authority " + testEd25519 + "\n", "deleting the last key", true},
			{"app", ca, nil, testEd25519 + "\n", "Cert-authority " + testEd25519 + "\n", false},
			// The options are as the update is to leave them (ignore_changes).
			{"root", forced, &asWanted, testEd25519 + "\n", testEd25519 + "\n", false},
			// The first line of a key stays, whatever it lets in, and the others go.
			{"root", plain, &twoLines, `command="x" ` + testEd25519 + "\n" + testEd25519 + "\n", "deleting a line of the last key that logs in from " + file + " could lock root out", true},
		} {
			mustWrite(t, file, tc.content, 0o600)
			s := *tc.spec
			s.User = tc.user
			err := convergeKeyIn(r, a, &s, tc.current)
			if tc.refused {
				if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
					t.Errorf("%s, %q: err = %v", tc.user, tc.content, err)
				}
				tc.want = tc.content
			} else if err != nil {
				t.Errorf("%s, %q: %v", tc.user, tc.content, err)
			}
			if got := mustRead(t, file); got != tc.want {
				t.Errorf("%s, %q: file %q, want %q", tc.user, tc.content, got, tc.want)
			}
		}
	})

	t.Run("adopted empty file stays", func(t *testing.T) {
		home, r, a := testHome(t)
		file := filepath.Join(home, ".ssh", "authorized_keys")
		mustWrite(t, file, "", 0o600)
		s := akSpec(t, testEd25519, false)
		if err := convergeKeyIn(r, a, s, nil); err != nil {
			t.Fatal(err)
		}
		if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, file); got != "" {
			t.Fatalf("file %q", got)
		}
	})

	t.Run("absent creates nothing", func(t *testing.T) {
		home, r, a := testHome(t)
		s := akSpec(t, testEd25519, true)
		if err := convergeKeyIn(r, a, s, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(home, ".ssh")); !os.IsNotExist(err) {
			t.Fatalf(".ssh: %v", err)
		}
		if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("absent deletes, and its removal leaves the file", func(t *testing.T) {
		home, r, a := testHome(t)
		file := filepath.Join(home, ".ssh", "authorized_keys")
		mustWrite(t, file, testRSA+" other\n"+testEd25519+" old\n# c\nno-pty "+testEd25519+"\n", 0o600)
		s := akSpec(t, testEd25519, true)
		if !(authorizedKeyImpl{}).Setting(nil, s) || (authorizedKeyImpl{}).Setting(nil, akSpec(t, testEd25519, false)) {
			t.Fatal("only absent is a setting")
		}
		if err := convergeKeyIn(r, a, s, nil); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, file); got != testRSA+" other\n# c\n" {
			t.Fatalf("file %q", got)
		}
		// A copy added by hand since stays at removal.
		const again = testRSA + " other\n# c\n" + testEd25519 + " again\n"
		mustWrite(t, file, again, 0o600)
		if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, file); got != again {
			t.Fatalf("file %q", got)
		}
	})

	t.Run("links", func(t *testing.T) {
		home, r, a := testHome(t)
		needXattr(t, home, "x")
		mustLink(t, "dotfiles/ssh", filepath.Join(home, ".ssh"))
		mustWrite(t, filepath.Join(home, "dotfiles", "ak"), testRSA+" other\n", 0o600)
		mustLink(t, "../ak", filepath.Join(home, "dotfiles", "ssh", "authorized_keys"))
		s := akSpec(t, testEd25519, false)
		if err := convergeKeyIn(r, a, s, nil); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, filepath.Join(home, "dotfiles", "ak")); got != testRSA+" other\n"+testEd25519+"\n" {
			t.Fatalf("file %q", got)
		}
		if err := deleteKeyIn(akCtx(), r, s, "root"); err != nil {
			t.Fatal(err)
		}
		// The links stay links; nothing tend did not create goes.
		for _, p := range []string{".ssh", "dotfiles/ssh/authorized_keys"} {
			if fi, err := os.Lstat(filepath.Join(home, p)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%s: %v", p, err)
			}
		}
		if got := mustRead(t, filepath.Join(home, "dotfiles", "ak")); got != testRSA+" other\n" {
			t.Fatalf("file %q", got)
		}
	})

	t.Run("outside the home", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "target")
		mustWrite(t, outside, "root's\n", 0o600)
		home, r, a := testHome(t)
		mustLink(t, outside, filepath.Join(home, ".ssh", "authorized_keys"))
		s := akSpec(t, testEd25519, false)
		if err := convergeKeyIn(r, a, s, nil); err == nil || !strings.Contains(err.Error(), "leads outside") {
			t.Fatalf("err = %v", err)
		}
		if err := deleteKeyIn(akCtx(), r, s, "root"); err == nil || !strings.Contains(err.Error(), "leads outside") {
			t.Fatalf("removal: err = %v", err)
		}
		if got := mustRead(t, outside); got != "root's\n" {
			t.Fatalf("target %q", got)
		}
	})
}

func TestKeyOptionValues(t *testing.T) {
	// Each refused value was refused by sshd on OpenSSH 8.0, 8.9, 9.6, 9.9,
	// 10.0, 10.2 and 10.6, unless its comment says otherwise; each accepted
	// one logged in on all of them.
	for _, tc := range []struct {
		name, value string
		// err is a substring of the error; "" when accepted.
		err string
	}{
		{"command", `echo "hi" 'a b'`, ""},
		{"principals", "", ""},
		{"environment", "A=b", ""},
		{"environment", "A_1=b c", ""},
		{"environment", "1A=", ""},
		{"environment", "a=b=c", ""},
		{"environment", "DEBUG", "NAME=value"},
		{"environment", "=b", "NAME=value"},
		{"environment", "A-B=c", "NAME=value"},
		{"environment", "A.B=c", "NAME=value"},
		{"environment", "", "NAME=value"},
		{"expiry-time", "20991231", ""},
		{"expiry-time", "209912312359", ""},
		{"expiry-time", "20991231235959", ""},
		{"expiry-time", "19700101", ""},
		{"expiry-time", "2030-01-01", "YYYYMMDD"},
		{"expiry-time", "20991232", "YYYYMMDD"},
		{"expiry-time", "20991300", "YYYYMMDD"},
		{"expiry-time", "20991231240000", "YYYYMMDD"},
		{"expiry-time", "209912312", "YYYYMMDD"},
		{"expiry-time", " 20991231", "YYYYMMDD"},
		{"expiry-time", "2099123a", "YYYYMMDD"}, // 8.0 and 8.9 take it
		{"expiry-time", "19691231", "from 1970 on"},
		// sshd takes these, as other dates; tend wants a date that exists.
		{"expiry-time", "20990231", "YYYYMMDD"},
		{"expiry-time", "20991231235960", "YYYYMMDD"},
		// 9.6 and later take a suffix for UTC.
		{"expiry-time", "20991231Z", "refuse a Z or UTC suffix"},
		{"expiry-time", "20991231235959z", "refuse a Z or UTC suffix"},
		{"expiry-time", "20991231UTC", "refuse a Z or UTC suffix"},
		{"from", "127.0.0.1", ""},
		{"from", "127.0.0.0/8,!10.0.0.1,*.example.com", ""},
		{"from", "::1/128", ""},
		{"from", "fe80::/10", ""},
		{"from", "foo/8", ""}, // matched as text
		// Addresses in inet_aton's forms, which sshd reads through glibc's
		// getaddrinfo: 127.0/8 is 127.0.0.0/8, 0x7f.0.0.1 is 127.0.0.1.
		{"from", "127.0/8,2130706432/8,0177.0.0.1,0x7f.0.0.1,0X7F.1", ""},
		// Not addresses to glibc, so matched as text: no 0b or _, no 08, a
		// part too large for the bytes left, 64 bytes or more.
		{"from", "0b1.0.0.1/8,1_0.0.0.1/8,08.0.0.1/8,0x.0.0.1/8,4294967296/8,1.16777216/8", ""},
		{"from", "127.0.0.1 x/8", ""},
		{"from", strings.Repeat("0", 53) + "127.0.0.1/8", ""},
		{"from", "fe80::%lo/64", ""},
		{"from", "", "a pattern is empty"},
		{"from", "127.0.0.1,", "a pattern is empty"},
		{"from", "127.0.0.1,,x", "a pattern is empty"},
		{"from", "!", "a pattern is empty"},
		{"from", "127.0.0.1/8", "127.0.0.1/8 has host bits set: write 127.0.0.0/8"},
		{"from", "!fe80::1/10", "fe80::1/10 has host bits set: write fe80::/10"},
		{"from", "127.0.0.0/33", "127.0.0.0/33: the mask is longer than 32 bits"},
		{"from", "::/129", "::/129: the mask is longer than 128 bits"}, // 9.9 and later refuse it, earlier ones match it as text
		{"from", "127.1/8", "127.1/8 has host bits set: write 127.0.0.0/8"},
		{"from", "10.1/16,127.0.0.0/8", "10.1/16 has host bits set: write 10.0.0.0/16"},
		{"from", "127.0.1/8", "127.0.1/8 has host bits set: write 127.0.0.0/8"},
		{"from", "2130706433/8", "2130706433/8 has host bits set: write 127.0.0.0/8"},
		{"from", "010.0.0.1/8", "010.0.0.1/8 has host bits set: write 8.0.0.0/8"},
		{"from", "0x7f.0.0.1/8", "0x7f.0.0.1/8 has host bits set: write 127.0.0.0/8"},
		{"from", "0X7F.0.0.1/8", "0X7F.0.0.1/8 has host bits set"},
		{"from", "!127.1/8", "127.1/8 has host bits set"},
		{"from", "127.0.0.1/0", "127.0.0.1/0 has host bits set: write 0.0.0.0/0"},
		// 63 bytes, the most addr_pton_cidr reads, ! not counted: 0127 is 87.
		{"from", strings.Repeat("0", 52) + "127.0.0.1/8", "has host bits set: write 87.0.0.0/8"},
		{"from", "!" + strings.Repeat("0", 52) + "127.0.0.1/8", "has host bits set: write 87.0.0.0/8"},
		// A zone glibc resolves (lo, a number) leaves the address one.
		{"from", "fe80::1%lo/64", "fe80::1%lo/64 has host bits set: write fe80::%lo/64"}, // without the zone, it never matches a link-local client
		{"from", "fe80::1%1/64", "fe80::1%1/64 has host bits set: write fe80::%1/64"},
		{"from", "fe80::%lo/64", ""},
		{"from", "fe80::1%nosuch/64", "has host bits set"}, // text where no such interface: refused all the same
		// 8.0, 8.9, 9.9, 10.0, 10.2 and 10.6 read /+8 and / 8 as /8; 9.6
		// matches them as text.
		{"from", "127.0.0.1/+8", "127.0.0.1/+8: the mask must be a number of bits"},
		{"from", "127.0.0.1/ 8", "the mask must be a number of bits"},
		{"from", "10.0.0.0/+8", "the mask must be a number of bits"},
		{"from", "127.0.0.1/8x", "the mask must be a number of bits"}, // text everywhere: never matches
		{"from", "10.0.0.0/x", "the mask must be a number of bits"},   // likewise
		{"permitopen", "host:22", ""},
		{"permitopen", "host:*", ""},
		{"permitopen", "*:*", ""},
		{"permitopen", "[::1]:22", ""},
		{"permitopen", "host/22", ""},
		{"permitopen", ":22", ""},
		{"permitopen", "host:65535", ""},
		{"permitopen", "db.internal", "must be host:port"},
		{"permitopen", "22", "must be host:port"},
		{"permitopen", "::1:22", "must be host:port"},
		{"permitopen", "host:0", "must be host:port"},
		{"permitopen", "host:65536", "must be host:port"},
		{"permitopen", "host:22:33", "must be host:port"},
		{"permitopen", "h:22,x", "must be host:port"},
		{"permitopen", "[::1]22", "must be host:port"},
		{"permitopen", "[::1]", "must be host:port"},
		{"permitopen", "[::1", "must be host:port"},
		{"permitopen", "host:ssh", "must be host:port"}, // found in /etc/services by 9.6 and later
		{"permitopen", "host:+22", "must be host:port"}, // sshd's strtonum takes it
		{"permitopen", strings.Repeat("h", 1025) + ":22", "must be host:port"},
		{"permitlisten", "8080", ""},
		{"permitlisten", "*", ""},
		{"permitlisten", "localhost:8080", ""},
		{"permitlisten", "[::1]:8080", ""},
		{"permitlisten", "localhost", "must be a port or host:port"},
		{"permitlisten", "localhost/8080", "must be a port or host:port"},
		{"permitlisten", "0", "must be a port or host:port"},
		{"permitlisten", "/8080", "must be a port or host:port"},
		{"tunnel", "0", ""},
		{"tunnel", "05", ""},
		{"tunnel", "any", ""},
		{"tunnel", "ANY", ""},
		{"tunnel", "2147483645", ""},
		{"tunnel", "2147483646", "tun device number"},
		{"tunnel", "tun0", "tun device number"},
		{"tunnel", "-1", "tun device number"},
		{"tunnel", "", "tun device number"},
		{"tunnel", "+5", "tun device number"}, // sshd's strtonum takes it
	} {
		err := checkKeyOptionValue(tc.name, tc.value)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s=%q: %v, want %q", tc.name, tc.value, err, tc.err)
		}
	}
	// The value is checked without its quotes and escapes.
	if err := checkKeyOption(`environment="A=\"b\""`, map[string]bool{}); err != nil {
		t.Error(err)
	}
}

func TestAuthorizedKeyOptionNames(t *testing.T) {
	// sshd(8)'s AUTHORIZED_KEYS FILE FORMAT, OpenSSH 10.
	names := slices.Concat(keyFlags, keyNegatable, keyValued)
	slices.Sort(names)
	want := []string{"agent-forwarding", "cert-authority", "command", "environment", "expiry-time", "from", "permitlisten", "permitopen", "port-forwarding", "principals", "pty", "restrict", "touch-required", "tunnel", "user-rc", "verify-required", "x11-forwarding"}
	if !slices.Equal(names, want) {
		t.Errorf("names %q", names)
	}
}

func TestInetAton(t *testing.T) {
	// glibc's inet_aton, as getaddrinfo with AI_NUMERICHOST calls it.
	for s, want := range map[string]string{
		"127.0.0.1":    "127.0.0.1",
		"127.1":        "127.0.0.1",
		"10.1":         "10.0.0.1",
		"127.0.1":      "127.0.0.1",
		"1.2.65535":    "1.2.255.255",
		"1.16777215":   "1.255.255.255",
		"2130706433":   "127.0.0.1",
		"4294967295":   "255.255.255.255",
		"0":            "0.0.0.0",
		"00":           "0.0.0.0",
		"010.0.0.1":    "8.0.0.1",
		"0177.0.0.01":  "127.0.0.1",
		"0x7f.0.0.1":   "127.0.0.1",
		"0X7F.0x1":     "127.0.0.1",
		"0x0.0xff.0.0": "0.255.0.0",
		"1.2.3.4.5":    "",
		"256.0.0.1":    "",
		"1.256.0.1":    "",
		"1.2.65536":    "",
		"1.16777216":   "",
		"4294967296":   "",
		"1..2":         "",
		"1.2.3.":       "",
		".1":           "",
		"":             "",
		"08":           "",
		"0x":           "",
		"0xg":          "",
		"0b1":          "",
		"1_0":          "",
		"+1":           "",
		" 1":           "",
		"1 ":           "",
		"::1":          "",
		"a.b.c.d":      "",
	} {
		a, ok := inetAton(s)
		if got := a.String(); ok != (want != "") || ok && got != want {
			t.Errorf("%q: %s %v, want %q", s, got, ok, want)
		}
	}
}

// The plan refuses a change that would take the last key that logs in, and the
// one removal that Delete would refuse: the removals run in order on the file
// as it is now, without the keys that the changes take, and those of replaced
// keys once the config's keys are in it.
func TestAuthorizedKeyPlanKeepsTheLast(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".ssh", "authorized_keys")
	fakeAccounts(t, map[string]string{"root": home, "admin": home, "app": home, "gone": home + "/none"})
	t.Setenv("SUDO_USER", "admin")
	key := func(user, key string, options ...string) *AuthorizedKeySpec {
		s := akSpec(t, key, false, options...)
		s.User = user
		return s
	}
	absent := func(user, k string) *AuthorizedKeySpec {
		s := key(user, k)
		s.Absent = true
		return s
	}
	ed, ecdsa, rsa := testEd25519, testECDSA256, testRSA
	type keys = []*AuthorizedKeySpec
	const early, late = "deleted before new ones are added", "Add another key first"
	const deleting, forced = "deleting the last key that logs in", `command="x"`
	const ca, toCA = "cert-authority", "changing cert-authority on the last key"
	for _, tc := range []struct {
		name    string
		content string
		config  keys
		// first and last are the removals before and after the config's
		// resources are applied; want has a part of each one's problem.
		first, last keys
		want        []string
		// refused has a part of the error for the config's last key.
		refused string
		ignored map[string]any
	}{
		{name: "swapped", content: ed, config: keys{key("root", ecdsa)}, first: keys{key("root", ed)}, want: []string{early}},
		{name: "no new key", content: ed, first: keys{key("root", ed)}, want: []string{early}},
		{name: "the login user's", content: ed, first: keys{key("admin", ed)}, want: []string{early}},
		{name: "another user's", content: ed, first: keys{key("app", ed)}, want: []string{""}},
		{name: "both in the file", content: ed + "\n" + ecdsa, config: keys{key("root", ecdsa)}, first: keys{key("root", ed)}, want: []string{""}},
		{name: "another kept by hand", content: ed + "\n" + rsa + " by hand", first: keys{key("root", ed)}, want: []string{""}},
		{name: "another that only runs a command", content: ed + "\ncommand=\"x\" " + rsa, first: keys{key("root", ed)}, want: []string{early}},
		{name: "several", content: ed + "\n" + ecdsa + "\n" + rsa, first: keys{key("root", ed), key("root", ecdsa), key("root", rsa)}, want: []string{"", "", early}},
		{name: "several, one stays", content: ed + "\n" + ecdsa + "\n" + rsa, first: keys{key("root", rsa), key("root", ed)}, want: []string{"", ""}},
		{name: "gone from the file", content: "# none", first: keys{key("root", ed)}, want: []string{""}},
		{name: "never a login", content: `command="x" ` + ed, first: keys{key("root", ed, `command="x"`)}, want: []string{""}},
		{name: "absent", content: ed, first: keys{absent("root", ecdsa), absent("root", ed)}, want: []string{"", ""}},
		{name: "no home", first: keys{key("gone", ed)}, want: []string{""}},
		{name: "replaced", content: ed, config: keys{key("root", ecdsa)}, last: keys{key("root", ed)}, want: []string{""}},
		{name: "replaced by one that only runs a command", content: ed, config: keys{key("root", ecdsa, `command="x"`)}, last: keys{key("root", ed)}, want: []string{late}},
		{name: "replaced, another user's new", content: ed, config: keys{key("app", ecdsa)}, last: keys{key("root", ed)}, want: []string{late}},
		{name: "replaced beside a removed one", content: ed + "\n" + rsa, config: keys{key("root", ecdsa)}, first: keys{key("root", rsa)}, last: keys{key("root", ed)}, want: []string{"", ""}},
		{name: "replaced, the other one absent", content: ed + "\n" + rsa, config: keys{absent("root", rsa)}, last: keys{key("root", ed)}, want: []string{late}},
		{name: "replaced by a new one, the other one absent", content: ed + "\n" + rsa, config: keys{absent("root", rsa), key("root", ecdsa)}, last: keys{key("root", ed)}, want: []string{""}},
		{name: "removed, the other one absent", content: ed + "\n" + rsa, config: keys{absent("root", rsa)}, first: keys{key("root", ed)}, want: []string{early}},
		{name: "removed, the other one to run a command", content: ed + "\n" + rsa, config: keys{key("root", rsa, forced)}, first: keys{key("root", ed)}, want: []string{early}},
		{name: "removed, the other one to be a CA", content: ed + "\n" + rsa, config: keys{key("root", rsa, ca)}, first: keys{key("root", ed)}, want: []string{early}},
		{name: "removed, a CA stays", content: ed + "\n" + ca + " " + rsa, first: keys{key("root", ed)}, want: []string{""}},
		{name: "replaced by a CA", content: ed, config: keys{key("root", rsa, ca)}, last: keys{key("root", ed)}, want: []string{""}},
		{name: "replaced beside an ignored option", content: ed + "\n" + rsa, config: keys{key("root", rsa, forced)}, ignored: map[string]any{"options": nil}, last: keys{key("root", ed)}, want: []string{""}},
		{name: "removed, another user's absent", content: ed + "\n" + rsa, config: keys{absent("app", rsa)}, first: keys{key("root", ed)}, want: []string{""}},

		{name: "made absent", content: ed, config: keys{absent("root", ed)}, refused: deleting},
		{name: "the login user's made absent", content: ed, config: keys{absent("admin", ed)}, refused: "could lock admin out of the host"},
		{name: "another user's made absent", content: ed, config: keys{absent("app", ed)}},
		{name: "made absent beside a new key", content: ed, config: keys{key("root", ecdsa), absent("root", ed)}, refused: deleting},
		{name: "made absent beside one that is there", content: ed + "\n" + ecdsa, config: keys{key("root", ecdsa), absent("root", ed)}},
		{name: "made absent beside one that only runs a command yet", content: ed + "\n" + forced + " " + ecdsa, config: keys{key("root", ecdsa), absent("root", ed)}, refused: deleting},
		{name: "all made absent", content: ed + "\n" + ecdsa, config: keys{absent("root", rsa), absent("root", ecdsa), absent("root", ed)}, refused: deleting},
		{name: "made absent, not there", content: ed, config: keys{absent("root", ecdsa)}},
		{name: "made absent, never a login", content: forced + " " + ed, config: keys{absent("root", ed)}},
		{name: "made absent, no home", config: keys{absent("gone", ed)}},
		{name: "to run a command", content: ed, config: keys{key("root", ed, "no-pty", forced)}, refused: "setting command on the last key"},
		{name: "to run a command, ignored", content: ed, config: keys{key("root", ed, forced)}, ignored: map[string]any{"options": nil}},
		{name: "ignored options, one line of two to go", content: forced + " " + ed + "\n" + ed, config: keys{key("root", ed)}, ignored: map[string]any{"options": nil}, refused: "deleting a line of the last key that logs in"},
		{name: "to run a command, new", content: "# none", config: keys{key("root", ed, forced)}},
		{name: "other options", content: ed, config: keys{key("root", ed, "restrict")}},
		{name: "to be a CA", content: ed, config: keys{key("root", ed, "no-pty", ca)}, refused: toCA},
		{name: "to be a CA, ignored", content: ed, config: keys{key("root", ed, ca)}, ignored: map[string]any{"options": nil}},
		{name: "to be a CA, beside a new key", content: ed, config: keys{key("root", ecdsa), key("root", ed, ca)}, refused: toCA},
		{name: "to be a CA, beside one that is there", content: ed + "\n" + rsa, config: keys{key("root", ed, ca)}},
		{name: "a CA no longer", content: ca + " " + ed, config: keys{key("root", ed)}, refused: toCA},
		{name: "a CA with other options", content: ca + " " + ed, config: keys{key("root", ed, "no-pty", ca)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustWrite(t, file, tc.content+"\n", 0o600)
			c := &resource.Ctx{Context: context.Background(), Declared: map[string]any{}, RemovedLast: map[string]bool{}}
			for _, s := range tc.config {
				c.Declared["authorized_key "+authorizedKeyImpl{}.ID(s)] = s
			}
			c.Ignored = tc.ignored
			for i, s := range tc.config {
				want := ""
				if i == len(tc.config)-1 {
					want = tc.refused
				}
				_, err := AuthorizedKey.Preview(c, s)
				if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), want) {
					t.Fatalf("change %d: %v, want %q", i, err, want)
				}
			}
			for _, s := range tc.last {
				c.RemovedLast["authorized_key "+authorizedKeyImpl{}.ID(s)] = true
			}
			checks, err := authorizedKeyImpl{}.CheckRemovals(c, slices.Concat(tc.first, tc.last))
			if err != nil || len(checks) != len(tc.want) {
				t.Fatalf("%+v, %v", checks, err)
			}
			for i, want := range tc.want {
				if got := checks[i].Problem; (got == "") != (want == "") || !strings.Contains(got, want) {
					t.Errorf("removal %d: %q, want %q", i, got, want)
				}
			}
			if got := mustRead(t, file); got != tc.content+"\n" {
				t.Errorf("file changed: %q", got)
			}
		})
	}
}

// Whoever wants no key at all keeps the whole file off the host, in place of the
// keys that tend manages: their removals then take the last one too.
func TestAuthorizedKeyReplacedByAnAbsentFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("authorized_key is of Linux")
	}
	h := newAbsentHost(t)
	h.engine.Registry["authorized_key"] = AuthorizedKey
	needXattr(t, h.dir, "x")
	me := myMeta(t, "").Owner
	fakeAccounts(t, map[string]string{me: h.dir})
	t.Setenv("SUDO_USER", me)
	key := func(name, key, more string) graph.Resource {
		return h.res("authorized_key", name, fmt.Sprintf(`{"user":%q,"key":%q%s}`, me, key, more))
	}
	service := func(by ...string) graph.Resource {
		return h.res("package", "service", `{"name":"service"}`, triggeredBy(by...))
	}
	h.apply("authorized_key.a:create authorized_key.b:create package.service:create",
		key("a", testEd25519, ""), key("b", testRSA, ""), service("authorized_key.a"))
	h.fails("To leave no key at all, replace this resource with a file that has absent = true and this path",
		key("a", testEd25519, `,"absent":true`), key("b", testRSA, `,"absent":true`))
	// The keys stay until the file's turn: a failure before it locks nobody out.
	deploy := h.file("deploy", "deploy/x")
	gone := h.absent("file", "keys", ".ssh/authorized_keys", after("file.deploy"))
	keys := mustRead(t, filepath.Join(h.dir, ".ssh/authorized_keys"))
	rs := []graph.Resource{service(), deploy, gone}
	for range 2 {
		_, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: rs}, nil)
		if err == nil || !strings.Contains(err.Error(), "file.deploy: the parent directory of") {
			t.Fatalf("err = %v", err)
		}
		if got := mustRead(t, filepath.Join(h.dir, ".ssh/authorized_keys")); got != keys {
			t.Fatalf("after a failure: file %q, want %q", got, keys)
		}
	}
	must(t, os.Mkdir(filepath.Join(h.dir, "deploy"), 0o755))
	// They go right before the file does, and what lists one reacts to that.
	h.apply("file.deploy:create authorized_key.b:delete authorized_key.a:delete file.keys:create package.service:trigger", rs...)
	if h.pkg.fired != 1 {
		t.Fatalf("the service was triggered %d times", h.pkg.fired)
	}
	h.has("deploy/ deploy/x")
	h.converged(rs...)
}

// An update changes what differs from current, and keeps the first line's
// own options or comment, or the other lines, where current equals the spec
// but the file does not: ignore_changes lists them.
func TestAuthorizedKeyConvergeFromCurrent(t *testing.T) {
	ed := testEd25519
	content := "restrict " + ed + " by hand\n" + ed + " copy\n"
	s := akSpec(t, ed+" new", false, "no-pty")
	for _, tc := range []struct {
		current authorizedKeyObserved
		want    string
	}{
		{authorizedKeyObserved{[]string{"restrict"}, "by hand", 2}, "no-pty " + ed + " new\n"},
		{authorizedKeyObserved{[]string{"no-pty"}, "by hand", 2}, "restrict " + ed + " new\n"},
		{authorizedKeyObserved{[]string{"restrict"}, "new", 2}, "no-pty " + ed + " by hand\n"},
		{authorizedKeyObserved{[]string{"no-pty"}, "new", 2}, "restrict " + ed + " by hand\n"},
		{authorizedKeyObserved{[]string{"restrict"}, "by hand", 1}, "no-pty " + ed + " new\n" + ed + " copy\n"},
	} {
		if got := string(s.converge([]byte(content), &tc.current)); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.current, got, tc.want)
		}
	}
}
