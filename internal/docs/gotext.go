package main

import (
	"fmt"
	"go/doc/comment"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// heading is what a page has above the declaration of names.
func heading(names []string) string {
	return "`" + strings.Join(names, "`, `") + "`"
}

// setAnchors finds the anchors of the headings on the package's page, in the
// template's order: Starlight numbers those that are the same.
func (p *goPackage) setAnchors() {
	p.anchors = map[string]string{}
	seen := map[string]int{}
	add := func(text string, names ...string) {
		anchor := strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '-'
			case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
				return unicode.ToLower(r)
			}
			return -1
		}, text)
		n := seen[anchor]
		seen[anchor]++
		if n > 0 {
			anchor += fmt.Sprintf("-%d", n)
		}
		for _, name := range names {
			p.anchors[name] = anchor
		}
	}
	members := func(i *goItem) {
		for _, m := range i.Members {
			add(heading(m.Names), m.Names...)
		}
	}
	for _, section := range []struct {
		title string
		items []*goItem
	}{{"Constants", p.Consts}, {"Variables", p.Vars}, {"Functions", p.Funcs}, {"Types", p.Types}} {
		if len(section.items) > 0 {
			add(section.title)
		}
		for _, i := range section.items {
			add(heading(i.Names), i.Names...)
			members(i)
			for _, c := range i.Consts {
				for _, name := range c.Names {
					p.anchors[name] = p.anchors[i.Names[0]]
				}
				members(c)
			}
			for _, m := range i.Methods {
				add(heading(m.Names), m.Names...)
			}
		}
	}
}

// goFormatter makes MDX of the doc comments of a package.
type goFormatter struct {
	*goPackage
	// byName has every package, for links to what the docs name.
	byName map[string]*goPackage
}

// formatDocs makes MDX of all docs of the package.
func (f goFormatter) formatDocs() {
	f.Doc = f.doc(f.Doc, nil)
	var format func(items []*goItem)
	format = func(items []*goItem) {
		for _, i := range items {
			i.Doc = f.doc(i.Doc, i.Names)
			for _, m := range i.Members {
				m.Doc = f.doc(m.Doc, m.Names)
			}
			format(i.Consts)
			format(i.Methods)
		}
	}
	format(slices.Concat(f.Consts, f.Vars, f.Funcs, f.Types))
}

// doc formats the doc comment of the names in self, which it does not link.
func (f goFormatter) doc(text string, self []string) string {
	var out []string
	for _, b := range f.parser.Parse(text).Content {
		out = append(out, f.block(b, self))
	}
	return strings.Join(out, "\n\n")
}

func (f goFormatter) block(b comment.Block, self []string) string {
	switch b := b.(type) {
	case *comment.Heading:
		return "**" + f.inline(b.Text, self) + "**"
	case *comment.Code:
		return "```\n" + b.Text + "```"
	case *comment.List:
		var items []string
		for _, i := range b.Items {
			mark := "- "
			if i.Number != "" {
				mark = i.Number + ". "
			}
			var blocks []string
			for _, c := range i.Content {
				blocks = append(blocks, f.block(c, self))
			}
			items = append(items, mark+strings.Join(blocks, "\n\n"+strings.Repeat(" ", len(mark))))
		}
		return strings.Join(items, "\n")
	default:
		return f.inline(b.(*comment.Paragraph).Text, self)
	}
}

// inline formats a text, on one line. What a doc links to is code.
func (f goFormatter) inline(texts []comment.Text, self []string) string {
	var plain func(texts []comment.Text) string
	plain = func(texts []comment.Text) string {
		var out strings.Builder
		for _, t := range texts {
			switch t := t.(type) {
			case comment.Plain:
				out.WriteString(string(t))
			case *comment.Link:
				out.WriteString(plain(t.Text))
				if !t.Auto {
					out.WriteString(" (" + t.URL + ")")
				}
			case *comment.DocLink:
				out.WriteString("`" + plain(t.Text) + "`")
			}
		}
		return out.String()
	}
	line := strings.ReplaceAll(plain(texts), "\n", " ")
	return formatText(line, goCodeLike, func(match string) string { return f.code(match, self) })
}

// goCodeLike matches what doc comments write as code. Of several that match at
// one place, the first counts.
var goCodeLike = regexp.MustCompile(strings.Join([]string{
	`\*?(?:\b\w+/)*\b[A-Za-z]\w*\.[A-Z]\w*(?:\.[A-Z]\w*)*(?:\([^()]*\))?`, // a name with its package or type, or a call of it
	`\([A-Z][A-Za-z0-9]+\)`,                       // a word in parentheses, which code checks
	`\b[A-Z][A-Za-z0-9]*[a-z][A-Z][A-Za-z0-9]*\b`, // a word with a capital in it, which code checks
	`\b[A-Z][A-Z_]*(?:=\w+|_<\w+>)`,               // a variable of the environment
	`""`,
	`\b\w+ = "[^"]*"`, // an argument with its value
	`\*\.[a-z]+`,      // *.hcl
	// What configs refer to, such as module.<name>.<output> and
	// file.app["x"].path, names of files, and import paths.
	`(?:[\w./-]*[./-])?(?:\b[a-z]\w*|<\w+>)(?:\.(?:[a-z]\w*|<\w+>))+(?:\["[^"]*"\](?:\.\w+)*(?:\[\d+\])?|/[\w./-]*\w)?`,
	codeLike.String(),
}, "|"))

var word = regexp.MustCompile(`^\(?([A-Za-z0-9]+)\)?$`)

// code formats what goCodeLike matched, with a link to what it names, unless
// that is in self.
func (f goFormatter) code(match string, self []string) string {
	if w := word.FindStringSubmatch(match); w != nil && !f.hasName(w[1]) {
		return match
	} else if w != nil && w[1] != match {
		return "(" + f.code(w[1], self) + ")"
	}
	code := "`" + strings.Trim(match, "`") + "`"
	name, _, _ := strings.Cut(strings.Trim(match, "`*"), "(")
	p, parts := f.goPackage, strings.Split(name, ".")
	if other, ok := f.byName[parts[0]]; ok {
		p, parts = other, parts[1:]
	}
	for ; len(parts) > 0; parts = parts[:len(parts)-1] {
		name := strings.Join(parts, ".")
		anchor, ok := p.anchors[name]
		if !ok {
			continue
		}
		if p == f.goPackage && slices.ContainsFunc(self, func(s string) bool { return s == name || strings.HasSuffix(s, "."+name) }) {
			break
		}
		return "[" + code + "](/docs/" + goDir + "/" + p.Name + "/#" + anchor + ")"
	}
	return code
}

// hasName reports whether the package has a word as a name, of a field or a
// method too.
func (f goFormatter) hasName(word string) bool {
	for name := range f.anchors {
		if name == word || strings.HasSuffix(name, "."+word) {
			return true
		}
	}
	return false
}
