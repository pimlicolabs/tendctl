package secret

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestHide(t *testing.T) {
	key := "-----BEGIN KEY-----\nabcdefghijkl\nxyz\n-----END KEY-----\n"
	script := "set -e\napt-get update\ncurl -H 'token: hunter2' x\n"
	for _, c := range []struct {
		name  string
		texts []string
		in    string
		want  string
	}{
		{"none", nil, "text", "text"},
		{"an empty text", []string{""}, "text", "text"},
		{"twice", []string{"hunter2"}, "hunter2 and hunter2", "(sensitive) and (sensitive)"},
		{"side by side", []string{"hunter2"}, "hunter2hunter2", "(sensitive)(sensitive)"},
		{"the longest of two", []string{"hunter", "hunter2"}, "is hunter2.", "is (sensitive)."},
		{"two that overlap", []string{"abc", "cdef"}, "xabcdefx", "x(sensitive)x"},
		{"one that overlaps itself", []string{"aba"}, "ababa!", "(sensitive)!"},
		{"without its white space", []string{"hunter2\n"}, "got hunter2.", "got (sensitive)."},
		{"quoted by Go", []string{"a\"b\tc"}, fmt.Sprintf("%q", "a\"b\tc"), `"(sensitive)"`},
		{"quoted as JSON", []string{"a<b&c"}, `{"x":"a\u003cb\u0026c"}`, `{"x":"(sensitive)"}`},
		{"quoted as XML", []string{"a<b&'c'"}, "<string>a&lt;b&amp;&#39;c&#39;</string>", "<string>(sensitive)</string>"},
		{"quoted for a shell", []string{"it's"}, `'it'\''s'`, `'(sensitive)'`},
		{"a line of a key", []string{key}, "bad line: abcdefghijkl", "bad line: (sensitive)"},
		{"a short line of a key", []string{key}, "bad line: xyz", "bad line: xyz"},
		{"a line of a key given twice", []string{key, strings.TrimSpace(key)}, "bad line: abcdefghijkl", "bad line: (sensitive)"},
		{"a file with two secrets", []string{"A=hunter2\nKEY=abcdefgh\n", "hunter2"}, "2:KEY=abcdefgh", "2:(sensitive)"},
		{"a URL without its login", []string{"https://u:pass@h.example/a/b?sig=x1"}, "git: https://****@h.example/a/b: pass, ?sig=x1", "git: https://****@(sensitive): (sensitive), ?(sensitive)"},
		{"the host of a URL", []string{"https://u:pass@localhost/"}, "is localhost up", "is localhost up"},
		{"a token in a URL", []string{"https://ghp_16CharsOrMore@h.example/a"}, "user ghp_16CharsOrMore", "user (sensitive)"},
		{"a user in a URL", []string{"https://deploy@h.example/a"}, "user deploy", "user deploy"},
		{"the path of a URL", []string{"https://h.example/hooks/T0/B0/abcdef"}, "404 for /hooks/T0/B0/abcdef", "404 for (sensitive)"},
		{"a short path", []string{"https://h.example/var/log"}, "in /var/log", "in /var/log"},
		{"a path beside another secret", []string{"https://u:pass@h.example/usr/share/keyrings"}, "in /usr/share/keyrings", "in /usr/share/keyrings"},
		{"a URL in apt's file", []string{"http://h.example:80/a_b/c/"}, "h.example:80_a%5fb_c_dists_x_InRelease", "(sensitive)_dists_x_InRelease"},
		{"a value of .env", []string{"PORT=8080\nTOKEN=\"abcdefgh12345678\"\n"}, "PORT 8080, bad abcdefgh12345678", "PORT 8080, bad (sensitive)"},
		{"words of .env", []string{"A=1\nHOME=/srv/application/data\nT=a value of 1234567890\n"}, "/srv/application/data, a value of 1234567890", "/srv/application/data, a value of 1234567890"},
		{"in a URL", []string{"a b|\"c/d"}, "GET /x/a%20b%7C%22c%2Fd and /a%20b%7C%22c/d and ?q=a+b%7C%22c%2Fd", "GET /x/(sensitive) and /(sensitive) and ?q=(sensitive)"},
	} {
		if got := New(c.texts...).Hide(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	x := New("hunter2")
	x.Add(script)
	if got := x.Hide("apt-get update failed: hunter2, " + script); got != "apt-get update failed: (sensitive), (sensitive)" {
		t.Errorf("a script that has a secret: %q", got)
	}
	if got := (*Texts)(nil).Hide("x"); got != "x" || (*Texts)(nil).In("x") {
		t.Errorf("nil: got %q", got)
	}
}

func TestName(t *testing.T) {
	x := New("hunter2")
	x.Name("unless X", "unless (sensitive)")
	x.Name(`unless X "y"`, "unless Y")
	if got, want := x.Hide(`unless X, unless X "y", "unless X \"y\"", hunter2`), `unless (sensitive), unless Y, "unless Y", (sensitive)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A name and a secret that overlap: the longer one is what is hidden.
func TestNameInSecret(t *testing.T) {
	x := New("app-9f8e")
	x.Name("app", "(sensitive)")
	x.Name("user app-9f8e of x", "user (sensitive) of x")
	if got, want := x.Hide("app with app-9f8e, user app-9f8e of x"), "(sensitive) with (sensitive), user (sensitive) of x"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestQuotedIsWithin(t *testing.T) {
	spec := json.RawMessage(`{"command": "login 'hun'\\''ter' '{\"p\":\"a\\\"b\"}'"}`)
	if got := Within([]string{"hun'ter", `a"b`, "other"}, spec); !slices.Equal(got, []string{"hun'ter", `a"b`}) {
		t.Errorf("got %q", got)
	}
	if !Composed("x hun'ter\ny", []string{"hun'ter\n"}) || Composed("KEY 9", []string{"9", "key"}) || Composed("a", nil) {
		t.Error("Composed")
	}
}

// tend's own types write SQL, and show some of it.
func TestHideSQL(t *testing.T) {
	const name = `own'er"Sec\ret`
	for _, s := range []string{`TO "own'er""Sec\ret";`, `= 'own''er"Sec\ret';`, `= E'own''er"Sec\\ret';`} {
		if got := New(name).Hide(s); strings.Contains(got, "own") || strings.Contains(got, "ret") {
			t.Errorf("%s: %s", s, got)
		}
	}
}

func TestAbove(t *testing.T) {
	for _, c := range []struct {
		path, secret string
		want         []string
	}{
		{"/etc/hunter2/sub/deep", "hunter2/sub/deep", []string{"/etc/hunter2/sub", "/etc/hunter2"}},
		{"/etc/hunter2/deep", "hunter2", []string{"/etc/hunter2"}},
		{"/etc/app/hunter2", "hunter2", nil},
		{"/etc/app/x", "/etc/app/x", nil},
		{"etc/hunter2/deep", "hunter2", nil},
	} {
		if got := Above([]string{c.path}, []string{c.secret}); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q", c.path, got)
		}
	}
}

