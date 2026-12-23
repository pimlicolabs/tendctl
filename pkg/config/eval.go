package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// frame holds what the nodes of a scope evaluate to.
type frame struct {
	// values are those of variables and locals.
	values map[node]cty.Value
	blocks map[*block]*instances
}

// evaluate evaluates every node, each after those it needs. It stops at an
// error in a local, which every use of it would repeat.
func (l *loader) evaluate() {
	l.host = cty.UnknownVal(hostType)
	if l.Facts != nil {
		var err error
		if l.host, err = hostValue(*l.Facts); err != nil {
			l.fail(errDiag(err.Error(), nil))
			return
		}
	}
	l.root.frame = &frame{values: map[node]cty.Value{}, blocks: map[*block]*instances{}}
	for _, b := range l.root.resources {
		l.fail(b.evalLifecycle()...)
	}
	for _, n := range l.order {
		diags := n.eval(l, l.root.frame)
		l.fail(diags...)
		if _, ok := n.(*block); !ok && diags.HasErrors() {
			return
		}
	}
}

func (o *local) eval(l *loader, f *frame) hcl.Diagnostics {
	v, diags := o.expr.Value(f.context(l, &o.decl))
	f.values[o] = v
	return diags
}

// context returns what the expressions of d see: what they use, since nothing
// else is sure to have its value yet, but for what is disabled.
func (f *frame) context(l *loader, d *decl) *hcl.EvalContext {
	names := map[string]map[string]cty.Value{"var": {}, "local": {}}
	for _, u := range d.uses {
		root, name, _ := strings.Cut(u.to.declaration().name, ".")
		v := f.values[u.to]
		if b, ok := u.to.(*block); ok {
			if !f.blocks[b].enabled() {
				continue
			}
			v = f.blocks[b].value
		}
		if names[root] == nil {
			names[root] = map[string]cty.Value{}
		}
		names[root][name] = v
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{"host": l.host}, Functions: d.functions}
	for root, vals := range names {
		ctx.Variables[root] = cty.ObjectVal(vals)
	}
	return ctx
}

// trace returns what an expression that uses these comes after, and what is
// disabled among them.
func (f *frame) trace(uses []use) (after, disabled []string) {
	for _, u := range uses {
		b, ok := u.to.(*block)
		if !ok {
			continue
		}
		list := &after
		if !f.blocks[b].enabled() {
			list = &disabled
		}
		if !slices.Contains(*list, b.name) {
			*list = append(*list, b.name)
		}
	}
	return after, disabled
}

// item is what a declaration makes for one key of its for_each, or all it
// makes without one.
type item struct {
	step graph.Step
	ctx  *hcl.EvalContext
}

// items evaluates for_each, which can be nil. With unknown, its value is not
// known, because the config is only checked: the one item stands for any.
func (l *loader) items(step graph.Step, forEach *hcl.Attribute, ctx *hcl.EvalContext) (items []item, unknown bool, diags hcl.Diagnostics) {
	if forEach == nil {
		return []item{{step, ctx}}, false, nil
	}
	v, diags := forEach.Expr.Value(ctx)
	if diags.HasErrors() {
		return nil, false, diags
	}
	each := func(key, val cty.Value) *hcl.EvalContext {
		c := ctx.NewChild()
		c.Variables = map[string]cty.Value{"each": cty.ObjectVal(map[string]cty.Value{"key": key, "value": val})}
		return c
	}
	if !v.IsWhollyKnown() {
		if !l.partial {
			return nil, false, append(diags, errDiag("for_each value is unknown", forEach.Expr.Range().Ptr()))
		}
		return []item{{step, each(cty.UnknownVal(cty.String), cty.DynamicVal)}}, true, diags
	}
	keys, vals, err := forEachItems(v)
	if err != nil {
		return nil, false, append(diags, errDiag("for_each: "+err.Error(), forEach.Expr.Range().Ptr()))
	}
	for i, k := range keys {
		items = append(items, item{step.At(k), each(cty.StringVal(k), vals[i])})
	}
	return items, false, diags
}

// forEachItems lists the keys and values of a for_each value: a map or
// object, or a set or list of strings, whose elements are both key and value.
func forEachItems(v cty.Value) ([]string, []cty.Value, error) {
	if v.IsNull() {
		return nil, nil, fmt.Errorf("must not be null")
	}
	ty := v.Type()
	var keys []string
	var vals []cty.Value
	switch {
	case ty.IsMapType() || ty.IsObjectType():
		for it := v.ElementIterator(); it.Next(); {
			k, val := it.Element()
			keys, vals = append(keys, k.AsString()), append(vals, val)
		}
	case ty.IsSetType() || ty.IsListType() || ty.IsTupleType():
		seen := map[string]bool{}
		for it := v.ElementIterator(); it.Next(); {
			_, val := it.Element()
			sv, err := convert.Convert(val, cty.String)
			if err != nil || sv.IsNull() {
				return nil, nil, fmt.Errorf("a list or set must hold strings; use a map for other values")
			}
			k := sv.AsString()
			if seen[k] {
				return nil, nil, fmt.Errorf("%q appears twice", k)
			}
			seen[k] = true
			keys, vals = append(keys, k), append(vals, sv)
		}
	default:
		return nil, nil, fmt.Errorf("must be a map, or a set or list of strings, not %s", ty.FriendlyName())
	}
	return keys, vals, nil
}

// evalWhen evaluates `when`, which can be nil. One that is not known, because
// the config is only checked, counts as true.
func evalWhen(when *hcl.Attribute, ctx *hcl.EvalContext) (bool, hcl.Diagnostics) {
	if when == nil {
		return true, nil
	}
	v, diags := when.Expr.Value(ctx)
	if diags.HasErrors() {
		return false, diags
	}
	v, err := convert.Convert(v, cty.Bool)
	if err != nil || v.IsNull() {
		return false, append(diags, errDiag("when must be true or false", when.Expr.Range().Ptr()))
	}
	return !v.IsKnown() || v.True(), diags
}
