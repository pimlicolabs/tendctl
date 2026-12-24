package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// target is what an entry of depends_on, triggered_by or triggers names, in
// the scope of the list.
type target struct {
	// step names a resource block or a call: all its instances or copies, or
	// with a key the one.
	step  graph.Step
	block *block
	call  *moduleCall
	// output is one of the call's whose value is a resource, or nil for
	// everything in the module.
	output *output
	rng    hcl.Range
}

// lists are the meta-arguments that list resources.
type lists struct {
	dependsOn, triggeredBy, triggers []target
}

const notReference = `expected a resource reference, such as file.caddyfile or file.site["code"]`

// lists reads the lists among the meta-arguments of what is called name. That
// an instance exists is only known once everything is evaluated.
func (s *scope) lists(name string, meta hcl.Attributes) (lists, hcl.Diagnostics) {
	var ls lists
	var all hcl.Diagnostics
	for _, list := range []struct {
		name string
		to   *[]target
	}{{"depends_on", &ls.dependsOn}, {"triggered_by", &ls.triggeredBy}, {"triggers", &ls.triggers}} {
		if a, ok := meta[list.name]; ok {
			var diags hcl.Diagnostics
			*list.to, diags = s.targets(a.Expr)
			all = append(all, diags...)
		}
	}
	for _, t := range ls.triggers {
		b := t.resource()
		switch {
		case b == nil:
			all = append(all, errDiag(fmt.Sprintf("a module has no trigger action, so %s cannot trigger %s: name an output of it that is a resource%s", name, t, t.call.resourceOutputs()), &t.rng))
		case !b.typ.Triggerable():
			all = append(all, errDiag(fmt.Sprintf("%s resources have no trigger action, so %s cannot trigger %s; to react to its changes, list it in triggered_by", b.typ.Name, name, t), meta["triggers"].Expr.Range().Ptr()))
		}
	}
	return ls, all
}

// targets reads a list of references to resources, modules and outputs, such
// as [file.caddyfile, file.site["code"], module.caddy, module.caddy.service].
func (s *scope) targets(list hcl.Expression) ([]target, hcl.Diagnostics) {
	exprs, diags := hcl.ExprList(list)
	var out []target
	for _, e := range exprs {
		t, err := s.target(e)
		if err != "" {
			diags = append(diags, errDiag(err, e.Range().Ptr()))
			continue
		}
		out = append(out, t)
	}
	return out, diags
}

// target reads one reference, or returns what is wrong with it.
func (s *scope) target(e hcl.Expression) (target, string) {
	tr, diags := hcl.AbsTraversalForExpr(e)
	if diags.HasErrors() {
		return target{}, notReference
	}
	step, rest, ok := readStep(tr)
	if !ok {
		return target{}, notReference
	}
	if step.Type == "var" && s.call != nil {
		return target{}, step.String() + " is a value, not a resource: to name something outside the module, set depends_on or triggers on its call"
	}
	t := target{step: step, rng: e.Range()}
	if step.Type != graph.ModuleType {
		name := graph.Step{Type: step.Type, Name: step.Name}.String()
		switch t.block = s.blocks[name]; {
		case len(rest) > 0:
			return target{}, notReference
		case t.block == nil:
			return target{}, "reference to undeclared resource " + name
		}
		return t, ""
	}
	t.call = s.calls[step.Name]
	if t.call == nil {
		return target{}, fmt.Sprintf("reference to undeclared module %q", step.Name)
	}
	if len(rest) == 0 {
		return t, ""
	}
	name, ok := rest[0].(hcl.TraverseAttr)
	if !ok {
		return target{}, notReference
	}
	t.output = t.call.body.outputs[name.Name]
	switch {
	case t.output == nil:
		return target{}, t.call.noOutput(name.Name)
	case t.output.target() == nil:
		return target{}, fmt.Sprintf("%s is a value, not a resource: name an output that is a resource%s. depends_on and triggered_by also take %s, for all that is in the module", t, t.call.resourceOutputs(), step)
	case len(rest) > 1:
		return target{}, fmt.Sprintf("%s is the resource: remove what follows it", t)
	}
	return t, ""
}

// readStep reads the first step of an address, and returns what follows.
func readStep(tr hcl.Traversal) (graph.Step, hcl.Traversal, bool) {
	if len(tr) < 2 {
		return graph.Step{}, nil, false
	}
	var typ string
	switch t := tr[0].(type) {
	case hcl.TraverseRoot:
		typ = t.Name
	case hcl.TraverseAttr:
		typ = t.Name
	}
	name, ok := tr[1].(hcl.TraverseAttr)
	if !ok || typ == "" {
		return graph.Step{}, nil, false
	}
	step := graph.Step{Type: typ, Name: name.Name}
	if len(tr) == 2 {
		return step, nil, true
	}
	idx, ok := tr[2].(hcl.TraverseIndex)
	if !ok {
		return step, tr[2:], true
	}
	if idx.Key.Type() != cty.String {
		return graph.Step{}, nil, false
	}
	return step.At(idx.Key.AsString()), tr[3:], true
}

// target returns the resource that the output stands for: its value is nothing
// but a reference to one, or to an output that stands for one. It returns nil
// when the output is a value.
func (o *output) target() *target {
	t, err := o.scope.target(o.value)
	switch {
	case err != "":
		return nil
	case t.block != nil && t.step.Keyed && t.block.forEach() == nil:
		return nil // an attribute of the resource
	case t.call != nil && (t.output == nil || t.step.Keyed != (t.call.forEach() != nil)):
		return nil
	}
	return &t
}

// resource returns the block that t stands for, or nil for a whole module.
func (t target) resource() *block {
	switch {
	case t.block != nil:
		return t.block
	case t.output != nil:
		return t.output.target().resource()
	}
	return nil
}

func (t target) String() string {
	if t.output != nil {
		return t.step.String() + "." + t.output.label
	}
	return t.step.String()
}

// resourceOutputs lists the outputs of c that stand for a resource, for a
// message about a list.
func (c *moduleCall) resourceOutputs() string {
	names := map[string]bool{}
	for name, o := range c.body.outputs {
		if o.target() != nil {
			names[name] = true
		}
	}
	if len(names) == 0 {
		return ""
	}
	return " (" + strings.Join(slices.Sorted(maps.Keys(names)), ", ") + ")"
}
