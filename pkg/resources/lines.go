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

// textDigest is how a plan shows a text it must hide.
func textDigest(text string) string { return "sha256:" + sha256Hex([]byte(text)) }

// concealLines is lines, of a file whose content is hidden, as a plan shows
// them: the digest of each but those in clear, which the config itself says.
func concealLines(lines []string, clear ...string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if out[i] = l; !slices.Contains(clear, l) {
			out[i] = textDigest(l)
		}
	}
	return out
}

// convergeLines makes content hold what r wants, and reports whether r
// matched a line of it. With Want set,
// the first matching line becomes Want, keeping its line ending, and the
// other matches are deleted; when none matches, Want is inserted at
// insertIndex, after a newline added to the line before it if that one
// lacks one. With Want nil, every match is deleted. Converging twice equals
// converging once, as long as Want matches.
func convergeLines(content []byte, r lineRule) ([]byte, bool) {
	var out []string
	matched, kept := false, false
	for _, l := range splitLines(content) {
		if !r.Match(lineText(l)) {
			out = append(out, l)
			continue
		}
		matched = true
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
	return []byte(strings.Join(out, "")), matched
}
