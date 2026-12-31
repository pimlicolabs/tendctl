package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	"github.com/zclconf/go-cty/cty/gocty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/secret"
)

// block is a resource block.
type block struct {
	decl
	typ   *resource.Type
	label string
	body  hcl.Body // the block body without meta-arguments
	meta  *hcl.BodyContent
	// lifecycle is the same for every instance.
	lifecycle graph.Lifecycle
	// lists are the resources that its meta-arguments name, and listErrs what
	// is wrong with them: an error only where the block has an instance.
	lists    lists
	listErrs hcl.Diagnostics
}

// metaSchema is what a block of the type takes beside the type's attributes:
// the meta-arguments, and the lists of its trigger actions. What the type no
// longer takes is in it too, for an error that says what to write instead. The
// type is nil for one that is not declared.
func metaSchema(t *resource.Type) *hcl.BodySchema {
	s := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "depends_on"},
			{Name: "triggered_by"},
			{Name: "triggers"},
			{Name: "when"},
			{Name: "for_each"},
		},
		Blocks: []hcl.BlockHeaderSchema{{Type: "lifecycle"}},
	}
	if t == nil {
		return s
	}
	if p := t.Plural; p != nil {
		s.Attributes = append(s.Attributes, hcl.AttributeSchema{Name: p.Name})
	}
	for _, a := range t.TriggerActions() {
		s.Attributes = append(s.Attributes, hcl.AttributeSchema{Name: a.Argument})
	}
	for name := range t.Retired() {
		s.Attributes = append(s.Attributes, hcl.AttributeSchema{Name: name})
	}
	return s
}

// readBody treats names = xs as for_each = xs and name = each.key, and
// likewise for the other plurals. Keep the original expression for linking,
// diagnostics and evaluation in each copy of a module.
func (b *block) readBody(body hcl.Body) hcl.Diagnostics {
	var diags hcl.Diagnostics
	b.meta, b.body, diags = body.PartialContent(metaSchema(b.typ))
	if b.typ == nil || b.typ.Plural == nil {
		return diags
	}
	p := b.typ.Plural
	list := b.meta.Attributes[p.Name]
	if list == nil {
		return diags
	}
	if a := b.forEach(); a != nil {
		return append(diags, errDiag(p.Name+" excludes for_each", &a.NameRange))
	}
	attrs, _ := b.body.JustAttributes()
	for _, name := range append([]string{p.Singular}, p.Excludes...) {
		if a := attrs[name]; a != nil {
			return append(diags, errDiag(p.Name+" excludes "+name, &a.NameRange))
		}
	}
	b.meta.Attributes["for_each"] = list
	delete(b.meta.Attributes, p.Name)
	return diags
}

var lifecycleSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "prevent_destroy"},
		{Name: "on_remove"},
		{Name: "ignore_changes"},
	},
}

// step is the block's part of its address.
func (b *block) step() graph.Step { return graph.Step{Type: b.typ.Name, Name: b.label} }

// expressions returns the block's expressions, but for the lists of resources,
// which are not evaluated.
func (b *block) expressions() []hcl.Expression {
	var out []hcl.Expression
	for _, name := range []string{"when", "for_each"} {
		if a, ok := b.meta.Attributes[name]; ok {
			out = append(out, a.Expr)
		}
	}
	attrs, _ := b.body.JustAttributes() // evalInstance reports what is wrong
	for _, a := range inOrder(attrs) {
		out = append(out, a.Expr)
	}
	return out
}

// instances are the resources that a block makes in a frame. With an unknown
// for_each there are none.
type instances struct {
	copies[*instance]
	// value is what expressions see: the instance's attributes, or for a
	// for_each block an object of instances by key.
	value cty.Value
	// failed has the keys of the instances with an error, and allFailed is set
	// when for_each has one.
	failed    []string
	allFailed bool
}

// instance is a resource, and what it comes after because it uses a value.
type instance struct {
	graph.Resource
	from []origin
	// unsure is set when it can be that there is no such instance, because the
	// config is only checked and when is not known.
	unsure bool
}

func (b *block) forEach() *hcl.Attribute { return b.meta.Attributes["for_each"] }

// eval evaluates the block into its instances.
func (b *block) eval(l *loader, f *frame) hcl.Diagnostics {
	is := &instances{copies: newCopies[*instance](b.forEach())}
	f.blocks[b] = is
	items, unknown, diags := l.items(f, &b.decl, b.step(), b.forEach())
	is.allFailed = diags.HasErrors()
	objs := map[string]cty.Value{}
	for _, it := range items {
		r, val, d := b.evalInstance(l, f, it)
		diags = append(diags, d...)
		switch {
		case d.HasErrors():
			is.failed = append(is.failed, it.step.Key)
		case r == nil:
			is.disable(it.step.Key)
		case !unknown:
			is.add(it.step.Key, r)
			f.use()
			objs[it.step.Key], is.value = val, val
		}
	}
	switch {
	case unknown:
		is.unknown, is.value = true, cty.DynamicVal
	case is.forEach:
		is.value = cty.ObjectVal(objs)
	}
	return diags
}

