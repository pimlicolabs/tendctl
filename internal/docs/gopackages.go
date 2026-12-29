package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/doc"
	"go/doc/comment"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// packagesDir holds the packages of the Go SDK, one directory each, and
// packagesPath is what their import paths start with.
const (
	packagesDir  = "../../pkg"
	packagesPath = "github.com/pimlicolabs/tendctl/pkg/"
)

// goSidebar lists the packages for the site's navigation.
const goSidebar = "../../go-packages.json"

// goDir holds only generated pages, one per package and an index.
const goDir = "reference/go"

// firstPackages are the packages that a caller uses first, in the order to
// read them in.
var firstPackages = []string{"graph", "config", "target", "engine", "fleet", "resource", "provider"}

// goPackages are the SDK's packages: those of firstPackages, and the others by
// name.
type goPackages struct{ First, Others []*goPackage }

// goPackage is the documentation of a package. Each doc in it is MDX.
type goPackage struct {
	Name, ImportPath, Summary, Doc string
	Consts, Vars, Funcs, Types     []*goItem

	parser *comment.Parser
	// anchors has the anchor of each name on the package's page. A field or a
	// method is Type.Name.
	anchors map[string]string
}

// goItem is a function, a method, a type, or a constant or a variable, or a
// group of these.
type goItem struct {
	// Names are what it declares. A method is Type.Method.
	Names []string
	// Decl is its declaration, without comments.
	Decl, Doc string
	// Members are those parts of the declaration that have a doc of their own.
	Members []*goMember
	// Consts and Methods are those of a type.
	Consts, Methods []*goItem
}

// goMember is a field of a struct, a method of an interface, or a constant or
// a variable of a group.
type goMember struct {
	// Names are Type.Name, but for one of a group.
	Names []string
	// Type is a field's type, or a constant's value.
	Type, Doc string
}

func readGoPackages() (*goPackages, error) {
	entries, err := os.ReadDir(packagesDir)
	if err != nil {
		return nil, err
	}
	out := &goPackages{First: make([]*goPackage, len(firstPackages))}
	byName := map[string]*goPackage{}
	for _, e := range entries {
		p, err := readGoPackage(e.Name())
		if err != nil {
			return nil, fmt.Errorf("package %s: %w", e.Name(), err)
		}
		byName[p.Name] = p
		if i := slices.Index(firstPackages, p.Name); i >= 0 {
			out.First[i] = p
		} else {
			out.Others = append(out.Others, p)
		}
	}
	if i := slices.Index(out.First, nil); i >= 0 {
		return nil, fmt.Errorf("%s has no package %s", packagesDir, firstPackages[i])
	}
	for _, p := range byName {
		goFormatter{p, byName}.formatDocs()
	}
	return out, nil
}

