package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/customdecode"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// An ephemeral input has to stand alone. A function, template or even a
// conditional around the call could lose its mark or use its placeholder.
// Check this while linking, including in branches that won't be evaluated.
func (b *block) acceptsEphemeral(expr hcl.Expression, call *hclsyntax.FunctionCallExpr) bool {
	if b.typ.Name != "exec" {
		return false
	}
	attrs, _ := b.body.JustAttributes()
	if a := attrs["stdin"]; a != nil && a.Expr == expr && expr == call {
		return true
	}
	if a := attrs["env"]; a != nil && a.Expr == expr {
		pairs, _ := hcl.ExprMap(expr)
		for _, pair := range pairs {
			if pair.Value == call {
				// The variable's name is public, even when its value is not.
				key, diags := pair.Key.Value(nil)
				return !diags.HasErrors() && key.Type() == cty.String && !key.IsNull()
			}
		}
	}
	return false
}

// As with try, let HCL capture the expression and its context without
// evaluating it. In particular, a plan needs neither the file nor the
// environment variable that a command would read.
var ephemeralFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "expression", Type: customdecode.ExpressionClosureType}},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal("").Mark(customdecode.ExpressionClosureFromVal(args[0])), nil
	},
})

type ephemeralInputs map[string]*customdecode.ExpressionClosure

// take removes the placeholders before the spec, its sensitive texts or
// references to its attributes can see them.
func (inputs ephemeralInputs) take(field string, v cty.Value) cty.Value {
	take := func(name string, v cty.Value) bool {
		for mark := range v.Marks() {
			if expr, ok := mark.(*customdecode.ExpressionClosure); ok {
				inputs[name] = expr
				return true
			}
		}
		return false
	}
	switch field {
	case "stdin":
		if take(field, v) {
			return cty.NullVal(cty.String)
		}
	case "env":
		bare, marks := v.Unmark()
		if !bare.IsKnown() || bare.IsNull() || !bare.Type().IsObjectType() {
			break
		}
		env := bare.AsValueMap()
		for k, val := range env {
			if take("env."+k, val) {
				delete(env, k)
			}
		}
		return cty.ObjectVal(env).WithMarks(marks)
	}
	return v
}

func (inputs ephemeralInputs) resolve() (map[string]string, error) {
	values := make(map[string]string, len(inputs))
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		expr := inputs[name]
		v, diags := expr.Value()
		// Even the error of a function can quote its input.
		if diags.HasErrors() {
			return nil, fmt.Errorf("cannot evaluate ephemeral input for %s at %s", name, expr.Expression.Range())
		}
		if !v.IsKnown() || v.IsNull() || v.Type() != cty.String {
			return nil, fmt.Errorf("ephemeral input for %s at %s must be a string", name, expr.Expression.Range())
		}
		v, _ = v.Unmark()
		values[name] = v.AsString()
	}
	return values, nil
}
