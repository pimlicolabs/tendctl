package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/secret"
)

// sensitive marks a value that must not be printed. The mark is the text of it,
// or empty for what has none, such as a list or a bool. So the marks of a value
// that was made of others, such as a command with a password in it, say which
// texts to look for in what the command prints.
//
// HCL and the functions keep the marks of what they are given. What a function
// returns can be a text of its own, which follow adds.
type sensitive string

// notShown is said in the place of what an error would quote.
const notShown = "its value is sensitive, and is not shown"

// Sensitive returns v with the mark of what must not be printed.
func Sensitive(v cty.Value) cty.Value { return markTexts(v.Mark(sensitive("")), true, nil) }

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
	v = follow(v)
	_, marks := v.WithMarks(keyMarks(v)).UnmarkDeep()
	return textsOf(marks)
}

func textsOf(marks cty.ValueMarks) []string {
	var out []string
	for m := range marks {
		if text, ok := m.(sensitive); ok && text != "" {
			out = append(out, string(text))
		}
	}
	slices.Sort(out)
	return out
}

// follow marks each sensitive text in v, which was made of others, with itself:
// also in a list or an object that is sensitive as a whole. But not one that has
// all of the others in it, such as a script with a password: then these are what
// is secret, and its other lines are not.
func follow(v cty.Value) cty.Value {
	if !IsSensitive(v) {
		return v
	}
	return markTexts(v, false, nil)
}

// ownKeyMarks returns the marks of the keys of v when it is a map or an object
// that is sensitive as a whole. A key has none of its own, and what is taken out of
// a map does not have those of all its keys, which are often plain names: they are
// added where the keys themselves come out. The keys of v say nothing of what is
// sensitive further in: a host has the same name whatever its variables hold.
func ownKeyMarks(v cty.Value) cty.ValueMarks {
	out := cty.ValueMarks{}
	bare, marks := v.Unmark()
	if bare.IsNull() || !bare.IsKnown() || !hasSensitive(marks) || !bare.Type().IsMapType() && !bare.Type().IsObjectType() {
		return out
	}
	for it := bare.ElementIterator(); it.Next(); {
		k, _ := it.Element()
		out[sensitive(k.AsString())] = struct{}{}
	}
	return out
}

// keyMarks is ownKeyMarks of v and of everything in it, for where all of v comes
// out.
func keyMarks(v cty.Value) cty.ValueMarks {
	out := ownKeyMarks(v)
	bare, _ := v.Unmark()
	// markTexts has seen to those in a set.
	if bare.IsNull() || !bare.IsKnown() || !bare.CanIterateElements() || bare.Type().IsSetType() {
		return out
	}
	for it := bare.ElementIterator(); it.Next(); {
		_, e := it.Element()
		maps.Copy(out, keyMarks(e))
	}
	return out
}

