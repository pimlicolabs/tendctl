package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// variable is a variable block. In a module it is evaluated in the scope of
// the call that sets it, and its uses are the call's.
type variable struct {
	decl
	label string
	// typ is its type, or the zero type without one, which takes any value.
	typ cty.Type
	// byDefault is its default, or nil without one, defaultRange where that is
	// written and defaultErrs what is wrong with it.
	byDefault    *cty.Value
	defaultRange hcl.Range
	defaultErrs  hcl.Diagnostics
	// given is its value in the config that is run, and givenRange where that
	// is written, if it is in a file.
	given      cty.Value
	givenRange hcl.Range
	// readsEach is set when the call sets it from each.
	readsEach bool
}

// input is the attribute of the call that sets v, or nil.
func (v *variable) input() *hcl.Attribute {
	if v.scope.call == nil {
		return nil
	}
	return v.scope.call.inputs[v.label]
}

var variableSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "default"},
		{Name: "description"},
		{Name: "type"},
	},
}

func (l *loader) declareVariable(name string, d decl, def *hcl.Block) *variable {
	d.name = "var." + name
	v := &variable{decl: d, label: name}
	body, diags := def.Body.Content(variableSchema)
	l.fail(diags...)
	if a, ok := body.Attributes["type"]; ok {
		typ, diags := typeexpr.TypeConstraint(a.Expr)
		l.fail(diags...)
		if diags.HasErrors() {
			typ = cty.DynamicPseudoType
		}
		v.typ = typ
	}
	if a, ok := body.Attributes["default"]; ok {
		val, diags := a.Expr.Value(nil)
		if !diags.HasErrors() {
			val, diags = v.convert(val, a.Expr.Range())
		}
		v.byDefault, v.defaultRange, v.defaultErrs = &val, a.Expr.Range(), diags
		if v.typed() {
			l.fail(diags...) // also when the default is not used
		}
	}
	return v
}

func (v *variable) typed() bool { return v.typ != cty.NilType }

// convert converts a value written at rng to the variable's type.
func (v *variable) convert(val cty.Value, rng hcl.Range) (cty.Value, hcl.Diagnostics) {
	if !v.typed() {
		return val, nil
	}
	out, err := convert.Convert(val, v.typ)
	if err != nil {
		return cty.DynamicVal, hcl.Diagnostics{errDiag(v.mismatch(err), &rng)}
	}
	return out, nil
}

func (v *variable) mismatch(err error) string {
	return fmt.Sprintf("variable %q must be %s: %s%s", v.label, typeexpr.TypeString(v.typ), where(err), err)
}

// where says which part of a value err is about, such as "[1].port: ", or
// nothing when it is about all of it.
func where(err error) string {
	var in cty.PathError
	if !errors.As(err, &in) || len(in.Path) == 0 {
		return ""
	}
	var tr hcl.Traversal
	for _, step := range in.Path {
		switch step := step.(type) {
		case cty.GetAttrStep:
			tr = append(tr, hcl.TraverseAttr{Name: step.Name})
		case cty.IndexStep:
			tr = append(tr, hcl.TraverseIndex{Key: step.Key})
		}
	}
	return string(hclwrite.TokensForTraversal(tr).Bytes()) + ": "
}

// unknown is the value of a variable that has none, because the config is
// only checked.
func (v *variable) unknown() cty.Value {
	if !v.typed() {
		return cty.UnknownVal(cty.String)
	}
	return cty.UnknownVal(v.typ)
}

// fromText returns the value that text stands for, from the command line or
// the environment. Text says nothing about its type, so it is text without
// one, and for a list, a map or an object it is JSON.
func (v *variable) fromText(text string) (cty.Value, error) {
	val := cty.StringVal(text)
	switch {
	case !v.typed() || v.typ == cty.DynamicPseudoType:
		return val, nil
	case v.typ == cty.Number:
		if as, ok := readsAs(text); !ok {
			return cty.NilVal, errors.New(v.mismatch(fmt.Errorf("%s reads as %s: write that, or give the variable the type string", text, as)))
		}
	case !v.typ.IsPrimitiveType():
		var err error
		if val, err = fromJSON([]byte(text)); err != nil {
			return cty.NilVal, errors.New(v.mismatch(fmt.Errorf("the value given is read as JSON: %w", err)))
		}
	}
	out, err := convert.Convert(val, v.typ)
	if err != nil {
		return cty.NilVal, errors.New(v.mismatch(err))
	}
	return out, nil
}

func fromJSON(raw []byte) (cty.Value, error) {
	typ, err := ctyjson.ImpliedType(raw)
	if err != nil {
		return cty.NilVal, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return ctyjson.Unmarshal(raw, typ)
		}
		if err != nil {
			return cty.NilVal, err
		}
		if n, ok := tok.(json.Number); ok {
			if as, ok := readsAs(n.String()); !ok {
				return cty.NilVal, errors.New(numberText(n.String(), as))
			}
		}
	}
}

