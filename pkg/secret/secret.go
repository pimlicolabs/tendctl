// Package secret keeps the texts of sensitive values out of what tend prints.
package secret

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Shown is printed in the place of what is sensitive.
const Shown = "(sensitive)"

// minLine is the shortest line of a sensitive text that is hidden by itself.
// A tool quotes the line of a key that it does not like, and a shorter one, such
// as "}" or "EOF", is in texts that say nothing.
const minLine = 8

// Texts finds sensitive texts in others. The zero value finds none, and so does
// nil.
type Texts struct {
	// find has each text in the forms that it is printed in.
	find []string
	// names maps whole texts, such as the ID of a resource, to what is printed
	// in their place.
	names [][2]string
}

// New returns the Texts of the given ones. Of a text with several lines each
// line is found too, unless the text has another one in it: then that is what
// is secret, and the lines around it are, say, those of a script.
func New(texts ...string) *Texts {
	t := &Texts{}
	seen := map[string]bool{}
	add := func(text string) {
		for _, form := range forms(text) {
			if form != "" && !seen[form] {
				seen[form] = true
				t.find = append(t.find, form)
			}
		}
	}
	texts = slices.Compact(slices.Sorted(slices.Values(texts)))
	for _, text := range texts {
		add(text)
		add(strings.TrimSpace(text))
		if !strings.Contains(strings.TrimSpace(text), "\n") ||
			slices.ContainsFunc(texts, func(other string) bool {
				return strings.TrimSpace(other) != "" && strings.TrimSpace(other) != strings.TrimSpace(text) && strings.Contains(text, other)
			}) {
			continue
		}
		for line := range strings.Lines(text) {
			if line = strings.TrimSpace(line); len(line) >= minLine {
				add(line)
			}
		}
	}
	return t
}

// forms returns text as it is, and as errors and logs quote it: like Go, JSON
// and a shell.
func forms(text string) []string {
	quoted := strconv.Quote(text)
	out := []string{text, quoted[1 : len(quoted)-1], strings.ReplaceAll(text, "'", `'\''`)}
	if raw, err := json.Marshal(text); err == nil {
		out = append(out, string(raw[1:len(raw)-1]))
	}
	var plain strings.Builder
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if enc.Encode(text) == nil {
		out = append(out, strings.TrimSuffix(plain.String(), "\"\n")[1:])
	}
	return out
}

// Name makes Hide print shown in the place of name.
func (t *Texts) Name(name, shown string) {
	if name == "" || name == shown {
		return
	}
	for i, form := range forms(name) {
		t.names = append(t.names, [2]string{form, forms(shown)[i]})
	}
	// The longest goes first: another one can start with it.
	slices.SortStableFunc(t.names, func(a, b [2]string) int { return len(b[0]) - len(a[0]) })
}

// In reports whether there is a sensitive text in s.
func (t *Texts) In(s string) bool {
	return t != nil && slices.ContainsFunc(t.find, func(text string) bool { return strings.Contains(s, text) })
}

// InDiff reports whether there is a sensitive text in d, a unified diff, which
// has a character before each line of a text.
func (t *Texts) InDiff(d string) bool {
	if t == nil || len(t.find) == 0 {
		return false
	}
	// The lines of each side, as they follow each other in the file.
	var old, new strings.Builder
	for line := range strings.Lines(d) {
		if line[0] != '+' {
			old.WriteString(line[1:])
		}
		if line[0] != '-' {
			new.WriteString(line[1:])
		}
	}
	return t.In(d) || t.In(old.String()) || t.In(new.String())
}

// Hide returns s with Shown in the place of each sensitive text. Texts that
// overlap are hidden as one: nothing is left of either.
func (t *Texts) Hide(s string) string {
	if t == nil {
		return s
	}
	for _, n := range t.names {
		s = strings.ReplaceAll(s, n[0], n[1])
	}
	type span struct{ from, to int }
	var spans []span
	for _, text := range t.find {
		for at := 0; ; {
			i := strings.Index(s[at:], text)
			if i < 0 {
				break
			}
			spans = append(spans, span{at + i, at + i + len(text)})
			at += i + 1
		}
	}
	if len(spans) == 0 {
		return s
	}
	slices.SortFunc(spans, func(a, b span) int { return a.from - b.from })
	var out strings.Builder
	done := 0
	for i := 0; i < len(spans); {
		from, to := spans[i].from, spans[i].to
		for i++; i < len(spans) && spans[i].from < to; i++ {
			to = max(to, spans[i].to)
		}
		out.WriteString(s[done:from])
		out.WriteString(Shown)
		done = to
	}
	out.WriteString(s[done:])
	return out.String()
}

// Error returns err with a text that hides what is sensitive. errors.Is and
// errors.As find what is in it.
func (t *Texts) Error(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if hidden := t.Hide(text); hidden != text {
		return hiddenError{hidden, err}
	}
	return err
}

type hiddenError struct {
	text string
	err  error
}

func (e hiddenError) Error() string { return e.text }
func (e hiddenError) Unwrap() error { return e.err }
