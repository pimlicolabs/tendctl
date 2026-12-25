package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// svcImpl is kv with two trigger actions.
type svcImpl struct{ kvImpl }

func (svcImpl) TriggerActions() []resource.TriggerAction {
	return []resource.TriggerAction{{Name: "reload", Argument: "reloaded_by"}, {Name: "restart", Argument: "restarted_by"}}
}

func (s svcImpl) Trigger(c *resource.Ctx, spec *kvSpec, action string) error {
	*s.triggers = append(*s.triggers, action+" "+spec.Key)
	return nil
}

func serviceFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("svc", "", false, svcImpl{f.kv()}),
	)
	return f
}

// service is svc.s, triggered by each address in by: "<address> <action>".
func service(t *testing.T, by ...string) graph.Resource {
	r := typed(t, "svc.s", "s")
	r.TriggerActions = map[string]string{}
	for _, b := range by {
		src, action, _ := strings.Cut(b, " ")
		r.TriggeredBy, r.TriggerActions[src] = append(r.TriggeredBy, src), action
	}
	return r
}

func inModule(name string, r graph.Resource) graph.Resource {
	r.Module = "module." + name
	return r
}

// fired is what the plan says of the trigger of svc.s.
func fired(p *Plan) string {
	for _, c := range p.Changes {
		if c.Address == "svc.s" {
			return c.TriggerAction + " by " + strings.Join(c.TriggeredBy, " ")
		}
	}
	return ""
}

