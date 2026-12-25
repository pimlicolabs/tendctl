package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
)

// sensitive marks a value that must not be printed. The mark is the text of it,
// or empty for what has none, such as a list or a bool. So the marks of a value
// that was made of others, such as a command with a password in it, say which
// texts to look for in what the command prints.
//
// HCL and the functions keep the marks of what they are given. What a function
// returns is a text of its own, which follow adds.
type sensitive string

// notShown is said in the place of what an error would quote.
const notShown = "its value is sensitive, and is not shown"

// Sensitive returns v with the mark of what must not be printed.
func Sensitive(v cty.Value) cty.Value { return follow(v.Mark(sensitive(""))) }

// IsSensitive reports whether v or something in it must not be printed.
func IsSensitive(v cty.Value) bool {
	if v == cty.NilVal || !v.ContainsMarked() {
		return false
	}
	_, marks := v.UnmarkDeep()
	return hasSensitive(marks)
}

func hasSensitive(marks cty.ValueMarks) bool {
	for m := range marks {
		if _, ok := m.(sensitive); ok {
			return true
		}
	}
	return false
}

// OnlySensitive returns v without any other mark than that of what must not be
// printed.
func OnlySensitive(v cty.Value) cty.Value {
	v, paths := v.UnmarkDeepWithPaths()
	var keep []cty.PathValueMarks
	for _, p := range paths {
		marks := cty.ValueMarks{}
		for m := range p.Marks {
			if _, ok := m.(sensitive); ok {
				marks[m] = struct{}{}
			}
		}
		if len(marks) > 0 {
			keep = append(keep, cty.PathValueMarks{Path: p.Path, Marks: marks})
		}
	}
	return v.MarkWithPaths(keep)
}

// SensitiveTexts returns the texts that must not be printed: those that v was
// made of, and its own.
func SensitiveTexts(v cty.Value) []string {
	_, marks := follow(v).UnmarkDeep()
	var out []string
	for m := range marks {
		if text, ok := m.(sensitive); ok && text != "" {
			out = append(out, string(text))
		}
	}
	slices.Sort(out)
	return out
}

// follow marks each sensitive text in v, also in a list or an object that is
// sensitive as a whole, with itself.
func follow(v cty.Value) cty.Value {
	if !IsSensitive(v) {
		return v
	}
	return followIn(v, false)
}

func followIn(v cty.Value, within bool) cty.Value {
	bare, marks := v.Unmark()
	within = within || hasSensitive(marks)
	if bare.IsNull() || !bare.IsKnown() {
		return v
	}
	ty := bare.Type()
	if ty.IsPrimitiveType() {
		if within && ty != cty.Bool {
			text, err := convert.Convert(bare, cty.String)
			if err == nil {
				v = v.Mark(sensitive(text.AsString()))
			}
		}
		return v
	}
	if !bare.CanIterateElements() || bare.LengthInt() == 0 {
		return v
	}
	if ty.IsSetType() {
		// Its elements have no marks of their own.
		if within {
			for it := bare.ElementIterator(); it.Next(); {
				_, e := it.Element()
				_, own := followIn(e, true).UnmarkDeep()
				v = v.WithMarks(own)
			}
		}
		return v
	}
	named := map[string]cty.Value{}
	var listed []cty.Value
	for it := bare.ElementIterator(); it.Next(); {
		k, e := it.Element()
		if e = followIn(e, within); ty.IsMapType() || ty.IsObjectType() {
			named[k.AsString()] = e
		} else {
			listed = append(listed, e)
		}
	}
	switch {
	case ty.IsObjectType():
		return cty.ObjectVal(named).WithMarks(marks)
	case ty.IsMapType():
		return cty.MapVal(named).WithMarks(marks)
	case ty.IsTupleType():
		return cty.TupleVal(listed).WithMarks(marks)
	}
	return cty.ListVal(listed).WithMarks(marks)
}

var sensitiveFunc = function.New(&function.Spec{
	Description: "Marks a value as sensitive: tend prints neither the value nor what is made of it, in a plan, an error or a log. Use it for a secret that is not a variable, such as the content of a file; a variable takes sensitive = true. Its result cannot be a key of for_each, which tend prints.",
	Params:      []function.Parameter{{Name: "value", Type: cty.DynamicPseudoType, AllowNull: true, AllowUnknown: true, AllowDynamicType: true, AllowMarked: true}},
	Type:        func(args []cty.Value) (cty.Type, error) { return args[0].Type(), nil },
	Impl:        func(args []cty.Value, _ cty.Type) (cty.Value, error) { return Sensitive(args[0]), nil },
})

// discreet returns f with errors that show nothing sensitive, and with the text
// of what it returns in the marks. An error can quote any argument, as that of
// a missing file does its path.
func discreet(f function.Function) function.Function {
	return Wrap(f, func(args []cty.Value, err error) error {
		if slices.ContainsFunc(args, IsSensitive) {
			return errors.New("an argument is sensitive, and is not shown")
		}
		return err
	}, follow)
}

