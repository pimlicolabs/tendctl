package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// A newer tend, or one from before tend lost a type, left a record that this one
// has no type for. Nothing changes then, whatever the config says and wherever the
// state has the record: it used to panic in the middle of an apply.
func TestRecordOfAnUnknownType(t *testing.T) {
	const want = `newer.b: this tend has no resource type newer, so it can neither manage the resource nor delete or forget it
Use the tend that last applied here, or a newer one. To go on with this one, remove the resource with that one first`
	forget := func(on string) []graph.Removed { return []graph.Removed{{From: "newer.b", OnRemove: on}} }
	a := res(t, "a", "k1", "v")
	for name, tc := range map[string]struct {
		state func(st *state.State, rec *state.Record)
		graph *graph.Graph
	}{
		"it left the config":  {graph: graphOf(a)},
		"all left the config": {graph: graphOf()},
		"with an update":      {graph: graphOf(res(t, "a", "k1", "changed"))},
		"with a replacement":  {graph: graphOf(res(t, "a", "k2", "v"))},
		"to delete":           {graph: &graph.Graph{Resources: []graph.Resource{a}, Removed: forget(graph.OnRemoveDelete)}},
		"to forget":           {graph: &graph.Graph{Resources: []graph.Resource{a}, Removed: forget(graph.OnRemoveForget)}},
		"its own on_remove": {graph: graphOf(a), state: func(_ *state.State, rec *state.Record) {
			rec.Lifecycle.OnRemove = graph.OnRemoveForget
		}},
		"adopted": {graph: graphOf(a), state: func(_ *state.State, rec *state.Record) { rec.Ownership = state.Adopted }},
		"deposed": {graph: graphOf(a), state: func(st *state.State, rec *state.Record) {
			delete(st.Resources, rec.Address)
			st.Deposed = append(st.Deposed, rec)
		}},
		"forgotten by an apply that failed": {graph: graphOf(a), state: func(st *state.State, rec *state.Record) {
			delete(st.Resources, rec.Address)
			st.Forgotten = append(st.Forgotten, rec)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.engine.Registry = resource.NewRegistry(
				resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()),
				resource.Define[kvSpec, kvObserved, kvData]("newer", "", true, f.kv()),
			)
			b, err := graph.New("newer", "b", kvSpec{Key: "/srv/b", Value: "v"})
			if err != nil {
				t.Fatal(err)
			}
			f.apply(a, b)
			if tc.state != nil {
				st, err := f.engine.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				tc.state(st, st.Resources["newer.b"])
				if err := f.engine.Store.Save(st); err != nil {
					t.Fatal(err)
				}
			}
			read := func() string {
				raw, err := os.ReadFile(filepath.Join(f.engine.Store.Dir, "state.json"))
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
			before := read()
			f.use(false, f.kv())
			f.calls = nil
			_, planned := f.engine.Plan(context.Background(), tc.graph)
			_, applied := f.engine.Apply(context.Background(), tc.graph, nil)
			_, imported := f.engine.Import(context.Background(), graphOf(a), graph.Import{To: "kv.a"})
			for _, err := range []error{planned, applied, imported} {
				if err == nil || err.Error() != want {
					t.Errorf("err = %v", err)
				}
			}
			if after := read(); after != before || len(f.calls) > 0 {
				t.Errorf("something changed: %v\n%s", f.calls, after)
			}
		})
	}
}

// A provider that cannot be used is an error too, whether the config names it or
// only a record does.
func TestProviderThatIsMissing(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v"))
	f.engine.Providers = []provider.Binary{{Name: "p", SHA256: strings.Repeat("0", 64), Path: "/nowhere"}}
	if _, err := f.engine.Plan(context.Background(), graphOf()); err == nil || !strings.HasPrefix(err.Error(), "provider p: ") {
		t.Errorf("in the config: %v", err)
	}
	f.engine.Providers = nil
	st, err := f.engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources["other.b"] = &state.Record{Address: "other.b", Type: "other", ID: "b", Provider: strings.Repeat("0", 64)}
	if err := f.engine.Store.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Plan(context.Background(), graphOf()); err == nil || !strings.HasPrefix(err.Error(), "other.b: the provider that last applied it: ") {
		t.Errorf("in the state: %v", err)
	}
}
