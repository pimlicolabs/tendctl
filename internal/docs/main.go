// Command docs writes the generated pages of the documentation site's
// reference (site/docs) from the code: resource types, those of tend's
// providers included, and facts from their doc tags, functions from their
// descriptions, commands from the CLI, and the Go SDK from its doc comments.
// Examples of resource types are in examples/, sections of their own in notes/,
// and examples of functions in functions.go. Run it with
// go generate ./internal/docs.
package main

import (
	"bytes"
	"embed"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/pimlicolabs/tendctl/internal/cli"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

//go:generate go run .

// content holds the site's pages, relative to this package, where go
// generate and go test run.
const content = "../../site/docs/src/content/docs"

// sidebar lists the resource types for the site's navigation.
const sidebar = "../../resource-types.json"

// typesDir holds only generated pages, one per resource type and an index.
const typesDir = "reference/resources"

// generatedDirs hold no other pages than generated ones.
var generatedDirs = []string{typesDir, goDir}

//go:embed templates/*.tmpl examples/*.hcl notes/*.mdx
var sources embed.FS

func main() {
	log.SetFlags(0)
	pages, err := generate()
	if err != nil {
		log.Fatal(err)
	}
	// Pages of types and packages that no longer exist go too.
	for _, dir := range generatedDirs {
		if err := os.RemoveAll(filepath.Join(content, dir)); err != nil {
			log.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(content, dir), 0o755); err != nil {
			log.Fatal(err)
		}
	}
	for path, page := range pages {
		if err := os.WriteFile(filepath.Join(content, path), page, 0o644); err != nil {
			log.Fatal(err)
		}
	}
}

// generate returns the generated pages by path under content.
func generate() (map[string][]byte, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"example": example,
		"note":    note,
		"text":    text,
		"summary": summary,
		"split":   split,
		"systems": systems,
		"heading": heading,
	}).ParseFS(sources, "templates/*.tmpl")
	if err != nil {
		return nil, err
	}
	fns, err := functionEntries()
	if err != nil {
		return nil, err
	}
	pages := map[string][]byte{}
	render := func(path, name string, data any) error {
		var out bytes.Buffer
		if err := tmpl.ExecuteTemplate(&out, name, data); err != nil {
			return err
		}
		pages[path] = out.Bytes()
		return nil
	}
	types, err := docTypes()
	if err != nil {
		return nil, err
	}
	groups, err := typeGroups(types)
	if err != nil {
		return nil, err
	}
	for _, t := range types {
		if err := render(typesDir+"/"+t.Name+".mdx", "resource.mdx.tmpl", t); err != nil {
			return nil, err
		}
	}
	goPkgs, err := readGoPackages()
	if err != nil {
		return nil, err
	}
	for _, p := range slices.Concat(goPkgs.First, goPkgs.Others) {
		if err := render(goDir+"/"+p.Name+".mdx", "gopackage.mdx.tmpl", p); err != nil {
			return nil, err
		}
	}
	for path, data := range map[string]any{
		typesDir + "/index.mdx":   groups,
		goDir + "/index.mdx":      goPkgs,
		"reference/facts.mdx":     factEntries("host", reflect.TypeFor[facts.Facts]()),
		"reference/functions.mdx": fns,
		"reference/cli.mdx":       commandEntries(cli.Root("")),
	} {
		name := strings.TrimPrefix(path, "reference/")
		name = strings.TrimSuffix(name, "/index.mdx")
		name = strings.TrimSuffix(name, ".mdx") + ".mdx.tmpl"
		if err := render(path, name, data); err != nil {
			return nil, err
		}
	}
	if pages[sidebar], err = sidebarItems(groups); err != nil {
		return nil, err
	}
	if pages[goSidebar], err = goSidebarItems(goPkgs); err != nil {
		return nil, err
	}
	return pages, nil
}

// example returns the example config of a resource type.
func example(typ string) (string, error) {
	src, err := sources.ReadFile("examples/" + typ + ".hcl")
	if err != nil {
		return "", fmt.Errorf("resource type %s has no example: %w", typ, err)
	}
	return strings.TrimSpace(string(src)), nil
}

