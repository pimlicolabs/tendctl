package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// scope is what the files of a config declare, by name. The config that is run
// has one, and each call of a module has its own.
type scope struct {
	module *module
	// call is the call that makes it, or nil for the config that is run, and
	// path the address of the call without the keys of copies.
	call *moduleCall
	path string

	vars    map[string]*variable
	locals  map[string]*local
	blocks  map[string]*block // by type and name, such as file.caddyfile
	calls   map[string]*moduleCall
	outputs map[string]*output
	// nodes holds all of these, in the order in which they are evaluated when
	// nothing else matters, and declared the blocks and the calls as written.
	nodes, declared []node
	// imports and removed are blocks that name resources; nothing refers to
	// them.
	imports, removed []*hcl.Block

	// frames are what it evaluates to: one for each copy of the call.
	frames []*frame
}

// node is a declaration that others can refer to.
type node interface {
	declaration() *decl
	// eval evaluates it in f, a frame of its scope.
	eval(l *loader, f *frame) hcl.Diagnostics
}

// decl is what every node has.
type decl struct {
	scope *scope
	// name is how expressions in its scope refer to it, such as var.domain,
	// local.sites, file.caddyfile or module.caddy. That of an output is what
	// follows the call's in the scope of the caller.
	name string
	rng  hcl.Range
	// source is the file that its expressions are in: for a variable that a
	// call sets, that of the call.
	source *source
	// uses holds what its expressions refer to, in the order written, and
	// needs the nodes that must be evaluated first.
	uses  []use
	needs []node
}

func (d *decl) declaration() *decl { return d }

// path is the name of d in the whole config, without the keys of copies.
func (d *decl) path() string { return join(d.scope.path, d.name) }

// join puts the address of a module in front of a name.
func join(module, name string) string {
	if module == "" {
		return name
	}
	return module + "." + name
}

// local is one attribute of a locals block.
type local struct {
	decl
	label string
	expr  hcl.Expression
}

// declare reads the config that is run and the modules it calls, and declares
// what is in them.
func (l *loader) declare() {
	var dirs []*directory
	for _, path := range l.Dirs {
		dir, err := openDirectory(path)
		if err != nil {
			l.fail(errDiag(fmt.Sprintf("config directory %s: %v", path, err), nil))
			return
		}
		dirs = append(dirs, dir)
	}
	m := l.readModule(dirs, func(dir *directory) map[string]function.Function { return Functions(dir.path, l.partial) })
	if m != nil {
		l.root = l.declareScope(m, nil)
	}
}

// newScope is the one place that makes a scope: that of m, for a call or for
// the config that is run. Nothing is declared in it yet.
func (l *loader) newScope(m *module, c *moduleCall) *scope {
	s := &scope{
		module: m, call: c,
		vars: map[string]*variable{}, locals: map[string]*local{}, blocks: map[string]*block{},
		calls: map[string]*moduleCall{}, outputs: map[string]*output{},
	}
	if c != nil {
		s.path = c.path()
	}
	l.scopes = append(l.scopes, s)
	return s
}

// declareScope declares what is in m, for a call or for the config that is run.
func (l *loader) declareScope(m *module, c *moduleCall) *scope {
	s := l.newScope(m, c)
	for _, f := range m.files {
		schema := m.schema
		if c != nil {
			schema = l.checkModule(m, f)
		}
		content, diags := f.Body.Content(schema)
		l.fail(diags...)
		for _, def := range content.Blocks {
			l.declareBlock(s, f, def)
		}
	}
	s.collectNodes()
	return s
}

// collectNodes fills s.nodes, once everything is declared.
func (s *scope) collectNodes() {
	for _, name := range slices.Sorted(maps.Keys(s.vars)) {
		s.nodes = append(s.nodes, s.vars[name])
	}
	for _, name := range slices.Sorted(maps.Keys(s.locals)) {
		s.nodes = append(s.nodes, s.locals[name])
	}
	s.nodes = append(s.nodes, s.declared...)
	for _, name := range slices.Sorted(maps.Keys(s.outputs)) {
		s.nodes = append(s.nodes, s.outputs[name])
	}
}

