package engine

import (
	"fmt"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// setApart moves the types that do not work on the system goos from Registry
// to elsewhere.
func (e *Engine) setApart(goos string) {
	e.elsewhere = resource.Registry{}
	for name, t := range e.Registry {
		if !t.WorksOn(goos) {
			e.elsewhere[name] = t
			delete(e.Registry, name)
		}
	}
}

// misplaced returns a problem for each resource whose type does not work on
// this system, and for each record of such a type that the config does not say
// to forget: nothing here can remove it.
func (e *Engine) misplaced(g *graph.Graph, st *state.State) []Problem {
	var out []Problem
	for _, r := range g.Resources {
		if t := e.elsewhere[r.Type]; t != nil {
			out = append(out, Problem{Address: r.Address(), Message: guard(t)})
		}
	}
	rules := g.RemovalRules()
	for _, rec := range allRecords(st) {
		t := e.elsewhere[rec.Type]
		if t == nil || rules.OnRemove(rec.Address, rec.Lifecycle.OnRemove) == graph.OnRemoveForget ||
			slices.ContainsFunc(out, func(p Problem) bool { return p.Address == rec.Address }) {
			continue
		}
		out = append(out, Problem{Address: rec.Address, Message: fmt.Sprintf(
			"%s, so tend cannot remove this resource here. To leave it on the host, set on_remove = \"forget\" in its lifecycle block or, when the config has no such block any more, add\n%s", where(t), onRemoveBlock(rec, false, `"forget"`))})
	}
	return out
}

// where says on which systems t works, for a host that is none of them.
func where(t *resource.Type) string {
	if t.WorksOn("linux") {
		return t.Name + " does not work on macOS"
	}
	return t.Name + " works only on macOS"
}

// guard is where, with the when that keeps a resource of t off such a host.
func guard(t *resource.Type) string {
	op := "=="
	if t.WorksOn("linux") {
		op = "!="
	}
	return fmt.Sprintf(`%s: guard it with when = host.os.family %s "macos"`, where(t), op)
}
