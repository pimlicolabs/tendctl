package config

import (
	"fmt"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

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

const notAddress = `expected the address of a resource, such as file.caddyfile or module.site["blog"].file.vhost, not that of an output`

// addressOf reads an expression that is an address: the modules that something
// is in, and itself.
func addressOf(e hcl.Expression) (graph.Address, bool) {
	tr, diags := hcl.AbsTraversalForExpr(e)
	if diags.HasErrors() {
		return nil, false
	}
	var addr graph.Address
	for {
		step, rest, ok := readStep(tr)
		if !ok || len(rest) > 0 && step.Type != graph.ModuleType {
			return nil, false
		}
		addr = append(addr, step)
		if len(rest) == 0 {
			return addr, true
		}
		tr = rest
	}
}

// split returns the modules in addr, and the resource or for_each block after
// them, without its key as the scope names it and with.
func split(addr graph.Address) (modules graph.Address, name string, step graph.Step) {
	step = addr[len(addr)-1]
	return addr[:len(addr)-1], graph.Step{Type: step.Type, Name: step.Name}.String(), step
}

// imports reads the import blocks. One of a for_each block covers every
// instance; one of a resource whose `when` is false covers none. In the
// address of a module too, a missing key stands for every copy.
func (l *loader) imports() []graph.Import {
	var out []graph.Import
	seen := map[string]bool{}
	for _, def := range l.root.imports {
		body, d := def.Body.Content(importSchema)
		l.fail(d...)
		if d.HasErrors() {
			continue
		}
		to := body.Attributes["to"]
		addr, ok := addressOf(to.Expr)
		if !ok {
			l.fail(errDiag(notAddress, to.Expr.Range().Ptr()))
			continue
		}
		s, undeclared := l.root.inside(addr)
		if undeclared != "" {
			l.fail(errDiag(fmt.Sprintf("import of %s, but the config has no %s", addr, undeclared), to.Expr.Range().Ptr()))
			continue
		}
		if addr.IsModule() {
			l.fail(errDiag(fmt.Sprintf("%s is a module: import its resources one by one%s", addr, s.example()), to.Expr.Range().Ptr()))
			continue
		}
		modules, name, step := split(addr)
		b := s.blocks[name]
		if b == nil {
			l.fail(errDiag("import of undeclared resource "+join(s.path, name), to.Expr.Range().Ptr()))
			continue
		}
		var id string
		if a, ok := body.Attributes["id"]; ok {
			l.fail(decodeLiteral(a, cty.String, &id)...)
			if err := b.typ.CheckImport(resource.Import{ID: id}); err != nil {
				l.fail(errDiag(err.Error(), a.Expr.Range().Ptr()))
			} else if many := l.root.many(addr); many != "" {
				l.fail(errDiag(fmt.Sprintf("%s has for_each, and an id names one thing: import each instance by its own address", many), a.Expr.Range().Ptr()))
			}
		}
		frames, there := l.framesOf(modules)
		if there && len(frames) > 0 {
			there = slices.ContainsFunc(frames, func(f *frame) bool {
				_, ok := f.blocks[b].pick(step)
				return ok || f.blocks[b].unknown
			})
		}
		if !there {
			l.fail(errDiag(fmt.Sprintf("import of %s, which does not exist", addr), to.Expr.Range().Ptr()))
		}
		for _, f := range frames {
			all, _ := f.blocks[b].pick(step)
			for _, r := range all {
				if seen[r.Address()] {
					l.fail(errDiag(fmt.Sprintf("%s is imported twice", r.Address()), def.DefRange.Ptr()))
					continue
				}
				seen[r.Address()] = true
				out = append(out, graph.Import{To: r.Address(), ID: id})
			}
		}
	}
	return out
}

// inside returns the scope of the modules in addr, or the first of them that
// the config does not declare.
func (s *scope) inside(addr graph.Address) (*scope, string) {
	for _, step := range addr {
		if step.Type != graph.ModuleType {
			break
		}
		c := s.calls[step.Name]
		if c == nil {
			return nil, join(s.path, graph.Module(step.Name).String())
		}
		s = c.body
	}
	return s, ""
}

// many returns the first declaration on the way to addr that has for_each
// though addr has no key for it, or "".
func (s *scope) many(addr graph.Address) string {
	for _, step := range addr {
		name := graph.Step{Type: step.Type, Name: step.Name}.String()
		path, forEach := join(s.path, name), false
		if c := s.calls[step.Name]; step.Type == graph.ModuleType {
			forEach, s = c.forEach() != nil, c.body
		} else {
			forEach = s.blocks[name].forEach() != nil
		}
		if forEach && !step.Keyed {
			return path
		}
	}
	return ""
}

// example names a resource in s, for a message about its module, or returns "".
func (s *scope) example() string {
	for _, n := range s.declared {
		switch n := n.(type) {
		case *block:
			return ", such as " + n.path()
		case *moduleCall:
			if in := n.body.example(); in != "" {
				return in
			}
		}
	}
	return ""
}

// framesOf returns the copies that modules, an address, stands for on this
// host. It reports false when a key in it is not one of its call's.
func (l *loader) framesOf(modules graph.Address) ([]*frame, bool) {
	s, frames := l.root, l.root.frames
	for _, step := range modules {
		c := s.calls[step.Name]
		there := len(frames) == 0
		var in []*frame
		for _, f := range frames {
			all, ok := f.calls[c].pick(step)
			there = there || ok || f.calls[c].unknown
			in = append(in, all...)
		}
		if !there {
			return nil, false
		}
		s, frames = c.body, in
	}
	return frames, true
}

// removed reads the removed blocks, and the on_remove of the resources still
// in the config of which this host has no instance, or fewer than it had:
// `when` is false or a key left for_each, of the resource or of a module that
// it is in.
func (l *loader) removed() []graph.Removed {
	var out []graph.Removed
	var modules []graph.Address
	seen := map[string]bool{}
	for _, def := range l.root.removed {
		body, d := def.Body.Content(removedSchema)
		l.fail(d...)
		if d.HasErrors() {
			continue
		}
		from := body.Attributes["from"]
		addr, ok := addressOf(from.Expr)
		if !ok {
			l.fail(errDiag(notAddress, from.Expr.Range().Ptr()))
			continue
		}
		if typ := addr[len(addr)-1].Type; !addr.IsModule() && !l.known(typ) {
			l.fail(errDiag(fmt.Sprintf("unknown resource type %q (a type of a provider needs its provider block until the removal is applied)", typ), from.Expr.Range().Ptr()))
			continue
		}
		if d := l.declared(addr); d != nil {
			instead := "set on_remove in its lifecycle block"
			if addr.IsModule() {
				instead = "set on_remove in the lifecycle of the module's resources"
			}
			l.fail(errDiag(fmt.Sprintf("%s is still in the config, at %s: delete it there, or %s", addr, d.rng, instead), from.Expr.Range().Ptr()))
			continue
		}
		if seen[addr.String()] {
			l.fail(errDiag(fmt.Sprintf("%s has two removed blocks", addr), def.DefRange.Ptr()))
			continue
		}
		seen[addr.String()] = true
		var on string
		a := body.Attributes["on_remove"]
		l.fail(decodeLiteral(a, cty.String, &on)...)
		if !graph.ValidOnRemove(on) {
			l.fail(errDiag(graph.OnRemoveHelp, a.Expr.Range().Ptr()))
		}
		out = append(out, graph.Removed{From: addr.String(), OnRemove: on})
		if addr.IsModule() {
			modules = append(modules, addr)
		}
	}
	for _, s := range l.scopes {
		out = append(out, s.lifecycles(modules)...)
	}
	return out
}

// known reports whether a type is tend's or of a provider that is declared.
func (l *loader) known(typ string) bool {
	return slices.ContainsFunc(l.scopes, func(s *scope) bool { return s.module.types[typ] != nil })
}

// declared returns what addr names if it is still in the config, or nil: a
// block or a call, or one instance or copy that this host has. A call has no
// on_remove of its own, so one whose `when` is false is not there.
func (l *loader) declared(addr graph.Address) *decl {
	s, frames := l.root, l.root.frames
	modules, name, last := addr, "", graph.Step{}
	if !addr.IsModule() {
		modules, name, last = split(addr)
	}
	for i, step := range modules {
		c := s.calls[step.Name]
		if c == nil {
			return nil
		}
		var in []*frame
		for _, f := range frames {
			all, _ := f.calls[c].pick(step)
			in = append(in, all...)
		}
		in = slices.DeleteFunc(in, func(f *frame) bool { return f.unsure })
		if every := c.forEach() != nil && !step.Keyed; !every && len(in) == 0 {
			return nil
		}
		if i == len(addr)-1 {
			return &c.decl
		}
		s, frames = c.body, in
	}
	b := s.blocks[name]
	if b == nil {
		return nil
	}
	if last.Keyed && !slices.ContainsFunc(frames, func(f *frame) bool {
		all, _ := f.blocks[b].pick(last)
		return slices.ContainsFunc(all, func(r *instance) bool { return !r.unsure })
	}) {
		return nil
	}
	return &b.decl
}

// lifecycles returns the on_remove of the blocks in s that have no instance on
// this host, or can have had more. In a module, it says too that one has none
// where a removed block for one of modules decides then: the lifecycle that the
// state recorded is not the config's anymore.
func (s *scope) lifecycles(modules []graph.Address) []graph.Removed {
	repeated := false
	var addr graph.Address
	for c := s.call; c != nil; c = c.scope.call {
		repeated = repeated || c.forEach() != nil
		addr = append(graph.Address{c.step()}, addr...)
	}
	var out []graph.Removed
	for _, n := range s.declared {
		b, ok := n.(*block)
		if !ok {
			continue
		}
		at := append(slices.Clone(addr), b.step())
		if b.lifecycle.OnRemove == "" && !slices.ContainsFunc(modules, func(m graph.Address) bool { return m.Bare().Covers(at) }) {
			continue
		}
		there := slices.ContainsFunc(s.frames, func(f *frame) bool { return len(f.blocks[b].all) > 0 })
		if repeated || b.forEach() != nil || !there {
			out = append(out, graph.Removed{From: at.String(), OnRemove: b.lifecycle.OnRemove, Declared: s.call != nil})
		}
	}
	return out
}