// markTexts is follow, or marks every text when v was given as it is. in has the
// marks of what v is in. A list, a map or an object in what is sensitive gets a
// mark too: a for expression takes off that of the outer one.
func markTexts(v cty.Value, given bool, in cty.ValueMarks) cty.Value {
	bare, marks := v.Unmark()
	all := cty.ValueMarks{}
	maps.Copy(all, in)
	maps.Copy(all, marks)
	within := hasSensitive(all)
	if bare.IsNull() || !bare.IsKnown() {
		return v
	}
	ty := bare.Type()
	if ty.IsPrimitiveType() {
		if within && ty != cty.Bool {
			text, err := convert.Convert(bare, cty.String)
			if err == nil && (given || !secret.Composed(text.AsString(), textsOf(all))) {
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
				e = markTexts(e, given, all)
				_, own := e.UnmarkDeep()
				v = v.WithMarks(own, keyMarks(e))
			}
		}
		return v
	}
	named := map[string]cty.Value{}
	var listed []cty.Value
	for it := bare.ElementIterator(); it.Next(); {
		k, e := it.Element()
		if e = markTexts(e, given, all); ty.IsMapType() || ty.IsObjectType() {
			named[k.AsString()] = e
		} else {
			listed = append(listed, e)
		}
	}
	if within {
		marks = maps.Clone(marks)
		if marks == nil {
			marks = cty.ValueMarks{}
		}
		marks[sensitive("")] = struct{}{}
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

var errSensitiveArgument = errors.New("an argument is sensitive, and is not shown")

// printedKeys has, for each function that returns the keys of a map or a text with
// them, the marks of the keys that it returns of an argument.
var printedKeys = map[string]func(cty.Value) cty.ValueMarks{"format": keyMarks, "jsonencode": keyMarks, "keys": ownKeyMarks, "plistencode": keyMarks, "yamlencode": keyMarks}

// discreet returns f, which configs call by name, with errors that show nothing
// sensitive, and with the text of what it returns in the marks. An error can quote
// any argument, as that of a missing file does its path.
func discreet(name string, f function.Function) function.Function {
	return Wrap(f, func(args []cty.Value, err error) error {
		if slices.ContainsFunc(args, IsSensitive) {
			return errSensitiveArgument
		}
		return err
	}, func(args []cty.Value, v cty.Value) cty.Value {
		if marks := printedKeys[name]; marks != nil {
			for _, a := range args {
				v = v.WithMarks(marks(a))
			}
		}
		if name == "format" && IsSensitive(v) {
			// It can cut one argument, as %.8s does, next to one that it leaves
			// whole: that it has the secret says nothing about the rest.
			return markTexts(v, true, nil)
		}
		return follow(v)
	})
}

// Wrap returns f with hide applied to the errors of its calls, and result to what
// it returns.
func Wrap(f function.Function, hide func(args []cty.Value, err error) error, result func(args []cty.Value, v cty.Value) cty.Value) function.Function {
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
			return result(args, v), nil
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
	"Unsupported attribute":                    true,
}

// Evaluate returns the value of expr in ctx, with errors that show nothing
// sensitive. That a map is written with a key twice is one of them.
func Evaluate(expr hcl.Expression, ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	picks, restore := watch(expr)
	v, diags := expr.Value(ctx)
	restore()
	if diags.HasErrors() {
		return v, hideValues(diags, expr, ctx)
	}
	if *picks {
		v = Sensitive(v)
	}
	return v, diags
}

// watch makes expr tell, while it is evaluated, what HCL drops the marks of. Each
// for expression goes through a collection that has its marks further in, and those
// of its keys when what it makes has them. And picks says whether something was
// taken out of another value by a sensitive key: what is taken tells the key.
//
// It also makes the keys of a map that is written out fail when two are the same
// (writtenKey), since HCL drops the first one's value.
//
// restore undoes this, since HCL finds no variables in an expression of another
// package.
func watch(expr hcl.Expression) (picks *bool, restore func()) {
	picks = new(bool)
	loops, indexes := map[*hclsyntax.ForExpr]*collection{}, map[*hclsyntax.IndexExpr]*indexKey{}
	var objects []*hclsyntax.ObjectConsExpr
	if node, ok := expr.(hclsyntax.Node); ok {
		hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
			switch n := n.(type) {
			case *hclsyntax.ForExpr:
				loops[n] = &collection{Expression: n.CollExpr, names: map[string]bool{n.ValVar: true}}
				if n.KeyVar != "" {
					loops[n].names[n.KeyVar] = true
					loops[n].keys = reads(n.ValExpr, map[string]bool{n.KeyVar: true})
				}
			case *hclsyntax.IndexExpr:
				indexes[n] = &indexKey{Expression: n.Key, picks: picks}
			case *hclsyntax.ObjectConsExpr:
				objects = append(objects, n)
			}
			return nil
		})
	}
	readBy := func(expr hcl.Expression) (from []*collection) {
		for _, c := range loops {
			if reads(expr, c.names) {
				from = append(from, c)
			}
		}
		return from
	}
	for _, c := range loops {
		c.from = readBy(c.Expression)
	}
	for _, k := range indexes {
		k.from = readBy(k.Expression)
	}
	// Only now: reads needs all of expr as it was.
	for loop, c := range loops {
		loop.CollExpr = c
	}
	for index, k := range indexes {
		index.Key = k
	}
	for _, object := range objects {
		seen := keysSeen{}
		for i := range object.Items {
			item := &object.Items[i]
			item.KeyExpr = &writtenKey{Expression: item.KeyExpr, seen: seen, first: i == 0}
		}
	}
	return picks, func() {
		for loop, c := range loops {
			loop.CollExpr = c.Expression
		}
		for index, k := range indexes {
			index.Key = k.Expression
		}
		for _, object := range objects {
			for i := range object.Items {
				item := &object.Items[i]
				item.KeyExpr = item.KeyExpr.(*writtenKey).Expression
			}
		}
	}
}