// TestTriggerActions: of the actions that fire for a resource in one apply, the
// strongest runs, once, after everything that fired it.
func TestTriggerActions(t *testing.T) {
	a := func(v string) graph.Resource { return res(t, "a", "a", v) }
	b := func(v string) graph.Resource { return res(t, "b", "b", v) }
	x := func(v string) graph.Resource { return res(t, `x["1"]`, "x1", v) }
	y := func(v string) graph.Resource { return res(t, `x["2"]`, "x2", v) }
	s := func(by ...string) graph.Resource { return service(t, by...) }
	for name, tc := range map[string]struct {
		before, after []graph.Resource
		plan, ran     string
	}{
		"the weaker one": {
			[]graph.Resource{a("1"), b("1"), s("kv.a reload", "kv.b restart")},
			[]graph.Resource{a("2"), b("1"), s("kv.a reload", "kv.b restart")}, "reload by kv.a", "reload s"},
		"the stronger one": {
			[]graph.Resource{a("1"), b("1"), s("kv.a reload", "kv.b restart")},
			[]graph.Resource{a("1"), b("2"), s("kv.a reload", "kv.b restart")}, "restart by kv.b", "restart s"},
		"both, the weaker first": {
			[]graph.Resource{a("1"), b("1"), s("kv.a reload", "kv.b restart")},
			[]graph.Resource{a("2"), b("2"), s("kv.a reload", "kv.b restart")}, "restart by kv.a kv.b", "restart s"},
		"both, the stronger first": {
			[]graph.Resource{a("1"), b("1"), s("kv.a restart", "kv.b reload")},
			[]graph.Resource{a("2"), b("2"), s("kv.a restart", "kv.b reload")}, "restart by kv.a kv.b", "restart s"},
		"neither": {
			[]graph.Resource{a("1"), s("kv.a reload")},
			[]graph.Resource{a("1"), s("kv.a reload")}, "", ""},
		"a block, and one of its instances": {
			[]graph.Resource{x("1"), y("1"), s("kv.x reload", `kv.x["1"] restart`)},
			[]graph.Resource{x("2"), y("1"), s("kv.x reload", `kv.x["1"] restart`)}, `restart by kv.x["1"]`, "restart s"},
		"a block, and another instance": {
			[]graph.Resource{x("1"), y("1"), s("kv.x reload", `kv.x["1"] restart`)},
			[]graph.Resource{x("1"), y("2"), s("kv.x reload", `kv.x["1"] restart`)}, `reload by kv.x["2"]`, "reload s"},
		// It fires what it did, with the list or without.
		"a source leaves, the weaker": {
			[]graph.Resource{a("1"), b("1"), s("kv.a reload", "kv.b restart")},
			[]graph.Resource{b("1"), s("kv.b restart")}, "reload by kv.a", "reload s"},
		"a source leaves, the stronger": {
			[]graph.Resource{a("1"), b("1"), s("kv.a reload", "kv.b restart")},
			[]graph.Resource{a("1"), s("kv.a reload")}, "restart by kv.b", "restart s"},
		"a source leaves while the other changes": {
			[]graph.Resource{a("1"), b("1"), s("kv.a reload", "kv.b restart")},
			[]graph.Resource{a("2"), s("kv.a reload")}, "restart by kv.a kv.b", "restart s"},
		"every source leaves": {
			[]graph.Resource{a("1"), s("kv.a reload")},
			[]graph.Resource{s()}, "reload by kv.a", "reload s"},
		"an instance leaves, of a block that moved": {
			[]graph.Resource{x("1"), y("1"), s("kv.x restart")},
			[]graph.Resource{x("1"), s("kv.x reload")}, `restart by kv.x["2"]`, "restart s"},
		"an instance leaves, with its own entry, of a block that stays": {
			[]graph.Resource{x("1"), y("1"), s("kv.x reload", `kv.x["2"] restart`)},
			[]graph.Resource{x("1"), s("kv.x reload")}, `restart by kv.x["2"]`, "restart s"},
		"a resource leaves, with its own entry, of a module that stays": {
			[]graph.Resource{res(t, "a", "a", "1"), inModule("m", res(t, "b", "b", "1")), inModule("m", res(t, "c", "c", "1")), s("module.m reload", "module.m.kv.b restart")},
			[]graph.Resource{res(t, "a", "a", "1"), inModule("m", res(t, "c", "c", "1")), s("module.m reload")}, "restart by module.m.kv.b", "restart s"},
		"no longer listed, and changed": {
			[]graph.Resource{a("1"), s("kv.a reload")},
			[]graph.Resource{a("2"), s()}, "reload by kv.a", "reload s"},
		// What the config says now holds.
		"moved to the stronger": {
			[]graph.Resource{a("1"), s("kv.a reload")},
			[]graph.Resource{a("2"), s("kv.a restart")}, "restart by kv.a", "restart s"},
		"moved to the weaker": {
			[]graph.Resource{a("1"), s("kv.a restart")},
			[]graph.Resource{a("2"), s("kv.a reload")}, "reload by kv.a", "reload s"},
		"moved, and unchanged": {
			[]graph.Resource{a("1"), s("kv.a restart")},
			[]graph.Resource{a("1"), s("kv.a reload")}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := serviceFixture(t)
			f.t = t
			f.apply(tc.before...)
			if len(f.triggers) != 0 {
				t.Fatalf("triggered when it was created: %v", f.triggers)
			}
			if got := fired(f.apply(tc.after...)); got != tc.plan {
				t.Errorf("planned %q, want %q", got, tc.plan)
			}
			if got := strings.Join(f.triggers, ", "); got != tc.ran {
				t.Errorf("ran %q, want %q", got, tc.ran)
			}
			if p := f.plan(tc.after...); !p.Done() {
				t.Errorf("not converged: %s, unrecorded %v", actions(p), p.Unrecorded)
			}
			// The next change goes by the lists as they are now.
			f.triggers = nil
			f.apply(tc.after...)
			if len(f.triggers) != 0 {
				t.Errorf("triggered again: %v", f.triggers)
			}
		})
	}
}

// A resource that is updated and triggered in one apply says both.
func TestTriggerActionOfAnUpdate(t *testing.T) {
	f := serviceFixture(t)
	s := service(t, "kv.a reload")
	f.apply(res(t, "a", "a", "1"), s)
	f.host["s"] = "by hand"
	p := f.apply(res(t, "a", "a", "2"), s)
	if got := actions(p); got != "kv.a:update svc.s:update" || fired(p) != "reload by kv.a" || !slices.Equal(f.triggers, []string{"reload s"}) {
		t.Errorf("planned %s, %s, ran %v", got, fired(p), f.triggers)
	}
	// One that is made fires nothing.
	delete(f.host, "s")
	f.triggers = nil
	if p := f.apply(res(t, "a", "a", "3"), s); fired(p) != " by " || len(f.triggers) != 0 {
		t.Errorf("planned %q, ran %v", fired(p), f.triggers)
	}
}

