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

// imports reads the import blocks. One of a for_each block covers every
// instance; one of a resource whose `when` is false covers none.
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
			l.fail(errDiag(notReference, to.Expr.Range().Ptr()))
			continue
		}
		step := addr[len(addr)-1]
		name := graph.Step{Type: step.Type, Name: step.Name}.String()
		b := l.root.blocks[name]
		if b == nil {
			l.fail(errDiag("import of undeclared resource "+name, to.Expr.Range().Ptr()))
			continue
		}
		is := l.root.frame.blocks[b]
		var id string
		if a, ok := body.Attributes["id"]; ok {
			l.fail(decodeLiteral(a, cty.String, &id)...)
			if err := b.typ.CheckImport(resource.Import{ID: id}); err != nil {
				l.fail(errDiag(err.Error(), a.Expr.Range().Ptr()))
			}
			if is.forEach && !step.Keyed {
				l.fail(errDiag(fmt.Sprintf("%s has for_each, and an id names one thing: import each instance by its own address", name), a.Expr.Range().Ptr()))
			}
		}
		there := is.unknown || is.disabled[step]
		for _, r := range is.resources {
			if step.Keyed && r.Address() != step.String() {
				continue
			}
			there = true
			if seen[r.Address()] {
				l.fail(errDiag(fmt.Sprintf("%s is imported twice", r.Address()), def.DefRange.Ptr()))
				continue
			}
			seen[r.Address()] = true
			out = append(out, graph.Import{To: r.Address(), ID: id})
		}
		if step.Keyed && !there {
			l.fail(errDiag(fmt.Sprintf("import of %s, which does not exist", step), to.Expr.Range().Ptr()))
		}
	}
	return out
}

// removed reads the removed blocks, and the on_remove of the resources still
// in the config of which this host has no instance, or fewer than it had:
// `when` is false, or a key left for_each.
func (l *loader) removed() []graph.Removed {
	var out []graph.Removed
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
			l.fail(errDiag(notReference, from.Expr.Range().Ptr()))
			continue
		}
		step := addr[len(addr)-1]
		if l.root.module.types[step.Type] == nil {
			l.fail(errDiag(fmt.Sprintf("unknown resource type %q (a type of a provider needs its provider block until the removal is applied)", step.Type), from.Expr.Range().Ptr()))
			continue
		}
		if b := l.root.blocks[graph.Step{Type: step.Type, Name: step.Name}.String()]; b != nil {
			there := slices.ContainsFunc(l.root.frame.blocks[b].resources, func(r *graph.Resource) bool { return r.Address() == step.String() })
			if !step.Keyed || there {
				l.fail(errDiag(fmt.Sprintf("%s is still in the config, at %s: delete it there, or set on_remove in its lifecycle block", step, b.rng), from.Expr.Range().Ptr()))
				continue
			}
		}
		if seen[step.String()] {
			l.fail(errDiag(fmt.Sprintf("%s has two removed blocks", step), def.DefRange.Ptr()))
			continue
		}
		seen[step.String()] = true
		var on string
		a := body.Attributes["on_remove"]
		l.fail(decodeLiteral(a, cty.String, &on)...)
		if !graph.ValidOnRemove(on) {
			l.fail(errDiag(graph.OnRemoveHelp, a.Expr.Range().Ptr()))
		}
		out = append(out, graph.Removed{From: step.String(), OnRemove: on})
	}
	for _, b := range l.root.resources {
		if is := l.root.frame.blocks[b]; b.lifecycle.OnRemove != "" && (is.forEach || len(is.resources) == 0) {
			out = append(out, graph.Removed{From: b.name, OnRemove: b.lifecycle.OnRemove})
		}
	}
	return out
}
