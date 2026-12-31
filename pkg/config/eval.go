package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/ctymarks"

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
	// contexts are what expressions see. filled has what fill returned.
	contexts map[hcl.Expression]*hcl.EvalContext
	filled   map[node]cty.Value
	// used is set when there is a resource in it.
	used bool
	// inherited is what everything in it comes after, once graph needs it.
	inherited *[]string
}

func newFrame() *frame {
	return &frame{
		values: map[node]value{}, blocks: map[*block]*instances{}, calls: map[*moduleCall]*copies[*frame]{},
		contexts: map[hcl.Expression]*hcl.EvalContext{}, filled: map[node]cty.Value{},
	}
}

// value is what a node evaluates to.
type value struct {
	cty.Value
	// from is what the value comes from.
	from []origin
	// lacks is what the value needs and cannot have. There is no value then,
	// and only what is disabled can use it.
	lacks []lack
}

// lack is a resource or a module that has no value: it is disabled, or failed,
// which is reported where it is. In the value of an expression it is also the
// mark of what stands in for it (standIn).
type lack struct {
	name   string
	failed bool
}

// standIn returns an unknown value that shows, in what is made of it, what is
// lacking.
func standIn(lacks ...lack) cty.Value {
	marks := cty.ValueMarks{}
	for _, k := range lacks {
		marks[k] = struct{}{}
	}
	return cty.DynamicVal.WithMarks(marks)
}

// lacking returns v without the marks of stand-ins, and what it lacks: what
// stands in for that is unknown, and so is what is made of it. A mark on
// something known is not about it: a conditional gives its value the marks of
// the branch not taken too. Other marks stay: that of what is sensitive, and
// those of who calls Locals.
func lacking(v cty.Value) (cty.Value, []lack) {
	found := cty.ValueMarks{}
	for _, part := range cty.DeepValues(v) {
		if part.IsMarked() && !part.IsKnown() {
			maps.Copy(found, part.Marks())
		}
	}
	v, _ = v.WrangleMarksDeep(func(mark any, _ cty.Path) (ctymarks.WrangleAction, error) {
		if _, ok := mark.(lack); ok {
			return ctymarks.WrangleDrop, nil
		}
		return nil, nil
	})
	return v, sorted(found)
}

