// Package config loads HCL configs into a graph.
//
// A config is one or more directories of *.hcl files, loaded together into
// one graph: a shared base plus per-host or per-person directories. Top-level
// blocks are `variable "name" {}` and `<resource type> "name" {}`.
// Expressions may refer to var.<name>, host.<fact> and
// <type>.<name>.<attribute>.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/gocty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/pimlicolabs/tend/pkg/facts"
	"github.com/pimlicolabs/tend/pkg/graph"
	"github.com/pimlicolabs/tend/pkg/resource"
)

// Options says what to load and with which inputs.
type Options struct {
	Dirs     []string
	Vars     map[string]string
	Registry resource.Registry
	// Facts are the target host's facts. Nil means they are unknown: the
	// config is only checked, missing variables and environment variables
	// are allowed, and the returned graph is not complete.
	Facts *facts.Facts
}

// Result is a loaded config.
type Result struct {
	Graph *graph.Graph
	// Files holds the parsed sources, for printing diagnostics with context.
	Files map[string]*hcl.File
}

var metaSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "depends_on"},
		{Name: "triggers"},
		{Name: "when"},
	},
	Blocks: []hcl.BlockHeaderSchema{{Type: "lifecycle"}},
}

var lifecycleSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "prevent_destroy"},
		{Name: "on_remove"},
		{Name: "ignore_changes"},
	},
}

var variableSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "default"},
		{Name: "description"},
	},
}

// block is one resource block on its way into the graph.
type block struct {
	typ   *resource.Type
	name  string
	dir   string
	def   *hcl.Block
	body  hcl.Body // the block body without meta-arguments
	meta  *hcl.BodyContent
	refs  []string // addresses referenced from expressions
	value cty.Value
	res   *graph.Resource
}

func (b *block) address() string { return b.typ.Name + "." + b.name }

