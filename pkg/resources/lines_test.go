package resources

import (
	"bytes"
	"math/rand"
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
			orig: []origLine{ol(0, "x=0\n", ""), ol(2, "x=2\n", "a")}},
		{name: "consecutive matches", in: "a\nx=0\nx=2\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nx=1\nb\n",
			orig: []origLine{ol(1, "x=0\n", "a"), ol(2, "x=2\n", "x=0")}},
		{name: "already converged", in: "a\nx=1\nb\n", r: rule("x=", "x=1", "", ""), want: "a\nx=1\nb\n",
			orig: []origLine{ol(1, "x=1\n", "a")}},
		{name: "crlf", in: "a\r\nx=0\r\nb\r\n", r: rule("x=", "x=1", "", ""), want: "a\r\nx=1\r\nb\r\n",
			orig: []origLine{ol(1, "x=0\r\n", "a")}},
		{name: "crlf match without its \\r", in: "a\r\nb\r\n", r: lineRule{Match: func(s string) bool { return s == "b" }, Want: ptr("b")}, want: "a\r\nb\r\n",
			orig: []origLine{ol(1, "b\r\n", "a")}},
		{name: "last line without newline replaced", in: "a\nx=0", r: rule("x=", "x=1", "", ""), want: "a\nx=1",
			orig: []origLine{ol(1, "x=0", "a")}},
		{name: "exact mode with duplicates", in: "x=1\na\nx=1\n", r: lineRule{Match: func(s string) bool { return s == "x=1" }, Want: ptr("x=1")}, want: "x=1\na\n",
			orig: []origLine{ol(0, "x=1\n", ""), ol(2, "x=1\n", "a")}},
		{name: "absent", in: "a\nx=0\nb\nx=2", r: rule("x=", "", "", ""), want: "a\nb\n",
			orig: []origLine{ol(1, "x=0\n", "a"), ol(3, "x=2", "b")}},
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

// ol is an origLine: index, text and the text of the line before.
func ol(index int, text, prev string) origLine {
	return origLine{Index: index, Text: []byte(text), Prev: []byte(prev)}
}

