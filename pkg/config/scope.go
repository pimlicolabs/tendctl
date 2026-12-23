package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// scope is what the files of a config declare, by name.
type scope struct {
	module *module
	vars   map[string]*variable
	locals map[string]*local
	blocks map[string]*block // by type and name, such as file.caddyfile
	// nodes holds all of these, in the order in which they are evaluated when
	// nothing else matters, and resources only the blocks, as declared.
	nodes     []node
	resources []*block
	// imports and removed are blocks that name resources; nothing refers to
	// them.
	imports, removed []*hcl.Block
	frame            *frame
}

// node is a declaration that has a value and can refer to others.
type node interface {
	declaration() *decl
	// eval evaluates it in f.
	eval(l *loader, f *frame) hcl.Diagnostics
}

// decl is what every node has.
type decl struct {
	// name is how expressions refer to it, such as var.domain, local.sites or
	// file.caddyfile.
	name string
	rng  hcl.Range
	// functions are those its expressions can call.
	functions map[string]function.Function
	// uses holds what its expressions refer to, in the order written, and
	// needs the nodes that must be evaluated first.
	uses  []use
	needs []node
}

func (d *decl) declaration() *decl { return d }

// local is one attribute of a locals block.
type local struct {
	decl
	expr hcl.Expression
}

func newScope(m *module) *scope {
	return &scope{module: m, vars: map[string]*variable{}, locals: map[string]*local{}, blocks: map[string]*block{}}
}

// declare reads the config, and declares what is in it in its scope.
func (l *loader) declare() {
	l.providerOf = map[string]string{}
	m := l.read(l.Dirs)
	if m == nil {
		return
	}
	l.root = newScope(m)
	top := &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "variable", LabelNames: []string{"name"}},
		{Type: "locals"},
		{Type: "import"},
		{Type: "removed"},
		providerBlock,
	}}
	for _, t := range slices.Sorted(maps.Keys(m.types)) {
		top.Blocks = append(top.Blocks, hcl.BlockHeaderSchema{Type: t, LabelNames: []string{"name"}})
	}
	for _, f := range m.files {
		content, diags := f.Body.Content(top)
		l.fail(diags...)
		for _, def := range content.Blocks {
			l.declareBlock(l.root, f, def)
		}
	}
	l.root.order()
}

// declareBlock declares one top-level block of a file.
func (l *loader) declareBlock(s *scope, f source, def *hcl.Block) {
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
	d := decl{rng: def.DefRange, functions: f.functions}
	if def.Type == "variable" {
		if prev, ok := s.vars[name]; ok {
			l.fail(errDiag(fmt.Sprintf("variable %q is already declared at %s", name, prev.rng), &def.DefRange))
			return
		}
		s.vars[name] = l.declareVariable(name, d, def)
		return
	}
	d.name = graph.Step{Type: def.Type, Name: name}.String()
	if prev, ok := s.blocks[d.name]; ok {
		l.fail(errDiag(fmt.Sprintf("%s is already declared at %s", d.name, prev.rng), &def.DefRange))
		return
	}
	b := &block{decl: d, typ: s.module.types[def.Type], label: name}
	var diags hcl.Diagnostics
	b.meta, b.body, diags = def.Body.PartialContent(metaSchema)
	l.fail(diags...)
	s.blocks[d.name] = b
	s.resources = append(s.resources, b)
}

func (l *loader) declareLocals(s *scope, f source, def *hcl.Block) {
	attrs, diags := def.Body.JustAttributes()
	l.fail(diags...)
	for _, a := range inOrder(attrs) {
		if prev, ok := s.locals[a.Name]; ok {
			l.fail(errDiag(fmt.Sprintf("local %q is already declared at %s", a.Name, prev.rng), &a.Range))
			continue
		}
		s.locals[a.Name] = &local{decl{name: "local." + a.Name, rng: a.Range, functions: f.functions}, a.Expr}
	}
}

// order fills s.nodes: variables, then locals, by name, then resources.
func (s *scope) order() {
	for _, name := range slices.Sorted(maps.Keys(s.vars)) {
		s.nodes = append(s.nodes, s.vars[name])
	}
	for _, name := range slices.Sorted(maps.Keys(s.locals)) {
		s.nodes = append(s.nodes, s.locals[name])
	}
	for _, b := range s.resources {
		s.nodes = append(s.nodes, b)
	}
}

// inOrder returns the attributes of a body as they are written.
func inOrder(attrs hcl.Attributes) []*hcl.Attribute {
	return slices.SortedFunc(maps.Values(attrs), func(a, b *hcl.Attribute) int {
		return a.Range.Start.Byte - b.Range.Start.Byte
	})
}
