package resources

import (
	"slices"
	"strings"

	udiff "github.com/aymanbagabas/go-udiff"
)

// diffLines is the edits that turn a into b, line by line, sorted and
// without overlaps. udiff.Lines alone stops searching after a few dozen
// differences and lumps everything between them into one edit, so changes
// scattered through a large file would cover lines nobody changed. Here
// lines that occur exactly once in a and once in b anchor the two texts,
// as in patience diff, and udiff.Lines diffs only what lies between
// anchors, which is small unless a whole region was rewritten.
func diffLines(a, b string) []udiff.Edit {
	return diffLineRange(splitLines([]byte(a)), splitLines([]byte(b)), 0)
}

// diffLineRange diffs the lines a and b; off is the offset of a's first
// line in the whole text.
func diffLineRange(a, b []string, off int) []udiff.Edit {
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		off += len(a[0])
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	anchors := uniqueAnchors(a, b)
	if len(anchors) == 0 {
		edits := udiff.Lines(strings.Join(a, ""), strings.Join(b, ""))
		for i := range edits {
			edits[i].Start += off
			edits[i].End += off
		}
		return edits
	}
	var out []udiff.Edit
	i, j := 0, 0
	for _, an := range append(anchors, [2]int{len(a), len(b)}) {
		out = append(out, diffLineRange(a[i:an[0]], b[j:an[1]], off)...)
		for _, l := range a[i:min(an[0]+1, len(a))] {
			off += len(l)
		}
		i, j = an[0]+1, an[1]+1
	}
	return out
}

// uniqueAnchors pairs the lines that occur exactly once in a and once in b,
// as indexes into a and b, keeping the longest run of pairs in the same
// order in both.
func uniqueAnchors(a, b []string) [][2]int {
	type seen struct{ inA, inB, atB int }
	count := map[string]*seen{}
	for _, l := range a {
		if c := count[l]; c != nil {
			c.inA++
		} else {
			count[l] = &seen{inA: 1}
		}
	}
	for j, l := range b {
		if c := count[l]; c != nil {
			c.inB++
			c.atB = j
		}
	}
	var pairs [][2]int
	for i, l := range a {
		if c := count[l]; c.inA == 1 && c.inB == 1 {
			pairs = append(pairs, [2]int{i, c.atB})
		}
	}
	return increasingRun(pairs)
}

// increasingRun is the longest subsequence of pairs, which are in
// increasing order of their first index, whose second indexes increase too
// (patience sorting).
func increasingRun(pairs [][2]int) [][2]int {
	if len(pairs) == 0 {
		return nil
	}
	var tails []int // tails[n]: the pair ending the best run of length n+1
	prev := make([]int, len(pairs))
	for k, p := range pairs {
		n, _ := slices.BinarySearchFunc(tails, p[1], func(t, j int) int { return pairs[t][1] - j })
		prev[k] = -1
		if n > 0 {
			prev[k] = tails[n-1]
		}
		if n == len(tails) {
			tails = append(tails, k)
		} else {
			tails[n] = k
		}
	}
	run := make([][2]int, len(tails))
	for n, k := len(tails)-1, tails[len(tails)-1]; n >= 0; n-- {
		run[n] = pairs[k]
		k = prev[k]
	}
	return run
}
