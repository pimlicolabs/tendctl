package config

import (
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// reference is a variable that an expression reads, and what follows it.
type reference struct {
	// Traversal is the variable and the literal steps after it.
	hcl.Traversal
	// steps are all that follow the variable, computed ones included.
	steps []step
	rng   hcl.Range
	// splat is the first [*] after the variable.
	splat *hclsyntax.SplatExpr
}

// step is one step after a variable: .name, ["name"], [expression] or [*].
type step struct {
	// name is the name that it reads, or "" when only evaluation can tell.
	name string
	// index is what is between the brackets, or nil. It is unknown when it uses
	// a variable of a for expression that it is in.
	index hcl.Expression
	splat bool
}

// references returns the variables that expr reads, in the order written.
func references(expr hcl.Expression) []*reference {
	w := &referenceWalker{at: map[hclsyntax.Node]*reference{}}
	hclsyntax.Walk(expr.(hclsyntax.Node), w) // it returns what w does: nothing
	return w.found
}

// referenceWalker finds references from the inside out: what follows a
// variable is around it in the syntax tree.
type referenceWalker struct {
	found []*reference
	// at holds the expressions that are a variable and what follows it, or
	// that in a splat are the element and what follows it.
	at map[hclsyntax.Node]*reference
	// names are the variables of the for expressions that the walk is in.
	names []map[string]struct{}
	// A computed index in an ephemeral input cannot be read to pick a
	// dependency at plan time. As for a loop variable, count all copies.
	ephemeral bool
}

func (w *referenceWalker) Enter(n hclsyntax.Node) hcl.Diagnostics {
	if call, ok := n.(*hclsyntax.FunctionCallExpr); ok && call.Name == "ephemeral" {
		w.ephemeral = true
	}
	if s, ok := n.(hclsyntax.ChildScope); ok {
		w.names = append(w.names, s.LocalNames)
	}
	return nil
}

func (w *referenceWalker) Exit(n hclsyntax.Node) hcl.Diagnostics {
	// The calls of a module share its syntax tree, and an earlier one has put
	// allCopies there.
	if all, ok := n.(allCopies); ok {
		n = all.Expression
	}
	switch n := n.(type) {
	case *hclsyntax.FunctionCallExpr:
		if n.Name == "ephemeral" {
			w.ephemeral = false
		}
	case hclsyntax.ChildScope:
		w.names = w.names[:len(w.names)-1]
	case *hclsyntax.ScopeTraversalExpr:
		if w.isLocal(n.Traversal) {
			return nil
		}
		ref := &reference{Traversal: n.Traversal, steps: literalSteps(n.Traversal[1:]), rng: n.SrcRange}
		w.found = append(w.found, ref)
		w.at[n] = ref
	case *hclsyntax.AnonSymbolExpr:
		w.at[n] = &reference{}
	case *hclsyntax.ParenthesesExpr:
		w.extend(n, n.Expression)
	case *hclsyntax.RelativeTraversalExpr:
		w.extend(n, n.Source, literalSteps(n.Traversal)...)
	case *hclsyntax.IndexExpr:
		key := hcl.Expression(n.Key)
		if w.ephemeral || slices.ContainsFunc(key.Variables(), w.isLocal) {
			// Outside the for expression the name can mean something else.
			key = hcl.StaticExpr(cty.DynamicVal, key.Range())
		}
		w.extend(n, n.Collection, step{index: key})
	case *hclsyntax.SplatExpr:
		source := n.Source
		if all, ok := source.(allCopies); ok {
			source = all.Expression
		}
		if ref := w.at[source]; ref != nil && ref.splat == nil {
			ref.splat = n
		}
		w.extend(n, source, append([]step{{splat: true}}, w.at[n.Item].steps...)...)
	}
	return nil
}

// isLocal reports whether a variable is one of a for expression that the walk is
// in.
func (w *referenceWalker) isLocal(tr hcl.Traversal) bool {
	return slices.ContainsFunc(w.names, func(names map[string]struct{}) bool {
		_, ok := names[tr.RootName()]
		return ok
	})
}

// extend makes n the reference that source is, if it is one, and more steps.
func (w *referenceWalker) extend(n, source hclsyntax.Node, more ...step) {
	if ref := w.at[source]; ref != nil {
		ref.steps, ref.rng = append(ref.steps, more...), n.Range()
		w.at[n] = ref
	}
}

func literalSteps(tr hcl.Traversal) []step {
	var out []step
	for _, t := range tr {
		s := step{name: stepName(t)}
		if i, ok := t.(hcl.TraverseIndex); ok {
			s.index = hcl.StaticExpr(i.Key, i.SrcRange)
		}
		out = append(out, s)
	}
	return out
}

// stepName is the name that a step reads, written .name or ["name"], or "".
func stepName(step hcl.Traverser) string {
	switch s := step.(type) {
	case hcl.TraverseAttr:
		return s.Name
	case hcl.TraverseIndex:
		if s.Key.Type() == cty.String && !s.Key.IsNull() {
			return s.Key.AsString()
		}
	}
	return ""
}

// allCopies is what a splat over a call with for_each goes through, such as
// module.site in module.site[*].url: the copies, in the order of their keys.
// HCL takes an object, which their value is, for a single element.
type allCopies struct{ hclsyntax.Expression }

func (e allCopies) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := e.Expression.Value(ctx)
	if diags.HasErrors() || !v.IsKnown() || !v.Type().IsObjectType() {
		return v, diags
	}
	var copies []cty.Value
	for it := v.ElementIterator(); it.Next(); {
		_, c := it.Element()
		copies = append(copies, c)
	}
	return cty.TupleVal(copies), diags
}
