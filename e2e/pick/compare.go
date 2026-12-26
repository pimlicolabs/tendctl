package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"path"
	"slices"
	"strings"
)

// changes are what a change touches: declarations, by name (see name), and
// files that are not Go source.
type changes struct {
	decls []string
	files []string
}

// compare finds the declarations that differ. Comments, formatting and the
// place of a declaration in its package do not count, nor does what goos does
// not build.
func compare(files []file, goos string) (changes, error) {
	var c changes
	before, after := map[string]string{}, map[string]string{}
	for _, f := range files {
		if !strings.HasSuffix(f.path, ".go") {
			c.files = append(c.files, f.path)
			continue
		}
		if strings.HasSuffix(f.path, "_test.go") && path.Dir(f.path) != "e2e" {
			continue // a unit test
		}
		if err := declarations(before, goos, f.path, f.old); err != nil {
			return c, err
		}
		if err := declarations(after, goos, f.path, f.new); err != nil {
			return c, err
		}
	}
	for name, src := range after {
		if before[name] != src {
			c.decls = append(c.decls, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; ok {
			continue
		}
		// Whatever used a declaration that is gone changed too. Only a type's
		// method can go unnoticed, where an interface asks for it.
		typ := name[:strings.LastIndex(name, ".")]
		if strings.Contains(path.Base(typ), ".") && !strings.HasPrefix(name, "e2e.") {
			c.decls = append(c.decls, typ)
		}
	}
	slices.Sort(c.decls)
	c.decls = slices.Compact(c.decls)
	return c, nil
}

// declarations adds the package-level declarations of a source file to
// decls, each with its tokens as text. A file that goos does not build has
// none.
func declarations(decls map[string]string, goos, file string, src []byte) error {
	if src == nil {
		return nil
	}
	system := build.Default
	system.GOOS, system.GOARCH, system.CgoEnabled = goos, "amd64", false
	system.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(src)), nil }
	if ok, err := system.MatchFile(path.Dir(file), path.Base(file)); err != nil || !ok {
		return err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	add := func(name string, n ast.Node) {
		decls[path.Dir(file)+"."+name] += tokens(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil {
				name = receiver(d.Recv.List[0].Type) + "." + name
			}
			add(name, d)
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					add(s.Name.Name, s)
				case *ast.ValueSpec:
					for _, n := range s.Names {
						add(n.Name, s)
					}
				}
			}
		}
	}
	return nil
}

// receiver is the name of a method receiver's type: T for *T and T[S].
func receiver(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			panic(fmt.Sprintf("receiver type %T", e))
		}
	}
}

// tokens is Go source without its comments and layout. A semicolon or comma
// before a closing bracket is layout: it is there when the bracket is on a
// line of its own.
func tokens(src []byte) string {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", fset.Base(), len(src)), src, nil, 0)
	var words []string
	for {
		_, tok, lit := s.Scan()
		switch tok {
		case token.EOF:
			return strings.Join(words, " ") + "\n"
		case token.RBRACE, token.RPAREN, token.RBRACK:
			if last := len(words) - 1; last >= 0 && (words[last] == ";" || words[last] == ",") {
				words = words[:last]
			}
		case token.SEMICOLON:
			lit = ""
		}
		if lit == "" {
			lit = tok.String()
		}
		words = append(words, lit)
	}
}
