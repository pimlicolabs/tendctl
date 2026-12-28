package config

import (
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// RepeatedKeys refuses a map in f that is written with a key twice: HCL keeps
// the last value alone, and what the others say would be lost without a word. It
// compares the keys that are plain text, also in what is never evaluated. Those
// that are expressions have no value yet: Evaluate compares them. f is in HCL's
// native syntax.
func RepeatedKeys(f *hcl.File) hcl.Diagnostics {
	return hclsyntax.VisitAll(f.Body.(*hclsyntax.Body), func(n hclsyntax.Node) hcl.Diagnostics {
		object, ok := n.(*hclsyntax.ObjectConsExpr)
		if !ok {
			return nil
		}
		var out hcl.Diagnostics
		seen := keysSeen{}
		for _, item := range object.Items {
			// What needs a variable or a function is an error without a context.
			if v, diags := item.KeyExpr.Value(nil); !diags.HasErrors() {
				out = append(out, seen.add(v, item.KeyExpr, nil)...)
			}
		}
		return out
	})
}

// keysSeen are the keys of a map that is written out, by their text, and where
// each is written first.
type keysSeen map[string]hcl.Range

// add adds the key expr, whose value in ctx is v, and returns an error when it
// is there. One that is not known can be any, and HCL reports one that is no
// text.
func (s keysSeen) add(v cty.Value, expr hcl.Expression, ctx *hcl.EvalContext) hcl.Diagnostics {
	text, ok := keyText(v)
	if !ok {
		return nil
	}
	first, ok := s[text]
	if !ok {
		s[text] = expr.Range()
		return nil
	}
	d := errDiag(fmt.Sprintf("this key is the same as the one at %s: write each key once", first), expr.Range().Ptr())
	// The error does not quote the key, which can be sensitive. It is shown with
	// the values of the variables in it, unless hideValues takes them out.
	d.Expression, d.EvalContext, d.Extra = expr, ctx, quotesNothing{}
	return hcl.Diagnostics{d}
}

// keyText returns the text of v as a key of a map, or false when it is not known
// or cannot be one.
func keyText(v cty.Value) (string, bool) {
	v, _ = v.Unmark()
	v, err := convert.Convert(v, cty.String)
	if err != nil || v.IsNull() || !v.IsKnown() {
		return "", false
	}
	return v.AsString(), true
}

// writtenKey is a key of a map that is written out, for watch.
type writtenKey struct {
	hclsyntax.Expression
	seen keysSeen // those before it in the map
	// first is set for the first key. The map is evaluated again for each element
	// of a for expression that it is in.
	first bool
}

func (k *writtenKey) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	if k.first {
		clear(k.seen)
	}
	v, diags := k.Expression.Value(ctx)
	if !diags.HasErrors() {
		diags = append(diags, k.seen.add(v, k.Expression, ctx)...)
	}
	return v, diags
}
