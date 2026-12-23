// Package config loads HCL configs into a graph.
//
// A config is one or more directories of *.hcl files, loaded together into
// one graph: a shared base plus per-host or per-person directories. Top-level
// blocks are `variable "name" {}`, `locals {}`, `provider "name" {}`,
// `<resource type> "name" {}`, `import {}` and `removed {}`.
// Expressions may refer to var.<name>, local.<name>, host.<fact>,
// <type>.<name>.<attribute> and, in a block with for_each, each.key and
// each.value. An instance of a for_each block is <type>.<name>["<key>"].
package config

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/gocty"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Options says what to load and with which inputs.
type Options struct {
	Dirs []string
	// Vars sets variables; each must be declared by the config.
	Vars map[string]string
	// EnvVars sets variables from the environment (the CLI reads
	// TEND_VAR_<name>). Vars take precedence, and values for variables the
	// config does not declare are ignored.
	EnvVars  map[string]string
	Registry resource.Registry
	// Providers gives the types of a provider that the config declares. Nil
	// means there are none to declare.
	Providers func(name string) (resource.Registry, error)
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
		{Name: "triggered_by"},
		{Name: "triggers"},
		{Name: "when"},
		{Name: "for_each"},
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

var importSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "to", Required: true},
		{Name: "id"},
	},
}

var removedSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "from", Required: true},
		{Name: "on_remove", Required: true},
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
	typ  *resource.Type
	name string
	dir  string
	def  *hcl.Block
	body hcl.Body // the block body without meta-arguments
	meta *hcl.BodyContent
	refs []string // block addresses referenced from expressions
	// byAddr holds every block of the config, by address.
	byAddr map[string]*block
	// disabledRefs lists referenced blocks whose `when` is false: an error
	// unless this block is disabled too.
	disabledRefs []string
	// forEach is set for a block with for_each; unknownForEach when its
	// value is unknown because the config is only checked.
	forEach, unknownForEach bool
	// instances holds the block's resources: one, or none when `when` is
	// false, or one per for_each key.
	instances []*graph.Resource
	// disabled holds the addresses of the block's instances whose `when`
	// is false.
	disabled []string
	// triggers lists the addresses that the block triggers, the same for
	// every instance.
	triggers []string
	// lifecycle is the block's lifecycle, the same for every instance.
	lifecycle graph.Lifecycle
	// value is what expressions see: the instance's attributes, or for a
	// for_each block an object of instances by key.
	value cty.Value
}

// enabled reports whether expressions may refer to the block.
func (b *block) enabled() bool { return b.forEach || len(b.instances) > 0 }

func (b *block) address() string { return b.typ.Name + "." + b.name }