// Wrap returns f with hide applied to the errors of its calls, and result to what
// it returns.
func Wrap(f function.Function, hide func(args []cty.Value, err error) error, result func(cty.Value) cty.Value) function.Function {
	// f itself deals with every kind of argument.
	open := func(p function.Parameter) function.Parameter {
		p.AllowMarked, p.AllowUnknown, p.AllowNull, p.AllowDynamicType = true, true, true, true
		return p
	}
	spec := &function.Spec{
		Description: f.Description(),
		Type: func(args []cty.Value) (cty.Type, error) {
			typ, err := f.ReturnTypeForValues(args)
			if err != nil {
				err = hide(args, err)
			}
			return typ, err
		},
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			v, err := f.Call(args)
			if err != nil {
				return v, hide(args, err)
			}
			return result(v), nil
		},
	}
	for _, p := range f.Params() {
		spec.Params = append(spec.Params, open(p))
	}
	if p := f.VarParam(); p != nil {
		rest := open(*p)
		spec.VarParam = &rest
	}
	return function.New(spec)
}

// quotesNoValue has the summaries of those errors of HCL whose details have only
// names that are written in the expression.
var quotesNoValue = map[string]bool{
	"Attempt to get attribute from null value": true,
	"Attempt to index null value":              true,
	"Call to unknown function":                 true,
	"Not enough function arguments":            true,
	"Too many function arguments":              true,
	"Unknown variable":                         true,
	"Unsupported attribute":                    true,
}

// Evaluate returns the value of expr in ctx, with errors that show nothing
// sensitive.
func Evaluate(expr hcl.Expression, ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return v, hideValues(diags, expr, ctx)
	}
	if picksBySensitive(expr, ctx) {
		v = Sensitive(v)
	}
	return v, diags
}

// picksBySensitive reports whether expr takes something out of another value by
// a sensitive key. What it takes tells the key, but HCL drops the mark of the key
// of an object.
func picksBySensitive(expr hcl.Expression, ctx *hcl.EvalContext) bool {
	node, ok := expr.(hclsyntax.Node)
	if !ok {
		return false
	}
	picks := false
	hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		if index, ok := n.(*hclsyntax.IndexExpr); ok && !picks {
			key, diags := index.Key.Value(ctx)
			picks = !diags.HasErrors() && IsSensitive(key)
		}
		return nil
	})
	return picks
}

// hideValues returns diags, of evaluating expr in ctx, without the details that
// can quote a value when a sensitive one is in the expression.
func hideValues(diags hcl.Diagnostics, expr hcl.Expression, ctx *hcl.EvalContext) hcl.Diagnostics {
	if len(diags) == 0 || !readsSensitive(expr, ctx) {
		return diags
	}
	var out hcl.Diagnostics
	for _, d := range diags {
		call, ok := d.Extra.(hclsyntax.FunctionCallDiagExtra)
		if !quotesNoValue[d.Summary] && !(ok && call.FunctionCallError() != nil) { // which discreet sees to
			hidden := *d
			hidden.Detail = "The details are not shown: there is a sensitive value in the expression."
			d = &hidden
		}
		out = append(out, d)
	}
	return out
}

func readsSensitive(expr hcl.Expression, ctx *hcl.EvalContext) bool {
	for _, tr := range expr.Variables() {
		// What it names can be missing: then what it is in counts.
		for n := len(tr); n > 0; n-- {
			if v, diags := tr[:n].TraverseAbs(ctx); !diags.HasErrors() {
				if IsSensitive(v) {
					return true
				}
				break
			}
		}
	}
	node, ok := expr.(hclsyntax.Node)
	if !ok {
		return true
	}
	calls := false
	hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		if call, ok := n.(*hclsyntax.FunctionCallExpr); ok && call.Name == "sensitive" {
			calls = true
		}
		return nil
	})
	return calls
}

// errSensitiveKey is that of a for_each with a key that must not be printed.
var errSensitiveKey = errors.New("a key is sensitive, and tend prints the keys: use keys that are not, with the sensitive values in a map")

// sensitiveKeys reports whether for_each over v has keys that are sensitive.
func sensitiveKeys(v cty.Value) bool {
	bare, marks := v.Unmark()
	if hasSensitive(marks) {
		return true
	}
	ty := bare.Type()
	if bare.IsNull() || !bare.IsKnown() || !ty.IsTupleType() && !ty.IsListType() {
		return false
	}
	return IsSensitive(v)
}

// readers are the functions whose argument says where a secret is, and is none.
var readers = map[string]bool{"env": true, "file": true, "filebase64": true, "templatefile": true}