func equalOrig(a, b []origLine) bool {
	for i := range a {
		if a[i].Index != b[i].Index || !bytes.Equal(a[i].Text, b[i].Text) || !bytes.Equal(a[i].Prev, b[i].Prev) {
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
			name: "lines added above: the originals go back after the lines before them",
			r:    present, orig: []origLine{ol(1, "x=0\n", "a"), ol(3, "x=2\n", "b")},
			in: "new1\nnew2\na\nx=1\nb\nc\n", want: "new1\nnew2\na\nx=0\nb\nx=2\nc\n",
		},
		{
			name: "tend's line deleted by hand",
			r:    present, orig: []origLine{ol(1, "x=0\n", "a"), ol(3, "x=2\n", "b")},
			in: "a\nb\nc\n", want: "a\nx=0\nb\nx=2\nc\n",
		},
		{
			// Deleted by hand and added again: tend's line went to the end.
			name: "tend's line added away from the original's place",
			r:    present, orig: []origLine{ol(1, "x=0\n", "a")},
			in: "a\nb\nc\nx=1\n", want: "a\nx=0\nb\nc\n",
		},
		{
			// Recorded by an absent rule, restored by the same regexp with a
			// line once absent was switched off: tend's line went to the end.
			name: "originals of an absent rule restored by a present one",
			r:    present, orig: []origLine{ol(1, "x=0\n", "a"), ol(3, "x=2\n", "b")},
			in: "a\nb\nc\nx=1\n", want: "a\nx=0\nb\nx=2\nc\n",
		},
		{
			name: "originals of a present rule restored by an absent one",
			r:    absent, orig: []origLine{ol(1, "x=0\n", "a"), ol(3, "x=2\n", "b")},
			in: "a\nb\nc\n", want: "a\nx=0\nb\nx=2\nc\n",
		},
		{
			name: "the line before appears twice: after the one nearest the index",
			r:    absent, orig: []origLine{ol(3, "x=0\n", "#")},
			in: "#\na\n#\nb\n#\nc\nd\n", want: "#\na\n#\nx=0\nb\n#\nc\nd\n",
		},
		{
			name: "the line before is gone: at the index",
			r:    absent, orig: []origLine{ol(2, "x=0\n", "gone")},
			in: "a\nb\nc\n", want: "a\nb\nx=0\nc\n",
		},
		{
			name: "an original at index 0",
			r:    absent, orig: []origLine{ol(0, "x=0\n", "")},
			in: "a\n", want: "x=0\na\n",
		},
		{
			name: "an original past the end is clamped",
			r:    absent, orig: []origLine{ol(10, "x=0\n", "gone")},
			in: "a\n", want: "a\nx=0\n",
		},
		{
			name: "an original past the end of a file without a final newline",
			r:    absent, orig: []origLine{ol(5, "x=0\n", "gone")},
			in: "a", want: "a\nx=0\n",
		},
		{
			name: "several originals past the end",
			r:    absent, orig: []origLine{ol(2, "x=1\n", "gone"), ol(3, "x=2\n", "x=1"), ol(4, "x=3\n", "x=2")},
			in: "a\n", want: "a\nx=1\nx=2\nx=3\n",
		},
		{
			name: "originals at and past the end",
			r:    absent, orig: []origLine{ol(3, "x=1\n", "gone"), ol(5, "x=2\n", "gone")},
			in: "a\nb\nc\n", want: "a\nb\nc\nx=1\nx=2\n",
		},
		{
			name: "an original without a line break moved before another line",
			r:    absent, orig: []origLine{ol(1, "x=0", "a")},
			in: "a\nb\n", want: "a\nx=0\nb\n",
		},
		{
			name: "matches added since stay in absent mode",
			r:    absent, orig: []origLine{ol(1, "x=0\n", "a")},
			in: "a\nb\nx=9\n", want: "a\nx=0\nb\nx=9\n",
		},
		{
			name: "an original added back by hand is not added again",
			r:    absent, orig: []origLine{ol(1, "x=0\n", "a"), ol(3, "x=0\n", "b")},
			in: "a\nb\nc\nx=0\n", want: "a\nb\nx=0\nc\nx=0\n",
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
	a, b := rule("a=", "", "", ""), rule("b=", "", "", "")
	converge := func(in string, rules ...lineRule) (string, [][]origLine) {
		out, origs := []byte(in), [][]origLine{}
		for _, r := range rules {
			var orig []origLine
			out, orig = convergeLines(out, r)
			origs = append(origs, orig)
		}
		return string(out), origs
	}

	// Two absent rules on lines apart, as for_each instances make them:
	// restored in either order.
	in := "x\na=1\ny\nb=1\nz\n"
	out, o := converge(in, a, b)
	if out != "x\ny\nz\n" {
		t.Fatalf("converged %q", out)
	}
	if back := restoreLines(restoreLines([]byte(out), a, o[0]), b, o[1]); string(back) != in {
		t.Fatalf("restored in creation order: %q", back)
	}
	if back := restoreLines(restoreLines([]byte(out), b, o[1]), a, o[0]); string(back) != in {
		t.Fatalf("restored in reverse order: %q", back)
	}

	// Lines next to each other, deleted by two rules: exact in reverse order
	// of the converges, the engine's order of removal. (In creation order
	// b=1, which never saw a=1, can go back before it.)
	in = "a=1\nb=1\nc\na=2\nb=2\nd\n"
	out, o = converge(in, a, b)
	if out != "c\nd\n" {
		t.Fatalf("converged %q", out)
	}
	if back := restoreLines(restoreLines([]byte(out), b, o[1]), a, o[0]); string(back) != in {
		t.Fatalf("restored %q", back)
	}

	// A present rule and an absent rule, restored in either order.
	in = "a=1\nb=1\nc\nb=2\nd\n"
	p := rule("a=", "a=9", "", "")
	out, o = converge(in, p, b)
	if out != "a=9\nc\nd\n" {
		t.Fatalf("converged %q", out)
	}
	if back := restoreLines(restoreLines([]byte(out), b, o[1]), p, o[0]); string(back) != in {
		t.Fatalf("restored absent then present: %q", back)
	}
	if back := restoreLines(restoreLines([]byte(out), p, o[0]), b, o[1]); string(back) != in {
		t.Fatalf("restored present then absent: %q", back)
	}
}

// Two rules on one file, present or absent, over random files: restored in
// reverse order of their converges, the engine's order of removal, they
// give the file back byte for byte.
func TestRestoreLinesOfTwoRulesInReverseOrder(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	alphabet := []string{"x", "y", "A=1", "B=1", "A=2", "B=2", "x"}
	for n := 0; n < 20000; n++ {
		var b strings.Builder
		for range r.Intn(7) {
			b.WriteString(alphabet[r.Intn(len(alphabet))] + "\n")
		}
		in := b.String()
		for mode := range 4 {
			ra, rb := rule("A=", "", "", ""), rule("B=", "", "", "")
			if mode&1 == 1 {
				ra = rule("A=", "A=9", "", "")
			}
			if mode&2 == 2 {
				rb = rule("B=", "B=9", "", "")
			}
			out, oa := convergeLines([]byte(in), ra)
			out, ob := convergeLines(out, rb)
			if back := restoreLines(restoreLines(out, rb, ob), ra, oa); string(back) != in {
				t.Fatalf("mode %d: %q -> %q -> %q", mode, in, out, back)
			}
		}
	}
}
