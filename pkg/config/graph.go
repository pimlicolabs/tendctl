package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// graph makes the graph of what was evaluated.
//
// The lists of resources, such as depends_on, are not evaluation dependencies, so
// they are resolved here, once everything is evaluated. A for_each block or a
// module stays its own address, which stands for what is in it (graph.Names):
// listing that in every resource that depends on it would make the graph and
// the state grow with their product. What is disabled adds nothing: ordering
// after it, or being triggered by it, is a no-op, which lets a resource depend
// on an optional one, such as the package of each distribution family. These
// lists carry no values, unlike references from attributes, which stay errors.
func (l *loader) graph() *graph.Graph {
	g := &graph.Graph{}
	for _, name := range slices.Sorted(maps.Keys(l.providers)) {
		g.Providers = append(g.Providers, l.providers[name].Provider)
	}
	// The graph has one direction: what something triggers is triggered by it.
	l.addTriggers(l.root.frames[0], l.root)
	l.addResources(g, l.root.frames[0], l.root)
	g.Imports = l.imports()
	g.Removed = l.removed()
	return g
}

func (l *loader) addTriggers(f *frame, s *scope) {
	trigger := func(d *decl, targets []target) {
		for _, t := range targets {
			for _, r := range l.resolve(f, d, t).resources {
				r.triggeredBy(t.resource().typ, t.action, join(f.module, d.name))
			}
		}
	}
	for _, n := range s.declared {
		switch n := n.(type) {
		case *block:
			if len(f.blocks[n].all) > 0 {
				trigger(&n.decl, n.lists.triggers)
			}
		case *moduleCall:
			all := f.calls[n].all
			if slices.ContainsFunc(all, (*frame).inGraph) {
				trigger(&n.decl, n.lists.triggers)
			}
			for _, in := range all {
				l.addTriggers(in, n.body)
			}
		}
	}
}

// addResources adds what is in f to g, with the lists of each resource.
func (l *loader) addResources(g *graph.Graph, f *frame, s *scope) {
	for _, n := range s.declared {
		switch n := n.(type) {
		case *block:
			all := f.blocks[n].all
			if len(all) == 0 {
				continue
			}
			var triggeredBy []string
			for _, t := range n.lists.triggeredBy {
				names := l.resolve(f, &n.decl, t).names
				triggeredBy = append(triggeredBy, names...)
				for _, r := range all {
					r.triggeredBy(n.typ, t.action, names...)
				}
			}
			// What triggers it comes before it, and with an output so does what
			// that brings along, which does not trigger it.
			brought := slices.DeleteFunc(l.dependencies(f, &n.decl, n.lists.triggeredBy), func(name string) bool { return slices.Contains(triggeredBy, name) })
			dependsOn := slices.Concat(l.dependencies(f, &n.decl, n.lists.dependsOn), brought, l.inherited(f, s))
			for _, r := range all {
				r.DependsOn = unique(slices.Concat(l.origins(r.from), dependsOn))
				r.TriggeredBy = unique(r.TriggeredBy)
				g.Resources = append(g.Resources, r.Resource)
				if r.unsure || f.optional() {
					l.unsure[r.Address()] = true
				}
			}
		case *moduleCall:
			for _, in := range f.calls[n].all {
				to := g
				if in.unknown {
					to = &graph.Graph{} // it is only checked
				}
				l.inherited(in, n.body) // checks the call also without a resource
				l.addResources(to, in, n.body)
			}
		}
	}
	for _, n := range s.nodes {
		if o, ok := n.(*output); ok { // is checked also when nothing uses it
			l.dependencies(f, &o.decl, o.lists.dependsOn)
		}
	}
}

