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

// frame holds what the nodes of a scope evaluate to: for the config that is
// run, or for one copy of a call.
type frame struct {
	// module is the address of the copy, or empty for the config that is run.
	// parent is the frame that the call is in, each what the call's each
	// means for this copy, eachFrom what its for_each comes from, and after
	// what its when and for_each come from.
	module          string
	parent          *frame
	each            cty.Value
	eachFrom, after []origin
	// unknown is set when it stands for copies that are not known, because
	// the config is only checked.
	unknown bool
	// unsure is set when it can be that there is no such copy, because the
	// call's when is not known.
	unsure bool

	values map[node]value // of variables, locals and outputs
	blocks map[*block]*instances
	calls  map[*moduleCall]*copies[*frame]
	// contexts are what expressions see, by the node that they are in.
	contexts map[*decl]*hcl.EvalContext
	// used is set when there is a resource in it.
	used bool
	// inherited is what everything in it comes after, once graph needs it.
	inherited *[]string
}

func newFrame() *frame {
	return &frame{
		values: map[node]value{}, blocks: map[*block]*instances{}, calls: map[*moduleCall]*copies[*frame]{},
		contexts: map[*decl]*hcl.EvalContext{},
	}
}

// value is what a node evaluates to.
type value struct {
	cty.Value
	// from is what the value comes from.
	from []origin
	// disabled names the resources and modules that the value needs though
	// they are disabled. It then has none, and only what is disabled too can
	// use it.
	disabled []string
}

// origin is something that a resource comes after because it uses a value: a
// resource block, or an output for what is in its depends_on.
type origin struct {
	frame *frame
	node  node
}

// copies are what for_each makes of a declaration in a frame: resources of a
// block, or frames of a call. A declaration without for_each makes one, with
// an empty key.
type copies[T comparable] struct {
	// forEach is set for a declaration with for_each, and unknown when its
	// value is not known, because the config is only checked.
	forEach, unknown bool
	// all are those that are enabled, in order. byKey also has the ones whose
	// when is false, as the zero T.
	all   []T
	byKey map[string]T
}

func newCopies[T comparable](forEach *hcl.Attribute) copies[T] {
	return copies[T]{forEach: forEach != nil, byKey: map[string]T{}}
}

func (c *copies[T]) add(key string, one T) {
	c.all = append(c.all, one)
	c.byKey[key] = one
}

func (c *copies[T]) disable(key string) {
	var none T
	c.byKey[key] = none
}

// disabled reports whether there is one with the key, whose when is false.
func (c *copies[T]) disabled(key string) bool {
	var none T
	one, ok := c.byKey[key]
	return ok && one == none
}

// pick returns what step stands for: the one with its key, or without a key all
// that are enabled. It reports false when there is none with the key.
func (c *copies[T]) pick(step graph.Step) ([]T, bool) {
	if !step.Keyed {
		return c.all, true
	}
	one, ok := c.byKey[step.Key]
	switch {
	case !c.forEach || !ok:
		return nil, false
	case c.disabled(step.Key):
		return nil, true
	}
	return []T{one}, true
}

// evaluate evaluates every node, each after those it needs, in every frame of
// its scope. After an error in something else than a resource, only the
// variables that are not affected are evaluated: the other errors would
// mostly repeat it.
func (l *loader) evaluate() {
	l.host = cty.UnknownVal(hostType)
	if l.Facts != nil {
		var err error
		if l.host, err = hostValue(*l.Facts); err != nil {
			l.fail(errDiag(err.Error(), nil))
			return
		}
	}
	l.root.frames = []*frame{newFrame()}
	for _, s := range l.scopes {
		for _, n := range s.declared {
			if b, ok := n.(*block); ok {
				l.fail(b.evalLifecycle()...)
			}
		}
	}
	failed := map[node]bool{}
	for _, n := range l.order {
		d := n.declaration()
		if _, ok := n.(*variable); len(failed) > 0 && (!ok || slices.ContainsFunc(d.needs, func(n node) bool { return failed[n] })) {
			failed[n] = true
			continue
		}
		for _, f := range d.scope.frames {
			diags := n.eval(l, f)
			l.fail(diags...)
			if _, ok := n.(*block); !ok && diags.HasErrors() {
				failed[n] = true
			}
		}
	}
}

func (o *local) eval(l *loader, f *frame) (diags hcl.Diagnostics) {
	f.values[o], diags = l.value(f, &o.decl, o.expr, cty.NilVal)
	return diags
}

func (o *output) eval(l *loader, f *frame) hcl.Diagnostics {
	v, diags := l.value(f, &o.decl, o.value, cty.NilVal)
	if len(o.lists.dependsOn) > 0 {
		v.from = append(slices.Clone(v.from), origin{f, o})
	}
	f.values[o] = v
	return diags
}

