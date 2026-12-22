package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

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

// Import makes the resource of g at imp.To, or every instance of that
// for_each block, tend's own on this host, as an import in the graph does on
// every host. It changes only the state: one tend adopted becomes owned at
// once, and one tend does not manage yet waits for the next apply, whose
// plan shows it.
func (e *Engine) Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]Imported, error) {
	if err := g.Validate(); err != nil {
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
	var current string
	c := e.newCtx(ctx, &current)
	var out []Imported
	for _, r := range g.Resources {
		addr := r.Address()
		if addr != imp.To && !strings.HasPrefix(addr, imp.To+"[") {
			continue
		}
		if imp.ID != "" && addr != imp.To {
			return nil, fmt.Errorf("%s has for_each: name one instance, such as %s, to import by id", imp.To, addr)
		}
		t, ok := e.Registry[r.Type]
		if !ok {
			return nil, fmt.Errorf("%s: unknown resource type %q", addr, r.Type)
		}
		if err := t.CheckImport(resource.Import{ID: imp.ID}); err != nil {
			return nil, fmt.Errorf("%s: %w", addr, err)
		}
		spec, err := t.Decode(r.Spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", addr, err)
		}
		if t.IsSetting(c, spec) {
			return nil, fmt.Errorf("%s is a setting: tend sets it whatever it was, and there is nothing to import", addr)
		}
		// A record at the address, or one the resource goes on with after a
		// rename.
		i := slices.IndexFunc(allRecords(st), func(rec *state.Record) bool { return rec.Type == r.Type && rec.ID == t.ID(spec) })
		if i < 0 {
			if st.Imports == nil {
				st.Imports = map[string]string{}
			}
			st.Imports[addr] = imp.ID
		} else {
			allRecords(st)[i].Ownership = state.Owned
		}
		out = append(out, Imported{Address: addr, Pending: i < 0})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is not in the config, or not on this host (when)", imp.To)
	}
	return out, e.Store.Save(st)
}