// collection is that of a for expression, for watch.
type collection struct {
	hclsyntax.Expression
	names map[string]bool // that the for expression gives to what it takes
	keys  bool            // whether what it makes has the keys
	from  []*collection   // whose names are read here

	// sensitive is whether the value, as last evaluated, is so as a whole: a key
	// and an element of a set have no mark of their own that says it.
	sensitive bool
}

func (c *collection) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := c.Expression.Value(ctx)
	v = follow(v)
	c.sensitive = hasSensitive(v.Marks()) || anySensitive(c.from)
	if c.keys {
		v = v.WithMarks(ownKeyMarks(v))
	}
	return v, diags
}

func anySensitive(collections []*collection) bool {
	return slices.ContainsFunc(collections, func(c *collection) bool { return c.sensitive })
}

// indexKey is the key of an index expression, for watch.
type indexKey struct {
	hclsyntax.Expression
	from  []*collection // whose names are read here
	picks *bool
}

func (k *indexKey) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := k.Expression.Value(ctx)
	if IsSensitive(v) || anySensitive(k.from) {
		*k.picks = true
	}
	return v, diags
}

// loopNames returns the names that for expressions in node give to what they take
// from something sensitive. HCL takes the mark off a set or a map that it goes
// through, and an element of a set and a key have none of their own.
func loopNames(node hclsyntax.Node, ctx *hcl.EvalContext) map[string]bool {
	names := map[string]bool{}
	hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics { // the outer one first
		if loop, ok := n.(*hclsyntax.ForExpr); ok && (readsSensitive(loop.CollExpr, ctx) || reads(loop.CollExpr, names)) {
			names[loop.KeyVar], names[loop.ValVar] = true, true
		}
		return nil
	})
	delete(names, "") // a loop without a name for the key
	return names
}

// reads reports whether expr has one of names in it.
func reads(expr hcl.Expression, names map[string]bool) bool {
	return slices.ContainsFunc(expr.Variables(), func(tr hcl.Traversal) bool { return names[tr.RootName()] })
}

// hideValues returns diags, of evaluating expr in ctx, without the details that
// can quote a value when a sensitive one is in the expression.
func hideValues(diags hcl.Diagnostics, expr hcl.Expression, ctx *hcl.EvalContext) hcl.Diagnostics {
	if len(diags) == 0 || !readsSensitive(expr, ctx) {
		return diags
	}
	node, ok := expr.(hclsyntax.Node)
	return hideDetails(diags, ok && len(loopNames(node, ctx)) == 0)
}

