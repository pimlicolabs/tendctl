// Package secret keeps the texts of sensitive values out of what tend prints.
package secret

import (
	"cmp"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Shown is printed in the place of what is sensitive.
const Shown = "(sensitive)"

// minLine is the shortest line of a sensitive text that is hidden by itself.
// A tool quotes the line of a key that it does not like, and a shorter one, such
// as "}" or "EOF", is in texts that say nothing.
const minLine = 8

// minPart is the shortest part of a sensitive text that is hidden by itself
// because it looks like a token: a shorter one can be a name, such as the user
// in a URL or the value of PORT.
const minPart = 16

// Texts finds sensitive texts in others. The zero value finds none, and so does
// nil.
type Texts struct {
	// find has each text in the forms that it is printed in, and so has has.
	find []string
	has  map[string]bool
	// lines are parts of texts: a line of one with several, and what is right of
	// a =. One of them can be a plain word, which says nothing where the config
	// has it in clear: Except leaves those out. Each has its forms.
	lines map[string][]string
	// clear has the lines of what Except was given.
	clear map[string]bool
	// names maps whole texts, such as the ID of a resource, to what is printed
	// in their place.
	names [][2]string
}

// New returns the Texts of the given ones. Of a text with several lines each
// line is found too, and of a URL the parts that errors print alone.
func New(texts ...string) *Texts {
	t := &Texts{}
	t.Add(texts...)
	for _, text := range texts {
		t.Add(urlParts(strings.TrimSpace(text))...)
		for _, value := range assigned(text) {
			t.addLine(value)
		}
		if !strings.Contains(strings.TrimSpace(text), "\n") {
			continue
		}
		for line := range strings.Lines(text) {
			t.addLine(strings.TrimSpace(line))
		}
	}
	return t
}

func (t *Texts) addLine(text string) {
	if len(text) < minLine || t.lines[text] != nil {
		return
	}
	if t.lines == nil {
		t.lines = map[string][]string{}
	}
	t.lines[text] = slices.Compact(slices.Sorted(slices.Values(forms(text))))
}

// Except returns t without the lines that spec, a JSON object, has in clear: in
// a text or a key that is in none of the sensitive attributes. A text with a whole
// sensitive one in it does not count: that is still a secret, and so are its lines.
func (t *Texts) Except(spec json.RawMessage, sensitive []string) *Texts {
	if t == nil || len(t.lines) == 0 {
		return t
	}
	m, _ := decode(spec).(map[string]any)
	for _, name := range sensitive {
		delete(m, name)
	}
	out := *t
	out.lines, out.clear = maps.Clone(t.lines), map[string]bool{}
	each(m, func(clear string) {
		if t.Whole(clear) {
			return
		}
		for line := range strings.Lines(clear) {
			out.clear[strings.TrimSpace(line)] = true
		}
		maps.DeleteFunc(out.lines, func(line string, _ []string) bool { return strings.Contains(clear, line) })
	})
	return &out
}

// Add makes t find texts too, but not their lines: such as a script in which
// only a password is secret, of which New was told.
func (t *Texts) Add(texts ...string) {
	for _, text := range texts {
		for _, form := range slices.Concat(forms(text), forms(strings.TrimSpace(text))) {
			if form != "" && !t.has[form] {
				if t.has == nil {
					t.has = map[string]bool{}
				}
				t.has[form] = true
				t.find = append(t.find, form)
			}
		}
	}
}

// urlParts returns what is secret in text if that is a URL. Errors of git and of
// Go leave the password out, and what is around it is then no longer the text.
func urlParts(text string) []string {
	u, err := url.Parse(text)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil
	}
	var out []string
	if password, ok := u.User.Password(); ok {
		out = append(out, password)
	} else if user := u.User.Username(); len(user) >= minPart {
		out = append(out, user) // a token, which git shows
	}
	if u.RawQuery != "" {
		out = append(out, u.RawQuery)
	}
	if path := u.EscapedPath(); len(path) > 1 {
		out = append(out, u.Host+path, aptName(u.Host+u.Path))
		// When nothing else in it is secret, the path is: curl and pip show it
		// without the host.
		if u.User == nil && u.RawQuery == "" && len(path) >= minPart {
			out = append(out, path)
		}
	}
	return out
}

// aptName is a URL's host and path as apt has them in the names of the files that
// it keeps of a repository.
func aptName(s string) string {
	var out strings.Builder
	for _, b := range []byte(strings.TrimSuffix(s, "/")) {
		switch {
		case b == '/':
			out.WriteByte('_')
		case b <= ' ' || b >= 0x7f || strings.IndexByte("\\|{}[]<>\"^~_=!@#$%&*", b) >= 0:
			fmt.Fprintf(&out, "%%%02x", b)
		default:
			out.WriteByte(b)
		}
	}
	return out.String()
}