// maskSource returns src, of a config file, with * in the place of each literal
// that is written as something sensitive: as an argument of sensitive(), as the
// default of a sensitive variable, or in one of the given ranges. An error that
// shows the lines it is about shows these. It goes by tokens, since a file with
// an error in its syntax has no expressions.
func maskSource(src []byte, filename string, ranges []hcl.Range) []byte {
	tokens, _ := hclsyntax.LexConfig(src, filename, hcl.InitialPos)
	is := func(i int, name string) bool {
		return i >= 0 && i < len(tokens) && tokens[i].Type == hclsyntax.TokenIdent && string(tokens[i].Bytes) == name
	}
	for i := range tokens {
		if is(i, "variable") && (i == 0 || tokens[i-1].Type == hclsyntax.TokenNewline || tokens[i-1].Type == hclsyntax.TokenComment) {
			ranges = append(ranges, sensitiveDefault(tokens[i:])...)
		}
	}
	out := slices.Clone(src)
	within := []bool{false} // of each open bracket
	for i, tok := range tokens {
		inner := within[len(within)-1]
		switch tok.Type {
		case hclsyntax.TokenOParen:
			if i > 0 && tokens[i-1].Type == hclsyntax.TokenIdent {
				name := string(tokens[i-1].Bytes)
				if name == "sensitive" {
					inner = true
				} else if readers[name] {
					inner = false
				}
			}
			within = append(within, inner)
		case hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
			within = append(within, inner)
		case hclsyntax.TokenCParen, hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenTemplateSeqEnd:
			if len(within) > 1 {
				within = within[:len(within)-1]
			}
		case hclsyntax.TokenQuotedLit, hclsyntax.TokenStringLit, hclsyntax.TokenNumberLit:
			in := func(rng hcl.Range) bool {
				return rng.Filename == filename && rng.Start.Byte <= tok.Range.Start.Byte && tok.Range.End.Byte <= rng.End.Byte
			}
			if !inner && !slices.ContainsFunc(ranges, in) {
				continue
			}
			for at := tok.Range.Start.Byte; at < tok.Range.End.Byte; at++ {
				if out[at] != '\n' && out[at] != '\r' {
					out[at] = '*'
				}
			}
		}
	}
	return out
}

// sensitiveDefault returns where the default of the variable is written whose
// block starts tokens, if it is sensitive.
func sensitiveDefault(tokens hclsyntax.Tokens) []hcl.Range {
	depth, is := 0, false
	var out []hcl.Range
	for i, tok := range tokens {
		switch tok.Type {
		case hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenOParen, hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
			depth++
		case hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenCParen, hclsyntax.TokenTemplateSeqEnd:
			depth--
			if depth == 0 {
				if is {
					return out
				}
				return nil
			}
		case hclsyntax.TokenNewline:
			if depth == 0 {
				return nil
			}
		case hclsyntax.TokenIdent:
			if depth != 1 || i+2 >= len(tokens) || tokens[i+1].Type != hclsyntax.TokenEqual {
				continue
			}
			switch string(tok.Bytes) {
			case "sensitive":
				is = string(tokens[i+2].Bytes) != "false"
			case "default":
				inner, end := 0, i+2
				for ; end < len(tokens); end++ {
					switch tokens[end].Type {
					case hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenOParen, hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
						inner++
					case hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenCParen, hclsyntax.TokenTemplateSeqEnd:
						inner--
					}
					if inner < 0 || inner == 0 && tokens[end].Type == hclsyntax.TokenNewline {
						break
					}
				}
				out = append(out, hcl.RangeBetween(tokens[i+2].Range, tokens[end-1].Range))
			}
		}
	}
	if is { // the block does not end
		return out
	}
	return nil
}

// shownFiles returns the parsed files as errors show them.
func (l *loader) shownFiles() map[string]*hcl.File {
	var ranges []hcl.Range
	for _, s := range l.scopes {
		if s.call == nil {
			continue
		}
		for name, a := range s.call.inputs {
			if v := s.vars[name]; v != nil && v.sensitive {
				ranges = append(ranges, a.Expr.Range())
			}
		}
	}
	out := map[string]*hcl.File{}
	for name, f := range l.parser.Files() {
		shown := *f
		shown.Bytes = maskSource(f.Bytes, name, ranges)
		out[name] = &shown
	}
	return out
}

// numberLiteral is the Extra of an error that quotes a number as it is written.
type numberLiteral struct{}

// hideNumbers takes the numbers out of errors about how they are written that
// files, as errors show them, do not show.
func hideNumbers(diags hcl.Diagnostics, files map[string]*hcl.File) {
	for _, d := range diags {
		if _, ok := d.Extra.(numberLiteral); !ok || files[d.Subject.Filename] == nil {
			continue
		}
		if text := string(d.Subject.SliceBytes(files[d.Subject.Filename].Bytes)); strings.Contains(text, "*") {
			d.Summary = "a sensitive number is written otherwise than it reads, as 0644 reads as 644: write it in quotes for text, or as it reads for the number"
		}
	}
}

// typeError says that v does not fit an attribute or a variable of a type, for
// the reason err, which can quote a key of it.
func typeError(what, typ string, v cty.Value, err error) string {
	if IsSensitive(v) {
		return fmt.Sprintf("%s must be %s: %s", what, typ, notShown)
	}
	return fmt.Sprintf("%s: %s", what, err)
}