// readGoPackage reads what a package exports on Linux. Its docs are as the code
// has them.
func readGoPackage(name string) (*goPackage, error) {
	dir := filepath.Join(packagesDir, name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	linux := build.Default
	linux.GOOS, linux.GOARCH = "linux", "amd64"
	r := declReader{token.NewFileSet()}
	var files []*ast.File
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		if ok, err := linux.MatchFile(dir, e.Name()); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		f, err := parser.ParseFile(r.fset, filepath.Join(dir, e.Name()), nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	d, err := doc.NewFromFiles(r.fset, files, packagesPath+name)
	if err != nil {
		return nil, err
	}
	p := &goPackage{Name: name, ImportPath: d.ImportPath, Summary: d.Synopsis(d.Doc), Doc: d.Doc, parser: d.Parser()}
	// go/doc has a function under the type it returns. Here it is among the
	// functions, where a reader looks for config.Load.
	funcs, vars := d.Funcs, d.Vars
	for _, t := range d.Types {
		funcs, vars = append(funcs, t.Funcs...), append(vars, t.Vars...)
		item := r.typ(t)
		item.Consts = r.values(t.Consts)
		for _, m := range t.Methods {
			item.Methods = append(item.Methods, r.function(t.Name+"."+m.Name, m))
		}
		p.Types = append(p.Types, item)
	}
	slices.SortFunc(funcs, func(a, b *doc.Func) int { return strings.Compare(a.Name, b.Name) })
	for _, f := range funcs {
		p.Funcs = append(p.Funcs, r.function(f.Name, f))
	}
	p.Consts, p.Vars = r.values(d.Consts), r.values(vars)
	p.setAnchors()
	return p, nil
}

// declReader makes items of declarations.
type declReader struct{ fset *token.FileSet }

func (r declReader) function(name string, f *doc.Func) *goItem {
	f.Decl.Doc, f.Decl.Body = nil, nil
	return &goItem{Names: []string{name}, Decl: r.source(f.Decl), Doc: f.Doc}
}

func (r declReader) typ(t *doc.Type) *goItem {
	out := &goItem{Names: []string{t.Name}, Doc: t.Doc}
	switch typ := t.Decl.Specs[0].(*ast.TypeSpec).Type.(type) {
	case *ast.StructType:
		out.Members = r.members(t.Name, typ.Fields, r.source)
	case *ast.InterfaceType:
		out.Members = r.members(t.Name, typ.Methods, func(any) string { return "method" })
	}
	out.Decl = r.source(t.Decl)
	return out
}

// members takes the docs out of the fields of the type called name: their
// comments, or else the doc tags.
func (r declReader) members(name string, fields *ast.FieldList, describe func(typ any) string) []*goMember {
	var out []*goMember
	for _, f := range fields.List {
		m := &goMember{Type: describe(f.Type), Doc: takeDoc(&f.Doc, &f.Comment)}
		for _, n := range f.Names {
			m.Names = append(m.Names, name+"."+n.Name)
		}
		if len(f.Names) == 0 { // embedded
			typ := strings.TrimPrefix(r.source(f.Type), "*")
			m.Names = []string{name + "." + typ[strings.LastIndex(typ, ".")+1:]}
		}
		if f.Tag != nil {
			if tag := docTag.FindStringSubmatch(f.Tag.Value); tag != nil {
				if m.Doc == "" {
					m.Doc, _ = strconv.Unquote(tag[1])
				}
				f.Tag.Value = strings.Replace(f.Tag.Value, tag[0], "", 1)
			}
		}
		if m.Doc != "" {
			out = append(out, m)
		}
	}
	return out
}

// docTag matches the doc in the tag of a field, which is in backquotes.
var docTag = regexp.MustCompile(` ?doc:("(?:[^"\\]|\\.)*")`)

func (r declReader) values(vs []*doc.Value) []*goItem {
	var out []*goItem
	for _, v := range vs {
		item := &goItem{Names: v.Names, Doc: v.Doc}
		for _, s := range v.Decl.Specs {
			spec := s.(*ast.ValueSpec)
			m := &goMember{Doc: takeDoc(&spec.Doc, &spec.Comment)}
			for _, n := range spec.Names {
				m.Names = append(m.Names, n.Name)
			}
			for _, value := range spec.Values {
				shorten(value)
				m.Type = r.source(value)
			}
			if len(v.Decl.Specs) == 1 && item.Doc == "" {
				item.Doc = m.Doc
			} else if m.Doc != "" {
				item.Members = append(item.Members, m)
			}
		}
		item.Decl = r.source(v.Decl)
		out = append(out, item)
	}
	return out
}

// takeDoc returns the text of the comments of one declaration, and takes them
// out of it.
func takeDoc(comments ...**ast.CommentGroup) string {
	var out string
	for _, c := range comments {
		out += (*c).Text()
		*c = nil
	}
	return out
}

// leftOut is in the place of what a declaration on a page leaves out.
const leftOut = "leftOut"

// shorten leaves of a call with several arguments the first, as go doc does.
// The others of resource.Define are a type's description, which the reference
// of resource types has, and its implementation.
func shorten(value ast.Expr) {
	if call, ok := value.(*ast.CallExpr); ok && len(call.Args) > 1 {
		end := call.Args[0].End()
		call.Args = []ast.Expr{call.Args[0], &ast.Ident{NamePos: end, Name: leftOut}}
		call.Rparen = end
	}
}

// source prints a declaration or a type. The empty lines that the comments
// leave go too.
func (r declReader) source(node any) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, r.fset, node); err != nil {
		panic(err) // it was parsed
	}
	src := emptyLines.ReplaceAll(buf.Bytes(), []byte("\n"))
	if aligned, err := format.Source(src); err == nil { // not for a type alone
		src = aligned
	}
	return strings.ReplaceAll(string(src), leftOut, "...")
}

var emptyLines = regexp.MustCompile(`\n\s*\n`)

// goSidebarItems returns the pages of the packages as Starlight sidebar items.
func goSidebarItems(ps *goPackages) ([]byte, error) {
	var out []string
	for _, p := range slices.Concat(ps.First, ps.Others) {
		out = append(out, goDir+"/"+p.Name)
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	return append(raw, '\n'), err
}
