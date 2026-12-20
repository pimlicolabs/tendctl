package resources

import (
	"regexp"
	"slices"
	"strings"
)

// lineRule says which lines a resource manages and what it wants of them.
type lineRule struct {
	// Match reports whether a line is one of the resource's; text is the
	// line without its line break and without one trailing \r.
	Match func(text string) bool
	// Want is the line to keep, without line break; nil: no line may match.
	Want *string
	// After and Before place a missing Want, through insertIndex.
	After, Before *regexp.Regexp
}

// origLine is a line tend replaced or deleted, as it was.
type origLine struct {
	Index int    `json:"index"` // 0-based line number before tend's edit
	Text  string `json:"text"`  // the line, line break included
}

// splitLines splits content after each \n; the last line may lack one.
func splitLines(content []byte) []string {
	lines := strings.SplitAfter(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// lineText is a line without its line break and one trailing \r.
func lineText(line string) string {
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
}

// lineEnding is the line break a line ends with: "\r\n", "\n", or "" for a
// last line without one.
func lineEnding(line string) string {
	switch {
	case strings.HasSuffix(line, "\r\n"):
		return "\r\n"
	case strings.HasSuffix(line, "\n"):
		return "\n"
	}
	return ""
}

// convergeLines makes content hold what r wants, and returns every line r
// matched, as it was. With Want set, the first matching line becomes Want,
// keeping its line ending, and the other matches are deleted; when none
// matches, Want is inserted at insertIndex, after a newline added to the
// line before it if that one lacks one. With Want nil, every match is
// deleted. Converging twice equals converging once, as long as Want matches.
func convergeLines(content []byte, r lineRule) ([]byte, []origLine) {
	var out []string
	var orig []origLine
	kept := false
	for i, l := range splitLines(content) {
		if !r.Match(lineText(l)) {
			out = append(out, l)
			continue
		}
		orig = append(orig, origLine{Index: i, Text: l})
		if r.Want != nil && !kept {
			out = append(out, *r.Want+lineEnding(l))
			kept = true
		}
	}
	if r.Want != nil && !kept {
		texts := make([]string, len(out))
		for i, l := range out {
			texts[i] = lineText(l)
		}
		i := insertIndex(texts, r.After, r.Before)
		if i > 0 && lineEnding(out[i-1]) == "" {
			out[i-1] += "\n"
		}
		out = slices.Insert(out, i, *r.Want+"\n")
	}
	return []byte(strings.Join(out, "")), orig
}

// restoreLines puts the lines convergeLines returned back, where tend's line
// is, or at their index. With Want set, every current match is deleted, and
// the originals shift by the distance tend's line moved (δ, the first
// match's index minus original[0]'s; 0 when nothing matches). With Want nil,
// current matches stay and δ is 0. Each original, in order, is inserted at
// its index plus δ, clamped to the file; one whose text is already the line
// at that position is skipped, so a second restore changes nothing. An
// original without a line break that lands before another line gets one,
// and so does a last line before a line is inserted after it. Every other
// byte stays.
//
// Several resources' restores on one file are exact when they run in the
// reverse order of their converges.
func restoreLines(content []byte, r lineRule, original []origLine) []byte {
	lines := splitLines(content)
	// With Want nil, current matches stay: a file that already holds every
	// original where this restore puts it is the result of an earlier one.
	// (With Want set, an earlier restore's originals are deleted and put
	// back at the same places.)
	if r.Want == nil && restored(lines, original) {
		return content
	}
	delta := 0
	if r.Want != nil {
		first := -1
		rest := lines[:0:0]
		for i, l := range lines {
			if r.Match(lineText(l)) {
				if first < 0 {
					first = i
				}
				continue
			}
			rest = append(rest, l)
		}
		if first >= 0 && len(original) > 0 {
			delta = first - original[0].Index
		}
		lines = rest
	}
	for _, o := range original {
		i := min(max(o.Index+delta, 0), len(lines))
		if i < len(lines) && lineText(lines[i]) == lineText(o.Text) {
			continue
		}
		text := o.Text
		if i < len(lines) && lineEnding(text) == "" {
			text += "\n"
		}
		if i == len(lines) && i > 0 && lineEnding(lines[i-1]) == "" {
			lines[i-1] += "\n"
		}
		lines = slices.Insert(lines, i, text)
	}
	return []byte(strings.Join(lines, ""))
}

// restored reports whether lines hold every original where restoreLines,
// with δ 0, puts it into the lines without them: at its index, or, past
// the end of those, after them in order.
func restored(lines []string, original []origLine) bool {
	base := len(lines) - len(original)
	if base < 0 || len(original) == 0 {
		return false
	}
	for k, o := range original {
		if p := min(o.Index, base+k); lineText(lines[p]) != lineText(o.Text) {
			return false
		}
	}
	return true
}