// triggeredBy adds what triggers r, a resource of the type, with the action it
// fires. An address that is listed for several fires the strongest.
func (r *instance) triggeredBy(typ *resource.Type, action string, by ...string) {
	r.TriggeredBy = append(r.TriggeredBy, by...)
	if action == "" {
		return
	}
	if r.TriggerActions == nil {
		r.TriggerActions = map[string]string{}
	}
	for _, name := range by {
		if was, ok := r.TriggerActions[name]; ok {
			r.TriggerActions[name] = typ.StrongestAction(was, action)
		} else {
			r.TriggerActions[name] = action
		}
	}
}

// inGraph reports whether a resource in f is in the graph.
func (f *frame) inGraph() bool { return f.used && !f.unknown }

// inherited returns what everything in f comes after: what the call refers to
// in its when and for_each, what is in its depends_on, and the same of the
// calls around it.
func (l *loader) inherited(f *frame, s *scope) []string {
	if f.parent == nil {
		return nil
	}
	if f.inherited == nil {
		names := unique(slices.Concat(
			l.inherited(f.parent, s.call.scope),
			l.origins(f.after),
			l.dependencies(f.parent, &s.call.decl, s.call.lists.dependsOn),
		))
		f.inherited = &names
	}
	return *f.inherited
}

// origins returns the addresses of what values come from. A for_each block can
// have no instances.
func (l *loader) origins(from []origin) []string {
	var out []string
	for _, o := range from {
		switch n := o.node.(type) {
		case *block:
			if len(o.frame.blocks[n].all) > 0 {
				out = append(out, join(o.frame.module, n.name))
			}
		case *output:
			out = append(out, l.dependencies(o.frame, &n.decl, n.lists.dependsOn)...)
		}
	}
	return out
}

// found is what a target stands for: its addresses in the lists of the graph,
// and the resources there. Both are empty when it is disabled.
type found struct {
	names     []string
	resources []*instance
}

// resolve finds what t, in a list of d, stands for in f.
func (l *loader) resolve(f *frame, d *decl, t target) found {
	name := join(f.module, t.step.String())
	if t.block != nil {
		is := f.blocks[t.block]
		all, ok := is.pick(t.step)
		if !ok && !is.unknown {
			l.missing(f, d, t)
		}
		if ok && len(all) == 0 {
			return found{}
		}
		return found{[]string{name}, all}
	}
	var out found
	for _, in := range l.copiesOf(f, d, t) {
		if t.output != nil {
			r := l.resolve(in, &t.output.decl, *t.output.target())
			out.names, out.resources = append(out.names, r.names...), append(out.resources, r.resources...)
		} else if in.inGraph() {
			out.names = []string{name}
		}
	}
	return out
}

// copiesOf returns the copies of a call that t, in a list of d, names in f, or
// none when they are not known.
func (l *loader) copiesOf(f *frame, d *decl, t target) []*frame {
	made := f.calls[t.call]
	if made.unknown {
		return nil
	}
	all, ok := made.pick(t.step)
	if !ok {
		l.missing(f, d, t)
	}
	return all
}

// missing reports a key in a list of d that does not exist in f.
func (l *loader) missing(f *frame, d *decl, t target) {
	l.failIn(f.module, errDiag(fmt.Sprintf("%s refers to %s, which does not exist", join(f.module, d.name), join(f.module, t.step.String())), &d.rng))
}

// dependencies returns the addresses that d comes after because of list, one of
// its lists. An output brings its own depends_on along, but not when its
// resource is disabled.
func (l *loader) dependencies(f *frame, d *decl, list []target) []string {
	var out []string
	for _, t := range list {
		if t.output == nil {
			out = append(out, l.resolve(f, d, t).names...)
			continue
		}
		o := t.output
		for _, in := range l.copiesOf(f, d, t) {
			if names := l.dependencies(in, &o.decl, []target{*o.target()}); len(names) > 0 {
				out = append(out, names...)
				out = append(out, l.dependencies(in, &o.decl, o.lists.dependsOn)...)
			}
		}
	}
	return out
}

// unique sorts names, and leaves out the second of two that are the same.
func unique(names []string) []string {
	slices.Sort(names)
	return slices.Compact(names)
}
