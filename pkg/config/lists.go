package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// target is what an entry of depends_on, triggers or a list of what triggers a
// resource names, in the scope of the list.
type target struct {
	// step names a resource block or a call: all its instances or copies, or
	// with a key the one.
	step  graph.Step
	block *block
	call  *moduleCall
	// output is one of the call's whose value is a resource, or nil for
	// everything in the module.
	output *output
	// action is the trigger action that the entry is about, of a type with
	// several: what follows the resource in triggers, or that of the list.
	action string
	rng    hcl.Range
}

// lists are the meta-arguments that list resources. triggeredBy holds those of
// triggered_by, or of the arguments of the type's trigger actions.
type lists struct {
	dependsOn, triggeredBy, triggers []target
}

const (
	notReference = `expected a resource reference, such as file.caddyfile or file.site["code"]`
	notList      = notReference + `, or a list of them, such as [file.caddyfile, file.site["code"]]`
)

// lists reads the lists among the meta-arguments of what is called name: a
// resource of the type, or a call when that is nil. That an instance exists is
// only known once everything is evaluated.
func (s *scope) lists(name string, typ *resource.Type, meta hcl.Attributes) (lists, hcl.Diagnostics) {
	var ls lists
	var all hcl.Diagnostics
	read := func(argument string) []target {
		a, ok := meta[argument]
		if !ok {
			return nil
		}
		ts, diags := s.targets(a.Expr, argument == "triggers")
		all = append(all, diags...)
		return ts
	}
	ls.dependsOn, ls.triggeredBy, ls.triggers = read("depends_on"), read("triggered_by"), read("triggers")
	if typ != nil {
		for _, a := range typ.TriggerActions() {
			for _, t := range read(a.Argument) {
				t.action = a.Name
				ls.triggeredBy = append(ls.triggeredBy, t)
			}
		}
	}
	for _, t := range ls.triggers {
		if err := t.notTriggered(name, typ); err != "" {
			all = append(all, errDiag(err, &t.rng))
		}
	}
	return ls, all
}

// notTriggered says why what is called name, a resource of the type or a call,
// cannot have t in its triggers, or is "".
func (t target) notTriggered(name string, typ *resource.Type) string {
	b := t.resource()
	if b == nil {
		return fmt.Sprintf("a module has no trigger action, so %s cannot trigger %s: name an output of it that is a resource%s", name, t, t.call.resourceOutputs())
	}
	actions := b.typ.TriggerActions()
	addr := t.String()
	if t.block != nil && t.step.Keyed && t.block.forEach() == nil {
		addr = t.block.name // as in x["reload"], with the action for a key
	}
	var each []string
	for _, a := range actions {
		each = append(each, addr+"."+a.Name)
	}
	switch {
	case !b.typ.Triggerable():
		msg := fmt.Sprintf("%s resources have no trigger action, so %s cannot trigger %s", b.typ.Name, name, t)
		if typ != nil && typ.Triggerable() {
			msg += "; to react to its changes, list it in " + strings.Join(triggerArguments(typ), " or ")
		}
		return msg
	case t.action == "" && len(actions) > 0:
		return fmt.Sprintf("%s resources have several trigger actions: say which one %s fires, with %s", b.typ.Name, name, strings.Join(each, " or "))
	case t.action != "" && len(actions) == 0:
		return fmt.Sprintf("%s resources have one trigger action, which has no name: write %s, without .%s", b.typ.Name, t, t.action)
	case t.action != "" && !b.typ.HasTriggerAction(t.action):
		return fmt.Sprintf("%s resources have no trigger action %q: write %s", b.typ.Name, t.action, strings.Join(each, " or "))
	}
	return ""
}

// triggerArguments names the arguments that list what triggers a resource of
// the type.
func triggerArguments(typ *resource.Type) []string {
	if len(typ.TriggerActions()) == 0 {
		return []string{"triggered_by"}
	}
	var out []string
	for _, a := range typ.TriggerActions() {
		out = append(out, a.Argument)
	}
	return out
}

// wrongArguments reports a triggered_by that the block's type does not take, and
// the attributes that it no longer does.
func (b *block) wrongArguments() hcl.Diagnostics {
	var out hcl.Diagnostics
	for _, a := range inOrder(b.meta.Attributes) {
		instead, retired := b.typ.Retired()[a.Name]
		switch {
		case retired:
			out = append(out, errDiag(fmt.Sprintf("%s no longer takes %s: %s", b.typ.Name, a.Name, instead), &a.NameRange))
		case a.Name != "triggered_by":
		case !b.typ.Triggerable():
			out = append(out, errDiag(fmt.Sprintf("%s resources have no trigger action, so triggered_by does nothing", b.typ.Name), a.Expr.Range().Ptr()))
		case len(b.typ.TriggerActions()) > 0:
			var each []string
			for _, act := range b.typ.TriggerActions() {
				each = append(each, fmt.Sprintf("in %s to %s", act.Argument, act.Name))
			}
			out = append(out, errDiag(fmt.Sprintf("%s resources have several trigger actions, and triggered_by does not say which one to run: list each resource %s", b.typ.Name, strings.Join(each, ", or ")), &a.NameRange))
		}
	}
	return out
}

// targets reads a list of references to resources, modules and outputs, such
// as [file.caddyfile, file.site["code"], module.caddy, module.caddy.service],
// or one of them without brackets. Those of triggers can end in an action.
func (s *scope) targets(list hcl.Expression, triggers bool) ([]target, hcl.Diagnostics) {
	exprs, notOne := hcl.ExprList(list)
	bare := notOne.HasErrors()
	if bare {
		exprs = []hcl.Expression{list}
	}
	var diags hcl.Diagnostics
	var out []target
	for _, e := range exprs {
		t, err := s.target(e)
		if err == notReference && bare {
			err = notList
		}
		if err == "" && t.action != "" && !triggers {
			err = fmt.Sprintf("%s is the resource: remove what follows it", t)
			if b := t.resource(); b != nil && b.typ.HasTriggerAction(t.action) {
				err = fmt.Sprintf("%s is the resource: remove .%s, which only an entry of triggers takes", t, t.action)
			}
		}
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
		if t.block = s.blocks[name]; t.block == nil {
			return target{}, "reference to undeclared resource " + name
		}
		return t.then(rest)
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
		return target{}, fmt.Sprintf("%s is a value, not a resource: name an output that is a resource%s. Every list but triggers also takes %s, for all that is in the module", t, t.call.resourceOutputs(), step)
	}
	return t.then(rest[1:])
}

// then returns t with what follows the resource that it names: nothing, or a
// name, which in triggers is that of an action.
func (t target) then(rest hcl.Traversal) (target, string) {
	if len(rest) == 0 {
		return t, ""
	}
	name, ok := rest[0].(hcl.TraverseAttr)
	if !ok || len(rest) > 1 {
		return target{}, fmt.Sprintf("%s is the resource: remove what follows it", t)
	}
	t.action = name.Name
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
	case err != "", t.action != "": // what follows a resource is an attribute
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