// A plan carries the action in its JSON, and an apply of the saved plan fails
// when another one would run.
func TestTriggerActionInASavedPlan(t *testing.T) {
	f := serviceFixture(t)
	f.apply(res(t, "a", "a", "1"), service(t, "kv.a reload"))
	raw, err := json.Marshal(f.plan(res(t, "a", "a", "2"), service(t, "kv.a reload")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"action":"trigger","triggered_by":["kv.a"],"trigger_action":"reload"`) {
		t.Errorf("as JSON: %s", raw)
	}
	var saved Plan
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	apply := func(by string) error {
		_, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{res(t, "a", "a", "2"), service(t, by)}}, &saved)
		return err
	}
	if err := apply("kv.a restart"); !errors.Is(err, ErrPlanChanged) || !strings.Contains(err.Error(), `change svc.s: trigger_action was "reload", now "restart"`) {
		t.Errorf("another action: %v", err)
	}
	if len(f.triggers) != 0 || f.host["a"] != "1" {
		t.Errorf("changed the host: %v, %v", f.triggers, f.host)
	}
	if err := apply("kv.a reload"); err != nil || !slices.Equal(f.triggers, []string{"reload s"}) {
		t.Errorf("the saved plan: %v, ran %v", err, f.triggers)
	}
}

// A record from before the type had several actions has none for its sources: a
// source that leaves the config fires the strongest, which covers what it fired
// then, and one that is still listed what the config says.
func TestTriggerActionOfAnOldRecord(t *testing.T) {
	a := func(v string) graph.Resource { return res(t, "a", "a", v) }
	x := func(key string) graph.Resource { return res(t, `x["`+key+`"]`, key, "1") }
	for _, tc := range []struct {
		before    []graph.Resource
		after     []graph.Resource
		plan, ran string
	}{
		{[]graph.Resource{a("1"), service(t, "kv.a reload")}, []graph.Resource{service(t)}, "restart by kv.a", "restart s"},
		{[]graph.Resource{x("1"), x("2"), service(t, "kv.x reload")}, []graph.Resource{x("1"), service(t, "kv.x reload")}, `reload by kv.x["2"]`, "reload s"},
		{[]graph.Resource{a("1"), service(t, "kv.a reload")}, []graph.Resource{a("2"), service(t, "kv.a reload")}, "reload by kv.a", "reload s"},
		{[]graph.Resource{a("1"), service(t, "kv.a reload")}, []graph.Resource{a("1"), service(t, "kv.a reload")}, "", ""},
	} {
		f := serviceFixture(t)
		f.apply(tc.before...)
		st, err := f.engine.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Resources["svc.s"].TriggerActions; len(got) != 1 {
			t.Fatalf("recorded %v", got)
		}
		st.Resources["svc.s"].TriggerActions = nil
		if err := f.engine.Store.Save(st); err != nil {
			t.Fatal(err)
		}
		if got := fired(f.apply(tc.after...)); got != tc.plan || strings.Join(f.triggers, " ") != tc.ran {
			t.Errorf("planned %q, ran %v, want %q", got, f.triggers, tc.plan)
		}
		if p := f.plan(tc.after...); !p.Done() {
			t.Errorf("not converged: %s, unrecorded %v", actions(p), p.Unrecorded)
		}
	}
}

// A graph must name the actions, as the config language does.
func TestTriggerActionsOfAGraph(t *testing.T) {
	f := serviceFixture(t)
	a := res(t, "a", "a", "1")
	single := res(t, "b", "b", "1")
	single.TriggeredBy, single.TriggerActions = []string{"kv.a"}, map[string]string{"kv.a": "reload"}
	unlisted := service(t)
	unlisted.TriggerActions = map[string]string{"kv.a": "reload"}
	for want, r := range map[string]graph.Resource{
		`svc.s: triggered by kv.a with the action "", which svc does not have`:     service(t, "kv.a"),
		`svc.s: triggered by kv.a with the action "stop", which svc does not have`: service(t, "kv.a stop"),
		`kv.b: has a trigger action for kv.a, which does not fire one`:             single,
		`svc.s: has a trigger action for kv.a, which does not fire one`:            unlisted,
	} {
		if _, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: []graph.Resource{a, r}}); err == nil || err.Error() != want {
			t.Errorf("%v, want %s", err, want)
		}
	}
}
