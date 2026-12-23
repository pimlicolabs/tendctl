package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// variable is a variable block.
type variable struct {
	decl
	// byDefault is its default, or nil without one.
	byDefault *hcl.Attribute
	// fixed is its value, given or by default.
	fixed cty.Value
}

var variableSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "default"},
		{Name: "description"},
	},
}

func (l *loader) declareVariable(name string, d decl, def *hcl.Block) *variable {
	d.name = "var." + name
	body, diags := def.Body.Content(variableSchema)
	l.fail(diags...)
	return &variable{decl: d, byDefault: body.Attributes["default"]}
}

// giveVariables gives the config's variables their values: from the command
// line, the environment or their defaults, in this order.
func (l *loader) giveVariables() {
	for _, name := range slices.Sorted(maps.Keys(l.Vars)) {
		if _, ok := l.root.vars[name]; !ok {
			l.fail(errDiag(fmt.Sprintf("a value was given for variable %q, which no config declares", name), nil))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.root.vars)) {
		v := l.root.vars[name]
		given, ok := l.Vars[name]
		if !ok {
			given, ok = l.EnvVars[name]
		}
		switch {
		case ok:
			v.fixed = cty.StringVal(given)
		case v.byDefault != nil:
			val, diags := v.byDefault.Expr.Value(nil)
			l.fail(diags...)
			v.fixed = val
		case l.partial:
			v.fixed = cty.UnknownVal(cty.String)
		default:
			l.fail(errDiag(fmt.Sprintf("variable %q has no default and no value was given (--var %s=... or TEND_VAR_%s)", name, name, name), &v.rng))
		}
	}
}

func (v *variable) eval(_ *loader, f *frame) hcl.Diagnostics {
	f.values[v] = v.fixed
	return nil
}

// numberTexts refuses the number literals in f written otherwise than the
// number reads, such as 3.10 (the number 3.1), 0644 or 1.0. HCL keeps only
// the number, so wherever it becomes text, a version or a mode is another
// one: as a string attribute, through a local, a variable's default,
// for_each or a template alike.
func numberTexts(f *hcl.File) hcl.Diagnostics {
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return nil
	}
	return hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
		lit, ok := n.(*hclsyntax.LiteralValueExpr)
		if !ok || !lit.Val.Type().Equals(cty.Number) || lit.Val.IsNull() {
			return nil
		}
		text := string(lit.SrcRange.SliceBytes(f.Bytes))
		as, err := convert.Convert(lit.Val, cty.String)
		if err != nil || as.AsString() == text {
			return nil
		}
		return hcl.Diagnostics{errDiag(fmt.Sprintf("%s is a number, which reads as %s: write %q, in quotes, for text, or %s for the number", text, as.AsString(), text, as.AsString()), lit.SrcRange.Ptr())}
	})
}
