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
		{"quoted for a shell", []string{"it's"}, `'it'\''s'`, `'(sensitive)'`},
		{"a line of a key", []string{key}, "bad line: abcdefghijkl", "bad line: (sensitive)"},
		{"a short line of a key", []string{key}, "bad line: xyz", "bad line: xyz"},
		{"a line of a key given twice", []string{key, strings.TrimSpace(key)}, "bad line: abcdefghijkl", "bad line: (sensitive)"},
		{"a script that has a secret", []string{script, "hunter2"}, "apt-get update failed: hunter2", "apt-get update failed: (sensitive)"},
	} {
		if got := New(c.texts...).Hide(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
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

func TestInDiff(t *testing.T) {
	x := New("line one\nline two", "hunter2")
	for d, want := range map[string]bool{
		"@@ -1 +1 @@\n-a\n+b\n":                 false,
		"@@ -1 +1 @@\n-a\n+T=hunter2\n":         true,
		"@@ -1 +1 @@\n-T=hunter2\n+a\n":         true,
		"@@ -1,2 +1,2 @@\n T=hunter2\n-a\n+b\n": true,
	} {
		if got := x.InDiff(d); got != want {
			t.Errorf("%q: %v", d, got)
		}
	}
	// Lines too short to be hidden alone, with one of the other side between.
	x = New("ab\ncd")
	if !x.InDiff("@@ -1,2 +1,2 @@\n ab\n-x\n+cd\n") || x.InDiff("@@ -1,2 +1,2 @@\n ab\n-x\n+y\n") {
		t.Error("a text of several lines")
	}
	if (*Texts)(nil).InDiff("+a") {
		t.Error("nil finds something")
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
	if got := Of(spec, []string{"a", "b", "n"}, []string{"hunter2"}); !slices.Equal(got, []string{"hunter2", "curl hunter2", "8080"}) {
		t.Errorf("Of: %q", got)
	}
	// Not what Of finds by itself, nor what is not there, nor twice.
	if got := Within([]string{"hunter2", "curl hunter2", "x", "x", "8080", "gone", " ", "k"}, spec, []string{"a", "b", "n"}); !slices.Equal(got, []string{"hunter2", "x", "k"}) {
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
