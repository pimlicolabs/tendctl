package resources

import (
	"regexp"
	"strings"
	"testing"
)

// rule builds a lineRule matching texts that start with prefix; want "" is
// nil (no line may match).
func rule(prefix, want string, after, before string) lineRule {
	r := lineRule{Match: func(text string) bool { return strings.HasPrefix(text, prefix) }}
	if want != "" {
		r.Want = &want
	}
	if after != "" {
		r.After = regexp.MustCompile(after)
	}
	if before != "" {
		r.Before = regexp.MustCompile(before)
	}
	return r
}

func TestConvergeLines(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       string
		nilInput bool
		r        lineRule
		want     string
		matched  bool
	}{
		{name: "append", in: "a\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nb\nx=1\n"},
		{name: "after the last of several matches", in: "a\n#x\nb\n#x\nc\n", r: rule("x=", "x=1", "^#x", ""), want: "a\n#x\nb\n#x\nx=1\nc\n"},
		{name: "before the first match", in: "a\n#x\nb\n#x\nc\n", r: rule("x=", "x=1", "", "^#x"), want: "a\nx=1\n#x\nb\n#x\nc\n"},
		{name: "before ^", in: "a\nb\n", r: rule("x=", "x=1", "", "^"), want: "x=1\na\nb\n"},
		{name: "anchors match nothing", in: "a\nb\n", r: rule("x=", "x=1", "^nope", "^nada"), want: "a\nb\nx=1\n"},
		{name: "after wins over before", in: "a\nb\nc\n", r: rule("x=", "x=1", "^a", "^b"), want: "a\nx=1\nb\nc\n"},
		{name: "no trailing newline", in: "a\nb", r: rule("x=", "x=1", "", ""), want: "a\nb\nx=1\n"},
		{name: "no trailing newline, inserted before", in: "a\nb", r: rule("x=", "x=1", "", "^a"), want: "x=1\na\nb"},
		{name: "empty", in: "", r: rule("x=", "x=1", "", ""), want: "x=1\n"},
		{name: "nil", nilInput: true, r: rule("x=", "x=1", "", "^"), want: "x=1\n"},
		{name: "first replaced, rest deleted", in: "x=0\na\nx=2\nb\n", r: rule("x=", "x=1", "", ""), want: "x=1\na\nb\n", matched: true},
		{name: "consecutive matches", in: "a\nx=0\nx=2\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nx=1\nb\n", matched: true},
		{name: "already converged", in: "a\nx=1\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nx=1\nb\n", matched: true},
		{name: "crlf", in: "a\r\nx=0\r\nb\r\n", r: rule("x=", "x=1", "", ""), want: "a\r\nx=1\r\nb\r\n", matched: true},
		{name: "crlf match without its \\r", in: "a\r\nb\r\n", r: lineRule{Match: func(s string) bool { return s == "b" }, Want: ptr("b")}, want: "a\r\nb\r\n", matched: true},
		{name: "last line without newline replaced", in: "a\nx=0", r: rule("x=", "x=1", "", ""), want: "a\nx=1", matched: true},
		{name: "exact mode with duplicates", in: "x=1\na\nx=1\n", r: lineRule{Match: func(s string) bool { return s == "x=1" }, Want: ptr("x=1")}, want: "x=1\na\n", matched: true},
		{name: "absent", in: "a\nx=0\nb\nx=2", r: rule("x=", "", "", ""), want: "a\nb\n", matched: true},
		{name: "absent, nothing matches", in: "a\nb\n", r: rule("x=", "", "", ""), want: "a\nb\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			if tc.nilInput {
				in = nil
			}
			out, matched := convergeLines(in, tc.r)
			if string(out) != tc.want || matched != tc.matched {
				t.Fatalf("converged %q, matched %v; want %q, %v", out, matched, tc.want, tc.matched)
			}
			if again, _ := convergeLines(out, tc.r); string(again) != string(out) {
				t.Fatalf("converging twice gave %q", again)
			}
		})
	}
}

func ptr(s string) *string { return &s }
