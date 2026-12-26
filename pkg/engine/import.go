package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Imported is what an import did with one resource.
type Imported struct {
	Address string `json:"address"`
	// Pending: the next apply takes over what is on the host, or creates it.
	// Otherwise the resource is tend's own already.
	Pending bool `json:"pending,omitempty"`
}

// Import makes the resource of g at imp.To tend's own on this host, as an
// import in the graph does on every host. A key that the address leaves out
// stands for every instance of the for_each block, or copy of the module. It
// changes only the state: one tend adopted becomes owned at once, and one tend
// does not manage yet, or no longer finds because it lost the ID tend gave it
// (resource.Matcher), waits for the next apply, whose plan shows it.
func (e *Engine) Import(ctx context.Context, g *graph.Graph, imp graph.Import) (_ []Imported, err error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	to, err := graph.ParseAddress(imp.To)
	if err != nil {
		return nil, err
	}
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	e, end, err := e.withProviders(g, st)
	if err != nil {
		return nil, err
	}
	defer end()
	e.texts = secretTexts(g, st)
	defer func() { err = e.said(err) }()
	var current string
	c := e.newCtx(ctx, &current)
	e.knowByAddress(g, st)
	e.setHolds(c, g, st)
	var out []Imported
	for _, r := range g.Resources {
		addr := r.Address()
		at, err := graph.ParseAddress(addr)
		if err != nil {
			return nil, err
		}
		if !to.Covers(at) {
			continue
		}
		if to.IsModule() {
			return nil, fmt.Errorf("%s is a module: import its resources one by one, such as %s", to, addr)
		}
		if imp.ID != "" && addr != to.String() {
			return nil, fmt.Errorf("%s has for_each: name one instance, such as %s, to import by id", to, addr)
		}
		if t := e.elsewhere[r.Type]; t != nil {
			return nil, fmt.Errorf("%s: %s", addr, guard(t))
		}
		t, ok := e.Registry[r.Type]
		if !ok {
			return nil, fmt.Errorf("%s: unknown resource type %q", addr, r.Type)
		}
		if err := t.CheckImport(resource.Import{ID: imp.ID}); err != nil {
			return nil, fmt.Errorf("%s: %w", addr, err)
		}
		spec, err := decode(t, r)
		if err != nil {
			return nil, err
		}
		id := identity(t, addr, spec)
		e.nameHidden(t, r.Spec, r.Sensitive, id)
		if t.IsSetting(c, spec) {
			return nil, fmt.Errorf("%s is a setting: tend sets it whatever it was, and there is nothing to import", addr)
		}
		// A record at the address, or one the resource goes on with after a
		// rename.
		i := slices.IndexFunc(allRecords(st), func(rec *state.Record) bool { return rec.Type == r.Type && rec.ID == id })
		pending := i < 0
		if i >= 0 {
			allRecords(st)[i].Ownership = state.Owned
			if t.NeedsImport() {
				_, found, err := t.Read(c, spec)
				if err != nil {
					return nil, fmt.Errorf("%s: read: %w", addr, err)
				}
				pending = !found
			}
		}
		if pending {
			if st.Imports == nil {
				st.Imports = map[string]string{}
			}
			st.Imports[addr] = imp.ID
		}
		out = append(out, Imported{Address: addr, Pending: pending})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is not in the config, or not on this host (when)", to)
	}
	return out, e.Store.Save(st)
}