// evalLifecycle reads the lifecycle block, which depends on nothing: it is
// known for a block without instances too.
func (b *block) evalLifecycle() hcl.Diagnostics {
	var diags hcl.Diagnostics
	for _, lb := range b.meta.Blocks {
		lc, d := lb.Body.Content(lifecycleSchema)
		diags = append(diags, d...)
		if a, ok := lc.Attributes["prevent_destroy"]; ok {
			var v bool
			diags = append(diags, decodeLiteral(a, cty.Bool, &v)...)
			b.lifecycle.PreventDestroy = v
		}
		if a, ok := lc.Attributes["on_remove"]; ok {
			var v string
			diags = append(diags, decodeLiteral(a, cty.String, &v)...)
			if !graph.ValidOnRemove(v) {
				diags = append(diags, errDiag(graph.OnRemoveHelp, a.Expr.Range().Ptr()))
			}
			b.lifecycle.OnRemove = v
		}
		if a, ok := lc.Attributes["ignore_changes"]; ok {
			var v []string
			diags = append(diags, decodeLiteral(a, cty.List(cty.String), &v)...)
			b.lifecycle.IgnoreChanges = v
		}
	}
	return diags
}

// evalInstance evaluates one instance of the block. It returns nil when the
// instance's `when` is false.
func (b *block) evalInstance(l *loader, f *frame, it item) (*instance, cty.Value, hcl.Diagnostics) {
	none := cty.NilVal
	on, sure, diags := l.when(f, &b.decl, b.meta.Attributes["when"], it.each)
	if !on || diags.HasErrors() {
		return nil, none, diags
	}
	used := f.trace(l, &b.decl, nil, it.each)
	if len(used.lacks) > 0 {
		return nil, none, append(diags, f.refersTo(&b.decl, used.lacks, b.rng))
	}
	diags = append(diags, b.listErrs...)

	res := &instance{
		Resource: graph.Resource{Module: f.module, Type: b.typ.Name, Name: it.step.Instance(), Lifecycle: b.lifecycle},
		from:     used.from,
		unsure:   !sure,
	}
	fields := resource.Fields(b.typ.SpecType)
	p := b.typ.Plural
	schema := &hcl.BodySchema{}
	for _, f := range fields {
		required := f.Required && (p == nil || f.Name != p.Singular)
		schema.Attributes = append(schema.Attributes, hcl.AttributeSchema{Name: f.Name, Required: required})
	}
	content, d := b.body.Content(schema)
	diags = append(diags, d...)
	if d.HasErrors() {
		return nil, none, diags
	}
	if p != nil && content.Attributes[p.Singular] == nil {
		list := b.forEach()
		if list == nil || list.Name != p.Name {
			return nil, none, append(diags, errDiag("set either "+p.Singular+" or "+p.Name, &b.rng))
		}
		content.Attributes[p.Singular] = &hcl.Attribute{
			Name: p.Singular, Expr: hcl.StaticExpr(it.each.GetAttr("key"), list.Expr.Range()),
		}
	}
	spec := reflect.New(b.typ.SpecType)
	attrs := map[string]cty.Value{}
	known := true
	// hidden has the marks of each attribute that holds a sensitive value.
	hidden := map[string]cty.ValueMarks{}
	inputs := ephemeralInputs{}
	for _, field := range fields {
		a, ok := content.Attributes[field.Name]
		if !ok {
			attrs[field.Name] = cty.NullVal(field.Type)
			continue
		}
		v, d := l.read(f, &b.decl, a.Expr, it.each)
		diags = append(diags, d...)
		if d.HasErrors() {
			return nil, none, diags
		}
		if b.typ.Name == "exec" && v.ContainsMarked() {
			v = inputs.take(field.Name, v)
		}
		given := v
		v, err := convert.Convert(v, field.Type)
		if err != nil {
			return nil, none, append(diags, errDiag(typeError(field.Name, field.Type.FriendlyName(), given, err), a.Expr.Range().Ptr()))
		}
		attrs[field.Name] = v
		if IsSensitive(v) {
			v, hidden[field.Name] = follow(v).UnmarkDeep()
		}
		if !v.IsWhollyKnown() {
			known = false
			continue
		}
		if v.IsNull() {
			continue
		}
		if err := toField(v, spec.Elem().Field(field.Index)); err != nil {
			return nil, none, append(diags, errDiag(typeError(field.Name, field.Type.FriendlyName(), given, err), a.Expr.Range().Ptr()))
		}
	}

	if !known {
		if !l.partial {
			return nil, none, append(diags, errDiag("value is unknown", &b.rng))
		}
		// Checking without facts: the spec cannot be finished, but
		// references to it still type-check.
		return res, cty.ObjectVal(attrs), diags
	}

	if len(inputs) > 0 {
		cmd, ok := spec.Interface().(interface{ SetEphemeral([]string) })
		if !ok {
			return nil, none, append(diags, errDiag("this resource does not accept ephemeral inputs", &b.rng))
		}
		cmd.SetEphemeral(slices.Sorted(maps.Keys(inputs)))
		res.Ephemeral = inputs.resolve
	}
	if d, ok := spec.Interface().(resource.HostDefaulter); ok && l.Facts != nil {
		d.HostDefaults(l.Facts.OS.Family)
	}
	raw, err := json.Marshal(spec.Interface())
	if err != nil {
		return nil, none, append(diags, errDiag(err.Error(), &b.rng))
	}
	// Decoding normalizes the spec: defaults and checks.
	norm, err := b.typ.DecodeSensitive(raw, slices.Sorted(maps.Keys(hidden)))
	if err != nil {
		return nil, none, append(diags, errDiag(fmt.Sprintf("%s: %s", join(f.module, b.name), err), &b.rng))
	}
	if raw, err = json.Marshal(norm); err != nil {
		return nil, none, append(diags, errDiag(err.Error(), &b.rng))
	}
	res.Spec = raw
	all := cty.ValueMarks{}
	for _, marks := range hidden {
		maps.Copy(all, marks)
	}
	texts := SensitiveTexts(cty.EmptyObjectVal.WithMarks(all))
	secrets := secret.New(texts...)
	// References see the normalized spec, defaults included.
	for _, f := range fields {
		if inputs[f.Name] != nil {
			delete(attrs, f.Name) // there is no value for another resource to read
			continue
		}
		v, err := fromField(reflect.ValueOf(norm).Elem().Field(f.Index), f.Type)
		if err != nil {
			return nil, none, append(diags, errDiag(err.Error(), &b.rng))
		}
		marks := hidden[f.Name]
		if _, given := content.Attributes[f.Name]; !given && marks == nil {
			if made, err := toJSON(v); err == nil && secrets.WholeInValue(made) {
				marks = all // the type made it of the others
			}
		}
		if marks != nil {
			v = v.WithMarks(marks)
			res.Sensitive = append(res.Sensitive, f.Name)
		}
		attrs[f.Name] = v
	}
	slices.Sort(res.Sensitive)
	res.Secrets = texts
	return res, cty.ObjectVal(attrs), diags
}

