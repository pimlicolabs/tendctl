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

// origLine is a line tend replaced or deleted, as it was, and where. Text
// and Prev are bytes, kept in state as JSON's base64: a file need not be
// UTF-8, and a JSON string cannot hold every byte.
type origLine struct {
	Index int    `json:"index"` // 0-based line number before tend's edit
	Text  []byte `json:"text"`  // the line, line break included
	// Prev is the text of the line before it, without line break; unused
	// at index 0. The original goes back after that line, wherever others'
	// edits or tend's own moved it.
	Prev []byte `json:"prev,omitempty"`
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
// matched, as it was, with the text of the line before it. With Want set,
// the first matching line becomes Want, keeping its line ending, and the
// other matches are deleted; when none matches, Want is inserted at
// insertIndex, after a newline added to the line before it if that one
// lacks one. With Want nil, every match is deleted. Converging twice equals
// converging once, as long as Want matches.
func convergeLines(content []byte, r lineRule) ([]byte, []origLine) {
	var out []string
	var orig []origLine
	kept := false
	lines := splitLines(content)
	for i, l := range lines {
		if !r.Match(lineText(l)) {
			out = append(out, l)
			continue
		}
		o := origLine{Index: i, Text: []byte(l)}
		if i > 0 {
			o.Prev = []byte(lineText(lines[i-1]))
		}
		orig = append(orig, o)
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

// restoreLines puts the lines convergeLines returned back where they were.
// With Want set, every current match, tend's line among them, is deleted
// first. With Want nil, current matches stay, and an original whose text is
// among them is back already (by hand, or by an earlier restore) and is not
// put back again. Each other original, in order, goes back after the line
// with its Prev text, the one nearest its index if there are several, or,
// when no line has that text, at its index, clamped to the file. An
// original without a line break that lands before another line gets one,
// and so does a last line before a line is inserted after it. Every other
// byte stays. Restoring twice equals restoring once.
//
// Anchoring on the line before, not on tend's line or the index alone,
// keeps restores exact when tend's line was added rather than put in an
// original's place (deleted by hand and added again, absent switched off),
// and when others added or deleted lines above. Several resources on one
// file are exact when restored in reverse order of their converges, which
// is the order the engine removes them in: two originals that were next to
// each other but deleted by two resources can otherwise come back swapped,
// since the one deleted second never saw the other.
func restoreLines(content []byte, r lineRule, original []origLine) []byte {
	lines := splitLines(content)
	back := map[string]int{} // texts of the current matches that stay
	if r.Want != nil {
		lines = slices.DeleteFunc(lines, func(l string) bool { return r.Match(lineText(l)) })
	} else {
		for _, l := range lines {
			if t := lineText(l); r.Match(t) {
				back[t]++
			}
		}
	}
	for _, o := range original {
		text := string(o.Text)
		if t := lineText(text); back[t] > 0 {
			back[t]--
			continue
		}
		i := restoreIndex(lines, o)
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

// restoreIndex is where o goes back among lines: right after the line with
// its Prev text nearest its index, or at its index, clamped, when no line
// has that text.
func restoreIndex(lines []string, o origLine) int {
	if o.Index == 0 {
		return 0
	}
	best := -1
	for i, l := range lines {
		if lineText(l) == string(o.Prev) && (best < 0 || abs(i+1-o.Index) < abs(best-o.Index)) {
			best = i + 1
		}
	}
	if best < 0 {
		return min(o.Index, len(lines))
	}
	return best
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
