package config

import (
	"fmt"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// graph makes the graph of what was evaluated.
//
// depends_on, triggered_by and triggers are not evaluation dependencies, so
// they are resolved here, once every block is evaluated. A for_each block
// stays its own address, which stands for its instances (graph.Names): listing
// them in every resource that depends on it would make the graph and the state
// grow with their product. A disabled block or instance adds nothing: ordering
// after it, or being triggered by it, is a no-op, which lets a resource depend
// on an optional one, such as the package of each distribution family. These
// lists carry no values, unlike references from attributes, which stay errors.
func (l *loader) graph() *graph.Graph {
	f := l.root.frame
	// The graph has one direction: what a block triggers is triggered by it.
	for _, b := range l.root.resources {
		if len(f.blocks[b].resources) == 0 {
			continue
		}
		for _, t := range b.lists.triggers {
			for _, r := range l.resolve(f, b, t).resources {
				r.TriggeredBy = append(r.TriggeredBy, b.name)
			}
		}
	}
	g := &graph.Graph{}
	for _, b := range l.root.resources {
		is := f.blocks[b]
		if len(is.resources) == 0 {
			continue
		}
		dependsOn, triggeredBy := l.names(f, b, b.lists.dependsOn), l.names(f, b, b.lists.triggeredBy)
		for _, r := range is.resources {
			// What it refers to can be a for_each block without instances.
			r.DependsOn = slices.DeleteFunc(r.DependsOn, func(name string) bool { return len(f.blocks[l.root.blocks[name]].resources) == 0 })
			r.DependsOn = unique(slices.Concat(r.DependsOn, dependsOn))
			r.TriggeredBy = unique(slices.Concat(r.TriggeredBy, triggeredBy))
			g.Resources = append(g.Resources, *r)
			if p := l.providerOf[r.Type]; p != "" && !slices.Contains(g.Providers, p) {
				g.Providers = append(g.Providers, p)
			}
		}
	}
	g.Imports = l.imports()
	g.Removed = l.removed()
	return g
}

// found is what a target stands for: its address in the lists of the graph, or
// "" when it is disabled, and the resources there.
type found struct {
	name      string
	resources []*graph.Resource
}

// resolve finds what t, in a list of b, stands for.
func (l *loader) resolve(f *frame, b *block, t target) found {
	is, name := f.blocks[t.block], t.step.String()
	if !t.step.Keyed {
		if len(is.resources) == 0 {
			return found{}
		}
		return found{name, is.resources}
	}
	i := slices.IndexFunc(is.resources, func(r *graph.Resource) bool { return r.Address() == name })
	switch {
	case i >= 0:
		return found{name, is.resources[i : i+1]}
	case is.disabled[t.step]:
		return found{}
	case !is.unknown:
		l.fail(errDiag(fmt.Sprintf("%s refers to %s, which does not exist", b.name, name), &b.rng))
	}
	return found{name: name}
}

// names returns the addresses that the targets in a list of b stand for.
func (l *loader) names(f *frame, b *block, list []target) []string {
	var out []string
	for _, t := range list {
		if name := l.resolve(f, b, t).name; name != "" {
			out = append(out, name)
		}
	}
	return out
}

// unique sorts names, and leaves out the second of two that are the same.
func unique(names []string) []string {
	slices.Sort(names)
	return slices.Compact(names)
}