// Load parses and evaluates the config.
func Load(opts Options) (*Result, hcl.Diagnostics) {
	parser := hclparse.NewParser()
	var diags hcl.Diagnostics
	partial := opts.Facts == nil

	top := &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "variable", LabelNames: []string{"name"}}}}
	names := make([]string, 0, len(opts.Registry))
	for n := range opts.Registry {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		top.Blocks = append(top.Blocks, hcl.BlockHeaderSchema{Type: n, LabelNames: []string{"name"}})
	}

	type varDef struct {
		def  *hcl.Block
		body *hcl.BodyContent
	}
	vars := map[string]varDef{}
	var blocks []*block
	byAddr := map[string]*block{}

	for _, dir := range opts.Dirs {
		paths, err := filepath.Glob(filepath.Join(dir, "*.hcl"))
		if err != nil {
			return nil, append(diags, errDiag(fmt.Sprintf("list %s: %v", dir, err), nil))
		}
		if len(paths) == 0 {
			if _, err := os.Stat(dir); err != nil {
				return nil, append(diags, errDiag(fmt.Sprintf("config directory %s: %v", dir, err), nil))
			}
		}
		for _, path := range paths {
			f, d := parser.ParseHCLFile(path)
			diags = append(diags, d...)
			if f == nil {
				continue
			}
			content, d := f.Body.Content(top)
			diags = append(diags, d...)
			for _, def := range content.Blocks {
				name := def.Labels[0]
				if !hclsyntax.ValidIdentifier(name) {
					diags = append(diags, errDiag(fmt.Sprintf("%q is not a valid name: use letters, digits, _ and -", name), &def.LabelRanges[0]))
					continue
				}
				if def.Type == "variable" {
					if prev, ok := vars[name]; ok {
						diags = append(diags, errDiag(fmt.Sprintf("variable %q is already declared at %s", name, prev.def.DefRange), &def.DefRange))
						continue
					}
					body, d := def.Body.Content(variableSchema)
					diags = append(diags, d...)
					vars[name] = varDef{def: def, body: body}
					continue
				}
				b := &block{typ: opts.Registry[def.Type], name: name, dir: filepath.Dir(path), def: def}
				if prev, ok := byAddr[b.address()]; ok {
					diags = append(diags, errDiag(fmt.Sprintf("%s is already declared at %s", b.address(), prev.def.DefRange), &def.DefRange))
					continue
				}
				b.meta, b.body, d = def.Body.PartialContent(metaSchema)
				diags = append(diags, d...)
				blocks = append(blocks, b)
				byAddr[b.address()] = b
			}
		}
	}
	if diags.HasErrors() {
		return &Result{Files: parser.Files()}, diags
	}

	// Variables.
	for name := range opts.Vars {
		if _, ok := vars[name]; !ok {
			diags = append(diags, errDiag(fmt.Sprintf("a value was given for variable %q, which no config declares", name), nil))
		}
	}
	varVals := map[string]cty.Value{}
	for name, v := range vars {
		if given, ok := opts.Vars[name]; ok {
			varVals[name] = cty.StringVal(given)
			continue
		}
		if attr, ok := v.body.Attributes["default"]; ok {
			val, d := attr.Expr.Value(nil)
			diags = append(diags, d...)
			varVals[name] = val
			continue
		}
		if partial {
			varVals[name] = cty.UnknownVal(cty.String)
			continue
		}
		diags = append(diags, errDiag(fmt.Sprintf("variable %q has no default and no value was given (--var %s=...)", name, name), &v.def.DefRange))
	}
	if diags.HasErrors() {
		return &Result{Files: parser.Files()}, diags
	}

	// References between resources decide the evaluation order.
	for _, b := range blocks {
		for _, tr := range blockTraversals(b) {
			root := tr.RootName()
			if _, ok := opts.Registry[root]; !ok {
				continue // var, host, or an error evaluation reports
			}
			if len(tr) < 2 {
				continue
			}
			step, ok := tr[1].(hcl.TraverseAttr)
			if !ok {
				continue
			}
			addr := root + "." + step.Name
			if _, ok := byAddr[addr]; !ok {
				rng := tr.SourceRange()
				diags = append(diags, errDiag(fmt.Sprintf("reference to undeclared resource %s", addr), &rng))
				continue
			}
			if addr == b.address() {
				rng := tr.SourceRange()
				diags = append(diags, errDiag(fmt.Sprintf("%s refers to itself", addr), &rng))
				continue
			}
			if !slices.Contains(b.refs, addr) {
				b.refs = append(b.refs, addr)
			}
		}
	}
	order, err := evalOrder(blocks, byAddr)
	if err != nil {
		return &Result{Files: parser.Files()}, append(diags, errDiag(err.Error(), nil))
	}
	if diags.HasErrors() {
		return &Result{Files: parser.Files()}, diags
	}

	var host cty.Value
	if opts.Facts != nil {
		host = mustToCty(*opts.Facts)
	} else {
		host = cty.UnknownVal(mustImplied(facts.Facts{}))
	}

	g := &graph.Graph{}
	for _, b := range order {
		ctx := &hcl.EvalContext{
			Variables: map[string]cty.Value{"var": cty.ObjectVal(varVals), "host": host},
			Functions: functions(b.dir, partial),
		}
		byType := map[string]map[string]cty.Value{}
		for _, dep := range b.refs {
			db := byAddr[dep]
			if db.res == nil {
				rng := b.def.DefRange
				diags = append(diags, errDiag(fmt.Sprintf("%s refers to %s, which is disabled", b.address(), dep), &rng))
				continue
			}
			if byType[db.typ.Name] == nil {
				byType[db.typ.Name] = map[string]cty.Value{}
			}
			byType[db.typ.Name][db.name] = db.value
		}
		for t, m := range byType {
			ctx.Variables[t] = cty.ObjectVal(m)
		}
		d := evalBlock(b, ctx, byAddr, partial)
		diags = append(diags, d...)
	}
	// depends_on and triggers are not evaluation dependencies, so they are
	// checked once every block is evaluated.
	for _, b := range blocks {
		if b.res == nil {
			continue
		}
		for _, addr := range append(append([]string{}, b.res.DependsOn...), b.res.Triggers...) {
			if byAddr[addr].res == nil {
				diags = append(diags, errDiag(fmt.Sprintf("%s refers to %s, which is disabled", b.address(), addr), b.def.DefRange.Ptr()))
			}
		}
		g.Resources = append(g.Resources, *b.res)
	}
	return &Result{Graph: g, Files: parser.Files()}, diags
}

