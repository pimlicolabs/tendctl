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

func TestConvergeAndRestoreLines(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       string
		nilInput bool
		r        lineRule
		want     string
		orig     []origLine
		// restored is what restoreLines gives back; the input when empty.
		restored string
	}{
		{name: "append", in: "a\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nb\nx=1\n"},
		{name: "after the last of several matches", in: "a\n#x\nb\n#x\nc\n", r: rule("x=", "x=1", "^#x", ""), want: "a\n#x\nb\n#x\nx=1\nc\n"},
		{name: "before the first match", in: "a\n#x\nb\n#x\nc\n", r: rule("x=", "x=1", "", "^#x"), want: "a\nx=1\n#x\nb\n#x\nc\n"},
		{name: "before ^", in: "a\nb\n", r: rule("x=", "x=1", "", "^"), want: "x=1\na\nb\n"},
		{name: "anchors match nothing", in: "a\nb\n", r: rule("x=", "x=1", "^nope", "^nada"), want: "a\nb\nx=1\n"},
		{name: "after wins over before", in: "a\nb\nc\n", r: rule("x=", "x=1", "^a", "^b"), want: "a\nx=1\nb\nc\n"},
		{name: "no trailing newline", in: "a\nb", r: rule("x=", "x=1", "", ""), want: "a\nb\nx=1\n", restored: "a\nb\n"},
		{name: "no trailing newline, inserted before", in: "a\nb", r: rule("x=", "x=1", "", "^a"), want: "x=1\na\nb"},
		{name: "empty", in: "", r: rule("x=", "x=1", "", ""), want: "x=1\n"},
		{name: "nil", nilInput: true, r: rule("x=", "x=1", "", "^"), want: "x=1\n"},
		{name: "first replaced, rest deleted", in: "x=0\na\nx=2\nb\n", r: rule("x=", "x=1", "", ""), want: "x=1\na\nb\n",
			orig: []origLine{{0, "x=0\n"}, {2, "x=2\n"}}},
		{name: "consecutive matches", in: "a\nx=0\nx=2\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nx=1\nb\n",
			orig: []origLine{{1, "x=0\n"}, {2, "x=2\n"}}},
		{name: "already converged", in: "a\nx=1\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nx=1\nb\n",
			orig: []origLine{{1, "x=1\n"}}},
		{name: "crlf", in: "a\r\nx=0\r\nb\r\n", r: rule("x=", "x=1", "", ""), want: "a\r\nx=1\r\nb\r\n",
			orig: []origLine{{1, "x=0\r\n"}}},
		{name: "crlf match without its \\r", in: "a\r\nb\r\n", r: lineRule{Match: func(s string) bool { return s == "b" }, Want: ptr("b")}, want: "a\r\nb\r\n",
			orig: []origLine{{1, "b\r\n"}}},
		{name: "last line without newline replaced", in: "a\nx=0", r: rule("x=", "x=1", "", ""), want: "a\nx=1",
			orig: []origLine{{1, "x=0"}}},
		{name: "exact mode with duplicates", in: "x=1\na\nx=1\n", r: lineRule{Match: func(s string) bool { return s == "x=1" }, Want: ptr("x=1")}, want: "x=1\na\n",
			orig: []origLine{{0, "x=1\n"}, {2, "x=1\n"}}},
		{name: "absent", in: "a\nx=0\nb\nx=2", r: rule("x=", "", "", ""), want: "a\nb\n",
			orig: []origLine{{1, "x=0\n"}, {3, "x=2"}}},
		{name: "absent, nothing matches", in: "a\nb\n", r: rule("x=", "", "", ""), want: "a\nb\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			if tc.nilInput {
				in = nil
			}
			out, orig := convergeLines(in, tc.r)
			if string(out) != tc.want {
				t.Fatalf("converged %q, want %q", out, tc.want)
			}
			if len(orig) != len(tc.orig) || (len(orig) > 0 && !equalOrig(orig, tc.orig)) {
				t.Fatalf("originals %+v, want %+v", orig, tc.orig)
			}
			if again, _ := convergeLines(out, tc.r); string(again) != string(out) {
				t.Fatalf("converging twice gave %q", again)
			}
			restored := tc.restored
			if restored == "" {
				restored = tc.in
			}
			back := restoreLines(out, tc.r, orig)
			if string(back) != restored {
				t.Fatalf("restored %q, want %q", back, restored)
			}
			if again := restoreLines(back, tc.r, orig); string(again) != string(back) {
				t.Fatalf("restoring twice gave %q", again)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func equalOrig(a, b []origLine) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRestoreLinesAfterOthersEdited(t *testing.T) {
	present := rule("x=", "x=1", "", "")
	absent := rule("x=", "", "", "")
	for _, tc := range []struct {
		name string
		r    lineRule
		orig []origLine
		in   string // the file when it is restored
		want string
	}{
		{
			// The file was "a\nx=0\nb\nx=2\nc\n"; two lines were added above.
			name: "lines added above move tend's line and its originals together",
			r:    present, orig: []origLine{{1, "x=0\n"}, {3, "x=2\n"}},
			in: "new1\nnew2\na\nx=1\nb\nc\n", want: "new1\nnew2\na\nx=0\nb\nx=2\nc\n",
		},
		{
			name: "tend's line deleted by hand: originals at their index",
			r:    present, orig: []origLine{{1, "x=0\n"}, {3, "x=2\n"}},
			in: "a\nb\nc\n", want: "a\nx=0\nb\nx=2\nc\n",
		},
		{
			name: "an original at index 0",
			r:    absent, orig: []origLine{{0, "x=0\n"}},
			in: "a\n", want: "x=0\na\n",
		},
		{
			name: "an original past the end is clamped",
			r:    absent, orig: []origLine{{10, "x=0\n"}},
			in: "a\n", want: "a\nx=0\n",
		},
		{
			name: "an original past the end of a file without a final newline",
			r:    absent, orig: []origLine{{5, "x=0\n"}},
			in: "a", want: "a\nx=0\n",
		},
		{
			name: "several originals past the end",
			r:    absent, orig: []origLine{{2, "x\n"}, {3, "y\n"}, {4, "z\n"}},
			in: "a\n", want: "a\nx\ny\nz\n",
		},
		{
			name: "originals at and past the end",
			r:    absent, orig: []origLine{{3, "x\n"}, {5, "y\n"}},
			in: "a\nb\nc\n", want: "a\nb\nc\nx\ny\n",
		},
		{
			name: "an original without a line break moved before another line",
			r:    absent, orig: []origLine{{1, "x"}},
			in: "a\nb\n", want: "a\nx\nb\n",
		},
		{
			name: "matches added since stay in absent mode",
			r:    absent, orig: []origLine{{1, "x=0\n"}},
			in: "a\nb\nx=9\n", want: "a\nx=0\nb\nx=9\n",
		},
		{
			name: "tend added the line: it is deleted",
			r:    present,
			in:   "a\nx=1\nb\n", want: "a\nb\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := restoreLines([]byte(tc.in), tc.r, tc.orig)
			if string(got) != tc.want {
				t.Fatalf("restored %q, want %q", got, tc.want)
			}
			if again := restoreLines(got, tc.r, tc.orig); string(again) != string(got) {
				t.Fatalf("restoring twice gave %q", again)
			}
		})
	}
}

func TestRestoreLinesOfTwoRules(t *testing.T) {
	in := "a=1\nb=1\nc\na=2\nb=2\nd\n"
	a, b := rule("a=", "", "", ""), rule("b=", "", "", "")
	// Two absent rules, restored in reverse order of their converges.
	out, origA := convergeLines([]byte(in), a)
	out, origB := convergeLines(out, b)
	if string(out) != "c\nd\n" {
		t.Fatalf("converged %q", out)
	}
	back := restoreLines(restoreLines(out, b, origB), a, origA)
	if string(back) != in {
		t.Fatalf("restored %q", back)
	}

	// A present rule whose original takes tend's line's place, and an absent
	// rule, restored in either order. (Originals placed by index, such as a
	// deleted duplicate, are exact only in reverse order.)
	in = "a=1\nb=1\nc\nb=2\nd\n"
	p := rule("a=", "a=9", "", "")
	out, origP := convergeLines([]byte(in), p)
	out, origB = convergeLines(out, b)
	if string(out) != "a=9\nc\nd\n" {
		t.Fatalf("converged %q", out)
	}
	if back := restoreLines(restoreLines(out, b, origB), p, origP); string(back) != in {
		t.Fatalf("restored absent then present: %q", back)
	}
	if back := restoreLines(restoreLines(out, p, origP), b, origB); string(back) != in {
		t.Fatalf("restored present then absent: %q", back)
	}
}