// hideDetails returns diags without the details that can quote a value. With
// marked, what is sensitive in the expression has its mark: then discreet sees to
// the errors of functions.
func hideDetails(diags hcl.Diagnostics, marked bool) hcl.Diagnostics {
	var out hcl.Diagnostics
	for _, d := range diags {
		hidden := *d
		// With these HCL lists the values of the variables in the expression.
		hidden.Expression, hidden.EvalContext = nil, nil
		call, ok := d.Extra.(hclsyntax.FunctionCallDiagExtra)
		discreet := ok && call.FunctionCallError() != nil && (marked || errors.Is(call.FunctionCallError(), errSensitiveArgument))
		if d.Detail != "" && !quotesNoValue[d.Summary] && !discreet {
			hidden.Detail = "The details are not shown: the expression is about a sensitive value."
		}
		out = append(out, &hidden)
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
		if call, ok := n.(*hclsyntax.FunctionCallExpr); ok && (call.Name == "sensitive" || call.Name == "ephemeral") {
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

// scopes are what a reference starts with.
var scopes = map[string]bool{"var": true, "local": true, "module": true, "each": true, "host": true, "fleet": true}

// maskSource returns src, of a config file, with * in the place of what is
// written as something sensitive: as an argument of sensitive(), in the block of
// a sensitive variable, or as a literal in one of the given ranges. An error that
// shows the lines it is about shows these. A secret can be written wrong, without
// its quotes or with one in it, and the file has no expressions then: so this goes
// by tokens, and hides rather too much.
func maskSource(src []byte, filename string, ranges []hcl.Range) []byte {
	tokens, _ := hclsyntax.LexConfig(src, filename, hcl.InitialPos)
	out := slices.Clone(src)
	mask := func(from, to int) {
		for at := from; at < to; at++ {
			if out[at] != '\n' && out[at] != '\r' {
				out[at] = '*'
			}
		}
	}
	is := func(i int, typ hclsyntax.TokenType) bool { return i >= 0 && i < len(tokens) && tokens[i].Type == typ }
	// What each open bracket is in: a call of sensitive(), and of a reader.
	type place struct{ inner, reader bool }
	within := []place{{}}
	line := 0 // of the last sensitive()
	for i, tok := range tokens {
		in := within[len(within)-1]
		switch tok.Type {
		case hclsyntax.TokenOParen:
			if is(i-1, hclsyntax.TokenIdent) {
				name := string(tokens[i-1].Bytes)
				if name == "sensitive" || name == "ephemeral" {
					in, line = place{inner: true}, tok.Range.Start.Line
				} else if readers[name] {
					in = place{reader: true}
				}
			}
			within = append(within, in)
			continue
		case hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
			within = append(within, in)
			continue
		case hclsyntax.TokenCParen, hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenTemplateSeqEnd:
			if len(within) > 1 {
				within = within[:len(within)-1]
			}
			continue
		}
		literal := tok.Type == hclsyntax.TokenQuotedLit || tok.Type == hclsyntax.TokenStringLit || tok.Type == hclsyntax.TokenNumberLit
		word := tok.Type == hclsyntax.TokenIdent && !is(i+1, hclsyntax.TokenOParen) && !is(i+1, hclsyntax.TokenEqual) &&
			!is(i-1, hclsyntax.TokenDot) && !scopes[string(tok.Bytes)]
		given := func(rng hcl.Range) bool {
			return rng.Filename == filename && rng.Start.Byte <= tok.Range.Start.Byte && tok.Range.End.Byte <= rng.End.Byte
		}
		// A quote or a bracket too many ends the argument early: the rest of
		// the line is no better known.
		rest := !in.reader && tok.Range.Start.Line == line
		if (in.inner || rest) && (literal || word || tok.Type == hclsyntax.TokenInvalid) || literal && slices.ContainsFunc(ranges, given) {
			mask(tok.Range.Start.Byte, tok.Range.End.Byte)
		}
	}
	for _, v := range sensitiveBlocks(src, tokens) {
		from, to := v.from, v.to
		names := argumentName.FindAllSubmatchIndex(src[from:to], -1)
		for _, w := range words.FindAllIndex(src[from:to], -1) {
			if !variableWords[string(src[from+w[0]:from+w[1]])] && !slices.ContainsFunc(names, func(n []int) bool { return n[2] == w[0] }) {
				mask(from+w[0], from+w[1])
			}
		}
	}
	return out
}

// variableBlock is the block of a variable in a file: its label and where its body
// is.
type variableBlock struct {
	label    string
	from, to int
}

// sensitiveBlocks returns the blocks in src, whose tokens are given, of the
// variables that are sensitive.
func sensitiveBlocks(src []byte, tokens hclsyntax.Tokens) []variableBlock {
	var out []variableBlock
	for i, tok := range tokens {
		if tok.Type != hclsyntax.TokenIdent || string(tok.Bytes) != "variable" ||
			i > 0 && tokens[i-1].Type != hclsyntax.TokenNewline && tokens[i-1].Type != hclsyntax.TokenComment {
			continue
		}
		v := variableBlock{}
		v.from, v.to = variableBody(src, tokens[i:])
		if !saysSensitive.Match(src[v.from:v.to]) {
			continue
		}
		for _, label := range tokens[i+1:] {
			if label.Type == hclsyntax.TokenQuotedLit || label.Type == hclsyntax.TokenIdent {
				v.label = string(label.Bytes)
			}
			if v.label != "" || label.Type == hclsyntax.TokenOBrace {
				break
			}
		}
		out = append(out, v)
	}
	return out
}

// SensitiveVariables returns the names of the variables that the config in dirs
// marks as sensitive, also when it has errors and cannot be loaded.
func SensitiveVariables(dirs []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, path := range dirs {
		dir, err := openDirectory(path)
		if err != nil {
			return nil, err
		}
		for _, file := range dir.files {
			src, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			tokens, _ := hclsyntax.LexConfig(src, file, hcl.InitialPos)
			for _, v := range sensitiveBlocks(src, tokens) {
				out[v.label] = true
			}
		}
	}
	return out, nil
}

var (
	words         = regexp.MustCompile(`[^\s=(){}\[\],"]+`)
	saysSensitive = regexp.MustCompile(`(^|[\s{])sensitive\s*([^\s=]|=\s*([^\sf]|f($|[^a]|a[^l]|al[^s]|als[^e])))`)
	argumentName  = regexp.MustCompile(`(?m)^[ \t]*([a-zA-Z_]\w*)[ \t]+=[ \t]`)
	blockEnd      = regexp.MustCompile(`(?m)^[ \t]*\}`)
)

// variableWords are those of a variable block that are never masked: its
// arguments and its types.
var variableWords = map[string]bool{
	"default": true, "description": true, "sensitive": true, "type": true, "true": true, "false": true, "null": true,
	"string": true, "number": true, "bool": true, "any": true, "list": true, "set": true, "map": true, "object": true, "tuple": true, "optional": true,
}

// variableBody returns where the body of the variable is whose block starts
// tokens. When the brackets in it are wrong, that is too far rather than not far
// enough.
func variableBody(src []byte, tokens hclsyntax.Tokens) (from, to int) {
	from, to = -1, len(src)
	depth := 0
	for _, tok := range tokens {
		switch tok.Type {
		case hclsyntax.TokenNewline:
			if from < 0 {
				return tok.Range.Start.Byte, tok.Range.Start.Byte // it has none
			}
		case hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenOParen, hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
			if depth++; from < 0 {
				from = tok.Range.End.Byte
			}
		case hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenCParen, hclsyntax.TokenTemplateSeqEnd:
			if depth--; depth > 0 || from < 0 {
				continue
			}
			to = tok.Range.Start.Byte
			// A } in a secret without its quotes ends it before the } on a line
			// of its own does.
			if end := bytes.IndexByte(src[to:], '\n'); end >= 0 && bytes.Contains(src[from:to], []byte("\n")) && len(bytes.TrimSpace(src[bytes.LastIndexByte(src[:to], '\n')+1:to])) > 0 {
				if at := blockEnd.FindIndex(src[to+end:]); at != nil {
					to += end + at[0]
				}
			}
			return from, to
		}
	}
	return max(from, 0), to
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

// hideSource takes out of diags what files, as errors show them, do not show: a
// text without its quotes is a name for HCL, and its error quotes it.
func hideSource(diags hcl.Diagnostics, sources, files map[string]*hcl.File) {
	for _, d := range diags {
		if d.Subject == nil || files[d.Subject.Filename] == nil || d.Extra == (quotesNothing{}) {
			continue
		}
		clear, shown := sources[d.Subject.Filename].Bytes, files[d.Subject.Filename].Bytes
		from := bytes.LastIndexByte(clear[:min(d.Subject.Start.Byte, len(clear))], '\n') + 1
		to := min(max(d.Subject.End.Byte, from), len(clear))
		if end := bytes.IndexByte(clear[to:], '\n'); end >= 0 {
			to += end
		} else {
			to = len(clear)
		}
		for at := from; at < to; at++ {
			start := at
			for at < to && shown[at] == '*' && clear[at] != '\n' {
				at++
			}
			masked := string(clear[start:at])
			if strings.Trim(masked, "*") == "" {
				continue // nothing, or it is written so
			}
			if _, ok := d.Extra.(numberLiteral); ok && strings.Contains(d.Summary, masked) {
				d.Summary = "a sensitive number is written otherwise than it reads, as 0644 reads as 644: write it in quotes for text, or as it reads for the number"
			}
			if strings.Contains(d.Summary, masked) {
				d.Summary = "What is written for a sensitive value is wrong"
			}
			if strings.Contains(d.Detail, masked) {
				d.Detail = "The details are not shown: they quote it. Text must be in quotes, and a quote in it is written \\\"."
			}
		}
	}
}

// numberLiteral is the Extra of an error that quotes a number as it is written.
type numberLiteral struct{}

// quotesNothing is the Extra of an error whose text has nothing of the file in
// it, though a short secret can look like a part of it.
type quotesNothing struct{}

// typeError says that v does not fit an attribute or a variable of a type, for
// the reason err, which can quote a key of it.
func typeError(what, typ string, v cty.Value, err error) string {
	if IsSensitive(v) {
		return fmt.Sprintf("%s must be %s: %s", what, typ, notShown)
	}
	return fmt.Sprintf("%s: %s", what, err)
}
