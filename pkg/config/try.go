package config

import (
	"errors"
	"fmt"
	"maps"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/customdecode"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// HCL's own try and can (ext/tryfunc) return a value without the marks of the
// expressions that failed, and quote these in their error. But that one failed,
// such as a regex on a password, says something of what is in it.

// tryFunc has no type before it has a value, so that its arguments are evaluated
// once.
var tryFunc = function.New(&function.Spec{
	Description: "Returns the value of the first argument that has one, and passes over those with an error, such as that of an attribute that an object lacks. Fails if none has one. A name that is not declared is still an error, and so is a resource that is disabled.",
	VarParam:    &function.Parameter{Name: "expressions", Type: customdecode.ExpressionClosureType},
	Type:        function.StaticReturnType(cty.DynamicPseudoType),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		if len(args) == 0 {
			return cty.NilVal, errors.New("it needs at least one argument")
		}
		failed := cty.ValueMarks{}
		reasons := "no argument has a value:"
		for _, arg := range args {
			expr := customdecode.ExpressionClosureFromVal(arg)
			v, diags := expr.Value()
			if !diags.HasErrors() {
				if !v.IsWhollyKnown() {
					// What is not known yet can still make it fail.
					_, marks := v.UnmarkDeep()
					v = cty.DynamicVal.WithMarks(marks)
				}
				return v.WithMarks(failed), nil
			}
			maps.Copy(failed, marksIn(expr))
			for _, d := range diags {
				reasons += fmt.Sprintf("\n- %s: %s", d.Summary, d.Detail)
			}
		}
		switch {
		case hasSensitive(failed):
			return cty.NilVal, errSensitiveArgument
		case len(failed) > 0:
			return cty.NilVal, errors.New("no argument has a value, and one is about what is not shown")
		}
		return cty.NilVal, errors.New(reasons)
	},
})

var canFunc = function.New(&function.Spec{
	Description: "Reports whether an expression has a value rather than an error, such as that of a regex without a match. A name that is not declared is still an error.",
	Params:      []function.Parameter{{Name: "expression", Type: customdecode.ExpressionClosureType}},
	Type:        function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		expr := customdecode.ExpressionClosureFromVal(args[0])
		v, diags := expr.Value()
		can := cty.BoolVal(!diags.HasErrors())
		if can.True() && !v.IsWhollyKnown() {
			can = cty.UnknownVal(cty.Bool)
		}
		return can.WithMarks(marksIn(expr)), nil
	},
})

// marksIn returns the marks of everything that is read in expr, which can fail as
// a whole.
func marksIn(expr *customdecode.ExpressionClosure) cty.ValueMarks {
	out := cty.ValueMarks{}
	hclsyntax.VisitAll(expr.Expression.(hclsyntax.Node), func(n hclsyntax.Node) hcl.Diagnostics {
		part, ok := n.(hclsyntax.Expression)
		if !ok {
			return nil
		}
		if v, diags := part.Value(expr.EvalContext); !diags.HasErrors() {
			_, marks := v.UnmarkDeep()
			maps.Copy(out, marks)
			return nil
		}
		// An attribute that is missing says something of what it is not in, but
		// not of the other attributes there.
		for _, tr := range part.Variables() {
			for i := 1; i < len(tr); i++ {
				if v, diags := tr[:i].TraverseAbs(expr.EvalContext); !diags.HasErrors() {
					maps.Copy(out, v.Marks())
				}
			}
		}
		return nil
	})
	return out
}
