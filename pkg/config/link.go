package config

import (
	"fmt"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// use is a reference in an expression to a node.
type use struct {
	in hcl.Expression
	to node
	// key says which instance of a for_each block it reads, or is nil.
	key hcl.Expression
}

// link finds what every node refers to, and the order that gives.
func (l *loader) link() {
	for _, n := range l.root.nodes {
		switch n := n.(type) {
		case *local:
			l.uses(l.root, n, n.expr)
		case *block:
			for _, expr := range n.expressions() {
				l.uses(l.root, n, expr)
			}
			l.linkLists(l.root, n)
		}
	}
	l.sort()
}

// uses adds what expr, an expression of n, refers to. What it leaves out, such
// as an undeclared variable, evaluation reports.
func (l *loader) uses(s *scope, n node, expr hcl.Expression) {
	d := n.declaration()
	add := func(to node, key hcl.Expression) {
		d.uses = append(d.uses, use{in: expr, to: to, key: key})
		if !slices.Contains(d.needs, to) {
			d.needs = append(d.needs, to)
		}
	}
	_, isLocal := n.(*local)
	for _, ref := range references(expr) {
		root, name := ref.RootName(), ""
		if len(ref.Traversal) > 1 {
			name = stepName(ref.Traversal[1])
		}
		rng := ref.SourceRange()
		switch {
		case root == "var" && name == "":
			for _, other := range s.nodes {
				if v, ok := other.(*variable); ok {
					add(v, nil)
				}
			}
		case root == "var":
			if v := s.vars[name]; v != nil {
				add(v, nil)
			}
		case root == "local" && name == "":
			for _, other := range s.nodes {
				if o, ok := other.(*local); ok && other != n {
					add(o, nil)
				}
			}
		case root == "local":
			if o := s.locals[name]; o != nil {
				add(o, nil)
			} else if isLocal {
				l.fail(errDiag(fmt.Sprintf("reference to undeclared local %q", name), &rng))
			}
		case s.module.types[root] == nil:
			// host, each, or an error that evaluation reports.
		case isLocal:
			l.fail(errDiag("locals cannot refer to resources", &rng))
		default:
			if len(ref.Traversal) < 2 {
				continue
			}
			if _, ok := ref.Traversal[1].(hcl.TraverseAttr); !ok {
				continue
			}
			b := s.blocks[root+"."+name]
			switch {
			case b == nil:
				l.fail(errDiag(fmt.Sprintf("reference to undeclared resource %s.%s", root, name), &rng))
			case node(b) == n:
				l.fail(errDiag(fmt.Sprintf("%s refers to itself", d.name), &rng))
			default:
				add(b, ref.key)
			}
		}
	}
}

// sort fills l.order. Nodes that need each other are an error.
func (l *loader) sort() {
	const visiting, done = 1, 2
	mark := map[node]int{}
	var path []node
	var visit func(n node) bool
	visit = func(n node) bool {
		switch mark[n] {
		case done:
			return true
		case visiting:
			l.fail(cycle(append(path[slices.Index(path, n):], n)))
			return false
		}
		mark[n] = visiting
		path = append(path, n)
		for _, other := range n.declaration().needs {
			if !visit(other) {
				return false
			}
		}
		path = path[:len(path)-1]
		mark[n] = done
		l.order = append(l.order, n)
		return true
	}
	for _, n := range l.root.nodes {
		if !visit(n) {
			return
		}
	}
}

// cycle is the error of nodes that each need the next one.
func cycle(path []node) *hcl.Diagnostic {
	what, names := "local reference cycle", []string{}
	for _, n := range path {
		if _, ok := n.(*local); !ok {
			what = "reference cycle"
		}
		names = append(names, n.declaration().name)
	}
	return errDiag(fmt.Sprintf("%s: %v", what, names), path[0].declaration().rng.Ptr())
}

// reference is a variable that an expression reads, as hcl.Expression's
// Variables gives it, and what follows.
type reference struct {
	hcl.Traversal
	// key is the index after a name of two steps, as in file.site[each.key].
	key hcl.Expression
}

// references returns the variables that expr reads, in the order written.
func references(expr hcl.Expression) []*reference {
	w := &referenceWalker{at: map[hclsyntax.Node]*reference{}}
	if n, ok := expr.(hclsyntax.Node); ok {
		hclsyntax.Walk(n, w) // it returns what w does: nothing
	}
	return w.found
}

// referenceWalker finds references from the inside out: what follows a
// variable is around it in the syntax tree.
type referenceWalker struct {
	found []*reference
	// at is the reference that an expression is, as far as it is a variable
	// and what follows.
	at map[hclsyntax.Node]*reference
	// names are the variables of the for expressions the walk is in.
	names []map[string]struct{}
}

func (w *referenceWalker) Enter(n hclsyntax.Node) hcl.Diagnostics {
	if s, ok := n.(hclsyntax.ChildScope); ok {
		w.names = append(w.names, s.LocalNames)
	}
	return nil
}

func (w *referenceWalker) Exit(n hclsyntax.Node) hcl.Diagnostics {
	switch n := n.(type) {
	case hclsyntax.ChildScope:
		w.names = w.names[:len(w.names)-1]
	case *hclsyntax.ScopeTraversalExpr:
		for _, names := range w.names {
			if _, ok := names[n.Traversal.RootName()]; ok {
				return nil
			}
		}
		ref := &reference{Traversal: n.Traversal}
		if len(n.Traversal) > 2 {
			if i, ok := n.Traversal[2].(hcl.TraverseIndex); ok {
				ref.key = hcl.StaticExpr(i.Key, i.SrcRange)
			}
		}
		w.found = append(w.found, ref)
		w.at[n] = ref
	case *hclsyntax.ParenthesesExpr:
		if ref := w.at[n.Expression]; ref != nil {
			w.at[n] = ref
		}
	case *hclsyntax.IndexExpr:
		if ref := w.at[n.Collection]; ref != nil && len(ref.Traversal) == 2 && ref.key == nil {
			ref.key = n.Key
			w.at[n] = ref
		}
	}
	return nil
}

// stepName is the attribute that a step reads, written .name or ["name"], or
// "".
func stepName(step hcl.Traverser) string {
	switch s := step.(type) {
	case hcl.TraverseAttr:
		return s.Name
	case hcl.TraverseIndex:
		if key, err := convert.Convert(s.Key, cty.String); err == nil && !key.IsNull() {
			return key.AsString()
		}
	}
	return ""
}