// blockTraversals returns every variable reference in a block, including
// its meta-arguments.
func blockTraversals(b *block) []hcl.Traversal {
	var out []hcl.Traversal
	if a, ok := b.meta.Attributes["when"]; ok {
		out = append(out, a.Expr.Variables()...)
	}
	if sb, ok := b.body.(*hclsyntax.Body); ok {
		for _, a := range sb.Attributes {
			out = append(out, a.Expr.Variables()...)
		}
	}
	return out
}

// evalOrder sorts blocks so each comes after the blocks it references.
func evalOrder(blocks []*block, byAddr map[string]*block) ([]*block, error) {
	state := map[*block]int{}
	var out []*block
	var visit func(b *block, path []string) error
	visit = func(b *block, path []string) error {
		switch state[b] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("reference cycle: %v", append(path, b.address()))
		}
		state[b] = 1
		for _, r := range b.refs {
			if err := visit(byAddr[r], append(path, b.address())); err != nil {
				return err
			}
		}
		state[b] = 2
		out = append(out, b)
		return nil
	}
	for _, b := range blocks {
		if err := visit(b, nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// evalBlock evaluates one resource block into b.res and b.value. A block
// whose `when` is false leaves b.res nil.
func evalBlock(b *block, ctx *hcl.EvalContext, byAddr map[string]*block, partial bool) hcl.Diagnostics {
	var diags hcl.Diagnostics

	if a, ok := b.meta.Attributes["when"]; ok {
		v, d := a.Expr.Value(ctx)
		diags = append(diags, d...)
		if d.HasErrors() {
			return diags
		}
		v, err := convert.Convert(v, cty.Bool)
		if err != nil || v.IsNull() {
			return append(diags, errDiag("when must be true or false", a.Expr.Range().Ptr()))
		}
		if !v.IsKnown() {
			// Only possible when checking without facts: check the block
			// as if it were enabled.
		} else if v.False() {
			return diags
		}
	}

	res := &graph.Resource{Type: b.typ.Name, Name: b.name}
	for _, kind := range []string{"depends_on", "triggers"} {
		a, ok := b.meta.Attributes[kind]
		if !ok {
			continue
		}
		addrs, d := addressList(a.Expr, byAddr)
		diags = append(diags, d...)
		if kind == "depends_on" {
			res.DependsOn = addrs
		} else {
			res.Triggers = addrs
			if !b.typ.Triggerable() {
				diags = append(diags, errDiag(fmt.Sprintf("%s resources have no trigger action, so triggers does nothing", b.typ.Name), a.Expr.Range().Ptr()))
			}
		}
	}
	for _, r := range b.refs {
		if !slices.Contains(res.DependsOn, r) {
			res.DependsOn = append(res.DependsOn, r)
		}
	}
	sort.Strings(res.DependsOn)

	for _, lb := range b.meta.Blocks {
		lc, d := lb.Body.Content(lifecycleSchema)
		diags = append(diags, d...)
		if a, ok := lc.Attributes["prevent_destroy"]; ok {
			var v bool
			diags = append(diags, decodeLiteral(a, cty.Bool, &v)...)
			res.Lifecycle.PreventDestroy = v
		}
		if a, ok := lc.Attributes["on_remove"]; ok {
			var v string
			diags = append(diags, decodeLiteral(a, cty.String, &v)...)
			if v != graph.OnRemoveDelete && v != graph.OnRemoveForget {
				diags = append(diags, errDiag(fmt.Sprintf("on_remove must be %q or %q", graph.OnRemoveDelete, graph.OnRemoveForget), a.Expr.Range().Ptr()))
			}
			res.Lifecycle.OnRemove = v
		}
		if a, ok := lc.Attributes["ignore_changes"]; ok {
			var v []string
			diags = append(diags, decodeLiteral(a, cty.List(cty.String), &v)...)
			res.Lifecycle.IgnoreChanges = v
		}
	}

	// The spec.
	fields := resource.Fields(b.typ.SpecType)
	schema := &hcl.BodySchema{}
	for _, f := range fields {
		schema.Attributes = append(schema.Attributes, hcl.AttributeSchema{Name: f.Name, Required: f.Required})
	}
	content, d := b.body.Content(schema)
	diags = append(diags, d...)
	if d.HasErrors() {
		return diags
	}
	spec := reflect.New(b.typ.SpecType)
	attrs := map[string]cty.Value{}
	known := true
	for _, f := range fields {
		a, ok := content.Attributes[f.Name]
		if !ok {
			attrs[f.Name] = cty.NullVal(f.Type)
			continue
		}
		v, d := a.Expr.Value(ctx)
		diags = append(diags, d...)
		if d.HasErrors() {
			return diags
		}
		v, err := convert.Convert(v, f.Type)
		if err != nil {
			return append(diags, errDiag(fmt.Sprintf("%s: %s", f.Name, err), a.Expr.Range().Ptr()))
		}
		attrs[f.Name] = v
		if !v.IsWhollyKnown() {
			known = false
			continue
		}
		if v.IsNull() {
			continue
		}
		if err := gocty.FromCtyValue(v, spec.Elem().Field(f.Index).Addr().Interface()); err != nil {
			return append(diags, errDiag(fmt.Sprintf("%s: %s", f.Name, err), a.Expr.Range().Ptr()))
		}
	}

	if !known {
		if !partial {
			return append(diags, errDiag("value is unknown", b.def.DefRange.Ptr()))
		}
		// Checking without facts: the spec cannot be finished, but
		// references to it still type-check.
		b.value = cty.ObjectVal(attrs)
		b.res = res
		return diags
	}

	raw, err := json.Marshal(spec.Interface())
	if err != nil {
		return append(diags, errDiag(err.Error(), b.def.DefRange.Ptr()))
	}
	// Decoding normalizes the spec: defaults and checks.
	norm, err := b.typ.Decode(raw)
	if err != nil {
		return append(diags, errDiag(fmt.Sprintf("%s: %s", b.address(), err), b.def.DefRange.Ptr()))
	}
	if raw, err = json.Marshal(norm); err != nil {
		return append(diags, errDiag(err.Error(), b.def.DefRange.Ptr()))
	}
	res.Spec = raw
	// References see the normalized spec, defaults included.
	for _, f := range fields {
		v, err := gocty.ToCtyValue(reflect.ValueOf(norm).Elem().Field(f.Index).Interface(), f.Type)
		if err != nil {
			return append(diags, errDiag(err.Error(), b.def.DefRange.Ptr()))
		}
		attrs[f.Name] = v
	}
	b.value = cty.ObjectVal(attrs)
	b.res = res
	return diags
}

// addressList reads a list of resource references, such as
// [file.caddyfile, directory.sites].
func addressList(expr hcl.Expression, byAddr map[string]*block) ([]string, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	exprs, d := hcl.ExprList(expr)
	diags = append(diags, d...)
	var out []string
	for _, e := range exprs {
		tr, d := hcl.AbsTraversalForExpr(e)
		if d.HasErrors() || len(tr) != 2 {
			diags = append(diags, errDiag("expected a resource reference, such as file.caddyfile", e.Range().Ptr()))
			continue
		}
		step, _ := tr[1].(hcl.TraverseAttr)
		addr := tr.RootName() + "." + step.Name
		if _, ok := byAddr[addr]; !ok {
			diags = append(diags, errDiag(fmt.Sprintf("reference to undeclared resource %s", addr), e.Range().Ptr()))
			continue
		}
		out = append(out, addr)
	}
	return out, diags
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

func errDiag(msg string, rng *hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: msg, Subject: rng}
}

// mustToCty converts a Go value through JSON, so field names follow the
// json tags.
func mustToCty(v any) cty.Value {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	ty, err := ctyjson.ImpliedType(raw)
	if err != nil {
		panic(err)
	}
	val, err := ctyjson.Unmarshal(raw, ty)
	if err != nil {
		panic(err)
	}
	return val
}

func mustImplied(v any) cty.Type { return mustToCty(v).Type() }