// note returns the sections that a resource type's page has of its own, if any.
func note(typ string) string {
	src, _ := sources.ReadFile("notes/" + typ + ".mdx") // fails when there is none
	return string(src)
}

// codeLike matches what docs in the code, which are plain text, write as
// code: spans in backticks, lifecycle blocks, addresses with a key, literals,
// flags, URLs, paths, function calls, verbs, facts, what fleet has, assignments and names with
// an underscore.
var codeLike = regexp.MustCompile("`[^`]+`" +
	`|lifecycle \{[^}]*\}|\b[\w.]+\["[^"]*"\](?:\.\w+)*|\["[^\]]*\]|"(?:[^"\\]|\\.)+"` +
	`|--[a-z][\w-]*(?:=\S+| [\w/]+=\S*\w)?` +
	`|\b\w+://[^\s,)]*[\w/>]` +
	`|~/(?:[\w./<>-]*[\w>])?|/(?:etc|var|usr|opt|srv|proc|sys|dev|bin|snap)/[\w./<>-]*[\w>]` +
	`|\b\w+\(\)|%s|\b(?:host|fleet)(?:\.\w+)+|\b\w+ = (?:true|false)\b|\b(?:\w+\.)*\w+_\w+(?:\.\w+)*\b`)

// text formats plain text as MDX.
func text(s string) string {
	return formatText(s, codeLike, func(match string) string { return "`" + strings.Trim(match, "`") + "`" })
}

// formatText formats plain text as MDX, with format for what code matches.
func formatText(s string, code *regexp.Regexp, format func(match string) string) string {
	var out strings.Builder
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", "{", "&#123;", "}", "&#125;", "|", `\|`, "*", `\*`)
	last := 0
	for _, m := range code.FindAllStringIndex(s, -1) {
		out.WriteString(escape.Replace(s[last:m[0]]))
		out.WriteString(format(s[m[0]:m[1]]))
		last = m[1]
	}
	out.WriteString(escape.Replace(s[last:]))
	return out.String()
}

// summary returns the first sentence of a doc.
func summary(doc string) string {
	first, _, more := strings.Cut(doc, ". ")
	if more {
		first += "."
	}
	return first
}

// split breaks a doc into paragraphs: what the resource is, how it behaves,
// and what removing it does.
func split(doc string) []string {
	var out []string
	first := summary(doc)
	rest := strings.TrimSpace(strings.TrimPrefix(doc, first))
	if i := strings.Index(" "+rest, " Removing "); i > 0 {
		out, rest = append(out, strings.TrimSpace(rest[:i])), rest[i:]
	}
	if rest != "" {
		out = append(out, rest)
	}
	return append([]string{first}, out...)
}

// systems names the systems a type works on: "Linux and macOS".
func systems(goos []string) string {
	var out []string
	for _, s := range goos {
		out = append(out, resource.SystemNames[s])
	}
	return strings.Join(out, " and ")
}

// entry documents one fact or function.
type entry struct {
	Name, Type, Doc string
	// Example shows a function call and its result.
	Example string
}

// factEntries lists the facts under prefix, as configs write them.
func factEntries(prefix string, t reflect.Type) []entry {
	var out []entry
	for _, f := range reflect.VisibleFields(t) {
		name, doc := prefix+"."+f.Tag.Get("json"), f.Tag.Get("doc")
		switch f.Type {
		case reflect.TypeFor[string]():
			out = append(out, entry{Name: name, Type: "string", Doc: doc})
		case reflect.TypeFor[[]string]():
			out = append(out, entry{Name: name, Type: "list of string", Doc: doc})
		case reflect.TypeFor[map[string]facts.Interface]():
			out = append(out, factEntries(name+`["<name>"]`, f.Type.Elem())...)
		default:
			out = append(out, factEntries(name, f.Type)...)
		}
	}
	return out
}