// eval makes the frames of the module, one for each copy.
func (c *moduleCall) eval(l *loader, f *frame) hcl.Diagnostics {
	made := newCopies[*frame](c.forEach())
	f.calls[c] = &made
	items, unknown, diags := l.items(f, &c.decl, c.step(), c.forEach())
	made.unknown = unknown
	var eachFrom []origin
	if a := c.forEach(); a != nil {
		eachFrom = f.trace(l, &c.decl, a.Expr, cty.NilVal).from
	}
	for _, it := range items {
		on, sure, d := l.when(f, &c.decl, c.meta["when"], it.each)
		diags = append(diags, d...)
		if !on {
			made.disable(it.step.Key)
			continue
		}
		in := newFrame()
		in.module, in.parent, in.each = join(f.module, it.step.String()), f, it.each
		in.eachFrom = eachFrom
		in.unknown, in.unsure = unknown, unknown || !sure
		in.after = f.trace(l, &c.decl, nil, it.each).from
		made.add(it.step.Key, in)
		c.body.frames = append(c.body.frames, in)
	}
	return diags
}

// use marks that there is a resource in f, and so in the modules around it.
// What is in a copy that stands for unknown ones is not in the graph.
func (f *frame) use() {
	for ; f != nil; f = f.parent {
		f.used = true
		if f.unknown {
			return
		}
	}
}

// value evaluates expr, which is in d, for a node that passes its value on.
// each is the value of each there, or the zero value.
func (l *loader) value(f *frame, d *decl, expr hcl.Expression, each cty.Value) (value, hcl.Diagnostics) {
	t := f.trace(l, d, expr, each)
	if len(t.disabled) > 0 {
		return value{Value: cty.DynamicVal, disabled: t.disabled}, nil
	}
	v, diags := expr.Value(f.context(l, d, each))
	if diags.HasErrors() {
		if off := l.blame(f, d, expr, each); off != nil {
			return value{Value: cty.DynamicVal, disabled: off}, nil
		}
		return value{Value: cty.DynamicVal}, diags
	}
	return value{Value: v, from: t.from}, diags
}

// read evaluates expr, which is in d, for d itself: that it cannot be, because
// of something disabled, is an error.
func (l *loader) read(f *frame, d *decl, expr hcl.Expression, each cty.Value) (cty.Value, hcl.Diagnostics) {
	v, diags := expr.Value(f.context(l, d, each))
	if diags.HasErrors() {
		if off := l.blame(f, d, expr, each); off != nil {
			return cty.DynamicVal, hcl.Diagnostics{f.refersTo(d, off, expr.Range())}
		}
	}
	return v, diags
}

func (f *frame) refersTo(d *decl, disabled []string, rng hcl.Range) *hcl.Diagnostic {
	return errDiag(fmt.Sprintf("%s refers to %s, which is disabled", join(f.module, d.name), strings.Join(disabled, ", ")), &rng)
}

// blame returns what is disabled and the reason that expr is an error, which
// it is when expr would be none if that were unknown.
func (l *loader) blame(f *frame, d *decl, expr hcl.Expression, each cty.Value) []string {
	t := f.trace(l, d, expr, each)
	off := slices.Concat(t.disabled, t.missing)
	if len(off) == 0 {
		return nil
	}
	if _, diags := expr.Value(withEach(f.newContext(l, d, true), each)); diags.HasErrors() {
		return nil
	}
	return off
}

// context returns what the expressions in d see: what they use, since nothing
// else is sure to have its value yet, but for what is disabled.
func (f *frame) context(l *loader, d *decl, each cty.Value) *hcl.EvalContext {
	if f.contexts[d] == nil {
		f.contexts[d] = f.newContext(l, d, false)
	}
	return withEach(f.contexts[d], each)
}

func withEach(ctx *hcl.EvalContext, each cty.Value) *hcl.EvalContext {
	if each == cty.NilVal {
		return ctx
	}
	ctx = ctx.NewChild()
	ctx.Variables = map[string]cty.Value{"each": each}
	return ctx
}

// newContext makes a context, in which what is disabled is missing, or with
// fill unknown.
func (f *frame) newContext(l *loader, d *decl, fill bool) *hcl.EvalContext {
	names := map[string]map[string]cty.Value{"var": {}, "local": {}}
	set := func(root, name string, v cty.Value, disabled bool) {
		if disabled {
			if !fill {
				return
			}
			v = cty.DynamicVal
		}
		if names[root] == nil {
			names[root] = map[string]cty.Value{}
		}
		names[root][name] = v
	}
	outputs := map[*moduleCall][]*output{}
	for _, u := range d.uses {
		switch n := u.to.(type) {
		case *variable:
			set("var", n.label, f.values[n].Value, f.values[n].disabled != nil)
		case *local:
			set("local", n.label, f.values[n].Value, f.values[n].disabled != nil)
		case *block:
			is := f.blocks[n]
			v := is.value
			if fill && is.forEach && !is.unknown {
				v = is.withDisabled()
			}
			set(n.typ.Name, n.label, v, !is.enabled())
		case *moduleCall:
			outputs[n] = outputs[n] // also without any output
		case *output:
			outputs[u.call] = append(outputs[u.call], n)
		}
	}
	for c, read := range outputs {
		v, enabled := f.moduleValue(c, read, fill)
		set(graph.ModuleType, c.label, v, !enabled)
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{"host": l.host}, Functions: d.source.functions}
	for root, vals := range names {
		ctx.Variables[root] = cty.ObjectVal(vals)
	}
	return ctx
}

