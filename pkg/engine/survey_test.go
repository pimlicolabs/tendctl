package engine

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// rest is a fake resource.Surveyor: the keys on the fake host that no kv
// declares, which it notes or, with purge, deletes. A box, "box-x", stays when the
// lifecycle ignores boxes, and keeps the key x.
type restSpec struct {
	Purge bool `hcl:"purge,optional" json:"purge,omitempty"`
}

type restObserved struct {
	Keys  []string `json:"keys,omitempty"`
	Boxes []string `json:"boxes,omitempty"`
}

type restImpl struct{ host map[string]string }

func (restImpl) Systems() []string                     { return everySystem }
func (restImpl) ID(*restSpec) string                   { return "rest" }
func (restImpl) Setting(*resource.Ctx, *restSpec) bool { return true }

func (r restImpl) keys(c *resource.Ctx) []string {
	var out []string
	for k := range r.host {
		key := "kv " + k
		if (c.Declared[key] == nil || c.Forgotten[key]) && c.Removing[key] == nil {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func (r restImpl) Read(c *resource.Ctx, s *restSpec) (restObserved, bool, error) {
	if !s.Purge {
		return restObserved{}, true, nil
	}
	var o restObserved
	_, ignored := c.Ignored["boxes"]
	for _, k := range r.keys(c) {
		if strings.HasPrefix(k, "box-") {
			o.Boxes = append(o.Boxes, k)
		} else if _, boxed := r.host["box-"+k]; !boxed || !ignored {
			o.Keys = append(o.Keys, k)
		}
	}
	return o, true, nil
}

func (r restImpl) Survey(c *resource.Ctx, s *restSpec) ([]string, error) {
	if keys := r.keys(c); !s.Purge && len(keys) > 0 {
		return []string{strings.Join(keys, ", ")}, nil
	}
	if _, ignored := c.Ignored["boxes"]; ignored {
		return []string{"boxes stay"}, nil
	}
	return nil, nil
}

func (restImpl) Desired(*resource.Ctx, *restSpec) (restObserved, error) { return restObserved{}, nil }

func (r restImpl) Create(c *resource.Ctx, s *restSpec, existing *restObserved) (struct{}, error) {
	return struct{}{}, r.Update(c, s, *existing, struct{}{})
}

func (r restImpl) Update(_ *resource.Ctx, _ *restSpec, current restObserved, _ struct{}) error {
	for _, k := range slices.Concat(current.Keys, current.Boxes) {
		delete(r.host, k)
	}
	return nil
}

func (restImpl) Delete(*resource.Ctx, *restSpec, struct{}) error { return nil }

func TestSurveyor(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()),
		resource.Define[restSpec, restObserved, struct{}]("rest", "", false, restImpl{f.host}),
	)
	rest := func(purge bool) graph.Resource {
		r, err := graph.New("rest", "r", restSpec{Purge: purge})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a, b := res(t, "a", "a", "1"), res(t, "b", "b", "1")
	check := func(p *Plan, want string, drift int, notes ...Note) {
		t.Helper()
		if got := actions(p); got != want || len(p.Drift) != drift || !reflect.DeepEqual(p.Notes, notes) {
			t.Fatalf("plan %q, drift %+v, notes %+v, want %q, %d and %+v", got, p.Drift, p.Notes, want, drift, notes)
		}
	}

	f.host["hand"] = "x"
	f.apply(a, b, rest(false))
	approved := f.plan(a, b, rest(false))
	check(approved, "", 0, Note{"rest.r", "hand"})

	// A note is no part of what is approved.
	f.host["other"] = "x"
	if _, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{a, b, rest(false)}}, approved); err != nil {
		t.Fatal(err)
	}
	check(f.plan(a, b, rest(false)), "", 0, Note{"rest.r", "hand, other"})

	check(f.apply(a, b, rest(true)), "rest.r:update", 0)
	check(f.plan(a, b, rest(true)), "", 0)
	f.host["hand"] = "x"
	check(f.apply(a, b, rest(true)), "rest.r:update", 1)

	// What leaves the config is left to its own removal, and what is forgotten
	// is nobody's: neither is a change outside tend.
	check(f.apply(b, rest(true)), "kv.a:delete", 0)
	g := &graph.Graph{Resources: []graph.Resource{rest(true)}, Removed: []graph.Removed{{From: "kv.b", OnRemove: graph.OnRemoveForget}}}
	check(f.applyGraph(g), "kv.b:forget rest.r:update", 0)
	check(f.plan(rest(true)), "", 0)
	if len(f.host) > 0 {
		t.Fatalf("left: %v", f.host)
	}
}

// TestSurveyorIgnores: a Surveyor knows in every Read what the lifecycle ignores,
// so what that keeps is neither planned nor drift, and the plan is empty again.
func TestSurveyorIgnores(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(resource.Define[restSpec, restObserved, struct{}]("rest", "", false, restImpl{f.host}))
	r, err := graph.New("rest", "r", restSpec{Purge: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Lifecycle.IgnoreChanges = []string{"boxes"}
	f.apply(r)
	f.host["x"], f.host["box-x"], f.host["y"] = "1", "1", "1"
	notes := []Note{{"rest.r", "boxes stay"}}
	p := f.apply(r)
	if got := actions(p); got != "rest.r:update" || !reflect.DeepEqual(p.Changes[0].Diff, []FieldDiff{{Attr: "keys", Old: []any{"y"}}}) || !reflect.DeepEqual(p.Notes, notes) {
		t.Fatalf("plan %q, %+v, notes %+v", got, p.Changes, p.Notes)
	}
	if p = f.plan(r); actions(p) != "" || len(p.Drift) > 0 || !p.Done() {
		t.Fatalf("not converged: %+v", p)
	}
	if len(f.host) != 2 {
		t.Fatalf("left: %v", f.host)
	}
}