func TestError(t *testing.T) {
	cause := errors.New("cause")
	x := New("hunter2")
	err := x.Error(fmt.Errorf("hunter2: %w", cause))
	if err.Error() != "(sensitive): cause" || !errors.Is(err, cause) {
		t.Errorf("got %v", err)
	}
	if err := x.Error(cause); err != cause {
		t.Errorf("an error without a secret changed: %v", err)
	}
	if x.Error(nil) != nil {
		t.Error("nil became an error")
	}
}

// A diff is hidden as a whole when a whole text is in it. When a line of one is,
// only what the config has in clear shows.
func TestDiff(t *testing.T) {
	all := New("[global]\npin=12\n\"key\": \"abcdefgh\",\nTOKEN=abcdefgh12345678\n", "hunter2")
	x := all.Except(json.RawMessage(`{"content": "[global]\n  port=2\n"}`), nil)
	for d, want := range map[string]string{
		"@@ -1 +1 @@\n-a\n+b\n":                 "@@ -1 +1 @@\n-a\n+b\n",
		"@@ -1 +1 @@\n-a\n+T=hunter2\n":         "",
		"@@ -1 +1 @@\n-T=hunter2\n+a\n":         "",
		"@@ -1,2 +1,2 @@\n T=hunter2\n-a\n+b\n": "",
		"@@ -1 +1 @@\n-pin=12\n+b\n":            "@@ -1 +1 @@\n-pin=12\n+b\n",
		// The line that the config has says nothing.
		"@@ -1,2 +1,2 @@\n [global]\n-a\n+port=2\n": "@@ -1,2 +1,2 @@\n [global]\n-a\n+port=2\n",
		// Beside a line of the text, another one is written in another way.
		"--- /f\n+++ /f\n@@ -1,4 +1,4 @@\n [global]\n #TOKEN=abcdefgh12345678;\n\n-key: abcdefgh\n+port=2\n\\ No newline at end of file\n": "--- /f\n+++ /f\n@@ -1,4 +1,4 @@\n [global]\n (sensitive)\n\n-(sensitive)\n+port=2\n\\ No newline at end of file\n",
		"@@ -1,2 +1 @@\n--- a comment\n-X abcdefgh12345678\n+ port=2\n":                                                                    "@@ -1,2 +1 @@\n-(sensitive)\n-(sensitive)\n+ port=2\n",
		// The whole text on one side, with a line of the other between.
		"@@ -1,4 +1,5 @@\n [global]\n+x\n pin=12\n \"key\": \"abcdefgh\",\n TOKEN=abcdefgh12345678\n": "",
	} {
		if got, ok := x.Diff(d); got != want || ok != (want != "") {
			t.Errorf("%q: %q, %v", d, got, ok)
		}
	}
	const other = "@@ -1,2 +1,2 @@\n [global]\n-a\n+port=2\n"
	if got, ok := all.Diff(other); got != "@@ -1,2 +1,2 @@\n (sensitive)\n-(sensitive)\n+(sensitive)\n" || !ok {
		t.Errorf("without a spec: %q", got)
	}
	// Lines too short to be found alone, with one of the other side between.
	x = New("ab\ncd")
	if _, ok := x.Diff("@@ -1,2 +1,2 @@\n ab\n-x\n+cd\n"); ok {
		t.Error("a text of short lines")
	}
	const d = "@@ -1,2 +1,2 @@\n ab\n-x\n+y\n"
	if got, ok := x.Diff(d); got != d || !ok {
		t.Errorf("a short line: %q", got)
	}
	if got, ok := (*Texts)(nil).Diff("+a"); got != "+a" || !ok {
		t.Error("nil finds something")
	}
}