// moduleValue returns what expressions see of a call: an object with those of
// its outputs, or for one with for_each an object of the copies by key. It
// reports false for a call whose when is false.
func (f *frame) moduleValue(c *moduleCall, outputs []*output, fill bool) (cty.Value, bool) {
	made := f.calls[c]
	if made.unknown {
		return cty.DynamicVal, true
	}
	copies := map[string]cty.Value{}
	for key, in := range made.byKey {
		if in == nil {
			if fill {
				copies[key] = cty.DynamicVal
			}
			continue
		}
		vals := map[string]cty.Value{}
		for _, o := range outputs {
			if v := in.values[o]; v.disabled == nil || fill {
				vals[o.label] = v.Value
			}
		}
		copies[key] = cty.ObjectVal(vals)
	}
	if made.forEach {
		return cty.ObjectVal(copies), true
	}
	v, ok := copies[""]
	return v, ok
}

// trace is what an expression uses.
type trace struct {
	from []origin
	// disabled names what is disabled, and missing the disabled instances and
	// copies that a key names: they are missing from their block's value or
	// their call's, so evaluation finds whether that matters.
	disabled, missing []string
	seen              map[any]bool
}

// trace finds what the expressions in d, or only expr if it is not nil, use.
func (f *frame) trace(l *loader, d *decl, expr hcl.Expression, each cty.Value) *trace {
	t := &trace{seen: map[any]bool{}}
	for _, u := range d.uses {
		if expr != nil && u.in != expr {
			continue
		}
		key, keyed := u.keyIn(f, l, d, each)
		switch n := u.to.(type) {
		case *block:
			switch is := f.blocks[n]; {
			case !is.enabled():
				t.add(value{disabled: []string{join(f.module, n.name)}})
			default:
				t.add(value{from: []origin{{f, n}}})
				if keyed && is.forEach && is.disabled(key) {
					t.miss(join(f.module, n.step().At(key).String()))
				}
			}
		case *moduleCall:
			switch made := f.calls[n]; {
			case !made.forEach && made.disabled(""):
				t.add(value{disabled: []string{join(f.module, n.name)}})
			case made.forEach && keyed && made.disabled(key):
				t.miss(join(f.module, n.step().At(key).String()))
			}
		case *output:
			made := f.calls[u.call]
			if keyed && made.forEach && !made.unknown {
				if in := made.byKey[key]; in != nil {
					t.add(in.values[n])
				}
				continue
			}
			for _, in := range made.all {
				t.add(in.values[n])
			}
		default:
			t.add(f.values[n])
		}
	}
	return t
}

func (t *trace) add(v value) {
	for _, o := range v.from {
		if !t.seen[o] {
			t.seen[o] = true
			t.from = append(t.from, o)
		}
	}
	for _, name := range v.disabled {
		if !t.seen[name] {
			t.seen[name] = true
			t.disabled = append(t.disabled, name)
		}
	}
}

func (t *trace) miss(name string) {
	if !t.seen[name] {
		t.seen[name] = true
		t.missing = append(t.missing, name)
	}
}

// keyIn evaluates the key of u, which is in d. It reports false without one, or
// when it is not known here, such as one that a for expression goes through.
func (u use) keyIn(f *frame, l *loader, d *decl, each cty.Value) (string, bool) {
	if u.key == nil {
		return "", false
	}
	v, diags := u.key.Value(f.context(l, d, each))
	if diags.HasErrors() {
		return "", false
	}
	v, err := convert.Convert(v, cty.String)
	if err != nil || v.IsNull() || !v.IsKnown() {
		return "", false
	}
	return v.AsString(), true
}

// item is what a declaration makes for one key of its for_each, or all that it
// makes without one, when each is the zero value.
type item struct {
	step graph.Step
	each cty.Value
}

// items evaluates forEach, which can be nil, for d, whose part of an address is
// step. With unknown, its value is not known, because the config is only
// checked: the one item stands for any.
func (l *loader) items(f *frame, d *decl, step graph.Step, forEach *hcl.Attribute) (items []item, unknown bool, diags hcl.Diagnostics) {
	if forEach == nil {
		return []item{{step: step}}, false, nil
	}
	v, diags := l.read(f, d, forEach.Expr, cty.NilVal)
	if diags.HasErrors() {
		return nil, false, diags
	}
	each := func(key, val cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"key": key, "value": val})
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

// when evaluates the attribute of that name, which can be nil, of d. One that
// is not known, because the config is only checked, counts as true, but not as
// sure.
func (l *loader) when(f *frame, d *decl, when *hcl.Attribute, each cty.Value) (on, sure bool, diags hcl.Diagnostics) {
	if when == nil {
		return true, true, nil
	}
	v, diags := l.read(f, d, when.Expr, each)
	if diags.HasErrors() {
		return false, true, diags
	}
	v, err := convert.Convert(v, cty.Bool)
	if err != nil || v.IsNull() {
		return false, true, append(diags, errDiag("when must be true or false", when.Expr.Range().Ptr()))
	}
	return !v.IsKnown() || v.True(), v.IsKnown(), diags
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