// Load parses and evaluates the config.
func Load(opts Options) (*Result, hcl.Diagnostics) {
	parser := hclparse.NewParser()
	var diags hcl.Diagnostics
	partial := opts.Facts == nil

	top := &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "variable", LabelNames: []string{"name"}},
		{Type: "locals"},
		{Type: "import"},
		{Type: "removed"},
		providerBlock,
	}}
	files, d := parseDirs(parser, opts.Dirs)
	diags = append(diags, d...)
	if files == nil {
		return nil, diags
	}
	// The types come first: they say which blocks a config can have.
	providerOf, d := loadProviders(&opts, files)
	diags = append(diags, d...)
	if d.HasErrors() {
		return &Result{Files: parser.Files()}, diags
	}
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
	locals := map[string]localDef{}
	var blocks []*block
	byAddr := map[string]*block{}
	var imports, removed []*hcl.Block

	for _, f := range files {
		diags = append(diags, numberTexts(f.File)...)
		content, d := f.Body.Content(top)
		diags = append(diags, d...)
		for _, def := range content.Blocks {
			if def.Type == "locals" {
				attrs, d := def.Body.JustAttributes()
				diags = append(diags, d...)
				for name, a := range attrs {
					if prev, ok := locals[name]; ok {
						diags = append(diags, errDiag(fmt.Sprintf("local %q is already declared at %s", name, prev.attr.Range), &a.Range))
						continue
					}
					locals[name] = localDef{attr: a, dir: filepath.Dir(f.path)}
				}
				continue
			}
			if def.Type == "import" {
				imports = append(imports, def)
				continue
			}
			if def.Type == "removed" {
				removed = append(removed, def)
				continue
			}
			if def.Type == providerBlock.Type {
				continue // loadProviders read it
			}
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
			b := &block{typ: opts.Registry[def.Type], name: name, dir: filepath.Dir(f.path), def: def, byAddr: byAddr}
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
		if given, ok := opts.EnvVars[name]; ok {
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
		diags = append(diags, errDiag(fmt.Sprintf("variable %q has no default and no value was given (--var %s=... or TEND_VAR_%s)", name, name, name), &v.def.DefRange))
	}
	if diags.HasErrors() {
		return &Result{Files: parser.Files()}, diags
	}

	host := cty.UnknownVal(hostType)
	if opts.Facts != nil {
		var err error
		if host, err = hostValue(*opts.Facts); err != nil {
			return &Result{Files: parser.Files()}, append(diags, errDiag(err.Error(), nil))
		}
	}
	localVals, d := evalLocals(locals, cty.ObjectVal(varVals), host, opts.Registry, partial)
	diags = append(diags, d...)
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

	for _, b := range order {
		ctx := &hcl.EvalContext{
			Variables: map[string]cty.Value{"var": cty.ObjectVal(varVals), "local": localVals, "host": host},
			Functions: functions(b.dir, partial),
		}
		byType := map[string]map[string]cty.Value{}
		for _, dep := range b.refs {
			db := byAddr[dep]
			if !db.enabled() {
				b.disabledRefs = append(b.disabledRefs, dep)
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
		diags = append(diags, evalBlock(b, ctx, partial)...)
	}
	if diags.HasErrors() {
		return &Result{Files: parser.Files()}, diags
	}

	// depends_on, triggered_by and triggers are not evaluation
	// dependencies, so they are resolved once every block is evaluated. A
	// for_each block stays its own address, which stands for its instances
	// (graph.Names): listing them in every resource that depends on it would
	// make the graph and the state grow with their product. A disabled block
	// or instance adds nothing: ordering after it, or being triggered by it,
	// is a no-op, which lets a resource depend on an optional one, such as
	// the package of each distribution family. These lists carry no values,
	// unlike references from attributes, which stay errors.
	instances, disabled := map[string]bool{}, map[string]bool{}
	for _, b := range blocks {
		for _, r := range b.instances {
			instances[r.Address()] = true
		}
		for _, addr := range b.disabled {
			disabled[addr] = true
		}
	}
	resolve := func(b *block, raw []string) []string {
		var out []string
		for _, addr := range raw {
			if blockAddr, _, indexed := strings.Cut(addr, "["); indexed {
				switch {
				case disabled[addr]:
					continue
				case !instances[addr] && !byAddr[blockAddr].unknownForEach:
					diags = append(diags, errDiag(fmt.Sprintf("%s refers to %s, which does not exist", b.address(), addr), b.def.DefRange.Ptr()))
				}
				out = append(out, addr)
				continue
			}
			if len(byAddr[addr].instances) > 0 {
				out = append(out, addr)
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	// The graph has one direction: what a block triggers is triggered by it.
	for _, b := range blocks {
		if len(b.instances) == 0 {
			continue
		}
		for _, addr := range resolve(b, b.triggers) {
			blockAddr, _, indexed := strings.Cut(addr, "[")
			for _, r := range byAddr[blockAddr].instances {
				if !indexed || r.Address() == addr {
					r.TriggeredBy = append(r.TriggeredBy, b.address())
				}
			}
		}
	}
	g := &graph.Graph{}
	for _, b := range blocks {
		for _, r := range b.instances {
			r.DependsOn = resolve(b, append(r.DependsOn, b.refs...))
			r.TriggeredBy = resolve(b, r.TriggeredBy)
			g.Resources = append(g.Resources, *r)
			if p := providerOf[r.Type]; p != "" && !slices.Contains(g.Providers, p) {
				g.Providers = append(g.Providers, p)
			}
		}
	}
	g.Imports, d = evalImports(imports, byAddr)
	diags = append(diags, d...)
	g.Removed, d = evalRemoved(removed, blocks, byAddr, opts.Registry)
	diags = append(diags, d...)
	return &Result{Graph: g, Files: parser.Files()}, diags
}

// evalImports reads the import blocks. One of a for_each block covers every
// instance; one of a resource whose `when` is false covers none.
func evalImports(defs []*hcl.Block, byAddr map[string]*block) ([]graph.Import, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	var out []graph.Import
	seen := map[string]bool{}
	for _, def := range defs {
		body, d := def.Body.Content(importSchema)
		diags = append(diags, d...)
		if d.HasErrors() {
			continue
		}
		to := body.Attributes["to"]
		addr, ok := referenceAddress(to.Expr)
		if !ok {
			diags = append(diags, errDiag(notReference, to.Expr.Range().Ptr()))
			continue
		}
		blockAddr, _, indexed := strings.Cut(addr, "[")
		b := byAddr[blockAddr]
		if b == nil {
			diags = append(diags, errDiag(fmt.Sprintf("import of undeclared resource %s", blockAddr), to.Expr.Range().Ptr()))
			continue
		}
		var id string
		if a, ok := body.Attributes["id"]; ok {
			diags = append(diags, decodeLiteral(a, cty.String, &id)...)
			if err := b.typ.CheckImport(resource.Import{ID: id}); err != nil {
				diags = append(diags, errDiag(err.Error(), a.Expr.Range().Ptr()))
			}
			if b.forEach && !indexed {
				diags = append(diags, errDiag(fmt.Sprintf("%s has for_each, and an id names one thing: import each instance by its own address", blockAddr), a.Expr.Range().Ptr()))
			}
		}
		found := b.unknownForEach || slices.Contains(b.disabled, addr)
		for _, r := range b.instances {
			if indexed && r.Address() != addr {
				continue
			}
			found = true
			if seen[r.Address()] {
				diags = append(diags, errDiag(fmt.Sprintf("%s is imported twice", r.Address()), def.DefRange.Ptr()))
				continue
			}
			seen[r.Address()] = true
			out = append(out, graph.Import{To: r.Address(), ID: id})
		}
		if indexed && !found {
			diags = append(diags, errDiag(fmt.Sprintf("import of %s, which does not exist", addr), to.Expr.Range().Ptr()))
		}
	}
	return out, diags
}

// evalRemoved reads the removed blocks, and the on_remove of the resources
// still in the config of which this host has no instance, or fewer than it
// had: `when` is false, or a key left for_each.
func evalRemoved(defs []*hcl.Block, blocks []*block, byAddr map[string]*block, reg resource.Registry) ([]graph.Removed, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	var out []graph.Removed
	seen := map[string]bool{}
	for _, def := range defs {
		body, d := def.Body.Content(removedSchema)
		diags = append(diags, d...)
		if d.HasErrors() {
			continue
		}
		from := body.Attributes["from"]
		addr, ok := referenceAddress(from.Expr)
		if !ok {
			diags = append(diags, errDiag(notReference, from.Expr.Range().Ptr()))
			continue
		}
		blockAddr, _, indexed := strings.Cut(addr, "[")
		typ, _, _ := strings.Cut(blockAddr, ".")
		if _, ok := reg[typ]; !ok {
			diags = append(diags, errDiag(fmt.Sprintf("unknown resource type %q (a type of a provider needs its provider block until the removal is applied)", typ), from.Expr.Range().Ptr()))
			continue
		}
		if b := byAddr[blockAddr]; b != nil {
			there := slices.ContainsFunc(b.instances, func(r *graph.Resource) bool { return r.Address() == addr })
			if !indexed || there {
				diags = append(diags, errDiag(fmt.Sprintf("%s is still in the config, at %s: delete it there, or set on_remove in its lifecycle block", addr, b.def.DefRange), from.Expr.Range().Ptr()))
				continue
			}
		}
		if seen[addr] {
			diags = append(diags, errDiag(fmt.Sprintf("%s has two removed blocks", addr), def.DefRange.Ptr()))
			continue
		}
		seen[addr] = true
		var on string
		a := body.Attributes["on_remove"]
		diags = append(diags, decodeLiteral(a, cty.String, &on)...)
		if !graph.ValidOnRemove(on) {
			diags = append(diags, errDiag(graph.OnRemoveHelp, a.Expr.Range().Ptr()))
		}
		out = append(out, graph.Removed{From: addr, OnRemove: on})
	}
	for _, b := range blocks {
		if b.lifecycle.OnRemove != "" && (b.forEach || len(b.instances) == 0) {
			out = append(out, graph.Removed{From: b.address(), OnRemove: b.lifecycle.OnRemove})
		}
	}
	return out, diags
}

// localDef is one attribute of a locals block.
type localDef struct {
	attr *hcl.Attribute
	dir  string
}

// evalLocals evaluates locals in the order they refer to each other. They
// may use variables, host facts and other locals, not resources.
func evalLocals(defs map[string]localDef, vars, host cty.Value, reg resource.Registry, partial bool) (cty.Value, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	vals := map[string]cty.Value{}
	state := map[string]int{}
	var visit func(name string, path []string)
	visit = func(name string, path []string) {
		switch state[name] {
		case 2:
			return
		case 1:
			diags = append(diags, errDiag(fmt.Sprintf("local reference cycle: %v", append(path, name)), defs[name].attr.Range.Ptr()))
			return
		}
		state[name] = 1
		def := defs[name]
		for _, tr := range def.attr.Expr.Variables() {
			root := tr.RootName()
			if _, ok := reg[root]; ok {
				rng := tr.SourceRange()
				diags = append(diags, errDiag("locals cannot refer to resources", &rng))
				continue
			}
			if root != "local" || len(tr) < 2 {
				continue
			}
			step, ok := tr[1].(hcl.TraverseAttr)
			if !ok {
				continue
			}
			if _, ok := defs[step.Name]; !ok {
				rng := tr.SourceRange()
				diags = append(diags, errDiag(fmt.Sprintf("reference to undeclared local %q", step.Name), &rng))
				continue
			}
			visit(step.Name, append(path, name))
		}
		state[name] = 2
		if diags.HasErrors() {
			return
		}
		ctx := &hcl.EvalContext{
			Variables: map[string]cty.Value{"var": vars, "host": host, "local": cty.ObjectVal(vals)},
			Functions: functions(def.dir, partial),
		}
		v, d := def.attr.Expr.Value(ctx)
		diags = append(diags, d...)
		vals[name] = v
	}
	names := make([]string, 0, len(defs))
	for n := range defs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		visit(n, nil)
	}
	return cty.ObjectVal(vals), diags
}

// blockTraversals returns every variable reference in a block, including
// its meta-arguments.
func blockTraversals(b *block) []hcl.Traversal {
	var out []hcl.Traversal
	for _, name := range []string{"when", "for_each"} {
		if a, ok := b.meta.Attributes[name]; ok {
			out = append(out, a.Expr.Variables()...)
		}
	}
	if sb, ok := b.body.(*hclsyntax.Body); ok {
		// The body still holds the meta-arguments, hidden from Content.
		for name, a := range sb.Attributes {
			if _, meta := b.meta.Attributes[name]; !meta {
				out = append(out, a.Expr.Variables()...)
			}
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

// evalBlock evaluates one resource block into its instances and value.
func evalBlock(b *block, ctx *hcl.EvalContext, partial bool) hcl.Diagnostics {
	diags := evalLifecycle(b)
	a, ok := b.meta.Attributes["for_each"]
	if !ok {
		res, val, d := evalInstance(b, ctx, b.name, partial)
		if res != nil {
			b.instances, b.value = []*graph.Resource{res}, val
		}
		return append(diags, d...)
	}
	b.forEach = true
	v, d := a.Expr.Value(ctx)
	diags = append(diags, d...)
	if diags.HasErrors() {
		return diags
	}
	if !v.IsWhollyKnown() {
		if !partial {
			return append(diags, errDiag("for_each value is unknown", a.Expr.Range().Ptr()))
		}
		// Checking without facts: check one instance with unknown keys.
		b.unknownForEach, b.value = true, cty.DynamicVal
		ictx := ctx.NewChild()
		ictx.Variables = map[string]cty.Value{"each": cty.ObjectVal(map[string]cty.Value{
			"key": cty.UnknownVal(cty.String), "value": cty.DynamicVal,
		})}
		_, _, d := evalInstance(b, ictx, b.name, partial)
		return append(diags, d...)
	}
	keys, vals, err := forEachItems(v)
	if err != nil {
		return append(diags, errDiag("for_each: "+err.Error(), a.Expr.Range().Ptr()))
	}
	objs := map[string]cty.Value{}
	for i, k := range keys {
		ictx := ctx.NewChild()
		ictx.Variables = map[string]cty.Value{"each": cty.ObjectVal(map[string]cty.Value{
			"key": cty.StringVal(k), "value": vals[i],
		})}
		res, val, d := evalInstance(b, ictx, b.name+"["+strconv.Quote(k)+"]", partial)
		diags = append(diags, d...)
		if res != nil {
			b.instances = append(b.instances, res)
			objs[k] = val
		}
	}
	b.value = cty.ObjectVal(objs)
	return diags
}

// evalLifecycle reads the lifecycle block, which depends on nothing: it is
// known for a block without instances too.
func evalLifecycle(b *block) hcl.Diagnostics {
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

// forEachItems lists the keys and values of a for_each value: a map or
// object, or a set or list of strings, whose elements are both key and value.
func forEachItems(v cty.Value) ([]string, []cty.Value, error) {
	if v.IsNull() {
		return nil, nil, fmt.Errorf("must not be null")
	}
	ty := v.Type()
	var keys []string
	var vals []cty.Value
	switch {
	case ty.IsMapType() || ty.IsObjectType():
		for it := v.ElementIterator(); it.Next(); {
			k, val := it.Element()
			keys, vals = append(keys, k.AsString()), append(vals, val)
		}
	case ty.IsSetType() || ty.IsListType() || ty.IsTupleType():
		seen := map[string]bool{}
		for it := v.ElementIterator(); it.Next(); {
			_, val := it.Element()
			sv, err := convert.Convert(val, cty.String)
			if err != nil || sv.IsNull() {
				return nil, nil, fmt.Errorf("a list or set must hold strings; use a map for other values")
			}
			k := sv.AsString()
			if seen[k] {
				return nil, nil, fmt.Errorf("%q appears twice", k)
			}
			seen[k] = true
			keys, vals = append(keys, k), append(vals, sv)
		}
	default:
		return nil, nil, fmt.Errorf("must be a map, or a set or list of strings, not %s", ty.FriendlyName())
	}
	return keys, vals, nil
}

// evalInstance evaluates one instance of a block. It returns a nil resource
// when the instance's `when` is false.
func evalInstance(b *block, ctx *hcl.EvalContext, name string, partial bool) (*graph.Resource, cty.Value, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	none := cty.NilVal

	if a, ok := b.meta.Attributes["when"]; ok {
		v, d := a.Expr.Value(ctx)
		diags = append(diags, d...)
		if d.HasErrors() {
			return nil, none, diags
		}
		v, err := convert.Convert(v, cty.Bool)
		if err != nil || v.IsNull() {
			return nil, none, append(diags, errDiag("when must be true or false", a.Expr.Range().Ptr()))
		}
		if !v.IsKnown() {
			// Only possible when checking without facts: check the block
			// as if it were enabled.
		} else if v.False() {
			b.disabled = append(b.disabled, b.typ.Name+"."+name)
			return nil, none, diags
		}
	}
	if len(b.disabledRefs) > 0 {
		return nil, none, append(diags, errDiag(fmt.Sprintf("%s refers to %s, which is disabled", b.address(), strings.Join(b.disabledRefs, ", ")), b.def.DefRange.Ptr()))
	}

	res := &graph.Resource{Type: b.typ.Name, Name: name, Lifecycle: b.lifecycle}
	for _, kind := range []string{"depends_on", "triggered_by", "triggers"} {
		a, ok := b.meta.Attributes[kind]
		if !ok {
			continue
		}
		addrs, d := addressList(a.Expr, b.byAddr)
		diags = append(diags, d...)
		switch kind {
		case "depends_on":
			res.DependsOn = addrs
		case "triggered_by":
			res.TriggeredBy = addrs
			if !b.typ.Triggerable() {
				diags = append(diags, errDiag(fmt.Sprintf("%s resources have no trigger action, so triggered_by does nothing", b.typ.Name), a.Expr.Range().Ptr()))
			}
		case "triggers":
			b.triggers = addrs
			for _, addr := range addrs {
				blockAddr, _, _ := strings.Cut(addr, "[")
				if typ := b.byAddr[blockAddr].typ; !typ.Triggerable() {
					diags = append(diags, errDiag(fmt.Sprintf("%s resources have no trigger action, so %s cannot trigger %s; to react to its changes, list it in triggered_by", typ.Name, b.address(), addr), a.Expr.Range().Ptr()))
				}
			}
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
		return nil, none, diags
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
			return nil, none, diags
		}
		v, err := convert.Convert(v, f.Type)
		if err != nil {
			return nil, none, append(diags, errDiag(fmt.Sprintf("%s: %s", f.Name, err), a.Expr.Range().Ptr()))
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
			return nil, none, append(diags, errDiag(fmt.Sprintf("%s: %s", f.Name, err), a.Expr.Range().Ptr()))
		}
	}

	if !known {
		if !partial {
			return nil, none, append(diags, errDiag("value is unknown", b.def.DefRange.Ptr()))
		}
		// Checking without facts: the spec cannot be finished, but
		// references to it still type-check.
		return res, cty.ObjectVal(attrs), diags
	}

	raw, err := json.Marshal(spec.Interface())
	if err != nil {
		return nil, none, append(diags, errDiag(err.Error(), b.def.DefRange.Ptr()))
	}
	// Decoding normalizes the spec: defaults and checks.
	norm, err := b.typ.Decode(raw)
	if err != nil {
		return nil, none, append(diags, errDiag(fmt.Sprintf("%s: %s", b.address(), err), b.def.DefRange.Ptr()))
	}
	if raw, err = json.Marshal(norm); err != nil {
		return nil, none, append(diags, errDiag(err.Error(), b.def.DefRange.Ptr()))
	}
	res.Spec = raw
	// References see the normalized spec, defaults included.
	for _, f := range fields {
		v, err := gocty.ToCtyValue(reflect.ValueOf(norm).Elem().Field(f.Index).Interface(), f.Type)
		if err != nil {
			return nil, none, append(diags, errDiag(err.Error(), b.def.DefRange.Ptr()))
		}
		attrs[f.Name] = v
	}
	return res, cty.ObjectVal(attrs), diags
}

// addressList reads a list of resource references, such as
// [file.caddyfile, file.site["code"]]: a block, meaning all its instances,
// or one instance of a for_each block. Load checks they exist.
func addressList(expr hcl.Expression, byAddr map[string]*block) ([]string, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	exprs, d := hcl.ExprList(expr)
	diags = append(diags, d...)
	var out []string
	for _, e := range exprs {
		addr, ok := referenceAddress(e)
		if !ok {
			diags = append(diags, errDiag(notReference, e.Range().Ptr()))
			continue
		}
		blockAddr, _, _ := strings.Cut(addr, "[")
		if _, ok := byAddr[blockAddr]; !ok {
			diags = append(diags, errDiag(fmt.Sprintf("reference to undeclared resource %s", blockAddr), e.Range().Ptr()))
			continue
		}
		out = append(out, addr)
	}
	return out, diags
}

const notReference = `expected a resource reference, such as file.caddyfile or file.site["code"]`

func referenceAddress(e hcl.Expression) (string, bool) {
	tr, d := hcl.AbsTraversalForExpr(e)
	if d.HasErrors() || len(tr) < 2 || len(tr) > 3 {
		return "", false
	}
	step, ok := tr[1].(hcl.TraverseAttr)
	if !ok {
		return "", false
	}
	addr := tr.RootName() + "." + step.Name
	if len(tr) == 3 {
		idx, ok := tr[2].(hcl.TraverseIndex)
		if !ok || idx.Key.Type() != cty.String {
			return "", false
		}
		addr += "[" + strconv.Quote(idx.Key.AsString()) + "]"
	}
	return addr, true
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