// assigned returns the values in text that look like tokens, if that is the
// content of a file such as .env: what reads it prints them without their names.
func assigned(text string) []string {
	var out []string
	for line := range strings.Lines(text) {
		_, value, _ := strings.Cut(line, "=")
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if len(value) >= minPart && !strings.ContainsAny(value, " \t") && strings.ContainsAny(value, "0123456789") &&
			strings.IndexFunc(value, unicode.IsLetter) >= 0 {
			out = append(out, value)
		}
	}
	return out
}

// forms returns text as it is, and as errors and logs quote it: like Go, JSON,
// a shell, a URL, XML and SQL.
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
	out = append(out, url.PathEscape(text), url.QueryEscape(text), (&url.URL{Path: text}).EscapedPath())
	var escaped strings.Builder
	xml.EscapeText(&escaped, []byte(text)) // the builder takes it all
	out = append(out, escaped.String())
	// A name, a string, and one that starts with E.
	return append(out, strings.ReplaceAll(text, `"`, `""`), strings.ReplaceAll(text, "'", "''"),
		strings.NewReplacer(`\`, `\\`, "'", "''").Replace(text))
}

// isIn reports whether text is in s, in any of its forms and without the white
// space around it, which a type or a function can take off.
func isIn(text, s string) bool {
	return slices.ContainsFunc(forms(strings.TrimSpace(text)), func(form string) bool { return form != "" && strings.Contains(s, form) })
}

// Composed reports whether text was made around all of parts: then these are
// what is secret in it, and the rest is not.
func Composed(text string, parts []string) bool {
	return len(parts) > 0 && !slices.ContainsFunc(parts, func(part string) bool { return !isIn(part, text) })
}

// Name makes Hide print shown in the place of name.
func (t *Texts) Name(name, shown string) {
	if name == "" || name == shown {
		return
	}
	for i, form := range forms(name) {
		t.names = append(t.names, [2]string{form, forms(shown)[i]})
	}
}

// In reports whether there is a sensitive text in s, or a line of one.
func (t *Texts) In(s string) bool {
	if t.Whole(s) {
		return true
	}
	if t != nil {
		for _, forms := range t.lines {
			if slices.ContainsFunc(forms, func(form string) bool { return strings.Contains(s, form) }) {
				return true
			}
		}
	}
	return false
}

// Whole is In for whole texts: one line of a text says nothing.
func (t *Texts) Whole(s string) bool {
	return t != nil && slices.ContainsFunc(t.find, func(text string) bool { return strings.Contains(s, text) })
}

// Diff returns d, a unified diff, which has a character before each line of a
// text, as it can be shown: not at all when there is a sensitive text in it. When
// there is a line of one, the rest of that text can be next to it, changed or
// written in another way: then only the lines that Except found in clear show,
// and Shown is in the place of each other one.
func (t *Texts) Diff(d string) (shown string, ok bool) {
	if t == nil {
		return d, true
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
	if t.Whole(d) || t.Whole(old.String()) || t.Whole(new.String()) {
		return "", false
	}
	if !t.In(d) {
		return d, true
	}
	var out strings.Builder
	lines := slices.Collect(strings.Lines(d))
	for i, line := range lines {
		// The path of the file is in two lines before the first "@@".
		file := func(i int) bool {
			return i >= 0 && i+2 < len(lines) && strings.HasPrefix(lines[i], "--- ") && lines[i+1] == "+++ "+lines[i][4:] && strings.HasPrefix(lines[i+2], "@@ ")
		}
		if text := strings.TrimSpace(line[1:]); strings.Contains(" +-", line[:1]) && text != "" && !t.clear[text] && !file(i) && !file(i-1) {
			line = line[:1] + Shown + "\n"
		}
		out.WriteString(line)
	}
	return out.String(), true
}

// Hide returns s with Shown in the place of each sensitive text, and with what is
// printed for each name in the place of that. Those that overlap are hidden as
// one: nothing is left of either.
func (t *Texts) Hide(s string) string {
	if t == nil {
		return s
	}
	type span struct {
		from, to int
		shown    string
	}
	var spans []span
	find := func(text, shown string) {
		for at := 0; ; {
			i := strings.Index(s[at:], text)
			if i < 0 {
				return
			}
			spans = append(spans, span{at + i, at + i + len(text), shown})
			at += i + 1
		}
	}
	for _, n := range t.names {
		find(n[0], n[1])
	}
	for _, text := range t.find {
		find(text, Shown)
	}
	for _, forms := range t.lines {
		for _, form := range forms {
			find(form, Shown)
		}
	}
	if len(spans) == 0 {
		return s
	}
	// The longest first of those that start together, and a name before a text.
	slices.SortStableFunc(spans, func(a, b span) int { return cmp.Or(a.from-b.from, b.to-a.to) })
	var out strings.Builder
	done := 0
	for i := 0; i < len(spans); {
		all := spans[i]
		for i++; i < len(spans) && spans[i].from < all.to; i++ {
			if spans[i].to > all.to {
				all.to, all.shown = spans[i].to, Shown
			}
		}
		out.WriteString(s[done:all.from])
		out.WriteString(all.shown)
		done = all.to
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