// What the config has in clear hides nothing, unless it is a whole text.
func TestExcept(t *testing.T) {
	x := New("[global]\nkey=abcdefgh\n", "whole-secret")
	spec := json.RawMessage(`{"content": "a\n[global]\n", "twice": "key=abcdefgh whole-secret", "n": {"k": 1}, "hidden": "key=abcdefgh"}`)
	const text = "[global] key=abcdefgh whole-secret"
	if got := x.Except(spec, []string{"hidden"}).Hide(text); got != "[global] (sensitive) (sensitive)" {
		t.Errorf("got %q", got)
	}
	if got := x.Except(nil, nil).Hide(text); got != "(sensitive) (sensitive) (sensitive)" {
		t.Errorf("without a spec: %q", got)
	}
	if got := x.Hide(text); got != "(sensitive) (sensitive) (sensitive)" {
		t.Errorf("Except changed the texts it was made of: %q", got)
	}
	if !x.In("[global]") || x.Whole("[global]") || !x.Whole("a whole-secret") || !x.WholeInValue([]any{"whole-secret"}) || x.WholeInValue("[global]") {
		t.Error("Whole")
	}
	if (*Texts)(nil).Except(spec, nil) != nil {
		t.Error("nil")
	}
}

func TestSpec(t *testing.T) {
	spec := json.RawMessage(`{"a": "curl hunter2", "b": {"k": "x\n"}, "n": 8080, "l": ["one", true, null], "e": "", "plain": "p"}`)
	masked, others := Mask(spec, []string{"a", "b", "n", "l", "e", "missing"})
	if want := `{"a":"(sensitive)","b":{"k":"(sensitive)"},"e":"","l":["(sensitive)",false,null],"n":0,"plain":"p"}`; string(masked) != want || !others {
		t.Errorf("Mask: %s, %v", masked, others)
	}
	if _, others := Mask(spec, []string{"a", "b"}); others {
		t.Error("Mask: only texts, but it says that there are others")
	}
	if got := Of(spec, []string{"a", "b", "n"}); !slices.Equal(got, []string{"curl hunter2", "8080"}) {
		t.Errorf("Of: %q", got)
	}
	// Not what is not there, nor twice.
	if got := Within([]string{"hunter2", "x", "x", "8080", "gone", " ", "k"}, spec); !slices.Equal(got, []string{"hunter2", "x", "8080", "k"}) {
		t.Errorf("Within: %q", got)
	}
	x := New("hunter2", "8080")
	for v, want := range map[string]bool{`"a hunter2"`: true, `["a", {"b": "hunter2"}]`: true, `{"hunter2": 1}`: true, `8080`: true, `["a", 80]`: false, `null`: false} {
		var value any
		if err := json.Unmarshal([]byte(v), &value); err != nil {
			t.Fatal(err)
		}
		if got := x.InValue(value); got != want {
			t.Errorf("InValue(%s) = %v", v, got)
		}
	}
}