// toJSON returns v, which has no marks and is known, as JSON has it, with each
// number as a json.Number.
func toJSON(v cty.Value) (any, error) {
	raw, err := ctyjson.Marshal(v, v.Type())
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	err = dec.Decode(&out)
	return out, err
}

// toField sets field, one of a spec, to v, which is of the attribute's type.
func toField(v cty.Value, field reflect.Value) error {
	if field.Kind() != reflect.Interface {
		return gocty.FromCtyValue(v, field.Addr().Interface())
	}
	out, err := toJSON(v)
	if err == nil {
		field.Set(reflect.ValueOf(out))
	}
	return err
}

// fromField returns what field has, one of a spec whose attribute has the type
// ty.
func fromField(field reflect.Value, ty cty.Type) (cty.Value, error) {
	if field.Kind() != reflect.Interface {
		return gocty.ToCtyValue(field.Interface(), ty)
	}
	raw, err := json.Marshal(field.Interface())
	if err != nil {
		return cty.NilVal, err
	}
	return stdlib.JSONDecode(cty.StringVal(string(raw)))
}

// decodeLiteral decodes a meta-argument that must not depend on anything.
func decodeLiteral(a *hcl.Attribute, ty cty.Type, out any) hcl.Diagnostics {
	v, diags := a.Expr.Value(nil)
	if diags.HasErrors() {
		return diags
	}
	v, err := convert.Convert(v, ty)
	if err != nil {
		return append(diags, errDiag(fmt.Sprintf("%s: %s", a.Name, err), a.Expr.Range().Ptr()))
	}
	if err := gocty.FromCtyValue(v, out); err != nil {
		return append(diags, errDiag(fmt.Sprintf("%s: %s", a.Name, err), a.Expr.Range().Ptr()))
	}
	return diags
}