// giveVariables gives the config's variables their values: from the command
// line, the environment or their defaults, in this order. With a fleet file
// they come from that or their defaults. Those of a module get theirs from its
// call.
func (l *loader) giveVariables() {
	for _, s := range l.scopes {
		if s.call != nil {
			l.checkInputs(s.call)
		}
	}
	if l.Fleet != nil {
		for _, d := range l.giveFleetValues() {
			d.Summary = l.Fleet.Host + ": " + d.Summary
			l.fail(d)
		}
		return
	}
	for _, name := range slices.Sorted(maps.Keys(l.Vars)) {
		if text, rng := l.undeclared(name, "--var is"); text != "" {
			l.fail(errDiag(text, rng))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.root.vars)) {
		v := l.root.vars[name]
		text, ok := l.Vars[name]
		if !ok {
			text, ok = l.EnvVars[name]
		}
		switch {
		case ok:
			var err error
			if v.given, err = v.fromText(text); err != nil {
				l.fail(errDiag(err.Error(), &v.rng))
			}
		case v.byDefault != nil:
			l.giveDefault(v)
		case l.partial:
			v.given = v.unknown()
		default:
			l.fail(errDiag(fmt.Sprintf("variable %q has no default and no value was given (--var %s=... or TEND_VAR_%s)", name, name, name), &v.rng))
		}
	}
}

// undeclared says what is wrong with a value for name, if the config that is run
// does not declare it, and which call sets it, if a module does. by is what
// gives the value.
func (l *loader) undeclared(name, by string) (string, *hcl.Range) {
	// The root is the first scope.
	i := slices.IndexFunc(l.scopes, func(s *scope) bool { return s.vars[name] != nil })
	switch {
	case i < 0:
		return fmt.Sprintf("a value was given for variable %q, which no config declares", name), nil
	case i > 0:
		c := l.scopes[i].call
		return fmt.Sprintf("a value was given for variable %q of %s: set it in the call, since %s for the variables of the config that is run", name, c.path(), by), &c.rng
	}
	return "", nil
}

// giveFleetValues gives the variables what the fleet file says, and returns
// what is wrong with that. The file says every value, so that one is missing is
// an error also when the config is only checked.
func (l *loader) giveFleetValues() (diags hcl.Diagnostics) {
	for _, name := range slices.Sorted(maps.Keys(l.Fleet.Values)) {
		in := l.Fleet.Values[name]
		text, _ := l.undeclared(name, "vars are")
		if text != "" && in.EnvName {
			text = "a value was given for a variable that no config declares. Its name is not shown, since it can be from the environment"
		}
		if text != "" {
			diags = append(diags, errDiag(text, &in.Range))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.root.vars)) {
		v := l.root.vars[name]
		in, ok := l.Fleet.Values[name]
		switch {
		case ok:
			var errs hcl.Diagnostics
			v.given, errs = v.convert(in.Value, in.Range)
			v.givenRange = in.Range
			if errs.HasErrors() && in.Env { // which can name a key of the value
				errs = hcl.Diagnostics{errDiag(v.mismatch(errors.New("its value was read from the environment, and is not shown")), &in.Range)}
			}
			diags = append(diags, errs...)
		case v.byDefault != nil:
			l.giveDefault(v)
		default:
			diags = append(diags, errDiag(fmt.Sprintf("variable %q has no default, and the fleet file gives it no value: set it in vars of the host or of one of its groups", name), &v.rng))
		}
	}
	return diags
}

func (l *loader) giveDefault(v *variable) {
	l.fail(v.defaultErrs...)
	v.given, v.givenRange = *v.byDefault, v.defaultRange
}

// listVariables fills l.variables, once each has its value.
func (l *loader) listVariables() {
	l.variables = make([]Variable, 0, len(l.root.vars))
	for _, name := range slices.Sorted(maps.Keys(l.root.vars)) {
		v := l.root.vars[name]
		l.variables = append(l.variables, Variable{Name: name, Value: v.given, Range: v.givenRange})
	}
}

func (v *variable) eval(l *loader, f *frame) hcl.Diagnostics {
	switch a := v.input(); {
	case a != nil:
		// What the call says is evaluated where the call is.
		val, diags := l.value(f.parent, &v.decl, a.Expr, f.each)
		if v.readsEach {
			val.from = slices.Concat(val.from, f.eachFrom)
		}
		if !diags.HasErrors() {
			val.Value, diags = v.convert(val.Value, a.Expr.Range())
		}
		f.values[v] = val
		return diags
	case v.scope.call != nil:
		f.values[v] = value{Value: *v.byDefault}
		return v.defaultErrs
	}
	f.values[v] = value{Value: v.given}
	return nil
}

// NumberTexts refuses the number literals in f written otherwise than the
// number reads, such as 3.10, 0644 or 1.0. HCL keeps only the number, so
// wherever it becomes text, a version or a mode is another one: as a string
// attribute, through a local, a variable's default, for_each or a template
// alike. f is in HCL's native syntax.
func NumberTexts(f *hcl.File) hcl.Diagnostics {
	return hclsyntax.VisitAll(f.Body.(*hclsyntax.Body), func(n hclsyntax.Node) hcl.Diagnostics {
		lit, ok := n.(*hclsyntax.LiteralValueExpr)
		if !ok || !lit.Val.Type().Equals(cty.Number) || lit.Val.IsNull() {
			return nil
		}
		text := string(lit.SrcRange.SliceBytes(f.Bytes))
		if as, ok := readsAs(text); !ok {
			return hcl.Diagnostics{errDiag(numberText(text, as), lit.SrcRange.Ptr())}
		}
		return nil
	})
}

// readsAs returns the text of the number that text stands for, and whether it
// is the same: 3.10 reads as 3.1. Text that is not a number is.
func readsAs(text string) (string, bool) {
	n, err := convert.Convert(cty.StringVal(text), cty.Number)
	if err != nil {
		return text, true
	}
	as, err := convert.Convert(n, cty.String)
	if err != nil {
		return text, true
	}
	return as.AsString(), as.AsString() == text
}

func numberText(text, as string) string {
	return fmt.Sprintf("%s is a number, which reads as %s: write %q, in quotes, for text, or %s for the number", text, as, text, as)
}
