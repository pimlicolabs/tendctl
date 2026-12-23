package config

import (
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// target is what an entry of depends_on, triggered_by or triggers names: a
// block, meaning all its instances, or one instance of a for_each block.
type target struct {
	block *block
	step  graph.Step
}

// lists are the meta-arguments that list resources.
type lists struct {
	dependsOn, triggeredBy, triggers []target
}

const notReference = `expected a resource reference, such as file.caddyfile or file.site["code"]`

// linkLists reads the lists of b. That an instance exists is only known once
// everything is evaluated.
func (l *loader) linkLists(s *scope, b *block) {
	for _, list := range []struct {
		name string
		to   *[]target
	}{{"depends_on", &b.lists.dependsOn}, {"triggered_by", &b.lists.triggeredBy}, {"triggers", &b.lists.triggers}} {
		a, ok := b.meta.Attributes[list.name]
		if !ok {
			continue
		}
		targets, diags := s.targets(a.Expr)
		*list.to = targets
		b.listErrs = append(b.listErrs, diags...)
		if list.name == "triggered_by" && !b.typ.Triggerable() {
			b.listErrs = append(b.listErrs, errDiag(fmt.Sprintf("%s resources have no trigger action, so triggered_by does nothing", b.typ.Name), a.Expr.Range().Ptr()))
		}
		if list.name == "triggers" {
			for _, t := range targets {
				if typ := t.block.typ; !typ.Triggerable() {
					b.listErrs = append(b.listErrs, errDiag(fmt.Sprintf("%s resources have no trigger action, so %s cannot trigger %s; to react to its changes, list it in triggered_by", typ.Name, b.name, t.step), a.Expr.Range().Ptr()))
				}
			}
		}
	}
}

// targets reads a list of resource references, such as
// [file.caddyfile, file.site["code"]].
func (s *scope) targets(list hcl.Expression) ([]target, hcl.Diagnostics) {
	exprs, diags := hcl.ExprList(list)
	var out []target
	for _, e := range exprs {
		addr, ok := addressOf(e)
		if !ok {
			diags = append(diags, errDiag(notReference, e.Range().Ptr()))
			continue
		}
		step := addr[len(addr)-1]
		name := graph.Step{Type: step.Type, Name: step.Name}.String()
		b := s.blocks[name]
		if b == nil {
			diags = append(diags, errDiag("reference to undeclared resource "+name, e.Range().Ptr()))
			continue
		}
		out = append(out, target{b, step})
	}
	return out, diags
}

// addressOf reads an expression that is an address.
func addressOf(e hcl.Expression) (graph.Address, bool) {
	tr, diags := hcl.AbsTraversalForExpr(e)
	if diags.HasErrors() || len(tr) < 2 || len(tr) > 3 {
		return nil, false
	}
	name, ok := tr[1].(hcl.TraverseAttr)
	if !ok {
		return nil, false
	}
	step := graph.Step{Type: tr.RootName(), Name: name.Name}
	if len(tr) == 3 {
		idx, ok := tr[2].(hcl.TraverseIndex)
		if !ok || idx.Key.Type() != cty.String {
			return nil, false
		}
		step = step.At(idx.Key.AsString())
	}
	return graph.Address{step}, true
}