// declareBlock declares one top-level block of a file.
func (l *loader) declareBlock(s *scope, f *source, def *hcl.Block) {
	switch def.Type {
	case providerBlock.Type:
		return // loadProviders read it
	case "locals":
		l.declareLocals(s, f, def)
		return
	case "import":
		s.imports = append(s.imports, def)
		return
	case "removed":
		s.removed = append(s.removed, def)
		return
	}
	name := def.Labels[0]
	if !hclsyntax.ValidIdentifier(name) {
		l.fail(errDiag(fmt.Sprintf("%q is not a valid name: use letters, digits, _ and -", name), &def.LabelRanges[0]))
		return
	}
	d := decl{scope: s, rng: def.DefRange, source: f}
	switch def.Type {
	case "variable":
		if prev, ok := s.vars[name]; ok {
			l.fail(errDiag(fmt.Sprintf("variable %q is already declared at %s", name, prev.rng), &def.DefRange))
			return
		}
		s.vars[name] = l.declareVariable(name, d, def)
	case "output":
		if prev, ok := s.outputs[name]; ok {
			l.fail(errDiag(fmt.Sprintf("output %q is already declared at %s", name, prev.rng), &def.DefRange))
			return
		}
		s.outputs[name] = l.declareOutput(name, d, def)
	case "module":
		if prev, ok := s.calls[name]; ok {
			l.fail(errDiag(fmt.Sprintf("module %q is already declared at %s", name, prev.rng), &def.DefRange))
			return
		}
		c := &moduleCall{decl: d, label: name}
		c.name = c.step().String()
		s.calls[name] = c
		s.declared = append(s.declared, c)
		l.declareCall(c, def)
	default:
		d.name = graph.Step{Type: def.Type, Name: name}.String()
		if prev, ok := s.blocks[d.name]; ok {
			l.fail(errDiag(fmt.Sprintf("%s is already declared at %s", d.name, prev.rng), &def.DefRange))
			return
		}
		if def.Type == "exec" {
			src := *f
			src.functions = maps.Clone(f.functions)
			src.functions["ephemeral"] = ephemeralFunc
			d.source = &src
		}
		b := &block{decl: d, typ: s.module.types[def.Type], label: name}
		var diags hcl.Diagnostics
		b.meta, b.body, diags = def.Body.PartialContent(metaSchema(b.typ))
		l.fail(diags...)
		s.blocks[d.name] = b
		s.declared = append(s.declared, b)
	}
}

func (l *loader) declareLocals(s *scope, f *source, def *hcl.Block) {
	attrs, diags := def.Body.JustAttributes()
	l.fail(diags...)
	for _, a := range inOrder(attrs) {
		if prev, ok := s.locals[a.Name]; ok {
			l.fail(errDiag(fmt.Sprintf("local %q is already declared at %s", a.Name, prev.rng), &a.Range))
			continue
		}
		s.locals[a.Name] = &local{decl{scope: s, name: "local." + a.Name, rng: a.Range, source: f}, a.Name, a.Expr}
	}
}

// Locals evaluates the locals blocks of a file that is not a config, which can
// call fns and refer only to each other. It returns them by name, or nil after
// an error.
func Locals(f *hcl.File, blocks hcl.Blocks, fns map[string]function.Function) (map[string]cty.Value, hcl.Diagnostics) {
	l := newLoader(Options{})
	l.root = l.newScope(&module{}, nil)
	for _, def := range blocks {
		l.declareLocals(l.root, &source{File: f, functions: fns}, def)
	}
	l.root.collectNodes()
	for _, phase := range []func(){l.link, l.evaluate} {
		if phase(); l.diags.HasErrors() {
			return nil, l.diags
		}
	}
	values := map[string]cty.Value{}
	for name, o := range l.root.locals {
		values[name] = l.root.frames[0].values[o].Value
	}
	return values, l.diags
}

// inOrder returns the attributes of a body as they are written.
func inOrder(attrs hcl.Attributes) []*hcl.Attribute {
	return slices.SortedFunc(maps.Values(attrs), func(a, b *hcl.Attribute) int {
		return a.Range.Start.Byte - b.Range.Start.Byte
	})
}