// sorted returns the marks that are of stand-ins by name, or nil without any.
func sorted(marks cty.ValueMarks) []lack {
	var lacks []lack
	for m := range marks {
		if k, ok := m.(lack); ok {
			lacks = append(lacks, k)
		}
	}
	slices.SortFunc(lacks, func(a, b lack) int { return strings.Compare(a.name, b.name) })
	return lacks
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
	switch {
	case l.Fleet != nil:
		l.fleet = l.Fleet.Object
	case l.partial:
		l.fleet = cty.UnknownVal(fleetType)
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
			l.failIn(f.module, diags...)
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
	if len(o.lists.dependsOn) > 0 && v.lacks == nil {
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

// optional reports whether it can be that there is no such copy as f, because
// the when of its call, or of one around that, is not known.
func (f *frame) optional() bool {
	for ; f != nil; f = f.parent {
		if f.unsure {
			return true
		}
	}
	return false
}

// value evaluates expr, which is in d, for a node that passes its value on.
// each is the value of each there, or the zero value.
func (l *loader) value(f *frame, d *decl, expr hcl.Expression, each cty.Value) (value, hcl.Diagnostics) {
	t := f.trace(l, d, expr, each)
	if len(t.lacks) > 0 {
		return value{Value: cty.DynamicVal, lacks: t.lacks}, nil
	}
	v, lacks, diags := l.try(f, d, expr, each)
	if lacks != nil || diags.HasErrors() {
		return value{Value: cty.DynamicVal, lacks: lacks}, diags
	}
	return value{Value: v, from: t.from}, diags
}

// read evaluates expr, which is in d, for d itself: that it cannot be, because
// of something it lacks, is an error.
func (l *loader) read(f *frame, d *decl, expr hcl.Expression, each cty.Value) (cty.Value, hcl.Diagnostics) {
	v, lacks, diags := l.try(f, d, expr, each)
	if lacks != nil {
		return cty.DynamicVal, hcl.Diagnostics{f.refersTo(d, lacks, expr.Range())}
	}
	return v, diags
}

// try evaluates expr, which is in d. It returns what expr lacks when that is all
// that is wrong with it.
func (l *loader) try(f *frame, d *decl, expr hcl.Expression, each cty.Value) (cty.Value, []lack, hcl.Diagnostics) {
	v, diags := Evaluate(expr, f.context(l, d, expr, each))
	if diags.HasErrors() {
		lacks, diags := l.blame(f, d, expr, each, diags)
		return cty.DynamicVal, lacks, diags
	}
	v, lacks := lacking(v)
	if lacks == nil && !l.partial && !v.IsWhollyKnown() {
		// Only a stand-in is unknown on a host, but what is made of it does not
		// always have its mark: lookup drops the marks in its object.
		lacks = f.lacksWhole(l, d, expr, each)
	}
	return v, lacks, diags
}

// lacksWhole returns what has a stand-in in the modules and copies that expr,
// which is in d, reads as a whole.
func (f *frame) lacksWhole(l *loader, d *decl, expr hcl.Expression, each cty.Value) []lack {
	found := cty.ValueMarks{}
	for _, u := range d.uses {
		if u.in != expr || !u.whole {
			continue
		}
		key, keyed := u.keyIn(f, l, d, each)
		for k, in := range f.calls[u.call].byKey {
			if in == nil || keyed && k != key {
				continue
			}
			for _, k := range in.values[u.to].lacks {
				found[k] = struct{}{}
			}
		}
	}
	return sorted(found)
}

// refersTo is the error of d, which uses what has no value.
func (f *frame) refersTo(d *decl, lacks []lack, rng hcl.Range) *hcl.Diagnostic {
	var disabled, bare []string
	for _, k := range lacks {
		if !k.failed {
			disabled = append(disabled, k.name)
			addr, _ := graph.ParseAddress(strings.TrimPrefix(k.name, f.module+"."))
			bare = append(bare, addr.Bare().String())
		}
	}
	if len(disabled) == 0 {
		return reported
	}
	diag := errDiag(fmt.Sprintf("%s refers to %s, which is disabled", join(f.module, d.name), strings.Join(disabled, ", ")), &rng)
	diag.Extra = sameMistake(d.name + " refers to " + strings.Join(slices.Compact(bare), ", "))
	return diag
}

// blame returns what expr lacks, if that is all that is wrong with it, or else
// the errors it has with stand-ins too. diags are those it has without.
func (l *loader) blame(f *frame, d *decl, expr hcl.Expression, each cty.Value, diags hcl.Diagnostics) ([]lack, hcl.Diagnostics) {
	v, others := Evaluate(expr, withEach(f.newContext(l, d, expr, true), each))
	if others.HasErrors() {
		return nil, others
	}
	_, found := v.UnmarkDeep()
	if lacks := sorted(found); lacks != nil {
		return lacks, nil
	}
	return nil, diags
}

// context returns what expr, which is in d, sees: what it uses, since nothing
// else is sure to have its value yet, but for what has none.
func (f *frame) context(l *loader, d *decl, expr hcl.Expression, each cty.Value) *hcl.EvalContext {
	if f.contexts[expr] == nil {
		f.contexts[expr] = f.newContext(l, d, expr, false)
	}
	return withEach(f.contexts[expr], each)
}

func withEach(ctx *hcl.EvalContext, each cty.Value) *hcl.EvalContext {
	if each == cty.NilVal {
		return ctx
	}
	ctx = ctx.NewChild()
	ctx.Variables = map[string]cty.Value{"each": each}
	return ctx
}

// fill returns the value of n, with a stand-in for what has none in it.
func (f *frame) fill(l *loader, n node) cty.Value {
	if v, ok := f.filled[n]; ok {
		return v
	}
	v := f.values[n]
	out := v.Value
	in, expr, each := f, hcl.Expression(nil), cty.NilVal
	switch n := n.(type) {
	case *local:
		expr = n.expr
	case *output:
		expr = n.value
	case *variable:
		if a := n.input(); a != nil {
			in, expr, each = f.parent, a.Expr, f.each
		}
	}
	if v.lacks != nil {
		out = standIn(v.lacks...)
	} else if expr != nil {
		full, diags := Evaluate(expr, withEach(in.newContext(l, n.declaration(), expr, true), each))
		if n, ok := n.(*variable); ok && !diags.HasErrors() {
			full, diags = n.convert(full, expr.Range())
		}
		if !diags.HasErrors() {
			out = full
		}
	}
	f.filled[n] = out
	return out
}

// newContext makes a context, in which what has no value is missing, or with
// fill has a stand-in.
func (f *frame) newContext(l *loader, d *decl, expr hcl.Expression, fill bool) *hcl.EvalContext {
	names := map[string]map[string]cty.Value{"var": {}, "local": {}}
	set := func(root, name string, v cty.Value) {
		if names[root] == nil {
			names[root] = map[string]cty.Value{}
		}
		names[root][name] = v
	}
	// pass is for what evaluates to a value that is passed on.
	pass := func(root, name string, n node) {
		if fill {
			set(root, name, f.fill(l, n))
		} else if v := f.values[n]; v.lacks == nil {
			set(root, name, v.Value)
		}
	}
	// made is for what makes things, v is their value.
	made := func(root, name string, lacks []lack, v func() cty.Value) {
		if lacks == nil {
			set(root, name, v())
		} else if fill {
			set(root, name, standIn(lacks...))
		}
	}
	reads := map[*moduleCall][]use{}
	for _, u := range d.uses {
		if u.in != expr {
			continue
		}
		switch n := u.to.(type) {
		case *variable:
			pass("var", n.label, n)
		case *local:
			pass("local", n.label, n)
		case *block:
			made(n.typ.Name, n.label, f.lacksBlock(n), func() cty.Value { return f.blockValue(n, fill) })
		case *moduleCall:
			reads[n] = append(reads[n], u)
		case *output:
			reads[u.call] = append(reads[u.call], u)
		}
	}
	for c, uses := range reads {
		made(graph.ModuleType, c.label, f.lacksCall(c), func() cty.Value { return f.moduleValue(l, c, uses, fill) })
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{"host": l.host}, Functions: d.source.functions}
	if l.fleet != cty.NilVal {
		ctx.Variables["fleet"] = l.fleet
	}
	for root, vals := range names {
		ctx.Variables[root] = cty.ObjectVal(vals)
	}
	return ctx
}

// lacksBlock returns b when it has no value: when is false, or it failed. One
// with for_each has a value then: the instances that there are.
func (f *frame) lacksBlock(b *block) []lack {
	if is := f.blocks[b]; is.allFailed || !is.forEach && len(is.all) == 0 {
		return []lack{{join(f.module, b.name), is.allFailed || len(is.failed) > 0}}
	}
	return nil
}

// blockValue returns what an expression sees of a block: the attributes of the
// resource, or for a block with for_each an object of the instances by key. One
// without a value is missing in it, or with fill has a stand-in.
func (f *frame) blockValue(b *block, fill bool) cty.Value {
	is := f.blocks[b]
	if !fill || !is.forEach || is.unknown {
		return is.value
	}
	objs := map[string]cty.Value{}
	stand := func(key string, failed bool) {
		objs[key] = standIn(lack{join(f.module, b.step().At(key).String()), failed})
	}
	for key, one := range is.byKey {
		if one == nil {
			stand(key, false)
		} else {
			objs[key] = is.value.GetAttr(key)
		}
	}
	for _, key := range is.failed {
		stand(key, true)
	}
	return cty.ObjectVal(objs)
}

// lacksCall returns c when its when is false. One with for_each has a value
// then: the copies that there are.
func (f *frame) lacksCall(c *moduleCall) []lack {
	if made := f.calls[c]; made.forEach || !made.disabled("") {
		return nil
	}
	return []lack{{name: join(f.module, c.name)}}
}

// moduleValue returns what an expression sees of a call, of which uses are what
// it reads: an object with those outputs, or for a call with for_each an object
// of the copies by key. A copy that is disabled is missing in it, and so is an
// output without a value. With fill they have stand-ins, and such an output
// always has one when it is read with all others: nothing asks for it by name
// then, so that it is missing would not show.
func (f *frame) moduleValue(l *loader, c *moduleCall, uses []use, fill bool) cty.Value {
	made := f.calls[c]
	if made.unknown {
		return cty.DynamicVal
	}
	copies := map[string]cty.Value{}
	for key, in := range made.byKey {
		if in == nil {
			if fill {
				copies[key] = standIn(lack{name: join(f.module, c.step().At(key).String())})
			}
			continue
		}
		vals := map[string]cty.Value{}
		for _, u := range uses {
			o, ok := u.to.(*output)
			if !ok {
				continue
			}
			if v := in.values[o]; fill || u.whole && v.lacks != nil {
				vals[o.label] = in.fill(l, o)
			} else if v.lacks == nil {
				vals[o.label] = v.Value
			}
		}
		copies[key] = cty.ObjectVal(vals)
	}
	if made.forEach {
		return cty.ObjectVal(copies)
	}
	return copies[""]
}

// trace is what an expression uses.
type trace struct {
	from  []origin
	lacks []lack
	seen  map[any]bool
}

// trace finds what the expressions in d, or only expr if it is not nil, use.
//
// It does not say that an instance or a copy that a key names is lacking, or an
// output of such a copy: they are missing from the value of the block or the
// call, so evaluation finds whether that matters. A key can be one that is not
// known here, or in a part of the expression that is not evaluated.
func (f *frame) trace(l *loader, d *decl, expr hcl.Expression, each cty.Value) *trace {
	t := &trace{seen: map[any]bool{}}
	for _, u := range d.uses {
		if expr != nil && u.in != expr {
			continue
		}
		switch n := u.to.(type) {
		case *block:
			if lacks := f.lacksBlock(n); lacks != nil {
				t.add(value{lacks: lacks})
			} else {
				t.add(value{from: []origin{{f, n}}})
			}
		case *moduleCall:
			t.add(value{lacks: f.lacksCall(n)})
			if n.forEach() != nil && u.key == nil {
				// Which copies there are comes from its for_each and when.
				t.add(value{from: f.trace(l, &n.decl, nil, cty.NilVal).from})
			}
		case *output:
			made := f.calls[u.call]
			read := made.all
			if key, ok := u.keyIn(f, l, d, each); ok && !made.unknown {
				read = nil
				if in := made.byKey[key]; in != nil {
					read = []*frame{in}
				}
			}
			for _, in := range read {
				v := in.values[n]
				if u.key != nil {
					v.lacks = nil
				}
				t.add(v)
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
	for _, k := range v.lacks {
		if !t.seen[k] {
			t.seen[k] = true
			t.lacks = append(t.lacks, k)
		}
	}
}

// keyIn evaluates the key of u, which is in d. It reports false without one, or
// when it is not known here, such as one that a for expression goes through
// (step.index).
func (u use) keyIn(f *frame, l *loader, d *decl, each cty.Value) (string, bool) {
	if u.key == nil {
		return "", false
	}
	v, diags := u.key.Value(f.context(l, d, u.in, each))
	if diags.HasErrors() {
		return "", false
	}
	return keyText(v)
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
	name := forEach.Name
	rng := forEach.Expr.Range().Ptr()
	if sensitiveKeys(v) { // also of one that is not known
		msg := "for_each: " + errSensitiveKey.Error()
		if name != "for_each" {
			msg = name + " must not be sensitive because each value is printed in an address"
		}
		return nil, false, append(diags, errDiag(msg, rng))
	}
	if name != "for_each" && !pluralValues(name, v) {
		msg := name + " must be a list or set of strings"
		if name == "ports" {
			msg += " or numbers"
		}
		return nil, false, append(diags, errDiag(msg, rng))
	}
	if !v.IsWhollyKnown() {
		if !l.partial {
			return nil, false, append(diags, errDiag(name+" value is unknown", rng))
		}
		return []item{{step, each(cty.UnknownVal(cty.String), cty.DynamicVal)}}, true, diags
	}
	keys, vals, err := ForEachItems(v)
	if err != nil {
		return nil, false, append(diags, errDiag(name+": "+err.Error(), rng))
	}
	seen := map[string]bool{}
	for i, key := range keys {
		k := key.AsString()
		if seen[k] {
			return nil, false, append(diags, errDiag(fmt.Sprintf("%s: %q appears twice", name, k), rng))
		}
		seen[k] = true
		items = append(items, item{step.At(k), each(key, vals[i])})
	}
	return items, false, diags
}

// A map would silently discard its values, and a boolean would become a
// package or group named "true" or "false". Ports also take numbers.
func pluralValues(name string, v cty.Value) bool {
	if v.IsNull() {
		return false
	}
	// Even when validate has no value for a variable, it has its type.
	valid := func(t cty.Type) bool {
		return t == cty.String || t == cty.DynamicPseudoType || name == "ports" && t == cty.Number
	}
	switch t := v.Type(); {
	case t.IsListType() || t.IsSetType():
		if !valid(t.ElementType()) {
			return false
		}
	case t.IsTupleType():
		for _, ty := range t.TupleElementTypes() {
			if !valid(ty) {
				return false
			}
		}
	default:
		return t == cty.DynamicPseudoType
	}
	if !v.IsKnown() {
		return true
	}
	v, _ = v.Unmark()
	for it := v.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if elem.IsNull() {
			return false
		}
	}
	return true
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
	v, _ = v.Unmark() // whether a resource is there shows
	return !v.IsKnown() || v.True(), v.IsKnown(), diags
}

// ForEachItems lists the keys, which are strings, and the values of a for_each
// value that is known: a map or object, or a set or list of strings, whose
// elements are both key and value. A list can have one twice. A mark on the
// whole is one on each key and value. That a key is sensitive is an error.
func ForEachItems(v cty.Value) (keys, vals []cty.Value, err error) {
	if sensitiveKeys(v) {
		return nil, nil, errSensitiveKey
	}
	v, marks := v.Unmark()
	if v.IsNull() {
		return nil, nil, fmt.Errorf("must not be null")
	}
	ty := v.Type()
	switch {
	case ty.IsMapType() || ty.IsObjectType():
		for it := v.ElementIterator(); it.Next(); {
			k, val := it.Element()
			keys, vals = append(keys, k.WithMarks(marks)), append(vals, val.WithMarks(marks))
		}
	case ty.IsSetType() || ty.IsListType() || ty.IsTupleType():
		for it := v.ElementIterator(); it.Next(); {
			_, val := it.Element()
			sv, err := convert.Convert(val, cty.String)
			if err != nil || sv.IsNull() {
				return nil, nil, fmt.Errorf("a list or set must hold strings; use a map for other values")
			}
			sv = sv.WithMarks(marks)
			keys, vals = append(keys, sv), append(vals, sv)
		}
	default:
		return nil, nil, fmt.Errorf("must be a map, or a set or list of strings, not %s", ty.FriendlyName())
	}
	return keys, vals, nil
}
