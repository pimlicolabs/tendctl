package resources

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	udiff "github.com/aymanbagabas/go-udiff"
)

// Applying the edits to a gives b, whatever the texts.
func TestDiffLinesRoundTrip(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	lines := []string{"a\n", "b\n", "c\n", "x=1\n", "x=2\n", "\n", "}\n", "end"}
	text := func(n int) string {
		var s strings.Builder
		for range n {
			s.WriteString(lines[rnd.IntN(len(lines)-1)])
		}
		if rnd.IntN(4) == 0 {
			s.WriteString(lines[len(lines)-1])
		}
		return s.String()
	}
	for range 2000 {
		a := text(rnd.IntN(30))
		b := a
		// Mostly small changes to a, sometimes another text altogether.
		if rnd.IntN(5) == 0 {
			b = text(rnd.IntN(30))
		} else {
			ls := splitLines([]byte(a))
			for range rnd.IntN(4) {
				i := rnd.IntN(len(ls) + 1)
				ls = append(ls[:i], append([]string{lines[rnd.IntN(len(lines)-1)]}, ls[i:]...)...)
			}
			if len(ls) > 0 && rnd.IntN(2) == 0 {
				i := rnd.IntN(len(ls))
				ls = append(ls[:i], ls[i+1:]...)
			}
			b = strings.Join(ls, "")
		}
		edits := diffLines(a, b)
		got, err := udiff.Apply(a, edits)
		if err != nil || got != b {
			t.Fatalf("diffLines(%q, %q) = %v: applied %q, %v", a, b, edits, got, err)
		}
	}
}

// Changes scattered through a large file are found one by one, in time
// about linear in its size, where udiff.Lines lumps all but a few dozen
// into one edit.
func TestDiffLinesScattered(t *testing.T) {
	var a, b strings.Builder
	for i := range 100000 {
		fmt.Fprintf(&a, "127.0.0.1 ads%d.example.com\n", i)
		switch i % 100 {
		case 0:
			fmt.Fprintf(&b, "# 127.0.0.1 ads%d.example.com\n", i)
		case 50:
			fmt.Fprintf(&b, "127.0.0.1 ads%d.example.com\nadded %d\n", i, i)
		default:
			fmt.Fprintf(&b, "127.0.0.1 ads%d.example.com\n", i)
		}
	}
	start := time.Now()
	edits := diffLines(a.String(), b.String())
	took := time.Since(start)
	if len(edits) != 2000 {
		t.Fatalf("%d edits, want 2000", len(edits))
	}
	if got, err := udiff.Apply(a.String(), edits); err != nil || got != b.String() {
		t.Fatalf("applied: %v", err)
	}
	if e := edits[0]; e.Start != 0 || e.End != len("127.0.0.1 ads0.example.com\n") || e.New != "# 127.0.0.1 ads0.example.com\n" {
		t.Fatalf("first edit: %+v", e)
	}
	if took > 5*time.Second {
		t.Fatalf("took %v", took)
	}
}
